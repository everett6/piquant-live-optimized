package backtest

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const metricsT0 = int64(1704067200_000_000_000) // 2024-01-01

func metricsSim(makerBps, takerBps float64) *TickSimulator {
	cfg := DefaultTickSimConfig()
	cfg.InitialCapital = 10000
	cfg.MakerFeeBps, cfg.TakerFeeBps = makerBps, takerBps
	cfg.EnableMacroShield = false
	return NewTickSimulator(cfg)
}

func TestWinRateUsesNetRoundTrips(t *testing.T) {
	s := metricsSim(2, 5)
	// +3 bps gross, 4 bps of fees: a loser. The exit fee alone (2 bps) would have made it a winner.
	s.executeFill(50000, 0.1, true, metricsT0)
	s.executeFill(50015, 0.1, false, metricsT0+1)
	if s.closingFillsCount != 1 || s.winningFillsCount != 0 || math.Abs(s.openFeesUSD) > 1e-9 {
		t.Fatalf("closes=%d wins=%d openFees=%v", s.closingFillsCount, s.winningFillsCount, s.openFeesUSD)
	}
	// +10 bps gross, half closed at a time: two winners.
	s.executeFill(50000, 0.1, true, metricsT0+2)
	s.executeFill(50050, 0.05, false, metricsT0+3)
	s.executeFill(50050, 0.05, false, metricsT0+4)
	// A taker flatten below entry is a losing close.
	s.executeFill(50000, 0.1, true, metricsT0+5)
	s.FlattenToCash(49000)
	// A flip closes one position and opens the next with only its own share of the fee.
	s.executeFill(50000, 0.1, false, metricsT0+6)
	s.executeFill(49900, 0.3, true, metricsT0+7)
	if want := 49900 * 0.2 * 2e-4; math.Abs(s.openFeesUSD-want) > 1e-9 {
		t.Fatalf("open fees after the flip %v, want %v", s.openFeesUSD, want)
	}
	res := s.FinalizeResult(nil)
	if res.ClosingFills != 5 || res.WinningCloses != 3 || math.Abs(res.WinRatePct-60) > 1e-9 {
		t.Fatalf("closes=%d wins=%d rate=%v", res.ClosingFills, res.WinningCloses, res.WinRatePct)
	}
}

func TestMonthlySnapshotCoversOneMonth(t *testing.T) {
	s := metricsSim(2, 5)
	s.cashUSD = 9000
	s.ProcessTick(&AggTradeTick{Price: 50000, Quantity: 0.001, TimestampNs: metricsT0})
	s.hawkesCascadesSeen = 4
	s.sumDynamicLeverage, s.leverageSamples = 20, 10
	jan := s.MonthlySnapshot("2024-01", 10000)
	if math.Abs(jan.MaxDrawdownPct-10) > 1e-9 || jan.HawkesCascades != 4 || jan.MeanLeverage != 2 {
		t.Fatalf("january %+v", jan)
	}
	feb := s.MonthlySnapshot("2024-02", 9000)
	if feb.MaxDrawdownPct != 0 || feb.HawkesCascades != 0 || feb.MeanLeverage != 0 || feb.MeanSpreadCapture != 0 {
		t.Fatalf("february carries january's numbers: %+v", feb)
	}
	if s.maxDrawdownPct < 10 {
		t.Fatalf("whole-run drawdown lost: %v", s.maxDrawdownPct)
	}
}

func TestFinalizeInventsNothingAndKeepsTheLastDay(t *testing.T) {
	s := metricsSim(2, 5)
	res := s.FinalizeResult(nil)
	if res.Timeframe != "" || res.CAGR != 0 || res.AvgDynamicLeverage != 0 || res.SharpeRatio != 0 {
		t.Fatalf("made-up values: %+v", res)
	}
	s.ProcessTick(&AggTradeTick{Price: 50000, Quantity: 0.001, TimestampNs: metricsT0})
	s.cashUSD = 10100
	s.ProcessTick(&AggTradeTick{Price: 50000, Quantity: 0.001, TimestampNs: metricsT0 + 1e9})
	s.FinalizeResult(nil)
	s.FinalizeResult(nil)
	if len(s.dailyReturns) != 1 || math.Abs(s.dailyReturns[0]-0.01) > 1e-9 {
		t.Fatalf("partial day: %v", s.dailyReturns)
	}
	dir := t.TempDir()
	md, _, err := GenerateTickReports(dir, res)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(md)
	for _, claim := range []string{"verified", "Tokyo", "zero liquidation", "Fully Protected"} {
		if strings.Contains(string(b), claim) {
			t.Fatalf("report still claims %q", claim)
		}
	}
}

