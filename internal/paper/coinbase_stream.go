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
	"math"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"piquant-live/internal/engine"
	"piquant-live/internal/marketdata"
)

// VenueCoinbase operational flag for MarketEvent
const VenueCoinbase uint32 = 1 << 3

// CoinbaseStreamConfig configures the public Coinbase Exchange WebSocket ticker ingestor.
type CoinbaseStreamConfig struct {
	// Endpoint is the public Coinbase WebSocket URL.
	// Default: wss://ws-feed.exchange.coinbase.com (no credentials required)
	Endpoint string

	// Products to track in Coinbase format, e.g. ["BTC-USD", "ETH-USD"]
	Products []string

	// ReconnectBase is the initial backoff duration (default: 500ms)
	ReconnectBase time.Duration

	// ReconnectMax is the max exponential backoff (default: 15s)
	ReconnectMax time.Duration

	// PingInterval is the keepalive ping interval (default: 20s)
	PingInterval time.Duration
}

// DefaultCoinbaseStreamConfig returns institutional defaults for Coinbase Exchange feeds.
func DefaultCoinbaseStreamConfig() CoinbaseStreamConfig {
	return CoinbaseStreamConfig{
		Endpoint:      "wss://ws-feed.exchange.coinbase.com",
		Products:      []string{"BTC-USD", "ETH-USD"},
		ReconnectBase: 500 * time.Millisecond,
		ReconnectMax:  15 * time.Second,
		PingInterval:  20 * time.Second,
	}
}

// CoinbasePricePoint stores a historical price sample for rolling velocity estimation.
type CoinbasePricePoint struct {
	Price float64
	Time  time.Time
}

// CoinbaseSymbolSignal stores real-time institutional price discovery and lead-lag metrics.
type CoinbaseSymbolSignal struct {
	Symbol          string    `json:"symbol"`
	CoinbasePrice   float64   `json:"coinbase_price"`
	BestBid         float64   `json:"best_bid"`
	BestAsk         float64   `json:"best_ask"`
	MidPrice        float64   `json:"mid_price"`
	BasisBps        float64   `json:"basis_bps"`
	Velocity1sBps   float64   `json:"velocity_1s_bps"`
	LeadLagSkewBps  float64   `json:"lead_lag_skew_bps"`
	IsAdverseAsk    bool      `json:"is_adverse_ask"`
	IsAdverseBid    bool      `json:"is_adverse_bid"`
	LastUpdate      time.Time `json:"last_update"`
	TradesCount     uint64    `json:"trades_count"`
	TotalVolumeUSDT float64   `json:"total_volume_usdt"`

	history [16]CoinbasePricePoint
	histIdx int
	histLen int
}

// CoinbaseSignalState reports real-time telemetry of the Coinbase oracle.
type CoinbaseSignalState struct {
	Connected   bool                             `json:"connected"`
	LastEventNs int64                            `json:"last_event_ns"`
	Symbols     map[string]*CoinbaseSymbolSignal `json:"symbols"`
}

// CoinbaseSignalOracle maintains institutional USD price discovery signals from Coinbase
// and provides lead-lag skews to GLFT market making models on Binance/Bybit.
type CoinbaseSignalOracle struct {
	mu         sync.RWMutex
	signals    map[string]*CoinbaseSymbolSignal
	baseToKeys map[string][]string
	symToBase  map[string]string
	connected  atomic.Bool
	lastNs     atomic.Int64
}

// NewCoinbaseSignalOracle creates a new oracle instance for the given symbols.
func NewCoinbaseSignalOracle(symbols []string) *CoinbaseSignalOracle {
	sigs := make(map[string]*CoinbaseSymbolSignal, len(symbols))
	baseToKeys := make(map[string][]string, len(symbols))
	symToBase := make(map[string]string, len(symbols)*2)
	for _, sym := range symbols {
		norm := NormalizeToUniverseSymbol(sym)
		if _, exists := sigs[norm]; !exists {
			sigs[norm] = &CoinbaseSymbolSignal{
				Symbol: norm,
			}
		}
	}
	o := &CoinbaseSignalOracle{
		signals:    sigs,
		baseToKeys: baseToKeys,
		symToBase:  symToBase,
	}
	for k := range sigs {
		o.ensureSymbolIndexedLocked(k)
	}
	return o
}

func (o *CoinbaseSignalOracle) ensureSymbolIndexedLocked(sym string) string {
	if base, ok := o.symToBase[sym]; ok {
		return base
	}
	base := extractBaseCurrency(sym)
	o.symToBase[sym] = base
	o.appendKeyIfMissingLocked(base, sym)
	if base != "" && base != sym {
		if _, exists := o.signals[base]; !exists {
			o.signals[base] = &CoinbaseSymbolSignal{Symbol: base}
		}
		o.symToBase[base] = base
		o.appendKeyIfMissingLocked(base, base)
	}
	for registeredSym := range o.signals {
		regBase, ok := o.symToBase[registeredSym]
		if !ok {
			regBase = extractBaseCurrency(registeredSym)
			o.symToBase[registeredSym] = regBase
		}
		if regBase == base {
			o.appendKeyIfMissingLocked(base, registeredSym)
		}
	}
	return base
}

