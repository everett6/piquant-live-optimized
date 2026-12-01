package paper

import (
	"math"
	"testing"
	"time"

	"piquant-live/internal/engine"
)

func TestFastParseCoinbaseTicker(t *testing.T) {
	raw := []byte(`{"type":"ticker","sequence":139021537219,"product_id":"BTC-USD","price":"74910.46","open_24h":"75753.64","volume_24h":"4671.23494267","low_24h":"73477","high_24h":"76094.99","volume_30d":"174980.14509405","best_bid":"74910.45","best_bid_size":"0.03608072","best_ask":"74910.46","best_ask_size":"0.07608485","side":"buy","time":"2026-11-09T04:15:04.337220Z","trade_id":1117362273,"last_size":"0.00540543"}`)

	sym, price, bestBid, bestAsk, lastSize, isBuy, ok := FastParseCoinbaseTicker(raw)
	if !ok {
		t.Fatalf("expected FastParseCoinbaseTicker to succeed")
	}
	if sym != "BTCUSD" && sym != "BTCUSDT" {
		t.Errorf("expected BTCUSD or BTCUSDT, got %s", sym)
	}
	if math.Abs(price-74910.46) > 1e-4 {
		t.Errorf("expected price 74910.46, got %f", price)
	}
	if math.Abs(bestBid-74910.45) > 1e-4 {
		t.Errorf("expected bestBid 74910.45, got %f", bestBid)
	}
	if math.Abs(bestAsk-74910.46) > 1e-4 {
		t.Errorf("expected bestAsk 74910.46, got %f", bestAsk)
	}
	if math.Abs(lastSize-0.00540543) > 1e-6 {
		t.Errorf("expected lastSize 0.00540543, got %f", lastSize)
	}
	if !isBuy {
		t.Errorf("expected isBuy true, got false")
	}

	// Test ETH-USD sell
	rawETH := []byte(`{"type":"ticker","sequence":104816080907,"product_id":"ETH-USD","price":"2142.31","best_bid":"2142.31","best_ask":"2142.56","side":"sell","last_size":"4.95452788"}`)
	symE, priceE, bestBidE, bestAskE, lastSizeE, isBuyE, okE := FastParseCoinbaseTicker(rawETH)
	if !okE || (symE != "ETHUSD" && symE != "ETHUSDT") {
		t.Fatalf("expected ETHUSD or ETHUSDT parse, got %s (ok=%v)", symE, okE)
	}
	if math.Abs(priceE-2142.31) > 1e-4 {
		t.Errorf("expected price 2142.31, got %f", priceE)
	}
	if math.Abs(bestBidE-2142.31) > 1e-4 || math.Abs(bestAskE-2142.56) > 1e-4 {
		t.Errorf("expected bid/ask 2142.31/2142.56, got %f/%f", bestBidE, bestAskE)
	}
	if math.Abs(lastSizeE-4.95452788) > 1e-6 {
		t.Errorf("expected lastSize 4.95452788, got %f", lastSizeE)
	}
	if isBuyE {
		t.Errorf("expected isBuy false for sell, got true")
	}
}

func TestNormalizeToUniverseSymbol(t *testing.T) {
	cases := map[string]string{
		"BTC-USD":  "BTCUSD",
		"ETH-USD":  "ETHUSD",
		"SOL-USD":  "SOLUSD",
		"BTC-USDT": "BTCUSDT",
		"BTCUSDT":  "BTCUSDT",
		"BTC-USDC": "BTCUSDC",
	}
	for in, expected := range cases {
		out := NormalizeToUniverseSymbol(in)
		if out != expected {
			t.Errorf("for %s, expected %s, got %s", in, expected, out)
		}
	}
}

func TestCoinbaseSignalOracleUSDCMatching(t *testing.T) {
	// Oracle initialized with BTCUSDC and ETHUSDC (USDC Universe)
	oracle := NewCoinbaseSignalOracle([]string{"BTCUSDC", "ETHUSDC"})
	now := time.Now()

	// Ticker arrives as BTC-USD from Coinbase
	oracle.UpdateTick("BTC-USD", 75000.00, 74999.00, 75001.00, 0.1, true, now.Add(-1*time.Second))
	oracle.UpdateTick("BTC-USD", 75030.00, 75029.00, 75031.00, 0.5, true, now)

	// Evaluated against Binance BTCUSDC mid price
	sig := oracle.EvaluateAgainstBinance("BTCUSDC", 75000.00, now)
	if sig.CoinbasePrice != 75030.00 {
		t.Errorf("expected BTCUSDC to resolve CoinbasePrice 75030.00, got %f", sig.CoinbasePrice)
	}
	if sig.BasisBps <= 0 {
		t.Errorf("expected positive BasisBps for BTCUSDC, got %f", sig.BasisBps)
	}
	if sig.LeadLagSkewBps <= 0 {
		t.Errorf("expected positive LeadLagSkewBps for BTCUSDC, got %f", sig.LeadLagSkewBps)
	}
}

