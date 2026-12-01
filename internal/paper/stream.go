package paper

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"piquant-live/internal/engine"
	"piquant-live/internal/marketdata"
)

// StreamConfig configures the public Binance market stream ingestor.
type StreamConfig struct {
	// Endpoint is the Binance WebSocket URL.
	// Default: wss://data-stream.binance.vision:9443/stream?streams=btcusdt@depth20@100ms/ethusdt@depth20@100ms/btcusdt@trade/ethusdt@trade
	Endpoint string

	// Symbols to track (default: BTCUSDT, ETHUSDT)
	Symbols []string

	// ReconnectBase is the initial backoff duration (default: 500ms)
	ReconnectBase time.Duration

	// ReconnectMax is the max exponential backoff (default: 15s)
	ReconnectMax time.Duration

	// EnableFallback flags the feed as fallback (no quoting, frozen marks) while it is offline or stale.
	// Default: false for paper dry run data integrity.
	EnableFallback bool
}

// BuildBinanceStreamURL constructs the Binance combined WebSocket URL for the given symbols.
func BuildBinanceStreamURL(symbols []string) string {
	return "wss://data-stream.binance.vision:9443/stream?streams=" + binanceStreamList(symbols)
}

// BuildBinanceUSStreamURL builds the Binance.US public combined-stream URL (depth20@100ms +
// trades). Binance.com rejects US IPs, so US accounts must quote against the Binance.US book.
func BuildBinanceUSStreamURL(symbols []string) string {
	return "wss://stream.binance.us:9443/stream?streams=" + binanceStreamList(symbols)
}

func binanceStreamList(symbols []string) string {
	if len(symbols) == 0 {
		symbols = DefaultSymbols()
	}
	streams := make([]string, 0, len(symbols)*2)
	for _, s := range symbols {
		clean := strings.ToLower(strings.TrimSpace(s))
		if clean == "" {
			continue
		}
		streams = append(streams, clean+"@depth20@100ms", clean+"@trade")
	}
	return strings.Join(streams, "/")
}

// DefaultStreamConfig returns institutional defaults for Binance public feeds.
func DefaultStreamConfig() StreamConfig {
	return StreamConfig{
		Endpoint:       "wss://data-stream.binance.vision:9443/stream?streams=btcusdt@depth20@100ms/ethusdt@depth20@100ms/btcusdt@trade/ethusdt@trade",
		Symbols:        DefaultSymbols(),
		ReconnectBase:  500 * time.Millisecond,
		ReconnectMax:   15 * time.Second,
		EnableFallback: false,
	}
}