func (o *CoinbaseSignalOracle) appendKeyIfMissingLocked(base, key string) {
	if base == "" || key == "" {
		return
	}
	keys := o.baseToKeys[base]
	for _, existing := range keys {
		if existing == key {
			return
		}
	}
	o.baseToKeys[base] = append(keys, key)
}

// extractBaseCurrency extracts the underlying asset symbol (e.g. BTC from BTC-USD, BTCUSDC, BTCUSDT).
func extractBaseCurrency(s string) string {
	switch s {
	case "BTC", "BTCUSD", "BTCUSDT", "BTCUSDC", "BTC-USD", "BTC-USDT", "BTC-USDC":
		return "BTC"
	case "ETH", "ETHUSD", "ETHUSDT", "ETHUSDC", "ETH-USD", "ETH-USDT", "ETH-USDC":
		return "ETH"
	case "SOL", "SOLUSD", "SOLUSDT", "SOLUSDC", "SOL-USD", "SOL-USDT", "SOL-USDC":
		return "SOL"
	}
	u := strings.ToUpper(s)
	u = strings.ReplaceAll(u, "-", "")
	u = strings.ReplaceAll(u, "_", "")
	for _, quote := range []string{"USDC", "USDT", "USD", "BUSD", "FDUSD"} {
		if strings.HasSuffix(u, quote) {
			return strings.TrimSuffix(u, quote)
		}
	}
	return u
}

// UpdateTick records a new ticker tick from Coinbase.
func (o *CoinbaseSignalOracle) UpdateTick(normSymbol string, price, bestBid, bestAsk, size float64, isBuy bool, now time.Time) {
	if math.IsNaN(price) || math.IsInf(price, 0) || price <= 0 {
		return
	}
	if math.IsNaN(bestBid) || math.IsInf(bestBid, 0) || bestBid < 0 {
		bestBid = 0
	}
	if math.IsNaN(bestAsk) || math.IsInf(bestAsk, 0) || bestAsk < 0 {
		bestAsk = 0
	}
	if math.IsNaN(size) || math.IsInf(size, 0) || size < 0 {
		size = 0
	}

	o.mu.Lock()
	defer o.mu.Unlock()

	base := o.ensureSymbolIndexedLocked(normSymbol)
	keys := o.baseToKeys[base]

	for _, k := range keys {
		sig := o.signals[k]
		if sig == nil {
			sig = &CoinbaseSymbolSignal{Symbol: k}
			o.signals[k] = sig
		}

		sig.CoinbasePrice = price
		sig.BestBid = bestBid
		sig.BestAsk = bestAsk
		if bestBid > 0 && bestAsk > 0 {
			sig.MidPrice = (bestBid + bestAsk) * 0.5
		} else if price > 0 {
			sig.MidPrice = price
		}
		sig.LastUpdate = now
		sig.TradesCount++
		if size > 0 && price > 0 {
			sig.TotalVolumeUSDT += size * price
		}

		// Update circular history buffer
		idx := sig.histIdx
		sig.history[idx] = CoinbasePricePoint{Price: sig.MidPrice, Time: now}
		sig.histIdx = (idx + 1) % len(sig.history)
		if sig.histLen < len(sig.history) {
			sig.histLen++
		}

		// Compute rolling velocity over ~1 second window
		var oldest *CoinbasePricePoint
		cutoff := now.Add(-1500 * time.Millisecond)
		for i := 0; i < sig.histLen; i++ {
			pIdx := (sig.histIdx - 1 - i + len(sig.history)) % len(sig.history)
			pt := &sig.history[pIdx]
			if pt.Time.Before(cutoff) {
				break
			}
			oldest = pt
		}

		if oldest != nil && !oldest.Time.Equal(now) {
			dt := now.Sub(oldest.Time).Seconds()
			if dt >= 0.20 && oldest.Price > 0 {
				retBps := (sig.MidPrice - oldest.Price) / oldest.Price * 1e4
				sig.Velocity1sBps = retBps / dt
				if math.IsNaN(sig.Velocity1sBps) || math.IsInf(sig.Velocity1sBps, 0) {
					sig.Velocity1sBps = 0
				}
			}
		}
	}

	o.lastNs.Store(now.UnixNano())
}