func TestCoinbaseSignalOracleLeadLagAndAdverseFlow(t *testing.T) {
	oracle := NewCoinbaseSignalOracle([]string{"BTCUSDT"})
	now := time.Now()

	// 1. Initial Tick: Coinbase at 75000.00
	oracle.UpdateTick("BTCUSDT", 75000.00, 74999.00, 75001.00, 0.1, true, now.Add(-1*time.Second))

	// 2. Second Tick (1 second later): Coinbase leaps up to 75030.00 (+4.0 bps surge)
	oracle.UpdateTick("BTCUSDT", 75030.00, 75029.00, 75031.00, 0.5, true, now)

	// 3. Evaluate against Binance mid price of 75000.00 (Binance hasn't reacted yet!)
	sig := oracle.EvaluateAgainstBinance("BTCUSDT", 75000.00, now)

	if sig.CoinbasePrice != 75030.00 {
		t.Errorf("expected CoinbasePrice 75030.00, got %f", sig.CoinbasePrice)
	}
	if sig.BasisBps <= 0 {
		t.Errorf("expected positive BasisBps when Coinbase leads upwards, got %f", sig.BasisBps)
	}
	if sig.Velocity1sBps <= 0 {
		t.Errorf("expected positive Velocity1sBps, got %f", sig.Velocity1sBps)
	}
	if sig.LeadLagSkewBps <= 0 {
		t.Errorf("expected positive LeadLagSkewBps, got %f", sig.LeadLagSkewBps)
	}
	// Rapid surge up: IsAdverseAsk must be true to prevent being short-swept
	if !sig.IsAdverseAsk {
		t.Errorf("expected IsAdverseAsk true during upward institutional surge, got false")
	}
	if sig.IsAdverseBid {
		t.Errorf("expected IsAdverseBid false during upward surge, got true")
	}

	// 4. Stale signal expiration test: after 6 seconds with no ticks, skew should clear
	staleSig := oracle.EvaluateAgainstBinance("BTCUSDT", 75000.00, now.Add(6*time.Second))
	if staleSig.LeadLagSkewBps != 0 || staleSig.IsAdverseAsk {
		t.Errorf("expected stale signals to clear, got skew=%f adverseAsk=%v", staleSig.LeadLagSkewBps, staleSig.IsAdverseAsk)
	}
}

func TestCoinbaseStreamIngestorPushToRing(t *testing.T) {
	ring := engine.NewSPSCRing(64)
	cfg := DefaultCoinbaseStreamConfig()
	ingestor := NewCoinbaseStreamIngestor(cfg, ring, nil)

	rawTicker := []byte(`{"type":"ticker","sequence":1001,"product_id":"BTC-USD","price":"75100.50","best_bid":"75100.00","best_ask":"75101.00","side":"buy","last_size":"0.25"}`)
	ingestor.HandleStreamPayload(rawTicker)

	// A ticker yields a top-of-book (depth) event at the mid first, then the trade print.
	depth, ok := ring.Pop()
	if !ok || depth.Kind != 1 || depth.Price != 75100.50 {
		t.Fatalf("expected depth event at mid 75100.50 first, got %+v ok=%v", depth, ok)
	}
	ev, ok := ring.Pop()
	if !ok {
		t.Fatalf("expected MarketEvent popped from ring")
	}
	if ev.Kind != 0 {
		t.Errorf("expected trade event, got kind %d", ev.Kind)
	}
	if ev.Price != 75100.50 {
		t.Errorf("expected price 75100.50, got %f", ev.Price)
	}
	if ev.Size != 0.25 {
		t.Errorf("expected size 0.25, got %f", ev.Size)
	}
	if ev.Flags&VenueCoinbase == 0 {
		t.Errorf("expected VenueCoinbase flag set, got %d", ev.Flags)
	}
	if ev.SymbolID != 0 {
		t.Errorf("expected BTCUSDT symbolID 0, got %d", ev.SymbolID)
	}

	snap := ingestor.Oracle().Snapshot()
	btcSig := snap.Symbols["BTCUSDT"]
	if btcSig == nil || btcSig.CoinbasePrice != 75100.50 {
		t.Errorf("expected oracle updated with BTC price, got %+v", btcSig)
	}
}