// MarketStreamIngestor connects to Binance public multi-stream WebSocket without credentials,
// parses depth20 and trades, maintains sequenced L2 order books, and pushes MarketEvents
// to an engine.SPSCRing with zero heap allocations on the hot path.
type MarketStreamIngestor struct {
	cfg        StreamConfig
	ring       *engine.SPSCRing
	booksMu    sync.RWMutex
	books      map[string]*marketdata.L2OrderBook
	symbolIDs  map[string]uint16
	symbolByID map[uint16]string // reverse of symbolIDs, for O(1) SymbolForID

	connected atomic.Bool
	fallback  atomic.Bool
	stats     StreamStats

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// StreamStats captures ingestor throughput and telemetry.
type StreamStats struct {
	TotalEvents     atomic.Uint64
	DepthUpdates    atomic.Uint64
	Trades          atomic.Uint64
	GapsDetected    atomic.Uint64
	Reconnects      atomic.Uint64
	FallbackTicks   atomic.Uint64
	RingDrops       atomic.Uint64
	LastEventNs     atomic.Int64
	LastRealEventNs atomic.Int64 // Last non-fallback event timestamp
}

// NewMarketStreamIngestor instantiates the live market ingestor.
func NewMarketStreamIngestor(cfg StreamConfig, ring *engine.SPSCRing) *MarketStreamIngestor {
	if cfg.Endpoint == "" {
		cfg.Endpoint = DefaultStreamConfig().Endpoint
	}
	if len(cfg.Symbols) == 0 {
		cfg.Symbols = DefaultSymbols()
	}
	if cfg.ReconnectBase <= 0 {
		cfg.ReconnectBase = 500 * time.Millisecond
	}
	if cfg.ReconnectMax <= 0 {
		cfg.ReconnectMax = 15 * time.Second
	}

	books := make(map[string]*marketdata.L2OrderBook, len(cfg.Symbols))
	symIDs := make(map[string]uint16, len(cfg.Symbols))
	byID := make(map[uint16]string, len(cfg.Symbols))
	for idx, s := range cfg.Symbols {
		upper := strings.ToUpper(s)
		books[upper] = marketdata.NewL2OrderBook(upper)
		symIDs[upper] = uint16(idx)
		byID[uint16(idx)] = upper
	}

	return &MarketStreamIngestor{
		cfg:        cfg,
		ring:       ring,
		books:      books,
		symbolIDs:  symIDs,
		symbolByID: byID,
	}
}

// Start begins the background streaming loop.
func (m *MarketStreamIngestor) Start(ctx context.Context) {
	streamCtx, cancel := context.WithCancel(ctx)
	m.cancel = cancel

	m.wg.Add(1)
	go m.runLoop(streamCtx)

	if m.cfg.EnableFallback {
		m.wg.Add(1)
		go m.fallbackWatchdog(streamCtx)
	}
}

// Stop terminates the ingestor and waits for routines to exit.
func (m *MarketStreamIngestor) Stop() {
	if m.cancel != nil {
		m.cancel()
	}
	m.wg.Wait()
}

// IsConnected reports whether live WebSocket frames are currently arriving.
func (m *MarketStreamIngestor) IsConnected() bool {
	return m.connected.Load()
}

// IsFallback reports whether fallback synthetic generator is actively driving the ring.
func (m *MarketStreamIngestor) IsFallback() bool {
	return m.fallback.Load()
}

// Stats returns a snapshot of stream statistics.
func (m *MarketStreamIngestor) Stats() (total, depths, trades, gaps, reconnects, fallbacks uint64, lastNs, lastRealNs int64) {
	return m.stats.TotalEvents.Load(),
		m.stats.DepthUpdates.Load(),
		m.stats.Trades.Load(),
		m.stats.GapsDetected.Load(),
		m.stats.Reconnects.Load(),
		m.stats.FallbackTicks.Load(),
		m.stats.LastEventNs.Load(),
		m.stats.LastRealEventNs.Load()
}

// GetL2Book returns a clone of the current in-memory L2 book for a symbol.
// SymbolForID returns the symbol a ring event's SymbolID refers to ("" if unknown).
func (m *MarketStreamIngestor) SymbolForID(id uint16) string {
	m.booksMu.RLock()
	defer m.booksMu.RUnlock()
	return m.symbolByID[id]
}

// CopyL2Book copies the symbol's book into dst without allocating (engine hot path).
func (m *MarketStreamIngestor) CopyL2Book(symbol string, dst *marketdata.L2OrderBook) bool {
	m.booksMu.RLock()
	defer m.booksMu.RUnlock()
	b, ok := m.books[symbol]
	if !ok {
		b, ok = m.books[strings.ToUpper(symbol)]
	}
	if !ok {
		return false
	}
	*dst = *b
	return true
}

func (m *MarketStreamIngestor) GetL2Book(symbol string) (*marketdata.L2OrderBook, bool) {
	m.booksMu.RLock()
	defer m.booksMu.RUnlock()
	b, ok := m.books[strings.ToUpper(symbol)]
	if !ok {
		return nil, false
	}
	cp := *b
	return &cp, true
}

func (m *MarketStreamIngestor) runLoop(ctx context.Context) {
	defer m.wg.Done()

	backoff := m.cfg.ReconnectBase
	if backoff < 200*time.Millisecond {
		backoff = 200 * time.Millisecond
	}
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		connStart := time.Now()
		_ = m.connectAndStream(ctx)
		m.connected.Store(false)
		if ctx.Err() != nil {
			return
		}

		m.stats.Reconnects.Add(1)

		// If connection was healthy for > 15s, reset backoff to base
		if time.Since(connStart) > 15*time.Second {
			backoff = m.cfg.ReconnectBase
		} else {
			backoff *= 2
			if backoff > m.cfg.ReconnectMax {
				backoff = m.cfg.ReconnectMax
			}
		}

		// Add +/- 20% jitter to prevent thundering-herd reconnect storms on network drops
		jitter := time.Duration(float64(backoff) * (0.8 + 0.4*(float64(time.Now().UnixNano()%100)/100.0)))
		select {
		case <-ctx.Done():
			return
		case <-time.After(jitter):
		}
	}
}