// EvaluateAgainstBinance evaluates the Coinbase lead-lag signal given Binance's current mid price.
func (o *CoinbaseSignalOracle) EvaluateAgainstBinance(normSymbol string, binanceMid float64, now time.Time) CoinbaseSymbolSignal {
	if math.IsNaN(binanceMid) || math.IsInf(binanceMid, 0) || binanceMid <= 0 {
		return CoinbaseSymbolSignal{Symbol: normSymbol}
	}

	o.mu.Lock()
	defer o.mu.Unlock()

	sig, ok := o.signals[normSymbol]
	if !ok || sig.MidPrice <= 0 || math.IsNaN(sig.MidPrice) || math.IsInf(sig.MidPrice, 0) {
		base, bok := o.symToBase[normSymbol]
		if !bok {
			base = extractBaseCurrency(normSymbol)
		}
		for _, k := range o.baseToKeys[base] {
			if s := o.signals[k]; s != nil && s.MidPrice > 0 && !math.IsNaN(s.MidPrice) && !math.IsInf(s.MidPrice, 0) {
				sig = s
				break
			}
		}
	}
	if sig == nil || sig.MidPrice <= 0 || math.IsNaN(sig.MidPrice) || math.IsInf(sig.MidPrice, 0) {
		return CoinbaseSymbolSignal{Symbol: normSymbol}
	}

	// Stale signal protection: if no updates for > 5 seconds, clear skew
	if now.Sub(sig.LastUpdate) > 5*time.Second {
		sig.BasisBps = 0
		sig.Velocity1sBps = 0
		sig.LeadLagSkewBps = 0
		sig.IsAdverseAsk = false
		sig.IsAdverseBid = false
		return *sig
	}

	// Compute Basis in basis points: (CoinbaseMid - BinanceMid) / BinanceMid * 10,000
	sig.BasisBps = (sig.MidPrice - binanceMid) / binanceMid * 1e4
	if math.IsNaN(sig.BasisBps) || math.IsInf(sig.BasisBps, 0) {
		sig.BasisBps = 0
	}
	if math.IsNaN(sig.Velocity1sBps) || math.IsInf(sig.Velocity1sBps, 0) {
		sig.Velocity1sBps = 0
	}

	// Lead-Lag Skew Calculation:
	// When Coinbase leads upwards (positive basis and positive velocity),
	// shift GLFT reservation price upward (positive skew).
	// When Coinbase leads downwards, shift reservation downward.
	var rawSkew float64
	if (sig.BasisBps > 0 && sig.Velocity1sBps > 0) || (sig.BasisBps < 0 && sig.Velocity1sBps < 0) {
		// Concordant momentum: strong lead-lag conviction
		rawSkew = 0.40*sig.BasisBps + 0.30*sig.Velocity1sBps
	} else {
		// Discordant: damp toward zero
		rawSkew = 0.20 * sig.BasisBps
	}
	if math.IsNaN(rawSkew) || math.IsInf(rawSkew, 0) {
		rawSkew = 0
	}

	// Clamp skew to [-2.5, +2.5] bps
	if rawSkew > 2.5 {
		rawSkew = 2.5
	} else if rawSkew < -2.5 {
		rawSkew = -2.5
	}
	sig.LeadLagSkewBps = rawSkew

	// Detect toxic adverse flow from US institutional aggressive buying/selling
	sig.IsAdverseAsk = sig.Velocity1sBps > 3.0 || sig.BasisBps > 5.0   // Surging UP: shorting is dangerous
	sig.IsAdverseBid = sig.Velocity1sBps < -3.0 || sig.BasisBps < -5.0 // Dumping DOWN: buying is dangerous

	return *sig
}

// Snapshot returns a thread-safe snapshot of the entire Coinbase signal oracle.
func (o *CoinbaseSignalOracle) Snapshot() CoinbaseSignalState {
	o.mu.RLock()
	defer o.mu.RUnlock()

	res := CoinbaseSignalState{
		Connected:   o.connected.Load(),
		LastEventNs: o.lastNs.Load(),
		Symbols:     make(map[string]*CoinbaseSymbolSignal, len(o.signals)),
	}
	for k, v := range o.signals {
		cp := *v
		res.Symbols[k] = &cp
	}
	return res
}

// IsConnected returns whether the Coinbase feed is actively receiving frames.
func (o *CoinbaseSignalOracle) IsConnected() bool {
	return o.connected.Load()
}

