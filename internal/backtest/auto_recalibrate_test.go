package backtest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// With no tick data, recalibration must fail loudly and write no parameter file.
func TestRunAutonomousRecalibrationNoTickDataWritesNothing(t *testing.T) {
	dir := t.TempDir()
	wd, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil { // keep relative fallbacks from finding repo data
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(wd) }()

	err := RunAutonomousRecalibration(context.Background(), "NOSUCHSYM", 200, dir)
	if !errors.Is(err, ErrNoTickData) {
		t.Fatalf("expected ErrNoTickData, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "config", "optimal_params.json")); !os.IsNotExist(statErr) {
		t.Fatalf("expected no params file to be written, stat err = %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "data", "reports", "optimal_params.json")); !os.IsNotExist(statErr) {
		t.Fatalf("expected no relative params file to be written, stat err = %v", statErr)
	}
}

// A configuration that failed the drawdown cap must never reach the live leverage settings.
func TestSaveOptimalParamsRefusesFailedCandidate(t *testing.T) {
	out := filepath.Join(t.TempDir(), "optimal_params.json")
	good := GridSearchCandidate{Config: DefaultTickSimConfig(), PassesDrawdownCap: true}
	if err := SaveOptimalParams(out, good); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(out)
	bad := good
	bad.PassesDrawdownCap, bad.Config.BaseLeverage = false, 9
	if err := SaveOptimalParams(out, bad); !errors.Is(err, ErrNoQualifyingParams) {
		t.Fatalf("expected ErrNoQualifyingParams, got %v", err)
	}
	if after, _ := os.ReadFile(out); string(after) != string(before) {
		t.Fatal("a refused candidate overwrote the earlier parameters")
	}
}

// The simulated breaker must see the net result of maker closes, fees of both legs included.
func TestMakerClosesReachCircuitBreaker(t *testing.T) {
	s := metricsSim(2, 5)
	s.executeFill(50000, 0.1, true, metricsT0)
	s.executeFill(50015, 0.1, false, metricsT0+1) // +3 bps gross, 4 bps fees: a loss
	if s.circuitBreaker.ConsecutiveLosses != 1 {
		t.Fatalf("long loss not counted: %d", s.circuitBreaker.ConsecutiveLosses)
	}
	s.executeFill(50000, 0.1, false, metricsT0+2)
	s.executeFill(50100, 0.1, true, metricsT0+3)
	if s.circuitBreaker.ConsecutiveLosses != 2 {
		t.Fatalf("short loss not counted: %d", s.circuitBreaker.ConsecutiveLosses)
	}
	s.executeFill(50000, 0.1, true, metricsT0+4)
	s.executeFill(50500, 0.1, false, metricsT0+5)
	if s.circuitBreaker.ConsecutiveLosses != 0 {
		t.Fatalf("a win must clear the streak: %d", s.circuitBreaker.ConsecutiveLosses)
	}
}
