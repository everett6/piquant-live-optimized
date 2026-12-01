package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"piquant-live/internal/backtest"
	"piquant-live/internal/paper"
)

func parseDryRun(t *testing.T, args ...string) *dryRunFlags {
	t.Helper()
	fs := flag.NewFlagSet("dry-run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	f := addDryRunFlags(fs)
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	return f
}

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = old }()
	fn()
	_ = w.Close()
	var b bytes.Buffer
	_, _ = io.Copy(&b, r)
	return b.String()
}

func TestLoneLeverageFlagIsNotComparedWithADefault(t *testing.T) {
	f := parseDryRun(t, "--max-leverage", "0.5")
	if err := validateDryRunFlags(f); err != nil {
		t.Fatalf("lone --max-leverage rejected: %v", err)
	}
	cfg := paper.DefaultDryRunConfig(t.TempDir())
	if err := paper.ApplyRegionProfile(&cfg, paper.RegionUSFutures); err != nil {
		t.Fatal(err)
	}
	applyLeverageOverrides(&cfg, paper.RegionUSFutures, f, f.explicit())
	if cfg.MaxLeverage != 0.5 || cfg.BaseLeverage != 0.5 {
		t.Fatalf("base %v max %v", cfg.BaseLeverage, cfg.MaxLeverage)
	}
	if validateDryRunFlags(parseDryRun(t, "--base-leverage", "2", "--max-leverage", "1")) == nil {
		t.Fatal("a stated ceiling below a stated base must be rejected")
	}
}

func TestLeverageClampWarns(t *testing.T) {
	cfg := paper.DefaultDryRunConfig(t.TempDir())
	if err := paper.ApplyRegionProfile(&cfg, paper.RegionUSFutures); err != nil {
		t.Fatal(err)
	}
	f := parseDryRun(t, "--base-leverage", "6", "--max-leverage", "8")
	out := captureStderr(t, func() { applyLeverageOverrides(&cfg, paper.RegionUSFutures, f, f.explicit()) })
	if !strings.Contains(out, "--max-leverage 8.00 clamped") || !strings.Contains(out, "--base-leverage 6.00 clamped") {
		t.Fatalf("silent clamp: %q", out)
	}
}

func TestNegativeFeeFlagIsARebate(t *testing.T) {
	f := parseDryRun(t, "--maker-fee", "-0.5")
	if err := validateDryRunFlags(f); err != nil {
		t.Fatal(err)
	}
	cfg := paper.DefaultDryRunConfig(t.TempDir())
	cfg.ZeroFeeMaker = true
	applyFeeOverrides(&cfg, f, f.explicit())
	if cfg.MakerFeeBps != -0.5 || cfg.ZeroFeeMaker {
		t.Fatalf("maker %v zero %v", cfg.MakerFeeBps, cfg.ZeroFeeMaker)
	}
	if validateDryRunFlags(parseDryRun(t, "--taker-fee", "NaN")) == nil {
		t.Fatal("NaN fee accepted")
	}
}

func TestOneDefaultSymbolList(t *testing.T) {
	if got, want := parseDryRun(t).symbols, strings.Join(paper.DefaultDryRunConfig(t.TempDir()).Symbols, ","); got != want {
		t.Fatalf("command line %q, engine %q", got, want)
	}
	if got, want := strings.Join(paper.DefaultStreamConfig().Symbols, ","), parseDryRun(t).symbols; got != want {
		t.Fatalf("feed %q, command line %q", got, want)
	}
}

func TestCoinbaseProductsNeverGuess(t *testing.T) {
	for _, s := range []string{"ETHBTC", "ETH-BTC", "BTCEUR", "-USD", ""} {
		if got := coinbaseProductForSymbol(s); got != "" {
			t.Fatalf("%q mapped to %q", s, got)
		}
	}
	prods, err := coinbaseProductsForSymbols([]string{"BTCUSDC", "BTCUSDT", "ETHBTC"})
	if err == nil || !strings.Contains(err.Error(), "ETHBTC") || len(prods) != 1 || prods[0] != "BTC-USD" {
		t.Fatalf("%v %v", prods, err)
	}
}

func TestMissingTicksWrapErrNoTickData(t *testing.T) {
	dir := t.TempDir()
	err := runBacktestTicks(context.Background(), []string{"--data-dir", dir, "--reports-dir", dir, "--months", "1"})
	if !errors.Is(err, backtest.ErrNoTickData) {
		t.Fatalf("got %v", err)
	}
}

func TestLogGoesToStderrAndFile(t *testing.T) {
	dir := t.TempDir()
	flags := log.Flags()
	defer log.SetFlags(flags)
	out := captureStderr(t, func() {
		f, err := openLog(dir, "x.log")
		if err != nil {
			t.Fatal(err)
		}
		log.Print("hello")
		closeLog(f)
		log.Print("after close")
	})
	log.SetOutput(os.Stderr)
	b, _ := os.ReadFile(filepath.Join(dir, "x.log"))
	if !strings.Contains(out, "hello") || !strings.Contains(out, "after close") || !strings.Contains(string(b), "hello") {
		t.Fatalf("stderr %q file %q", out, b)
	}
}