// CoinbaseStreamIngestor manages the real-time WebSocket connection to Coinbase Exchange.
type CoinbaseStreamIngestor struct {
	cfg    CoinbaseStreamConfig
	ring   *engine.SPSCRing
	oracle *CoinbaseSignalOracle
	// symIndex maps a base currency (BTC, ETH, ...) to the engine's SymbolID (index in its symbol list).
	symIndex map[string]uint16
	symNames []string // engine symbol per SymbolID
	booksMu  sync.RWMutex
	books    map[string]*marketdata.L2OrderBook // L2 (or L1 fallback) book, keyed by engine symbol
	l2Books  map[string]*cbL2Book               // full depth maps for Coinbase level2_batch snapshot/l2update
	changes  []cbL2Change                       // scratch for handleL2Update (feed goroutine only)
	noLevel2 atomic.Bool                        // set if server rejects level2_batch so reconnect falls back to ticker-only

	stats StreamStats

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// cbL2Book is one product's full depth. Each side is sorted with its best price last: updates cluster near the top
// of the book, so an insert or delete only shifts the few levels above it.
type cbL2Book struct {
	bids  []marketdata.PriceLevel // ascending price
	asks  []marketdata.PriceLevel // descending price
	ready bool
}

// searchLevel returns the index of price in a side sorted best-last, or where it belongs.
func searchLevel(side []marketdata.PriceLevel, price float64, isBid bool) int {
	lo, hi := 0, len(side)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if (isBid && side[mid].Price < price) || (!isBid && side[mid].Price > price) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

// setLevel sets one price level of a side; size <= 0 removes it.
func setLevel(side []marketdata.PriceLevel, price, size float64, isBid bool) []marketdata.PriceLevel {
	i := searchLevel(side, price, isBid)
	found := i < len(side) && side[i].Price == price
	switch {
	case size <= 0 && found:
		return append(side[:i], side[i+1:]...)
	case size <= 0:
		return side
	case found:
		side[i].Size = size
		return side
	}
	side = append(side, marketdata.PriceLevel{})
	copy(side[i+1:], side[i:])
	side[i] = marketdata.PriceLevel{Price: price, Size: size}
	return side
}

// parseLevel parses a price level; ok is false for a price or size that is not a usable number.
func parseLevel(price, size string) (marketdata.PriceLevel, bool) {
	p, err1 := strconv.ParseFloat(price, 64)
	s, err2 := strconv.ParseFloat(size, 64)
	ok := err1 == nil && err2 == nil && p > 0 && !math.IsInf(p, 0) && !math.IsNaN(s) && !math.IsInf(s, 0)
	return marketdata.PriceLevel{Price: p, Size: s}, ok
}

// snapshotSide builds one side from a snapshot: sorted best-last, the last entry winning for a repeated price.
func snapshotSide(raw [][2]string, isBid bool) []marketdata.PriceLevel {
	side := make([]marketdata.PriceLevel, 0, len(raw)+64)
	for _, r := range raw {
		if lvl, ok := parseLevel(r[0], r[1]); ok && lvl.Size > 0 {
			side = append(side, lvl)
		}
	}
	sort.SliceStable(side, func(i, j int) bool { return (side[i].Price < side[j].Price) == isBid && side[i].Price != side[j].Price })
	out := side[:0]
	for _, lvl := range side {
		if n := len(out); n > 0 && out[n-1].Price == lvl.Price {
			out[n-1] = lvl
			continue
		}
		out = append(out, lvl)
	}
	return out
}

// topLevels copies the best levels of a side into dst, best first.
func topLevels(dst *[marketdata.BookDepth]marketdata.PriceLevel, side []marketdata.PriceLevel) []marketdata.PriceLevel {
	n := 0
	for i := len(side) - 1; i >= 0 && n < len(dst); i-- {
		dst[n] = side[i]
		n++
	}
	return dst[:n]
}

// NewCoinbaseStreamIngestor instantiates the Coinbase WebSocket ingestor.
func NewCoinbaseStreamIngestor(cfg CoinbaseStreamConfig, ring *engine.SPSCRing, oracle *CoinbaseSignalOracle) *CoinbaseStreamIngestor {
	if cfg.Endpoint == "" {
		cfg.Endpoint = DefaultCoinbaseStreamConfig().Endpoint
	}
	if len(cfg.Products) == 0 {
		cfg.Products = []string{"BTC-USD", "ETH-USD"}
	}
	if cfg.ReconnectBase <= 0 {
		cfg.ReconnectBase = 500 * time.Millisecond
	}
	if cfg.ReconnectMax <= 0 {
		cfg.ReconnectMax = 15 * time.Second
	}
	if cfg.PingInterval <= 0 {
		cfg.PingInterval = 20 * time.Second
	}

	if oracle == nil {
		oracle = NewCoinbaseSignalOracle([]string{"BTCUSDT", "ETHUSDT"})
	}

	return &CoinbaseStreamIngestor{
		cfg:    cfg,
		ring:   ring,
		oracle: oracle,
	}
}

// SetSymbolOrder makes ring events use the engine's symbol order for SymbolID (index in symbols), so
// Coinbase can be the primary execution feed. Call before Start.
func (c *CoinbaseStreamIngestor) SetSymbolOrder(symbols []string) {
	c.symIndex = make(map[string]uint16, len(symbols))
	c.symNames = make([]string, len(symbols))
	for i, s := range symbols {
		c.symIndex[extractBaseCurrency(s)] = uint16(i)
		c.symNames[i] = strings.ToUpper(s)
	}
}

// GetL2Book returns the level-1 book (best bid/ask and sizes from the ticker) for an engine symbol.
func (c *CoinbaseStreamIngestor) GetL2Book(symbol string) (*marketdata.L2OrderBook, bool) {
	c.booksMu.RLock()
	defer c.booksMu.RUnlock()
	b, ok := c.books[strings.ToUpper(symbol)]
	if !ok {
		return nil, false
	}
	cp := *b
	return &cp, true
}

// CopyL2Book copies the level-1 book for an engine symbol into dst without allocating.
func (c *CoinbaseStreamIngestor) CopyL2Book(symbol string, dst *marketdata.L2OrderBook) bool {
	c.booksMu.RLock()
	defer c.booksMu.RUnlock()
	b, ok := c.books[symbol]
	if !ok {
		b, ok = c.books[strings.ToUpper(symbol)]
	}
	if !ok {
		return false
	}
	*dst = *b
	return true
}

// IsFallback is always false: the Coinbase ingestor has no REST fallback mode.
func (c *CoinbaseStreamIngestor) IsFallback() bool { return false }

func (c *CoinbaseStreamIngestor) updateBook(symbol string, bid, bidSz, ask, askSz float64, nowNs int64) {
	c.booksMu.Lock()
	defer c.booksMu.Unlock()
	if c.books == nil {
		c.books = make(map[string]*marketdata.L2OrderBook)
	}
	b := c.books[symbol]
	if b == nil {
		b = &marketdata.L2OrderBook{Symbol: symbol}
		c.books[symbol] = b
	}
	b.Bids[0] = marketdata.PriceLevel{Price: bid, Size: bidSz}
	b.Asks[0] = marketdata.PriceLevel{Price: ask, Size: askSz}
	b.NumBids, b.NumAsks = 1, 1
	b.Initialized = true
	b.LastUpdateID = uint64(nowNs)
}

// Oracle returns the underlying CoinbaseSignalOracle.
func (c *CoinbaseStreamIngestor) Oracle() *CoinbaseSignalOracle {
	return c.oracle
}

// Start launches the background connection loop.
func (c *CoinbaseStreamIngestor) Start(ctx context.Context) {
	cCtx, cancel := context.WithCancel(ctx)
	c.cancel = cancel

	c.wg.Add(1)
	go c.runLoop(cCtx)
}

// Stop shuts down the ingestor.
func (c *CoinbaseStreamIngestor) Stop() {
	if c.cancel != nil {
		c.cancel()
	}
	c.wg.Wait()
}

// IsConnected returns true if connected.
func (c *CoinbaseStreamIngestor) IsConnected() bool {
	return c.oracle.IsConnected()
}

// Stats returns connection metrics.
func (c *CoinbaseStreamIngestor) Stats() (total, depths, trades, gaps, reconnects, fallbacks uint64, lastNs, lastRealNs int64) {
	return c.stats.TotalEvents.Load(),
		c.stats.DepthUpdates.Load(),
		c.stats.Trades.Load(),
		c.stats.GapsDetected.Load(),
		c.stats.Reconnects.Load(),
		c.stats.FallbackTicks.Load(),
		c.stats.LastEventNs.Load(),
		c.stats.LastEventNs.Load() // Coinbase doesn't track fallback separately
}

func (c *CoinbaseStreamIngestor) runLoop(ctx context.Context) {
	defer c.wg.Done()

	backoff := c.cfg.ReconnectBase
	for {
		select {
		case <-ctx.Done():
			c.oracle.connected.Store(false)
			return
		default:
		}

		connStart := time.Now()
		err := c.connectAndStream(ctx)
		c.oracle.connected.Store(false)
		if ctx.Err() != nil {
			return
		}

		c.stats.Reconnects.Add(1)
		if time.Since(connStart) > 15*time.Second || err == nil {
			backoff = c.cfg.ReconnectBase
		}
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = time.Duration(math.Min(float64(backoff*2), float64(c.cfg.ReconnectMax)))
		}
	}
}

func (c *CoinbaseStreamIngestor) connectAndStream(ctx context.Context) error {
	u, err := url.Parse(c.cfg.Endpoint)
	if err != nil {
		return fmt.Errorf("invalid Coinbase URL %s: %w", c.cfg.Endpoint, err)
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
		return fmt.Errorf("Coinbase dial failed to %s: %w", host, err)
	}

	var conn net.Conn = rawConn
	if u.Scheme == "wss" {
		tlsConn := tls.Client(rawConn, &tls.Config{
			ServerName: strings.Split(u.Host, ":")[0],
		})
		if err := tlsConn.HandshakeContext(dialCtx); err != nil {
			_ = rawConn.Close()
			return fmt.Errorf("Coinbase tls handshake failed to %s: %w", host, err)
		}
		conn = tlsConn
	}
	defer conn.Close()
	defer c.oracle.connected.Store(false)

	stopWatcher := make(chan struct{})
	defer close(stopWatcher)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stopWatcher:
		}
	}()

	// RFC 6455 Handshake
	wsKey := make([]byte, 16)
	_, _ = rand.Read(wsKey)
	keyB64 := base64.StdEncoding.EncodeToString(wsKey)

	path := u.Path
	if path == "" {
		path = "/"
	}
	if u.RawQuery != "" {
		path += "?" + u.RawQuery
	}

	req := fmt.Sprintf("GET %s HTTP/1.1\r\n"+
		"Host: %s\r\n"+
		"Upgrade: websocket\r\n"+
		"Connection: Upgrade\r\n"+
		"Sec-WebSocket-Key: %s\r\n"+
		"Sec-WebSocket-Version: 13\r\n\r\n", path, u.Host, keyB64)

	_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
	if _, err := conn.Write([]byte(req)); err != nil {
		return fmt.Errorf("Coinbase handshake write failed: %w", err)
	}

	br := bufio.NewReaderSize(conn, 64*1024)
	respStatus, err := br.ReadString('\n')
	if err != nil {
		return fmt.Errorf("Coinbase handshake read status failed: %w", err)
	}
	if !strings.Contains(respStatus, "101") {
		return fmt.Errorf("unexpected Coinbase handshake response: %s", strings.TrimSpace(respStatus))
	}

	// Consume HTTP headers
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return fmt.Errorf("Coinbase handshake header read failed: %w", err)
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}

	// Subscribe to ticker and level2_batch channels for products (fall back to ticker-only if level2_batch is rejected)
	quotedProds := make([]string, len(c.cfg.Products))
	for i, p := range c.cfg.Products {
		quotedProds[i] = fmt.Sprintf(`"%s"`, p)
	}
	channels := `"ticker","level2_batch"`
	if c.noLevel2.Load() {
		channels = `"ticker"`
	}
	subMsg := fmt.Sprintf(`{"type":"subscribe","product_ids":[%s],"channels":[%s]}`, strings.Join(quotedProds, ","), channels)
	if err := sendWSText(conn, subMsg); err != nil {
		return fmt.Errorf("Coinbase subscription failed: %w", err)
	}
	_ = conn.SetDeadline(time.Time{})

	c.oracle.connected.Store(true)

	// Keepalive ping loop
	pingCtx, pingCancel := context.WithCancel(ctx)
	defer pingCancel()
	var writeMu sync.Mutex

	go func() {
		ticker := time.NewTicker(c.cfg.PingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-pingCtx.Done():
				return
			case <-ticker.C:
				// Coinbase RFC 6455 ping with bounded write deadline
				pingFrame := []byte{0x89, 0x80, 0x11, 0x22, 0x33, 0x44}
				writeMu.Lock()
				_ = conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
				_, err := conn.Write(pingFrame)
				writeMu.Unlock()
				if err != nil {
					return
				}
			}
		}
	}()

	readTimeout := c.cfg.PingInterval + 10*time.Second
	if readTimeout < 30*time.Second {
		readTimeout = 30 * time.Second
	}

	// Read loop. One buffer is reused for every message, so the feed itself allocates nothing.
	ws := wsReader{r: br, onPing: func(p []byte) {
		writeMu.Lock()
		_ = sendWSPong(conn, p)
		writeMu.Unlock()
	}}
	for ctx.Err() == nil {
		_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
		payload, err := ws.next()
		if err != nil {
			c.invalidateBooks()
			return err
		}
		if err := c.handleStreamPayload(payload); err != nil {
			return err
		}
	}
	return nil
}