// binanceCandidateEndpoints returns the ordered failover endpoints and optional vision fallback URL.
func binanceCandidateEndpoints(endpoint string) ([]string, string) {
	endpoints := []string{endpoint}
	var visionFallback string
	// If connecting to data-stream.binance.vision, add stream.binance.com:9443 as secondary fallback.
	// If connecting to stream.binance.com, add data-stream.binance.vision:9443 as fallback and promote on HTTP 451.
	if strings.Contains(endpoint, "data-stream.binance.vision") {
		if u, err := url.Parse(endpoint); err == nil {
			comURL := *u
			comURL.Host = "stream.binance.com:9443"
			endpoints = append(endpoints, comURL.String())
		}
	} else if strings.Contains(endpoint, "stream.binance.com") {
		if u, err := url.Parse(endpoint); err == nil {
			visionURL := *u
			visionURL.Host = "data-stream.binance.vision:9443"
			visionFallback = visionURL.String()
			endpoints = append(endpoints, visionFallback)
		}
	}
	return endpoints, visionFallback
}

// connectAndStream dials the public WebSocket, performs handshake, and reads frames.
func (m *MarketStreamIngestor) connectAndStream(ctx context.Context) error {
	endpoints, visionFallback := binanceCandidateEndpoints(m.cfg.Endpoint)

	var lastErr error
	for i, ep := range endpoints {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		err := m.dialAndStreamEndpoint(ctx, ep)
		if err == nil || ctx.Err() != nil {
			return err
		}
		lastErr = err
		// If returned 451 legal restriction, promote data-stream.binance.vision and try next candidate immediately
		if strings.Contains(err.Error(), "451") {
			if visionFallback != "" && strings.Contains(ep, "stream.binance.com") {
				m.cfg.Endpoint = visionFallback
			}
			if i+1 < len(endpoints) {
				log.Printf("[MarketStreamIngestor] Endpoint %s returned HTTP 451 (geoblocked in US by Binance policy); failing over to public gateway...", ep)
				continue
			}
		}
		// On other network errors, also try the next fallback endpoint (if available) before backing off
		if i+1 < len(endpoints) {
			log.Printf("[MarketStreamIngestor] Endpoint %s returned error: %v; trying fallback gateway...", ep, err)
			continue
		}
		// No fallback available or already tried all endpoints, break to respect backoff
		break
	}
	return lastErr
}

func (m *MarketStreamIngestor) dialAndStreamEndpoint(ctx context.Context, endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("invalid endpoint %s: %w", endpoint, err)
	}

	host := u.Host
	if !strings.Contains(host, ":") {
		if u.Scheme == "wss" {
			host += ":443"
		} else {
			host += ":80"
		}
	}

	d := net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 10 * time.Second,
	}
	dialCtx, dialCancel := context.WithTimeout(ctx, 8*time.Second)
	defer dialCancel()

	rawConn, err := d.DialContext(dialCtx, "tcp", host)
	if err != nil {
		return fmt.Errorf("dial failed to %s: %w", host, err)
	}

	var conn net.Conn = rawConn
	if u.Scheme == "wss" {
		tlsConn := tls.Client(rawConn, &tls.Config{
			ServerName: strings.Split(u.Host, ":")[0],
		})
		if err := tlsConn.HandshakeContext(dialCtx); err != nil {
			_ = rawConn.Close()
			return fmt.Errorf("tls handshake failed to %s: %w", host, err)
		}
		conn = tlsConn
	}
	defer conn.Close()
	defer m.connected.Store(false)

	stopWatcher := make(chan struct{})
	defer close(stopWatcher)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stopWatcher:
		}
	}()

	// WebSocket Client Handshake (RFC 6455)
	wsKey := make([]byte, 16)
	_, _ = rand.Read(wsKey)
	keyB64 := base64.StdEncoding.EncodeToString(wsKey)

	path := u.Path
	if u.RawQuery != "" {
		path += "?" + u.RawQuery
	}

	req := fmt.Sprintf("GET %s HTTP/1.1\r\n"+
		"Host: %s\r\n"+
		"Upgrade: websocket\r\n"+
		"Connection: Upgrade\r\n"+
		"Sec-WebSocket-Key: %s\r\n"+
		"Sec-WebSocket-Version: 13\r\n\r\n", path, u.Host, keyB64)

	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte(req)); err != nil {
		return fmt.Errorf("handshake write failed: %w", err)
	}

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReaderSize(conn, 64*1024)
	respStatus, err := br.ReadString('\n')
	if err != nil {
		return fmt.Errorf("handshake read status failed: %w", err)
	}
	if !strings.Contains(respStatus, "101") {
		return fmt.Errorf("unexpected handshake response from %s: %s", host, strings.TrimSpace(respStatus))
	}

	// Consume remaining HTTP headers until \r\n\r\n
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return fmt.Errorf("handshake read header failed: %w", err)
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}

	_ = conn.SetWriteDeadline(time.Time{})
	_ = conn.SetReadDeadline(time.Time{})

	m.connected.Store(true)

	// Synchronize concurrent writes (keepalive ping goroutine vs read-loop pong).
	var writeMu sync.Mutex

	// Proactive keepalive ping loop to detect half-open TCP hangs in <= 15s
	pingCtx, pingCancel := context.WithCancel(ctx)
	defer pingCancel()
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-pingCtx.Done():
				return
			case <-ticker.C:
				writeMu.Lock()
				_ = sendWSPing(conn)
				writeMu.Unlock()
			}
		}
	}()

	// Read loop. One buffer is reused for every message, so the feed itself allocates nothing.
	ws := wsReader{r: br, onPing: func(p []byte) {
		writeMu.Lock()
		_ = sendWSPong(conn, p)
		writeMu.Unlock()
	}}
	for ctx.Err() == nil {
		_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
		payload, err := ws.next()
		if err != nil {
			return err
		}
		m.handleStreamPayload(payload)
	}
	return nil
}