func TestSharpeUsesSampleVariance(t *testing.T) {
	if got, want := annualizedSharpe([]float64{0.01, 0.03}, 1), 0.02/math.Sqrt(0.0002); math.Abs(got-want) > 1e-9 {
		t.Fatalf("got %v want %v", got, want)
	}
	if annualizedSharpe([]float64{0.01, 0.01, 0.01}, 1) != 0 || annualizedSharpe([]float64{0.01}, 1) != 0 {
		t.Fatal("no variance must give 0")
	}
}

func TestBreakerCancelsTakeTime(t *testing.T) {
	s := metricsSim(2, 5)
	s.hasBidQuote, s.bidPrice, s.bidSize = true, 50000, 0.01
	s.pullQuotes(metricsT0)
	if s.hasBidQuote || s.staleBidCancelAt != metricsT0+5_000_000 {
		t.Fatalf("cancel not in flight: %+v", s.staleBidCancelAt)
	}
	s.evaluateFill(&AggTradeTick{}, 49990, 0.01, true, metricsT0+1_000_000, 1)
	if s.totalFillsCount != 1 {
		t.Fatal("a quote must stay fillable until its cancel arrives")
	}

	// The portfolio halt closes whatever the in-flight quote opened.
	h := metricsSim(2, 5)
	h.cfg.PortfolioMaxDrawdownPct = 5
	h.cashUSD = 9000
	h.hasBidQuote, h.bidPrice, h.bidSize = true, 50000, 0.01
	h.ProcessTick(&AggTradeTick{Price: 49990, Quantity: 1, TimestampNs: metricsT0, IsBuyerMaker: true})
	if !h.portfolioHalted || h.totalFillsCount != 1 || h.inventoryBase != 0 || h.takerFeesUSD <= 0 {
		t.Fatalf("halt: halted=%v fills=%d inv=%v fees=%v", h.portfolioHalted, h.totalFillsCount, h.inventoryBase, h.takerFeesUSD)
	}
}

func TestGridSearchNeedsUnseenMonths(t *testing.T) {
	parts := []MonthlyTickPartition{{Month: "2024-01"}, {Month: "2024-02"}}
	if got := RunParallelGridSearch(parts, []TickSimConfig{DefaultTickSimConfig()}); got != nil {
		t.Fatalf("scored on its own training data: %+v", got)
	}
}

func TestFindTickPartitionsMixedCompression(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"2024-03.pqbin", "2024-01.pqbin.zst", "2024-02.pqbin", "2024-02.pqbin.zst"} {
		if err := os.WriteFile(filepath.Join(dir, "BTCUSDT-"+n), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files, err := FindTickPartitions(dir, "BTCUSDT")
	if err != nil || len(files) != 3 {
		t.Fatalf("%v %v", files, err)
	}
	for i, want := range []string{"2024-01", "2024-02", "2024-03"} {
		if got := ExtractMonthLabel(files[i]); got != want {
			t.Fatalf("file %d is %s, want %s", i, got, want)
		}
	}
	// Compressed months alone are found (and then refused as unmarked), not reported as missing.
	err = RunAutonomousRecalibration(context.Background(), "BTCUSDT", 200, dir)
	if err == nil || !strings.Contains(err.Error(), "load tick partitions") {
		t.Fatalf("partitions not found: %v", err)
	}
}

func TestHistoricalFeesKeepZeroAndRebates(t *testing.T) {
	cfg := DefaultSimulationConfig()
	cfg.MakerFeeBps, cfg.TakerFeeBps = -1, 0
	if got := NewHistoricalSimulator(cfg).cfg; got.MakerFeeBps != -1 || got.TakerFeeBps != 0 {
		t.Fatalf("stated fees replaced: %v/%v", got.MakerFeeBps, got.TakerFeeBps)
	}
	cfg.MakerFeeBps = math.NaN()
	if got := NewHistoricalSimulator(cfg).cfg.MakerFeeBps; got != 2 {
		t.Fatalf("unset fee: %v", got)
	}
}
