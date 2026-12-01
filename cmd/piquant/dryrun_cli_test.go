package main

import (
	"flag"
	"testing"

	"piquant-live/internal/paper"
)

func TestMonthlyTargetValidation(t *testing.T) {
	parse := func(args ...string) (*dryRunFlags, error) {
		fs := flag.NewFlagSet("dry-run", flag.ContinueOnError)
		f := addDryRunFlags(fs)
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		return f, validateDryRunFlags(f)
	}

	if _, err := parse("--monthly-target", "0"); err != nil {
		t.Fatalf("expected --monthly-target 0 to be valid, got: %v", err)
	}
	if _, err := parse("--monthly-target", "7.0"); err != nil {
		t.Fatalf("expected --monthly-target 7.0 to be valid, got: %v", err)
	}
	if _, err := parse("--monthly-target", "-1"); err == nil {
		t.Fatal("expected --monthly-target -1 to be rejected")
	}
}

func TestApplyLeverageOverridesAfterRegionProfile(t *testing.T) {
	cfg := paper.DefaultDryRunConfig(t.TempDir())
	if err := paper.ApplyRegionProfile(&cfg, paper.RegionUSFutures); err != nil {
		t.Fatal(err)
	}
	f := &dryRunFlags{baseLev: 1.0, maxLev: 2.0}
	setFlags := map[string]bool{"base-leverage": true, "max-leverage": true}
	applyLeverageOverrides(&cfg, paper.RegionUSFutures, f, setFlags)
	if cfg.BaseLeverage != 1.0 || cfg.MaxLeverage != 2.0 {
		t.Fatalf("expected user overrides 1.0/2.0 on us-futures, got %v/%v", cfg.BaseLeverage, cfg.MaxLeverage)
	}

	// Over-limit request on a fresh us-futures config clamps to region max (USFuturesMaxLeverage=5.0)
	cfg2 := paper.DefaultDryRunConfig(t.TempDir())
	if err := paper.ApplyRegionProfile(&cfg2, paper.RegionUSFutures); err != nil {
		t.Fatal(err)
	}
	f2 := &dryRunFlags{baseLev: 6.0, maxLev: 8.0}
	applyLeverageOverrides(&cfg2, paper.RegionUSFutures, f2, setFlags)
	if cfg2.MaxLeverage != paper.USFuturesMaxLeverage || cfg2.BaseLeverage != paper.USFuturesMaxLeverage {
		t.Fatalf("expected clamping to USFuturesMaxLeverage=%v, got %v/%v", paper.USFuturesMaxLeverage, cfg2.BaseLeverage, cfg2.MaxLeverage)
	}

	// RegionUS always keeps 1.0x and SpotOnly=true
	usCfg := paper.DefaultDryRunConfig(t.TempDir())
	if err := paper.ApplyRegionProfile(&usCfg, paper.RegionUS); err != nil {
		t.Fatal(err)
	}
	applyLeverageOverrides(&usCfg, paper.RegionUS, f2, setFlags)
	if usCfg.BaseLeverage != 1.0 || usCfg.MaxLeverage != 1.0 || !usCfg.SpotOnly {
		t.Fatalf("RegionUS must remain 1.0x SpotOnly, got %v/%v spot=%v", usCfg.BaseLeverage, usCfg.MaxLeverage, usCfg.SpotOnly)
	}

	// RegionUSFutures respects explicit --spot-only=true override
	futCfg := paper.DefaultDryRunConfig(t.TempDir())
	if err := paper.ApplyRegionProfile(&futCfg, paper.RegionUSFutures); err != nil {
		t.Fatal(err)
	}
	applyLeverageOverrides(&futCfg, paper.RegionUSFutures, &dryRunFlags{spotOnly: true}, map[string]bool{"spot-only": true})
	if !futCfg.SpotOnly {
		t.Fatalf("expected explicit --spot-only=true to be honored on us-futures")
	}
}

func TestCoinbaseProductAndFallbackConfig(t *testing.T) {
	cases := map[string]string{
		"BTCUSDC": "BTC-USD",
		"ETHUSDT": "ETH-USD",
		"SOL-USD": "SOL-USD",
		"AVAX":    "AVAX-USD",
	}
	for in, want := range cases {
		if got := coinbaseProductForSymbol(in); got != want {
			t.Fatalf("coinbaseProductForSymbol(%q) = %q, want %q", in, got, want)
		}
	}

	cbExp := fallbackExperimentConfig([]string{"BTCUSDC", "ETHUSDT"}, "coinbase")
	if len(cbExp.Symbols) != 2 || cbExp.Symbols[0].Venue != "coinbase" || cbExp.Symbols[0].VenueSym != "BTC-USD" {
		t.Fatalf("unexpected coinbase fallback symbols: %+v", cbExp.Symbols)
	}
	if len(cbExp.Targets["ETH"]) != 1 || cbExp.Targets["ETH"][0] != "coinbase:ETH-USD" {
		t.Fatalf("unexpected coinbase fallback targets: %+v", cbExp.Targets)
	}
}

func TestExplicitFeeFlagsWin(t *testing.T) {
	for _, c := range []struct {
		name      string
		region    string
		f         dryRunFlags
		set       map[string]bool
		wantZero  bool
		wantMaker float64
	}{
		{"maker fee beats the default zero tier", paper.RegionUS, dryRunFlags{makerFeeBps: 5, takerFeeBps: -1, zeroFeeMaker: true}, map[string]bool{"maker-fee": true}, false, 5},
		{"both stated", paper.RegionUS, dryRunFlags{makerFeeBps: 5, takerFeeBps: -1, zeroFeeMaker: true}, map[string]bool{"maker-fee": true, "zero-fee-btc": true}, true, 5},
		{"zero tier stated on us-futures", paper.RegionUSFutures, dryRunFlags{makerFeeBps: -1, takerFeeBps: -1, zeroFeeMaker: true}, map[string]bool{"zero-fee-btc": true}, true, paper.USFuturesMakerFeeBps},
		{"nothing stated on us-futures", paper.RegionUSFutures, dryRunFlags{makerFeeBps: -1, takerFeeBps: -1, zeroFeeMaker: true}, nil, false, paper.USFuturesMakerFeeBps},
	} {
		cfg := paper.DefaultDryRunConfig(t.TempDir())
		cfg.ZeroFeeMaker = c.f.zeroFeeMaker
		if err := paper.ApplyRegionProfile(&cfg, c.region); err != nil {
			t.Fatal(err)
		}
		applyFeeOverrides(&cfg, &c.f, c.set)
		if cfg.ZeroFeeMaker != c.wantZero || cfg.MakerFeeBps != c.wantMaker {
			t.Fatalf("%s: zero=%v maker=%v", c.name, cfg.ZeroFeeMaker, cfg.MakerFeeBps)
		}
	}
}

func TestDefaultsStayWithinTheLeverageCap(t *testing.T) {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	f := addDryRunFlags(fs)
	if f.baseLev != 1 || f.maxLev != 2 || f.cloudParams || f.monthlyTarget != 0 {
		t.Fatalf("unsafe defaults: %+v", f)
	}
	if c := paper.DefaultDryRunConfig(t.TempDir()); c.MaxLeverage > 2 || c.MonthlyTargetPct != 0 {
		t.Fatalf("unsafe engine defaults: %+v", c)
	}
	for _, p := range paper.SupportedVenueProfiles() {
		if p.MaxLeverage > paper.MaxUnquarantinedLeverage {
			t.Fatalf("%s allows %vx", p.Venue, p.MaxLeverage)
		}
	}
}