func TestCoinbaseStreamIngestorLevel2SnapshotAndUpdate(t *testing.T) {
	ring := engine.NewSPSCRing(64)
	cfg := DefaultCoinbaseStreamConfig()
	ingestor := NewCoinbaseStreamIngestor(cfg, ring, nil)
	ingestor.SetSymbolOrder([]string{"BTCUSDC", "ETHUSDT"})

	snapMsg := []byte(`{
		"type":"snapshot",
		"product_id":"BTC-USD",
		"bids":[["75000.00","1.5"],["74999.00","2.0"],["74998.00","3.0"]],
		"asks":[["75001.00","1.2"],["75002.00","2.5"]]
	}`)
	ingestor.HandleStreamPayload(snapMsg)

	ev, ok := ring.Pop()
	if !ok || ev.Kind != 1 || ev.SymbolID != 0 || ev.Price != 75000.5 {
		t.Fatalf("expected snapshot depth event mid=75000.5, got %+v ok=%v", ev, ok)
	}

	book, ok := ingestor.GetL2Book("BTCUSDC")
	if !ok || !book.Initialized || book.NumBids != 3 || book.NumAsks != 2 {
		t.Fatalf("expected 3x2 L2 book after snapshot, got ok=%v book=%+v", ok, book)
	}

	updMsg := []byte(`{
		"type":"l2update",
		"product_id":"BTC-USD",
		"changes":[
			["buy","74999.00","0"],
			["buy","75000.50","0.8"],
			["sell","75003.00","4.0"]
		]
	}`)
	ingestor.HandleStreamPayload(updMsg)

	ev2, ok := ring.Pop()
	if !ok || ev2.Kind != 1 || ev2.Price != 75000.75 {
		t.Fatalf("expected l2update depth event mid=75000.75, got %+v ok=%v", ev2, ok)
	}

	// Subsequent ticker should push trade without clobbering the multi-level L2 book back to 1x1.
	tickerMsg := []byte(`{"type":"ticker","sequence":1002,"product_id":"BTC-USD","price":"75000.80","best_bid":"75000.50","best_ask":"75001.00","best_bid_size":"0.8","best_ask_size":"1.2","side":"buy","last_size":"0.10"}`)
	ingestor.HandleStreamPayload(tickerMsg)

	ev3, ok := ring.Pop()
	if !ok || ev3.Kind != 0 || ev3.Price != 75000.80 {
		t.Fatalf("expected ticker trade event only (Kind=0), got %+v ok=%v", ev3, ok)
	}

	book, ok = ingestor.GetL2Book("BTCUSDC")
	if !ok || book.NumBids != 3 || book.NumAsks != 3 || book.Bids[0].Price != 75000.50 || book.Asks[2].Price != 75003.00 {
		t.Fatalf("expected multi-level L2 book preserved after ticker, got %+v", book)
	}
}

func TestCoinbaseStreamIngestorLevel2ErrorFallback(t *testing.T) {
	ingestor := NewCoinbaseStreamIngestor(DefaultCoinbaseStreamConfig(), nil, nil)
	err := ingestor.handleStreamPayload([]byte(`{"type":"error","message":"Failed to subscribe","reason":"level2_batch requires auth"}`))
	if err == nil {
		t.Fatal("expected level2_batch error to return error for immediate fallback reconnect")
	}
	if !ingestor.noLevel2.Load() {
		t.Fatal("expected noLevel2 flag to be set after level2 rejection")
	}
}

func BenchmarkCoinbaseSignalOracleUpdateTick(b *testing.B) {
	oracle := NewCoinbaseSignalOracle([]string{"BTCUSDT", "ETHUSDT", "SOLUSDT"})
	baseTime := time.Unix(1795300000, 0).UTC()
	oracle.UpdateTick("BTC-USD", 75000, 74999, 75001, 0.1, true, baseTime)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		oracle.UpdateTick("BTC-USD", 75005, 75004, 75006, 0.2, true, baseTime.Add(time.Duration(i+1)*time.Millisecond))
	}
}
