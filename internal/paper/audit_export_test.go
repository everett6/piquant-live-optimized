package paper

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"piquant-live/internal/engine"
)

func auditEngine(t *testing.T, auditPath string) *DryRunEngine {
	t.Helper()
	cfg := testDryRunConfig(t.TempDir())
	cfg.Symbols = []string{"BTCUSDT"}
	cfg.AuditPath = auditPath
	e, err := NewDryRunEngine(cfg, engine.NewSPSCRing(1024), nil)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func readAudit(t *testing.T, path string) (recs []AuditRecord, bad int) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var r AuditRecord
		if json.Unmarshal([]byte(line), &r) != nil {
			bad++
			continue
		}
		recs = append(recs, r)
	}
	return recs, bad
}

func TestAuditRecordUnitsAndSigns(t *testing.T) {
	e := auditEngine(t, "")
	now := time.Now()
	e.mu.Lock()
	e.state.Equity, e.state.RealizedPnL = 198, -2
	e.state.MaxDrawdownPct, e.state.WinRate, e.state.TotalTrades = 1.5, 40, 25
	e.state.FeedDownSeconds = 385559 // lifetime total, must not be reported as a running outage
	e.state.QuotingPaused = true     // macro halts pause quoting too; the feed is still live
	e.lastTickTime = now.Add(-time.Second)
	e.mu.Unlock()
	// Bought at 99.99 with mid 100; 10 s later mid is 99.90: 1 bp captured, then 9 bps lost.
	ns := now.UnixNano()
	e.tcaTracker.RecordFill(1, "BTCUSDT", 1, 99.99, 100, ns)
	for _, s := range []int64{1, 5, 10} {
		e.tcaTracker.OnTick("BTCUSDT", 99.90, ns+s*int64(time.Second)+1)
	}

	r := e.auditRecord(now)
	if r.MaxDrawdown != 0.015 || r.WinRate != 0.40 || r.TotalTrades != 25 || r.Equity != 198 || r.RealizedPnL != -2 {
		t.Errorf("account fields wrong: %+v", r)
	}
	if r.FeedDownSec != 0 {
		t.Errorf("live feed reported down %.1f s", r.FeedDownSec)
	}
	if r.MeanSpreadCaptureBps <= 0 || r.MeanMarkout10sBps >= 0 || r.AdverseSelectionBps >= -5 || r.ToxicFillRatio != 1 {
		t.Errorf("markout signs wrong: %+v", r)
	}
	var sum float64
	for _, w := range r.AdaptiveEnsembleWeights {
		sum += w
	}
	if len(r.AdaptiveEnsembleWeights) != e.adaHedge.NumExperts || math.Abs(sum-1) > 1e-9 {
		t.Errorf("weights %v do not cover the %d live experts", r.AdaptiveEnsembleWeights, e.adaHedge.NumExperts)
	}
	if r.CircuitState != "NORMAL" || r.CurrentRegime == "" || r.FatalErrors != 0 || r.LastError != "" {
		t.Errorf("healthy engine reported %+v", r)
	}
	if ts, err := time.Parse(time.RFC3339, r.Timestamp); err != nil || ts.Location() != time.UTC {
		t.Errorf("timestamp %q: %v", r.Timestamp, err)
	}
}

func TestAuditRecordReportsTrouble(t *testing.T) {
	e := auditEngine(t, "")
	now := time.Now()
	e.lastTickTime = now.Add(-42 * time.Second)
	e.noteFatal("journal write", errors.New("disk full"))
	e.journalDropped.Add(2)
	e.state.CircuitHalted = true
	r := e.auditRecord(now)
	if math.Abs(r.FeedDownSec-42) > 0.01 || r.CircuitState != "TRIPPED" || r.FatalErrors != 3 ||
		r.LastError != "journal write: disk full" {
		t.Errorf("trouble not reported: %+v", r)
	}

	e = auditEngine(t, "")
	e.state.Equity = math.NaN()
	e.adaHedge.Weights[0] = math.Inf(1)
	r = e.auditRecord(now)
	if r.FatalErrors != 1 || r.Equity != 0 {
		t.Errorf("NaN equity must be fatal: %+v", r)
	}
	if _, err := json.Marshal(r); err != nil {
		t.Errorf("record not JSON: %v", err)
	}
}

// The safeguard has no lock, so the exporter reads the copy the tick path publishes.
func TestAuditCircuitStateFollowsSafeguard(t *testing.T) {
	e := auditEngine(t, "")
	e.riskSafeguard.OnFill(0, 1e9)
	e.evaluateQuotesAndGating("BTCUSDT", 90000, time.Now())
	if got, want := e.auditRecord(time.Now()).CircuitState, e.riskSafeguard.State.String(); got != want || want == "NORMAL" {
		t.Errorf("circuit_state %q, safeguard %q", got, want)
	}
}

func TestAppendAuditRecordSurvivesTornTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new", auditFileName)
	if err := appendAuditRecord(path, AuditRecord{TotalTrades: 1}); err != nil {
		t.Fatal(err)
	}
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0644)
	_, _ = f.WriteString(`{"timestamp":"2026`) // power cut mid-write
	_ = f.Close()
	if err := appendAuditRecord(path, AuditRecord{TotalTrades: 2}); err != nil {
		t.Fatal(err)
	}
	recs, bad := readAudit(t, path)
	if len(recs) != 2 || bad != 1 || recs[1].TotalTrades != 2 {
		t.Errorf("got %d records, %d bad lines: %+v", len(recs), bad, recs)
	}
}

func TestAuditLoopWritesEvery25Fills(t *testing.T) {
	path := filepath.Join(t.TempDir(), auditFileName)
	e := auditEngine(t, path)
	e.auditStart = time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	e.wg.Add(1)
	go e.runAuditLoop(ctx, time.Millisecond, time.Hour)

	waitFor := func(n int) bool {
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
			if _, err := os.Stat(path); err == nil {
				if recs, _ := readAudit(t, path); len(recs) >= n {
					return len(recs) == n
				}
			}
		}
		return false
	}
	addFills := func(n int64) { e.mu.Lock(); e.state.TotalTrades += n; e.mu.Unlock() }

	time.Sleep(20 * time.Millisecond)
	addFills(24)
	time.Sleep(50 * time.Millisecond)
	if _, err := os.Stat(path); err == nil {
		t.Error("wrote before 25 fills")
	}
	addFills(1)
	if !waitFor(1) {
		t.Error("no record after 25 fills")
	}
	addFills(25)
	if !waitFor(2) {
		t.Error("no record after 50 fills")
	}
	cancel()
	e.wg.Wait()
}

func TestAuditStartStopAndFirstRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), auditFileName)
	e := auditEngine(t, path)
	e.auditStart = time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	e.wg.Add(1)
	go e.runAuditLoop(ctx, time.Millisecond, 0)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			break
		}
	}
	cancel()
	e.wg.Wait()
	if recs, bad := readAudit(t, path); len(recs) != 1 || bad != 0 {
		t.Errorf("first record: %d records, %d bad", len(recs), bad)
	}

	e = auditEngine(t, path)
	e.Start(context.Background())
	done := make(chan struct{})
	go func() { e.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop hangs with the audit loop on")
	}
}

// The exporter must not cost the tick path a single allocation.
func TestAuditAddsNoTickAllocations(t *testing.T) {
	run := func(path string) float64 {
		e := auditEngine(t, path)
		e.auditStart = time.Now()
		ctx, cancel := context.WithCancel(context.Background())
		if path != "" {
			e.wg.Add(1)
			go e.runAuditLoop(ctx, time.Hour, 0)
		}
		base, px, i := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC), 90000.0, 0
		tick := func() {
			i++
			px += float64((i*7)%11-5) * 0.5
			e.evaluateQuotesAndGating("BTCUSDT", px, base.Add(time.Duration(i)*200*time.Millisecond))
		}
		for range 500 {
			tick()
		}
		n := testing.AllocsPerRun(500, tick)
		cancel()
		e.wg.Wait()
		return n
	}
	if off, on := run(""), run(filepath.Join(t.TempDir(), auditFileName)); on > off {
		t.Errorf("allocs per tick: %v with the exporter, %v without", on, off)
	}
	e, ns := auditEngine(t, ""), time.Now().UnixNano()
	if n := testing.AllocsPerRun(1000, func() {
		ns += int64(time.Second)
		e.riskState.Store(int32(StateWarning))
		e.tcaTracker.RecordFill(1, "BTCUSDT", 1, 99.99, 100, ns)
		e.tcaTracker.OnTick("BTCUSDT", 100, ns)
	}); n != 0 {
		t.Errorf("risk state and TCA tick calls allocate %v", n)
	}
}

func TestDefaultAuditPath(t *testing.T) {
	t.Setenv("PIQUANT_AUDIT_PATH", "/x/y.jsonl")
	if got := DefaultAuditPath(); got != "/x/y.jsonl" {
		t.Errorf("override ignored: %s", got)
	}
	t.Setenv("PIQUANT_AUDIT_PATH", "")
	if got := DefaultAuditPath(); got != "/var/lib/piquant/data/trade_audit.jsonl" && got != "data/trade_audit.jsonl" {
		t.Errorf("unexpected path %s", got)
	}
}