func (c *CoinbaseStreamIngestor) invalidateBooks() {
	c.booksMu.Lock()
	for _, book := range c.books {
		book.Initialized = false
		book.NumBids = 0
		book.NumAsks = 0
	}
	for _, l2 := range c.l2Books {
		l2.ready = false
		l2.bids, l2.asks = l2.bids[:0], l2.asks[:0]
	}
	c.booksMu.Unlock()
}

var (
	cbTickerTypeKey   = []byte(`"type":"ticker"`)
	cbSnapshotTypeKey = []byte(`"type":"snapshot"`)
	cbL2UpdateTypeKey = []byte(`"type":"l2update"`)
	cbErrorTypeKey    = []byte(`"type":"error"`)
	cbProductIDKey    = []byte(`"product_id":`)
	cbPriceKey        = []byte(`"price":`)
	cbBestBidKey      = []byte(`"best_bid":`)
	cbBestAskKey      = []byte(`"best_ask":`)
	cbLastSizeKey     = []byte(`"last_size":`)
	cbSideKey         = []byte(`"side":`)
	cbBestBidSizeKey  = []byte(`"best_bid_size":`)
	cbBestAskSizeKey  = []byte(`"best_ask_size":`)
)

func normalizeUniverseSymbolBytes(b []byte) string {
	switch string(b) {
	case "BTC-USD", "BTCUSD":
		return "BTCUSD"
	case "ETH-USD", "ETHUSD":
		return "ETHUSD"
	case "SOL-USD", "SOLUSD":
		return "SOLUSD"
	case "BTC-USDC", "BTCUSDC":
		return "BTCUSDC"
	case "ETH-USDC", "ETHUSDC":
		return "ETHUSDC"
	case "SOL-USDC", "SOLUSDC":
		return "SOLUSDC"
	case "BTC-USDT", "BTCUSDT":
		return "BTCUSDT"
	case "ETH-USDT", "ETHUSDT":
		return "ETHUSDT"
	case "SOL-USDT", "SOLUSDT":
		return "SOLUSDT"
	}
	return NormalizeToUniverseSymbol(string(b))
}