// binanceDepth20Payload represents top 20 bids and asks payload from depth20 stream.
type binanceDepth20Payload struct {
	LastUpdateID uint64     `json:"lastUpdateId"`
	Bids         [][]string `json:"bids"`
	Asks         [][]string `json:"asks"`
}

// binanceTradePayload represents trade stream event.
// Note: explicitly mapping both lowercase and uppercase keys (e/E, t/T, m/M) prevents
// Go's encoding/json case-insensitive fallback from mistargeting string fields to int fields.
type binanceTradePayload struct {
	EventType string `json:"e"`
	EventTime int64  `json:"E"`
	Symbol    string `json:"s"`
	TradeID   uint64 `json:"t"`
	Price     string `json:"p"`
	Quantity  string `json:"q"`
	TradeTime int64  `json:"T"`
	IsBuyerMM bool   `json:"m"`
	Ignore    bool   `json:"M"`
}

// binanceCombinedStreamPayload wraps multi-stream payload: {"stream":"...","data":{...}}
type binanceCombinedStreamPayload struct {
	Stream string          `json:"stream"`
	Data   json.RawMessage `json:"data"`
}

// handleStreamPayload parses raw JSON and routes to SPSCRing using zero-alloc fast byte parsers.
func (m *MarketStreamIngestor) handleStreamPayload(payload []byte) {
	nowNs := time.Now().UnixNano()
	m.stats.LastEventNs.Store(nowNs)

	// Route based on stream name or JSON shape with zero heap allocations
	if bytes.Contains(payload, []byte(`"trade"`)) || bytes.Contains(payload, []byte(`"e":"trade"`)) {
		m.handleTradeUpdate(payload, nowNs)
	} else if bytes.Contains(payload, []byte(`"depth"`)) || bytes.Contains(payload, []byte(`"lastUpdateId"`)) || bytes.Contains(payload, []byte(`"bids"`)) || bytes.Contains(payload, []byte(`"asks"`)) {
		m.handleDepthUpdate(payload, nowNs)
	}
}

func (m *MarketStreamIngestor) handleDepthUpdate(payload []byte, nowNs int64) {
	var delta marketdata.OrderBookDelta
	if !marketdata.FastParseDepth20(payload, &delta) {
		return
	}

	symbol := marketdata.FastExtractSymbol(payload)

	m.booksMu.Lock()
	book, ok := m.books[symbol]
	if !ok {
		book = marketdata.NewL2OrderBook(symbol)
		m.books[symbol] = book
		m.symbolIDs[symbol] = uint16(len(m.symbolIDs))
		m.symbolByID[m.symbolIDs[symbol]] = symbol
	}

	// Set fresh snapshot or update in-place with zero allocations
	book.SetSnapshot(delta.FinalUpdateID(), delta.Bids, delta.Asks)
	symID := m.symbolIDs[symbol]
	mid, hasMid := book.MidPrice()
	m.booksMu.Unlock()

	if !hasMid && len(delta.Bids) > 0 && len(delta.Asks) > 0 {
		mid = (delta.Bids[0].Price + delta.Asks[0].Price) * 0.5
	}

	var size float64
	if len(delta.Bids) > 0 {
		size += delta.Bids[0].Size
	}
	if len(delta.Asks) > 0 {
		size += delta.Asks[0].Size
	}

	// Push to lock-free SPSC Ring
	if m.ring != nil {
		if !m.ring.Push(engine.MarketEvent{
			Timestamp: nowNs,
			Sequence:  delta.FinalUpdateID(),
			Price:     mid,
			Size:      size,
			Side:      0,
			Kind:      1, // Depth
			SymbolID:  symID,
		}) {
			m.stats.RingDrops.Add(1)
		}
	}

	m.stats.DepthUpdates.Add(1)
	m.stats.TotalEvents.Add(1)
	m.stats.LastRealEventNs.Store(nowNs)
}

