package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"piquant-live/internal/backtest"
)

func TestFindTickPartitionsAndEnsureFailFast(t *testing.T) {
	dir := t.TempDir()
	// Missing partitions must fail fast without fabricating synthetic .pqbin files.
	if err := ensureMonthlyPartitions(dir, "BTCUSDT", 2, false); err == nil {
		t.Fatal("expected error when partitions are missing")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("expected no synthetic files created in %s, got %d", dir, len(entries))
	}

	zst1 := filepath.Join(dir, "BTCUSDT-2024-01.pqbin.zst")
	zst2 := filepath.Join(dir, "BTCUSDT-2024-02.pqbin.zst")
	if err := os.WriteFile(zst1, []byte("zst1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(zst2, []byte("zst2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ensureMonthlyPartitions(dir, "BTCUSDT", 2, false); err != nil {
		t.Fatalf("expected .pqbin.zst partitions to satisfy ensureMonthlyPartitions, got: %v", err)
	}
	files, err := backtest.FindTickPartitions(dir, "BTCUSDT")
	if err != nil || len(files) != 2 {
		t.Fatalf("expected 2 partitions, got %v err=%v", files, err)
	}
	if rng := formatPartitionRange(files); rng != "2024-01 to 2024-02" {
		t.Fatalf("unexpected partition range: %q", rng)
	}
}

func TestFormatFeeEconomicsSign(t *testing.T) {
	neg := formatFeeEconomics(backtest.TickSimResult{
		MakerRebatesEarnedUSD: -420.38,
		TakerFeesPaidUSD:      0.99,
		NetFeesCapturedUSD:    -421.37,
	})
	if strings.Contains(neg, "+$-") || !strings.Contains(neg, "Maker Fees Paid") {
		t.Fatalf("unexpected negative fee summary: %q", neg)
	}

	pos := formatFeeEconomics(backtest.TickSimResult{
		MakerRebatesEarnedUSD: 164.37,
		TakerFeesPaidUSD:      1.13,
		NetFeesCapturedUSD:    163.24,
	})
	if !strings.Contains(pos, "Maker Rebates Earned") || !strings.Contains(pos, "+$163.24 Net") {
		t.Fatalf("unexpected positive fee summary: %q", pos)
	}
}

func TestRunBacktestTicksLegacyRebateAliasAndMissingData(t *testing.T) {
	dir := t.TempDir()
	err := runBacktestTicks(context.Background(), []string{
		"--data-dir", dir,
		"--reports-dir", dir,
		"--months", "1",
		"--maker-rebate-bps", "1.5",
	})
	if err == nil || !strings.Contains(err.Error(), "synthetic tick generation disabled") {
		t.Fatalf("expected fail-fast missing-data error, got: %v", err)
	}
}