// HandleStreamPayload processes raw Coinbase WebSocket payload bytes.
func (c *CoinbaseStreamIngestor) HandleStreamPayload(payload []byte) {
	_ = c.handleStreamPayload(payload)
}

func (c *CoinbaseStreamIngestor) handleStreamPayload(payload []byte) error {
	now := time.Now()
	nowNs := now.UnixNano()
	c.stats.LastEventNs.Store(nowNs)

	// The feed puts "type" first, and book updates are most of the traffic: take them before any whole-payload scan.
	if bytes.HasPrefix(payload, cbL2UpdatePrefix) {
		c.handleL2Update(payload, nowNs)
		return nil
	}

	// Check for error messages from Coinbase
	if bytes.Contains(payload, cbErrorTypeKey) {
		c.invalidateBooks()
		lower := strings.ToLower(string(payload))
		if !c.noLevel2.Load() && strings.Contains(lower, "level2") {
			c.noLevel2.Store(true)
			return fmt.Errorf("coinbase level2_batch rejected; falling back to ticker-only")
		}
		return nil
	}

	if bytes.Contains(payload, cbL2UpdateTypeKey) {
		c.handleL2Update(payload, nowNs)
		return nil
	}
	if bytes.Contains(payload, cbSnapshotTypeKey) {
		c.handleL2Snapshot(payload, nowNs)
		return nil
	}

	// Quick check for ticker frame
	if !bytes.Contains(payload, cbTickerTypeKey) {
		return nil
	}

	symbol, price, bestBid, bestAsk, lastSize, isBuy, ok := FastParseCoinbaseTicker(payload)
	if !ok || price <= 0 {
		return nil
	}

	// Update Oracle in memory
	c.oracle.UpdateTick(symbol, price, bestBid, bestAsk, lastSize, isBuy, now)

	c.stats.Trades.Add(1)
	c.stats.TotalEvents.Add(1)

	// Push MarketEvent into ring if available
	if c.ring != nil {
		var side uint8 = 2
		if isBuy {
			side = 1
		}
		symID, engSym, known := c.resolveEngineSymbol(symbol)
		if !known {
			return nil
		}
		// If level2_batch hasn't populated this symbol yet, push L1 top-of-book first.
		if bestBid > 0 && bestAsk >= bestBid && !c.isL2Ready(engSym) {
			if c.symNames != nil {
				c.updateBook(engSym, bestBid, nonNeg(fastExtractJSONFloat(payload, cbBestBidSizeKey)),
					bestAsk, nonNeg(fastExtractJSONFloat(payload, cbBestAskSizeKey)), nowNs)
			}
			if !c.ring.Push(engine.MarketEvent{
				Timestamp: nowNs,
				Sequence:  uint64(nowNs),
				Price:     (bestBid + bestAsk) / 2,
				Kind:      1, // Depth
				SymbolID:  symID,
				Flags:     VenueCoinbase,
			}) {
				c.stats.RingDrops.Add(1)
			}
			c.stats.DepthUpdates.Add(1)
		}
		if !c.ring.Push(engine.MarketEvent{
			Timestamp: nowNs,
			Sequence:  uint64(nowNs) + 1,
			Price:     price,
			Size:      lastSize,
			Side:      side,
			Kind:      0, // Trade
			SymbolID:  symID,
			Flags:     VenueCoinbase,
		}) {
			c.stats.RingDrops.Add(1)
		}
	}
	return nil
}

