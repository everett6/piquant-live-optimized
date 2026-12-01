package backtest

import (
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

const simT0 = int64(1700000000_000_000_000)

func quietSim() *TickSimulator {
	cfg := DefaultTickSimConfig()
	cfg.EnableMacroShield = false
	return NewTickSimulator(cfg)
}

func TestTickSimQueueVolumeIsNotCountedTwice(t *testing.T) {
	for _, isBid := range []bool{true, false} {
		s := quietSim()
		q, sz := &s.bidQueueAhead, &s.bidSize
		if isBid {
			s.hasBidQuote, s.bidPrice = true, 50000
		} else {
			s.hasAskQuote, s.askPrice = true, 50000
			q, sz = &s.askQueueAhead, &s.askSize
		}
		*q, *sz = 1.0, 0.5
		trade := func(qty float64) { s.evaluateFill(&AggTradeTick{}, 50000, qty, isBid, simT0, 10) }
		trade(1.2) // clears the queue of 1.0, 0.2 reaches us
		if math.Abs(math.Abs(s.inventoryBase)-0.2) > 1e-9 || math.Abs(*sz-0.3) > 1e-9 || *q != 0 {
			t.Fatalf("bid=%v: inv=%v size=%v queue=%v", isBid, s.inventoryBase, *sz, *q)
		}
		trade(0.1) // the remainder is at the front
		if math.Abs(math.Abs(s.inventoryBase)-0.3) > 1e-9 {
			t.Fatalf("bid=%v: remainder waited again, inv=%v", isBid, s.inventoryBase)
		}
	}
}

func TestTickSimPartialFillKeepsQueuePlace(t *testing.T) {
	if sizeMoved(1.0, 1.0, 0.4) {
		t.Fatal("a partial fill alone must not replace the order")
	}
	if sizeMoved(0.4, 1.0, 0.4) {
		t.Fatal("a remainder equal to the target must not be replaced")
	}
	if !sizeMoved(2.0, 1.0, 1.0) {
		t.Fatal("a real size change must replace the order")
	}
	s := quietSim()
	s.lastMidPrice = 50000
	s.refreshQuotes(50000, simT0, 1)
	placed, quotes := s.bidSize, s.totalQuotesPlaced
	s.bidSize, s.bidQueueAhead = placed*0.5, 0
	s.refreshQuotes(50000, simT0+1, 1)
	if s.bidQueueAhead != 0 || s.totalQuotesPlaced != quotes {
		t.Fatalf("queue place lost after a partial fill: queue=%v", s.bidQueueAhead)
	}
}

func TestTickSimMidAtFillIsThePreTradeMid(t *testing.T) {
	s := quietSim()
	ts := simT0
	tick := func(p float64, sell bool) {
		ts += 100_000_000
		s.ProcessTick(&AggTradeTick{TradeID: 1, Price: p, Quantity: 0.001, TimestampNs: ts, IsBuyerMaker: sell})
	}
	for i := 0; i < 400; i++ { // bid 49999, ask 50001: true mid 50000
		tick(49999, true)
		tick(50001, false)
	}
	if math.Abs(s.mid-50000) > 0.2 {
		t.Fatalf("mid estimate %v, want about 50000", s.mid)
	}
	tick(49999, true)
	if math.Abs(s.preTradeMid-50000) > 0.2 {
		t.Fatalf("pre-trade mid %v, want about 50000 and not the print", s.preTradeMid)
	}
	s.executeFill(49999, 0.001, true, ts)
	if got := s.tca.Snapshot().MeanSpreadCaptureBps; got <= 0 {
		t.Fatalf("buying at the bid must capture spread, got %v", got)
	}
}

func TestResetCapitalClearsPeriodDrawdownOnly(t *testing.T) {
	s := quietSim()
	s.cfg.PortfolioMaxDrawdownPct = 10
	s.peakEquity, s.cashUSD, s.inventoryBase, s.avgEntryPrice = 1000, 0, 0.02, 50000
	tick := &AggTradeTick{TradeID: 1, Price: 40000, Quantity: 0.01, TimestampNs: simT0}
	s.ProcessTick(tick)
	if !s.portfolioHalted {
		t.Fatal("expected a halt")
	}
	s.ResetCapitalTo(1000)
	tick.TimestampNs += 1e9
	s.ProcessTick(tick)
	if s.portfolioHalted {
		t.Fatal("new period halted by the previous period's drawdown")
	}
	if s.maxDrawdownPct < 19 {
		t.Fatalf("whole-run drawdown lost: %v", s.maxDrawdownPct)
	}
}

func TestGridSearchNeverRaisesLeverageCap(t *testing.T) {
	for _, lev := range []float64{0, 1, 2, 3} {
		want := lev
		if want == 0 {
			want = 2
		}
		c := DefaultGridSearchCandidates(TickSimConfig{MaxLeverage: lev})
		if len(c) == 0 {
			t.Fatalf("cap %v: no candidates", lev)
		}
		for _, x := range c {
			if x.MaxLeverage != want || x.BaseLeverage > want {
				t.Fatalf("cap %v: candidate base %v max %v", lev, x.BaseLeverage, x.MaxLeverage)
			}
		}
	}
}

func TestUnmarkedPartitionsAreRejected(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "BTCUSDT-2024-01.pqbin")
	ticks := []AggTradeTick{{TradeID: 1, Price: 50000, Quantity: 1, TimestampNs: simT0}}
	if err := SavePQBin(p, "BTCUSDT", 2024, 1, ticks); err != nil {
		t.Fatal(err)
	}
	if err := RequireRealPartitions([]string{p}); !errors.Is(err, ErrNoTickData) {
		t.Fatalf("got %v", err)
	}
	if _, err := LoadMonthlyPartitions([]string{p}); !errors.Is(err, ErrNoTickData) {
		t.Fatalf("got %v", err)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	raw[25] = PQBinSourceReal
	if err := os.WriteFile(p, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadMonthlyPartitions([]string{p}); err != nil {
		t.Fatalf("real partition refused: %v", err)
	}
	if _, err := exec.LookPath("zstd"); err != nil {
		t.Skip("zstd not installed")
	}
	if out, err := exec.Command("zstd", "-q", p).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if err := RequireRealPartitions([]string{p + ".zst"}); err != nil {
		t.Fatalf("real .zst partition refused: %v", err)
	}
}
