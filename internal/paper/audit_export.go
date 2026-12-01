package paper

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"time"

	"piquant-live/internal/models/common"
)

const (
	auditFileName   = "trade_audit.jsonl"
	auditPollEvery  = 5 * time.Second
	auditFirstAfter = 30 * time.Second // early enough for alpha_loop.py's 60 s post-deploy watchdog
	auditEvery      = 15 * time.Minute
	auditEveryFills = 25
	auditFeedGrace  = 1500 * time.Millisecond // same staleness limit as checkFeedLiveness
)

// auditExpertNames follows the order of currPreds in evaluateQuotesAndGating. common.DefaultExpertNames
// lists a different set, so it would mislabel the live weights.
var auditExpertNames = [...]string{
	"mlofi_ridge", "rough_signature_ofi", "glft_queue_reactive", "stoikov_microprice",
	"short_horizon_reversion", "hawkes_signed_flow", "cartea_jaimungal",
}

// AuditRecord is one line of trade_audit.jsonl. Ratios (max_drawdown, win_rate) are fractions, 0.05 = 5%.
type AuditRecord struct {
	Timestamp               string             `json:"timestamp"`
	Equity                  float64            `json:"equity"`
	RealizedPnL             float64            `json:"realized_pnl"`
	MaxDrawdown             float64            `json:"max_drawdown"`
	TotalTrades             int64              `json:"total_trades"`
	WinRate                 float64            `json:"win_rate"`
	MeanSpreadCaptureBps    float64            `json:"mean_spread_capture_bps"`
	MeanMarkout1sBps        float64            `json:"mean_markout_1s_bps"`
	MeanMarkout5sBps        float64            `json:"mean_markout_5s_bps"`
	MeanMarkout10sBps       float64            `json:"mean_markout_10s_bps"`
	AdverseSelectionBps     float64            `json:"adverse_selection_bps"` // negative = the price moved against our fills
	ToxicFillRatio          float64            `json:"toxic_fill_ratio"`
	CircuitState            string             `json:"circuit_state"`
	CurrentRegime           string             `json:"current_regime"`
	AdaptiveEnsembleWeights map[string]float64 `json:"adaptive_ensemble_weights"`
	FeedDownSec             float64            `json:"feed_down_sec"` // the outage running now, 0 when the feed is live
	FatalErrors             int64              `json:"fatal_errors"`  // since this process started
	LastError               string             `json:"last_error"`
}

// DefaultAuditPath returns $PIQUANT_AUDIT_PATH, else the Pi's data directory when this process can write there,
// else ./data.
func DefaultAuditPath() string {
	if p := os.Getenv("PIQUANT_AUDIT_PATH"); p != "" {
		return p
	}
	const dir = "/var/lib/piquant/data"
	if f, err := os.CreateTemp(dir, ".audit-probe-*"); err == nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return filepath.Join(dir, auditFileName)
	}
	return filepath.Join("data", auditFileName)
}

// noteFatal counts an error that can lose trades or state. Called from housekeeping goroutines only.
func (e *DryRunEngine) noteFatal(what string, err error) {
	log.Printf("[DryRunEngine] %s failed: %v", what, err)
	msg := fmt.Sprintf("%s: %v", what, err)
	e.lastFatal.Store(&msg)
	e.fatalErrors.Add(1)
}