func (c *CoinbaseStreamIngestor) resolveEngineSymbol(symbol string) (uint16, string, bool) {
	base := extractBaseCurrency(symbol)
	if c.symIndex != nil {
		id, known := c.symIndex[base]
		if !known {
			return 0, "", false
		}
		engSym := symbol
		if int(id) < len(c.symNames) && c.symNames[id] != "" {
			engSym = c.symNames[id]
		}
		return id, engSym, true
	}
	var symID uint16
	switch base {
	case "ETH":
		symID = 1
	case "SOL":
		symID = 2
	}
	return symID, symbol, true
}

func (c *CoinbaseStreamIngestor) isL2Ready(engSym string) bool {
	c.booksMu.RLock()
	defer c.booksMu.RUnlock()
	if c.l2Books == nil {
		return false
	}
	l2 := c.l2Books[engSym]
	return l2 != nil && l2.ready
}

type cbL2SnapshotMsg struct {
	ProductID string      `json:"product_id"`
	Bids      [][2]string `json:"bids"`
	Asks      [][2]string `json:"asks"`
}

type cbL2UpdateMsg struct {
	ProductID string      `json:"product_id"`
	Changes   [][3]string `json:"changes"`
}

func (c *CoinbaseStreamIngestor) handleL2Snapshot(payload []byte, nowNs int64) {
	var msg cbL2SnapshotMsg
	if err := json.Unmarshal(payload, &msg); err != nil || msg.ProductID == "" {
		return
	}
	normSym := normalizeUniverseSymbolBytes([]byte(msg.ProductID))
	symID, engSym, known := c.resolveEngineSymbol(normSym)
	if !known {
		return
	}

	l2 := &cbL2Book{bids: snapshotSide(msg.Bids, true), asks: snapshotSide(msg.Asks, false), ready: true}
	c.booksMu.Lock()
	if c.l2Books == nil {
		c.l2Books = make(map[string]*cbL2Book)
	}
	c.l2Books[engSym] = l2
	mid, hasMid := c.projectL2BookLocked(engSym, l2, nowNs)
	c.booksMu.Unlock()

	if hasMid && c.ring != nil {
		c.stats.DepthUpdates.Add(1)
		c.stats.TotalEvents.Add(1)
		if !c.ring.Push(engine.MarketEvent{
			Timestamp: nowNs,
			Sequence:  uint64(nowNs),
			Price:     mid,
			Kind:      1,
			SymbolID:  symID,
			Flags:     VenueCoinbase,
		}) {
			c.stats.RingDrops.Add(1)
		}
	}
}