func (m *MarketStreamIngestor) handleTradeUpdate(payload []byte, nowNs int64) {
	var (
		symbol       string
		price        float64
		qty          float64
		tradeTime    int64
		isBuyerMaker bool
	)
	if !marketdata.FastParseTrade(payload, &symbol, &price, &qty, &tradeTime, &isBuyerMaker) {
		return
	}
	if price <= 0 || qty <= 0 {
		return
	}
	if symbol == "" {
		return // never attribute a trade to a guessed symbol
	}

	m.booksMu.RLock()
	symID, ok := m.symbolIDs[symbol]
	m.booksMu.RUnlock()
	if !ok {
		m.booksMu.Lock()
		if id, exists := m.symbolIDs[symbol]; exists {
			symID = id
		} else {
			symID = uint16(len(m.symbolIDs))
			m.symbolIDs[symbol] = symID
			m.symbolByID[symID] = symbol
		}
		m.booksMu.Unlock()
	}

	side := uint8(1) // Buy
	if isBuyerMaker {
		side = 2 // Sell
	}

	if m.ring != nil {
		if !m.ring.Push(engine.MarketEvent{
			Timestamp: nowNs,
			Sequence:  uint64(tradeTime),
			Price:     price,
			Size:      qty,
			Side:      side,
			Kind:      0, // Trade
			SymbolID:  symID,
		}) {
			m.stats.RingDrops.Add(1)
		}
	}

	m.stats.Trades.Add(1)
	m.stats.TotalEvents.Add(1)
	m.stats.LastRealEventNs.Store(nowNs)
}

// fallbackWatchdog flags the feed as fallback while no real event has arrived for 2 seconds. It publishes
// nothing: the ring has a single producer (the feed), and a synthetic price queued just before the feed
// recovers would be read as a real one. The engine already pauses quoting and freezes marks on the flag.
func (m *MarketStreamIngestor) fallbackWatchdog(ctx context.Context) {
	defer m.wg.Done()

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			lastRealNs := m.stats.LastRealEventNs.Load()
			stale := lastRealNs == 0 || (time.Now().UnixNano()-lastRealNs) > int64(2*time.Second)
			m.fallback.Store(stale)
			if stale {
				m.stats.FallbackTicks.Add(1)
			}
		}
	}
}

// sendWSPong replies to a WebSocket ping frame with bounded write timeout.
func sendWSPong(w io.Writer, payload []byte) error {
	var header []byte
	n := len(payload)
	if n <= 125 {
		header = []byte{0x8A, 0x80 | byte(n)} // Client frames must be masked
	} else {
		return nil
	}

	// 4-byte mask key
	mask := []byte{0x12, 0x34, 0x56, 0x78}
	maskedPayload := make([]byte, n)
	for i := 0; i < n; i++ {
		maskedPayload[i] = payload[i] ^ mask[i%4]
	}

	packet := append(header, mask...)
	packet = append(packet, maskedPayload...)
	if c, ok := w.(interface{ SetWriteDeadline(time.Time) error }); ok {
		_ = c.SetWriteDeadline(time.Now().Add(3 * time.Second))
	}
	_, err := w.Write(packet)
	return err
}

// sendWSPing sends an active keepalive ping frame with bounded write timeout.
func sendWSPing(w io.Writer) error {
	pingFrame := []byte{0x89, 0x80, 0x12, 0x34, 0x56, 0x78}
	if c, ok := w.(interface{ SetWriteDeadline(time.Time) error }); ok {
		_ = c.SetWriteDeadline(time.Now().Add(3 * time.Second))
	}
	_, err := w.Write(pingFrame)
	return err
}