// auditRecord copies what it needs under a short read lock and formats it after the lock is released.
func (e *DryRunEngine) auditRecord(now time.Time) AuditRecord {
	var weights [common.MaxEnsembleExperts]float64
	var volBps, hawkes float64

	e.mu.RLock()
	r := AuditRecord{
		Equity:      e.state.Equity,
		RealizedPnL: e.state.RealizedPnL,
		MaxDrawdown: e.state.MaxDrawdownPct / 100,
		TotalTrades: e.state.TotalTrades,
		WinRate:     e.state.WinRate / 100,
	}
	halted, haltReason := e.state.CircuitHalted, e.state.CircuitHaltReason
	lastTick := e.lastTickTime
	if e.adaHedge != nil {
		weights = e.adaHedge.Weights
	}
	for _, sm := range e.symMicro {
		volBps = math.Max(volBps, sm.VolVarBps)
	}
	for _, d := range e.state.MFTDiagnostics {
		hawkes = math.Max(hawkes, d.HawkesRatio)
	}
	e.mu.RUnlock()

	r.Timestamp = now.UTC().Format(time.RFC3339)
	// The most stressed symbol sets the regime. The live engine keeps no jump ratio, so it stays 0 here.
	r.CurrentRegime = common.ClassifyMarketRegime(volBps, 0, hawkes).String()

	if e.tcaTracker != nil {
		s := e.tcaTracker.Snapshot()
		r.MeanSpreadCaptureBps = s.MeanSpreadCaptureBps
		r.MeanMarkout1sBps = s.MeanMarkout1sBps
		r.MeanMarkout5sBps = s.MeanMarkout5sBps
		r.MeanMarkout10sBps = s.MeanMarkout10sBps
		r.ToxicFillRatio = s.ToxicFillRatio
		r.AdverseSelectionBps = 0 - s.AdverseSelectionBps // the tracker counts a loss as positive
	}

	r.CircuitState = RiskState(e.riskState.Load()).String()
	if halted {
		r.CircuitState = StateTripped.String()
	}

	r.AdaptiveEnsembleWeights = make(map[string]float64, len(auditExpertNames))
	for i, name := range auditExpertNames {
		r.AdaptiveEnsembleWeights[name] = finiteOrZero(weights[i])
	}

	if lastTick.IsZero() {
		lastTick = e.auditStart
	}
	if gap := now.Sub(lastTick); gap > auditFeedGrace {
		r.FeedDownSec = gap.Seconds()
	}

	r.FatalErrors = e.fatalErrors.Load() + e.journalDropped.Load()
	if p := e.lastFatal.Load(); p != nil {
		r.LastError = *p
	} else if e.journalDropped.Load() > 0 {
		r.LastError = "trade journal buffer overflowed"
	} else if halted {
		r.LastError = haltReason
	}

	for _, v := range []*float64{
		&r.Equity, &r.RealizedPnL, &r.MaxDrawdown, &r.WinRate, &r.MeanSpreadCaptureBps, &r.MeanMarkout1sBps,
		&r.MeanMarkout5sBps, &r.MeanMarkout10sBps, &r.AdverseSelectionBps, &r.ToxicFillRatio,
	} {
		if math.IsNaN(*v) || math.IsInf(*v, 0) { // JSON cannot hold it, and a broken account number is fatal
			*v = 0
			r.FatalErrors++
			r.LastError = "non-finite account or markout value"
		}
	}
	return r
}

func finiteOrZero(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

// appendAuditRecord writes one line, starting on a new line if a power cut left the previous one torn.
func appendAuditRecord(path string, r AuditRecord) error {
	line, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0644)
	if err != nil {
		return err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil {
		return err
	} else if st.Size() > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], st.Size()-1); err != nil {
			return err
		}
		if last[0] != '\n' {
			line = append([]byte{'\n'}, line...)
		}
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		return err
	}
	return f.Sync()
}

// runAuditLoop appends a snapshot every 15 minutes or 25 fills. It is a housekeeping goroutine: the tick path
// never waits for it.
func (e *DryRunEngine) runAuditLoop(ctx context.Context, poll, firstAfter time.Duration) {
	defer e.wg.Done()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	e.mu.RLock()
	lastFills := e.state.TotalTrades
	e.mu.RUnlock()
	next := e.auditStart.Add(firstAfter)

	for {
		select {
		case <-ctx.Done():
			return
		case <-e.stopCh:
			return
		case now := <-ticker.C:
			e.mu.RLock()
			fills := e.state.TotalTrades
			e.mu.RUnlock()
			if now.Before(next) && fills-lastFills < auditEveryFills {
				continue
			}
			next, lastFills = now.Add(auditEvery), fills
			if err := appendAuditRecord(e.cfg.AuditPath, e.auditRecord(now)); err != nil {
				log.Printf("[DryRunEngine] trade audit export failed: %v", err)
			}
		}
	}
}