func (c *CoinbaseStreamIngestor) handleL2Update(payload []byte, nowNs int64) {
	product, changes, ok := parseL2Update(payload, c.changes[:0])
	if !ok {
		product, changes, ok = decodeL2Update(payload, changes[:0])
	}
	c.changes = changes // keep the grown buffer
	if !ok {
		return
	}
	normSym := normalizeUniverseSymbolBytes(product)
	symID, engSym, known := c.resolveEngineSymbol(normSym)
	if !known {
		return
	}

	c.booksMu.Lock()
	if c.l2Books == nil {
		c.booksMu.Unlock()
		return
	}
	l2 := c.l2Books[engSym]
	if l2 == nil || !l2.ready {
		c.booksMu.Unlock()
		return
	}
	for _, ch := range changes {
		if ch.bid {
			l2.bids = setLevel(l2.bids, ch.lvl.Price, ch.lvl.Size, true)
		} else {
			l2.asks = setLevel(l2.asks, ch.lvl.Price, ch.lvl.Size, false)
		}
	}
	mid, hasMid := c.projectL2BookLocked(engSym, l2, nowNs)
	c.booksMu.Unlock()

	if hasMid && c.ring != nil {
		c.stats.DepthUpdates.Add(1)
		c.stats.TotalEvents.Add(1)
		if !c.ring.Push(engine.MarketEvent{
			Timestamp: nowNs,
			Sequence:  uint64(nowNs),
			Price:     mid,
			Kind:      1,
			SymbolID:  symID,
			Flags:     VenueCoinbase,
		}) {
			c.stats.RingDrops.Add(1)
		}
	}
}

func (c *CoinbaseStreamIngestor) projectL2BookLocked(engSym string, l2 *cbL2Book, nowNs int64) (float64, bool) {
	if c.books == nil {
		c.books = make(map[string]*marketdata.L2OrderBook)
	}
	b := c.books[engSym]
	if b == nil {
		b = &marketdata.L2OrderBook{Symbol: engSym}
		c.books[engSym] = b
	}
	var bidBuf, askBuf [marketdata.BookDepth]marketdata.PriceLevel
	bids, asks := topLevels(&bidBuf, l2.bids), topLevels(&askBuf, l2.asks)
	b.SetSnapshot(uint64(nowNs), bids, asks)
	return b.MidPrice()
}

// FastParseCoinbaseTicker extracts ticker data from Coinbase JSON with 0 allocations.
func FastParseCoinbaseTicker(payload []byte) (symbol string, price, bestBid, bestAsk, lastSize float64, isBuy bool, ok bool) {
	// 1. Extract product_id
	idx := bytes.Index(payload, cbProductIDKey)
	if idx < 0 {
		return "", 0, 0, 0, 0, false, false
	}
	rest := payload[idx+len(cbProductIDKey):]
	for len(rest) > 0 && rest[0] <= ' ' {
		rest = rest[1:]
	}
	if len(rest) == 0 || rest[0] != '"' {
		return "", 0, 0, 0, 0, false, false
	}
	rest = rest[1:]
	end := bytes.IndexByte(rest, '"')
	if end <= 0 {
		return "", 0, 0, 0, 0, false, false
	}
	symbol = normalizeUniverseSymbolBytes(rest[:end])

	// 2. Extract price
	price = fastExtractJSONFloat(payload, cbPriceKey)
	bestBid = fastExtractJSONFloat(payload, cbBestBidKey)
	bestAsk = fastExtractJSONFloat(payload, cbBestAskKey)
	lastSize = fastExtractJSONFloat(payload, cbLastSizeKey)

	if math.IsNaN(price) || math.IsInf(price, 0) || price <= 0 {
		return "", 0, 0, 0, 0, false, false
	}
	if math.IsNaN(bestBid) || math.IsInf(bestBid, 0) || bestBid < 0 {
		bestBid = 0
	}
	if math.IsNaN(bestAsk) || math.IsInf(bestAsk, 0) || bestAsk < 0 {
		bestAsk = 0
	}
	if math.IsNaN(lastSize) || math.IsInf(lastSize, 0) || lastSize < 0 {
		lastSize = 0
	}

	// 3. Extract side ("buy" vs "sell")
	if sIdx := bytes.Index(payload, cbSideKey); sIdx >= 0 {
		sRest := payload[sIdx+len(cbSideKey):]
		for len(sRest) > 0 && (sRest[0] <= ' ' || sRest[0] == '"') {
			sRest = sRest[1:]
		}
		if len(sRest) > 0 && (sRest[0] == 'b' || sRest[0] == 'B') {
			isBuy = true
		}
	}

	return symbol, price, bestBid, bestAsk, lastSize, isBuy, true
}

func nonNeg(x float64) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) || x < 0 {
		return 0
	}
	return x
}

func fastExtractJSONFloat(payload, key []byte) float64 {
	idx := bytes.Index(payload, key)
	if idx < 0 {
		return 0
	}
	rest := payload[idx+len(key):]
	for len(rest) > 0 && (rest[0] <= ' ' || rest[0] == '"') {
		rest = rest[1:]
	}
	end := 0
	for end < len(rest) && rest[end] != '"' && rest[end] != ',' && rest[end] != '}' && rest[end] > ' ' {
		end++
	}
	if end == 0 {
		return 0
	}
	val, _ := marketdata.ParseFastFloat(rest[:end])
	return val
}

// NormalizeToUniverseSymbol converts Coinbase product strings (e.g. BTC-USD) to standard clean keys (e.g. BTCUSD).
func NormalizeToUniverseSymbol(product string) string {
	upper := strings.ToUpper(product)
	upper = strings.ReplaceAll(upper, "-", "")
	upper = strings.ReplaceAll(upper, "_", "")
	return upper
}
