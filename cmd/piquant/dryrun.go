package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"piquant-live/internal/alert"
	"piquant-live/internal/backtest"
	"piquant-live/internal/config"
	"piquant-live/internal/dashboard"
	"piquant-live/internal/discovery"
	"piquant-live/internal/engine"
	"piquant-live/internal/experiment"
	"piquant-live/internal/paper"
	"piquant-live/internal/secrets"
	"piquant-live/internal/trend"
)

type dryRunFlags struct {
	serveFlags
	capital           float64
	durationH         float64
	window            string
	maxDD             float64
	baseLev           float64
	maxLev            float64
	symbols           string
	targetProfitBps   float64
	entryOffsetBps    float64
	stopLossBps       float64
	monthlyGainCap    float64
	spotOnly          bool
	taxRate           float64
	zeroFeeMaker      bool
	clipFraction      float64
	cleanReset        bool
	enableTaker       bool
	debug             bool
	statusOnly        bool
	reportOnly        bool
	watch             bool
	live              bool
	enableFallback    bool
	enableAllModels   bool
	extendOnShutdown  bool
	flattenOnShutdown bool
	wsURL             string
	enableCoinbase    bool
	coinbaseWS        string
	feedVenue         string
	expBreaker        int
	trendGate         bool
	mftEntries        bool
	autoRecalibrate   bool
	allowQuarantined  bool
	clock             *clockFlags
	alertEnv          *string
	trendDir          string
	carryDir          string
	dtb3Path          string
	enableNews        bool
	region            string
	makerFeeBps       float64
	takerFeeBps       float64
	orderLatencyMs    float64
	maxHoldMin        float64
	monthlyTarget     float64
	targetWinRate     float64
	cloudParams       bool
	fs                *flag.FlagSet // the set these flags are registered on
}

// explicit reports the flags stated on the command line.
func (f *dryRunFlags) explicit() map[string]bool {
	set := make(map[string]bool)
	if f.fs != nil {
		f.fs.Visit(func(fl *flag.Flag) { set[fl.Name] = true })
	}
	return set
}

func addDryRunFlags(fs *flag.FlagSet) *dryRunFlags {
	f := &dryRunFlags{fs: fs}
	fs.StringVar(&f.addr, "addr", ":8080", "listen address for the monitoring dashboard, e.g. :8080")
	fs.StringVar(&f.secretsDir, "secrets-dir", "", "secrets directory (default ~/.config/piquant)")
	fs.StringVar(&f.dataDir, "data", "", "data directory where paper checkpoints live")
	fs.StringVar(&f.logDir, "log-dir", "", "directory holding the service logs")
	fs.BoolVar(&f.noDiscover, "no-discovery", false, "do not announce or search for the peer board")
	fs.StringVar(&f.app, "app", version, "version string shown in the interface")

	fs.Float64Var(&f.capital, "capital", 200.00, "initial paper capital in USDT")
	fs.StringVar(&f.window, "window", "7d", "evaluation window preset: '7d' (last week), '30d' (last month), '14d' (2 weeks)")
	fs.Float64Var(&f.durationH, "duration-hours", 0, "target autonomous duration in hours (0 = infer from --window, e.g. 168h for 7d, 720h for 30d)")
	fs.Float64Var(&f.maxDD, "max-drawdown", 2.0, "maximum allowable drawdown percentage before circuit breaker halts")
	fs.Float64Var(&f.baseLev, "base-leverage", 1.0, "nominal base leverage multiplier; above 2.0 needs --allow-quarantined")
	fs.Float64Var(&f.maxLev, "max-leverage", 2.0, "maximum allowable leverage ceiling; above 2.0 needs --allow-quarantined")
	fs.StringVar(&f.symbols, "symbols", strings.Join(paper.DefaultSymbols(), ","), "comma-separated trading symbols")
	fs.Float64Var(&f.targetProfitBps, "target-profit", 35.0, "net take-profit target in bps; decays to 80% of this while holding (default 35 -> 28 bps floor)")
	fs.Float64Var(&f.entryOffsetBps, "entry-offset", 2.5, "minimum maker entry distance from mid in bps (default: 2.5 bps = 0.025%)")
	fs.Float64Var(&f.stopLossBps, "stop-loss", 30.0, "stop loss in bps, executed as a taker exit (default 30, matched to the 28 bps target floor)")
	fs.Float64Var(&f.monthlyGainCap, "monthly-cap", 15.0, "maximum target gain percentage per month before entering capital preservation (default: 15.0%)")
	fs.BoolVar(&f.spotOnly, "spot-only", false, "spot-only cash account mode: disable naked shorting, long inventory only (default false)")
	fs.Float64Var(&f.taxRate, "tax-rate", 35.0, "estimated income/capital gains tax rate percentage for after-tax reserve (default: 35.0% for US/CA)")
	fs.BoolVar(&f.zeroFeeMaker, "zero-fee-btc", true, "zero-fee maker tier on BTC pairs (default true for Binance.US)")
	fs.Float64Var(&f.clipFraction, "clip-fraction", 0.45, "fraction of max allocation per quote clip (default: 0.45 = 45% for high capital turnover)")
	fs.BoolVar(&f.enableTaker, "enable-taker", false, "opt-in to tactical taker executions on high-conviction momentum (default false)")
	fs.BoolVar(&f.debug, "debug", false, "enable verbose real-time MFT decision matrix logging and deep telemetry")
	fs.BoolVar(&f.enableNews, "enable-news", true, "enable macro and micro news intelligence pipeline with time-decay & exploit defense (default true)")
	fs.BoolVar(&f.cleanReset, "reset", false, "reset cumulative historical win/loss stats and trade count on start")
	fs.BoolVar(&f.statusOnly, "status", false, "print terminal summary of active dry run and exit")
	fs.BoolVar(&f.reportOnly, "report", false, "generate and print institutional EOD risk & tear-sheet report and exit")
	fs.BoolVar(&f.watch, "watch", false, "attach live updating Bloomberg/HFT Terminal UI (TUI) monitor")
	fs.BoolVar(&f.live, "live", false, "alias for --watch")
	fs.BoolVar(&f.enableFallback, "fallback", false, "flag the feed as fallback while it is offline or stale: no quoting, frozen marks, no synthetic prices (default false)")
	fs.BoolVar(&f.enableAllModels, "enable-all-models", false, "re-enable all registered models in ensemble regardless of ablation gate")
	fs.BoolVar(&f.extendOnShutdown, "extend-on-shutdown", true, "automatically extend target end time by offline duration upon shutdown/power-cycle recovery (default true)")
	fs.BoolVar(&f.flattenOnShutdown, "flatten-on-shutdown", true, "automatically liquidate all open positions to cash at current mark price on shutdown (default true)")
	fs.StringVar(&f.wsURL, "ws-url", "", "custom Binance public WebSocket URL (default auto)")
	fs.BoolVar(&f.enableCoinbase, "coinbase", true, "enable Coinbase institutional USD lead-lag signal ingestor (default true)")
	fs.StringVar(&f.coinbaseWS, "coinbase-ws", "", "custom Coinbase public WebSocket URL (default auto)")
	fs.BoolVar(&f.trendGate, "trend-gate", true, "gate new entries by the daily BTC SMA50 trend (long only above it, no new entries below) and run the 2x/1x trend core ledger in-process")
	fs.BoolVar(&f.mftEntries, "mft-entries", false, "QUARANTINED: allow new medium-frequency / market-making entries (failed PREREG8-10 at ~-14 bps/trade); needs --allow-quarantined")
	fs.BoolVar(&f.autoRecalibrate, "auto-recalibrate", false, "QUARANTINED: unregistered in-sample grid search that hot-reloads live params; needs --allow-quarantined")
	f.clock = addClockFlags(fs)
	f.alertEnv = addAlertFlag(fs)
	fs.BoolVar(&f.allowQuarantined, "allow-quarantined", false, "permit quarantined code paths (market making, auto-recalibration, global region, leverage above 2x) for research only")
	fs.StringVar(&f.trendDir, "trend-dir", "", "trend core ledger directory (default <data dir>/trend)")
	fs.StringVar(&f.carryDir, "carry-dir", os.Getenv("PIQUANT_CARRY_DIR"), "carry state directory (optional)")
	fs.StringVar(&f.dtb3Path, "dtb3", os.Getenv("PIQUANT_DTB3_PATH"), "FRED DTB3 CSV path (optional)")
	fs.IntVar(&f.expBreaker, "expectancy-breaker", 50, "stop new entries after N closed trades if mean net bps/trade is < 0 at the upper 95% bound (0 = off; default 50: round 4 showed the live entry loses ~its cost per trade)")
	fs.StringVar(&f.feedVenue, "feed-venue", "auto", "primary market feed for fills and flow features: 'auto' (coinbase for us-futures, else binance), 'binance' or 'coinbase'")
	fs.StringVar(&f.region, "region", paper.RegionUS, "trading region rules: 'us' (Binance.US spot, 1x, long-only), 'us-futures' (US regulated nano futures, 2x cap, long/short) or 'global'")
	fs.Float64Var(&f.makerFeeBps, "maker-fee", -1, "override maker fee in bps, negative for a rebate (default: region schedule)")
	fs.Float64Var(&f.takerFeeBps, "taker-fee", -1, "override taker fee in bps, negative for a rebate (default: region schedule)")
	fs.Float64Var(&f.orderLatencyMs, "order-latency-ms", 0, "override order placement latency in ms (default: region measurement)")
	fs.Float64Var(&f.monthlyTarget, "monthly-target", 0, "goal controller monthly return target in % (reporting only; never changes position size)")
	fs.Float64Var(&f.targetWinRate, "target-win-rate", 60.0, "goal controller target win rate in %")
	fs.BoolVar(&f.cloudParams, "cloud-params", false, "hot-reload optimal_params.json overrides (gamma, leverage, clip) from cloud/backtest tuning; explicit flags always win (default false)")
	fs.Float64Var(&f.maxHoldMin, "max-hold-minutes", 45, "time stop: exit a losing position held longer than this many minutes (0 disables)")
	return f
}

func validateDryRunFlags(f *dryRunFlags) error {
	finitePositive := func(name string, value float64) error {
		if math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 {
			return fmt.Errorf("--%s must be a finite value greater than zero", name)
		}
		return nil
	}
	if err := finitePositive("capital", f.capital); err != nil {
		return err
	}
	if f.durationH < 0 || math.IsNaN(f.durationH) || math.IsInf(f.durationH, 0) {
		return fmt.Errorf("--duration-hours must be a finite value greater than or equal to zero")
	}
	maxDurationHours := float64(math.MaxInt64) / float64(time.Hour)
	if f.durationH > maxDurationHours {
		return fmt.Errorf("--duration-hours is too large (maximum %g hours)", maxDurationHours)
	}
	if f.maxDD <= 0 || f.maxDD > 100 || math.IsNaN(f.maxDD) || math.IsInf(f.maxDD, 0) {
		return fmt.Errorf("--max-drawdown must be in the range (0, 100]")
	}
	if err := finitePositive("base-leverage", f.baseLev); err != nil {
		return err
	}
	if err := finitePositive("max-leverage", f.maxLev); err != nil {
		return err
	}
	if f.monthlyTarget < 0 || math.IsNaN(f.monthlyTarget) || math.IsInf(f.monthlyTarget, 0) {
		return fmt.Errorf("--monthly-target must be a finite value greater than or equal to zero")
	}
	if err := checkLeverageOrder(f, f.explicit()); err != nil {
		return err
	}
	for _, fee := range []struct {
		name  string
		value float64
	}{{"maker-fee", f.makerFeeBps}, {"taker-fee", f.takerFeeBps}} {
		if math.IsNaN(fee.value) || math.IsInf(fee.value, 0) || math.Abs(fee.value) > 1000 {
			return fmt.Errorf("--%s must be between -1000 and 1000 bps", fee.name)
		}
	}
	symbolCount := 0
	for _, rawSymbol := range strings.Split(f.symbols, ",") {
		if strings.TrimSpace(rawSymbol) == "" {
			return fmt.Errorf("--symbols contains an empty symbol")
		}
		symbolCount++
	}
	if symbolCount == 0 {
		return fmt.Errorf("--symbols must contain at least one symbol")
	}
	switch strings.ToLower(strings.TrimSpace(f.window)) {
	case "1d", "3d", "7d", "14d", "30d", "1w", "2w", "1m", "month":
	default:
		return fmt.Errorf("unknown --window %q (want 1d, 3d, 7d, 14d, 30d, 1w, 2w, 1m, or month)", f.window)
	}
	switch strings.ToLower(strings.TrimSpace(f.region)) {
	case paper.RegionUS, paper.RegionUSFutures, paper.RegionGlobal:
	default:
		return fmt.Errorf("unknown --region %q (want us, us-futures or global)", f.region)
	}
	return nil
}

// checkLeverageOrder rejects a ceiling below the base only when both were stated. A lone flag is never
// compared with the other one's default; applyLeverageOverrides clamps the base to the ceiling instead.
func checkLeverageOrder(f *dryRunFlags, setFlags map[string]bool) error {
	if setFlags["base-leverage"] && setFlags["max-leverage"] && f.maxLev < f.baseLev {
		return fmt.Errorf("--max-leverage must be greater than or equal to --base-leverage")
	}
	return nil
}

func applyLeverageOverrides(cfg *paper.DryRunConfig, region string, f *dryRunFlags, setFlags map[string]bool) {
	if cfg == nil || f == nil {
		return
	}
	if region == paper.RegionUS {
		if setFlags["base-leverage"] && f.baseLev > 1.0 {
			fmt.Fprintln(os.Stderr, "warning: --region us caps leverage at 1.0x; --base-leverage ignored")
		}
		if setFlags["max-leverage"] && f.maxLev > 1.0 {
			fmt.Fprintln(os.Stderr, "warning: --region us caps leverage at 1.0x; --max-leverage ignored")
		}
		if setFlags["spot-only"] && !f.spotOnly {
			fmt.Fprintln(os.Stderr, "warning: --region us forces --spot-only=true")
		}
		return
	}
	regionMax := cfg.MaxLeverage
	if region == paper.RegionUSFutures {
		regionMax = paper.USFuturesMaxLeverage // above the 2x profile cap only past checkQuarantine
	}
	if setFlags["max-leverage"] && f.maxLev > 0 {
		if region != paper.RegionGlobal && regionMax > 0 && f.maxLev > regionMax {
			fmt.Fprintf(os.Stderr, "warning: --max-leverage %.2f clamped to the %s limit %.2f\n", f.maxLev, region, regionMax)
			cfg.MaxLeverage = regionMax
		} else {
			cfg.MaxLeverage = f.maxLev
		}
	}
	if setFlags["base-leverage"] && f.baseLev > 0 {
		base := f.baseLev
		if cfg.MaxLeverage > 0 && base > cfg.MaxLeverage {
			fmt.Fprintf(os.Stderr, "warning: --base-leverage %.2f clamped to the maximum leverage %.2f\n", base, cfg.MaxLeverage)
			base = cfg.MaxLeverage
		}
		cfg.BaseLeverage = base
	}
	if cfg.BaseLeverage > cfg.MaxLeverage && cfg.MaxLeverage > 0 {
		cfg.BaseLeverage = cfg.MaxLeverage
	}
	if setFlags["spot-only"] && (region == paper.RegionGlobal || f.spotOnly) {
		cfg.SpotOnly = f.spotOnly
	}
}

// applyFeeOverrides applies explicit fee flags after the region profile. A stated maker fee replaces the
// zero-fee tier, which would otherwise hide it, unless --zero-fee-btc is stated as well. A negative fee is a
// rebate, so whether the flag was stated decides, not its sign.
func applyFeeOverrides(cfg *paper.DryRunConfig, f *dryRunFlags, setFlags map[string]bool) {
	if setFlags["maker-fee"] {
		cfg.MakerFeeBps = f.makerFeeBps
		cfg.ZeroFeeMaker = false
	}
	if setFlags["taker-fee"] {
		cfg.TakerFeeBps = f.takerFeeBps
	}
	if setFlags["zero-fee-btc"] {
		cfg.ZeroFeeMaker = f.zeroFeeMaker
	}
}

func runDryRun(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("dry-run", flag.ContinueOnError)
	f := addDryRunFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := validateDryRunFlags(f); err != nil {
		return err
	}
	setFlags := f.explicit()

	// Every background goroutine runs on this context so any return path, including a failed
	// dashboard start, can stop them before waiting.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var bgWG sync.WaitGroup

	dDir := f.dataDir
	if dDir == "" {
		dDir = defaultDataDir()
	}

	stateFile := filepath.Join(dDir, "paper", "dryrun_state.json")

	// If --report is requested, print Markdown EOD tear-sheet report and return
	if f.reportOnly {
		return printDailyReport(stateFile, dDir)
	}

	// If --watch or --live is requested, launch live updating Terminal UI (TUI)
	if f.watch || f.live {
		var monitorArgs []string
		if f.dataDir != "" {
			monitorArgs = append(monitorArgs, "--data", f.dataDir)
		}
		return runMonitor(ctx, monitorArgs)
	}

	// If --status is requested, print terminal report and return
	if f.statusOnly {
		return printDryRunStatus(stateFile, f.debug)
	}

	// Exclusive file lock on dataDir prevents concurrent processes from clobbering state and accidental shutdown liquidations
	lockFile := filepath.Join(dDir, "paper", ".dryrun.lock")
	_ = os.MkdirAll(filepath.Dir(lockFile), 0o755)
	fl, err := os.OpenFile(lockFile, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("failed to open lock file %s: %w", lockFile, err)
	}
	defer fl.Close()
	if err := syscall.Flock(int(fl.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("another instance of piquant dryrun is already active on %s (use 'piquant top' to monitor)", dDir)
	}
	defer func() {
		_ = syscall.Flock(int(fl.Fd()), syscall.LOCK_UN)
	}()
	_ = fl.Truncate(0)
	_, _ = fl.WriteString(fmt.Sprintf("%d\n", os.Getpid()))

	store, err := openStore(f.secretsDir)
	if err != nil {
		return err
	}
	instance, err := discovery.InstanceID(secretsDirOf(f.secretsDir))
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: no stable instance id, the dashboard cannot recognise this board across restarts: %v\n", err)
	}

	logDir := f.logDir
	if logDir == "" {
		logDir = defaultLogDir()
	}
	if lf, err := openLog(logDir, "dryrun.log"); err != nil {
		fmt.Fprintf(os.Stderr, "warning: logging to stderr only: %v\n", err)
	} else {
		defer closeLog(lf)
	}

	// Setup ring buffer & public Binance market stream ingestor
	ring := engine.NewSPSCRing(4096)

	symList := strings.Split(f.symbols, ",")
	for i := range symList {
		symList[i] = strings.TrimSpace(strings.ToUpper(symList[i]))
	}

	region := strings.ToLower(strings.TrimSpace(f.region))
	if region != paper.RegionUS && region != paper.RegionUSFutures && region != paper.RegionGlobal {
		return fmt.Errorf("unknown --region %q (want us, us-futures or global)", f.region)
	}
	if err := checkQuarantine(f, region); err != nil {
		return err
	}

	feed, err := resolveFeedVenue(f.feedVenue, region, f.wsURL)
	if err != nil {
		return err
	}
	coinbasePrimary := feed == "coinbase"
	var coinbaseProducts []string
	if f.enableCoinbase || coinbasePrimary {
		coinbaseProducts, err = coinbaseProductsForSymbols(symList)
		if err != nil && coinbasePrimary {
			return err
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: Coinbase lead-lag signal: %v\n", err)
		}
	}
	var ingestor *paper.MarketStreamIngestor
	feedEndpoint := paper.DefaultCoinbaseStreamConfig().Endpoint
	if f.coinbaseWS != "" {
		feedEndpoint = f.coinbaseWS
	}
	if !coinbasePrimary {
		streamCfg := paper.DefaultStreamConfig()
		streamCfg.Symbols = symList
		streamCfg.EnableFallback = f.enableFallback
		switch {
		case f.wsURL != "":
			streamCfg.Endpoint = f.wsURL
		case region == paper.RegionUS || region == paper.RegionUSFutures:
			streamCfg.Endpoint = paper.BuildBinanceUSStreamURL(symList)
		default:
			streamCfg.Endpoint = paper.BuildBinanceStreamURL(symList)
		}
		feedEndpoint = streamCfg.Endpoint
		ingestor = paper.NewMarketStreamIngestor(streamCfg, ring)
		ingestor.Start(ctx)
		defer ingestor.Stop()
	}
	fmt.Printf("[FEED] primary market feed: %s\n", feed)

	// Initialize dry run engine with selected window preset
	paperCfg := paper.DefaultDryRunConfig(dDir)
	paperCfg.InitialCapital = f.capital
	paperCfg.WindowPreset = f.window
	if f.durationH > 0 {
		paperCfg.TargetDuration = time.Duration(f.durationH * float64(time.Hour))
		paperCfg.TargetDurationExplicit = true
	} else {
		switch f.window {
		case "30d", "1m", "month":
			paperCfg.TargetDuration = 30 * 24 * time.Hour
		case "14d", "2w":
			paperCfg.TargetDuration = 14 * 24 * time.Hour
		case "7d", "1w":
			paperCfg.TargetDuration = 7 * 24 * time.Hour
		case "3d":
			paperCfg.TargetDuration = 3 * 24 * time.Hour
		case "1d":
			paperCfg.TargetDuration = 24 * time.Hour
		default:
			paperCfg.TargetDuration = 14 * 24 * time.Hour
		}
	}
	paperCfg.MaxDrawdownPct = f.maxDD
	paperCfg.ExpectancyBreakerMinTrades = f.expBreaker
	paperCfg.MFTEntriesOff = !f.mftEntries
	if coinbasePrimary {
		paperCfg.VPINBucketUSDK = paper.CoinbaseVPINBucketsUSDK // Binance.US-sized buckets read Coinbase flow as toxic
	}
	if f.baseLev > 0 {
		paperCfg.BaseLeverage = f.baseLev
	}
	if f.maxLev > 0 {
		paperCfg.MaxLeverage = f.maxLev
	}
	paperCfg.Symbols = symList
	if f.targetProfitBps > 0 {
		paperCfg.TargetProfitBps = f.targetProfitBps
	}
	if f.entryOffsetBps > 0 {
		paperCfg.EntryOffsetBps = f.entryOffsetBps
	}
	if f.stopLossBps > 0 {
		paperCfg.StopLossBps = f.stopLossBps
	}
	if f.monthlyGainCap > 0 {
		paperCfg.MonthlyGainCapPct = f.monthlyGainCap
	}
	if f.clipFraction > 0 {
		paperCfg.ClipFraction = f.clipFraction
	}
	paperCfg.SpotOnly = f.spotOnly
	paperCfg.TaxRatePct = f.taxRate
	paperCfg.ZeroFeeMaker = f.zeroFeeMaker
	paperCfg.CleanReset = f.cleanReset
	paperCfg.EnableTaker = f.enableTaker
	paperCfg.Debug = f.debug
	paperCfg.EnableAllModels = f.enableAllModels
	paperCfg.ExtendOnShutdown = f.extendOnShutdown
	paperCfg.FlattenOnShutdown = f.flattenOnShutdown
	paperCfg.EnableNewsPipeline = f.enableNews

	// Apply region profile first, then apply explicit CLI leverage/fee/runtime overrides cleanly.
	if err := paper.ApplyRegionProfile(&paperCfg, region); err != nil {
		return err
	}
	applyLeverageOverrides(&paperCfg, region, f, setFlags)
	applyFeeOverrides(&paperCfg, f, setFlags)
	paperCfg.PinBaseLeverage = setFlags["base-leverage"]
	paperCfg.PinMaxLeverage = setFlags["max-leverage"]
	paperCfg.PinClipFraction = setFlags["clip-fraction"]
	paperCfg.MaxHoldMinutes = f.maxHoldMin
	paperCfg.MonthlyTargetPct = f.monthlyTarget
	paperCfg.TargetWinRatePct = f.targetWinRate
	// Recalibration publishes through the hot-reload file, so it implies reading it unless refused explicitly.
	paperCfg.DisableCloudParams = !(f.cloudParams || (f.autoRecalibrate && !setFlags["cloud-params"]))
	if f.orderLatencyMs > 0 {
		paperCfg.OrderLatency = time.Duration(f.orderLatencyMs * float64(time.Millisecond))
	}

	paperCfg.AuditPath = paper.DefaultAuditPath()
	dryRunEngine, err := paper.NewDryRunEngine(paperCfg, ring, ingestor)
	if err != nil {
		return fmt.Errorf("failed to initialize dry run engine: %w", err)
	}
	if f.autoRecalibrate {
		dryRunEngine.SetAutonomousRecalibrator(backtest.RunAutonomousRecalibration)
	}

	// Live venue latency probe drives order timing and the HFT/MFT/LFT strategy regime
	latMon := paper.NewLatencyMonitor(feedEndpoint, 15*time.Second)
	latMon.Start(ctx)
	dryRunEngine.SetLatencyMonitor(latMon)
	ordMon := paper.NewLatencyMonitor(paper.OrderEntryEndpoint(region), 15*time.Second)
	ordMon.Start(ctx)
	defer func() { // cancel first: an early return would otherwise wait on live probes
		cancel()
		latMon.Wait()
		ordMon.Wait()
	}()
	dryRunEngine.SetOrderLatencyMonitor(ordMon)

	// Initialize optional Coinbase institutional USD lead-lag signal ingestor
	if len(coinbaseProducts) > 0 {
		cbCfg := paper.DefaultCoinbaseStreamConfig()
		if f.coinbaseWS != "" {
			cbCfg.Endpoint = f.coinbaseWS
		}
		cbCfg.Products = coinbaseProducts
		cbOracle := paper.NewCoinbaseSignalOracle(symList)
		// Exactly one producer feeds the SPSC ring: Coinbase when it is the primary feed, otherwise the
		// Binance ingestor (and Coinbase is only the cross-venue lead-lag oracle).
		var cbRing *engine.SPSCRing
		if coinbasePrimary {
			cbRing = ring
		}
		cbIngestor := paper.NewCoinbaseStreamIngestor(cbCfg, cbRing, cbOracle)
		if coinbasePrimary {
			cbIngestor.SetSymbolOrder(symList)
			dryRunEngine.SetMarketFeed(cbIngestor)
		}
		cbIngestor.Start(ctx)
		defer cbIngestor.Stop()

		dryRunEngine.SetCoinbaseOracle(cbOracle)
	}

	al := alert.New(*f.alertEnv, "pi")
	if g := startClockGuard(ctx, f.clock, filepath.Join(dDir, "paper", "clock_offsets.jsonl"), al); g != nil {
		dryRunEngine.SetClockGuard(g)
	}

	if f.trendGate {
		tdir := f.trendDir
		if tdir == "" {
			tdir = filepath.Join(dDir, "trend")
		}
		gate := paper.NewTrendGate(48 * time.Hour)
		dryRunEngine.SetTrendGate(gate)
		bgWG.Add(2)
		go func() {
			defer bgWG.Done()
			runTrendCore(ctx, tdir, gate)
		}()
		go func() {
			defer bgWG.Done()
			runEmergencyWatch(ctx, tdir, al)
		}()
		fmt.Printf("[TREND] daily SMA50 gate on; 2x/1x trend core ledger in %s; intraday %.0f%% emergency check every minute, sleeves capped at %.1fx\n",
			tdir, trend.EmergencyDD*100, trend.MaxSafeLev)
	}

	alertTrendDir := ""
	if f.trendGate {
		alertTrendDir = f.trendDir
		if alertTrendDir == "" {
			alertTrendDir = filepath.Join(dDir, "trend")
		}
	}
	setKillHook(al)
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		watchEngine(ctx, dryRunEngine, al, alertTrendDir)
	}()

	dryRunEngine.Start(ctx)
	defer dryRunEngine.Stop()
	defer func() {
		cancel()
		bgWG.Wait()
	}()

	// Start Announcer and Browser for zero-config peering
	var browser *discovery.Browser
	if !f.noDiscover {
		b := &discovery.Browser{Token: storeToken(store, secrets.PeerToken), SelfID: instance}
		if err := b.Listen(); err == nil {
			browser = b
			defer b.Close()
		}
	}
	port := parsePort(f.addr)
	if a := startAnnouncer(discovery.RoleEngine, port, storeToken(store, secrets.PeerToken), instance, f.app, browser); a != nil {
		defer a.Stop()
	}

	// Initialize local experiment manager so research engine endpoints work co-located
	_ = os.MkdirAll(dDir, 0o755)

	expCfg, err := config.Load("configs/production.yaml")
	if err != nil {
		expCfg, _ = config.Load("configs/dev.yaml")
	}
	if expCfg == nil {
		expCfg = fallbackExperimentConfig(symList, feed)
	}

	mgr, err := experiment.NewManager(dDir, expCfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: cannot initialize experiment manager: %v\n", err)
	}

	// Launch Dashboard Server exposing 2-week paper run, blotter and co-located engine
	srv, err := dashboard.New(dashboard.Options{
		Addr:        f.addr,
		Token:       storeToken(store, secrets.DashboardToken),
		PeerToken:   storeToken(store, secrets.PeerToken),
		Keys:        store,
		LogFiles:    logFiles(logDir),
		DataDirs:    dataDirs(f.dataDir),
		Role:        discovery.RoleEngine,
		App:         f.app,
		Discover:    browser,
		Instance:    instance,
		SessionTTL:  12 * time.Hour,
		ClusterMode: "pi5_only",
		Manager:     mgr,
		DryRun:      dryRunEngine,
		TrendDir:    f.trendDir,
		CarryDir:    f.carryDir,
		DTB3Path:    f.dtb3Path,
	})
	if err != nil {
		return err
	}

	st := dryRunEngine.State()
	targetHours := int(st.TargetEndTime.Sub(st.StartTime).Hours())
	if targetHours <= 0 {
		targetHours = st.TargetDays * 24
	}
	fmt.Printf("\n=======================================================\n")
	fmt.Printf(" [PIQUANT] %d-DAY AUTONOMOUS PAPER DRY RUN INITIATED\n", st.TargetDays)
	fmt.Printf("=======================================================\n")
	fmt.Printf(" Window Preset:   %s (%d Days / %dh)\n", st.WindowPreset, st.TargetDays, targetHours)
	fmt.Printf(" Initial Capital: $%.2f USDT\n", st.InitialCapital)
	fmt.Printf(" Active Universe: %s\n", strings.Join(symList, ", "))
	epHost, _, _ := strings.Cut(feedEndpoint, "?")
	fmt.Printf(" Region:          %s (feed %s, leverage %.1fx, maker %.2f / taker %.2f bps, latency %s)\n",
		strings.ToUpper(region), epHost, paperCfg.MaxLeverage,
		paperCfg.MakerFeeBps, paperCfg.TakerFeeBps, paperCfg.OrderLatency)
	fmt.Printf(" Max Drawdown Limit: %.2f%% (Circuit Breaker)\n", paperCfg.MaxDrawdownPct)
	fmt.Printf(" State Checkpoint: %s\n", paperCfg.StateFile)
	fmt.Printf(" Monitoring Dashboard: http://%s\n", listenHint(f.addr))
	fmt.Printf("=======================================================\n\n")

	return srv.ListenAndServe(ctx)
}

func printDryRunStatus(stateFile string, showDebug ...bool) error {
	isDebug := false
	if len(showDebug) > 0 {
		isDebug = showDebug[0]
	}
	_ = isDebug
	data, err := os.ReadFile(stateFile)
	if err != nil {
		if os.IsNotExist(err) {
			fmt.Printf("No active 2-week dry run checkpoint found at %s.\n", stateFile)
			fmt.Println("Run 'piquant dry-run' to start the 14-day autonomous paper money run.")
			return nil
		}
		return fmt.Errorf("failed to read state file: %w", err)
	}

	var st paper.DryRunState
	if err := json.Unmarshal(data, &st); err != nil {
		return fmt.Errorf("corrupted state file %s: %w", stateFile, err)
	}

	now := time.Now()
	rem := st.TargetEndTime.Sub(now)
	if rem < 0 {
		rem = 0
	}

	ds := st.DataSource
	if ds == "" {
		ds = "live"
	}
	if st.QuotingPaused {
		ds += " (QUOTING PAUSED)"
	}

	totDays := st.TargetDays
	if totDays <= 0 {
		totDays = 14
	}
	presetName := st.WindowPreset
	if presetName == "" {
		presetName = fmt.Sprintf("%dd", totDays)
	}

	fmt.Println("=======================================================")
	fmt.Printf(" PIQUANT %d-DAY (%s) AUTONOMOUS DRY RUN STATUS REPORT\n", totDays, strings.ToUpper(presetName))
	fmt.Println("=======================================================")
	fmt.Printf(" Status:          %s\n", pick(!st.CircuitHalted, "ACTIVE (OK)", "CIRCUIT BREAKER HALTED"))
	fmt.Printf(" Window Preset:   %s (%d days)\n", presetName, totDays)
	if st.SpotOnly {
		fmt.Printf(" Trading Mode:    SPOT-ONLY (Cash Account - No Margin / No Naked Shorting)\n")
	}
	fmt.Printf(" Data Source:     %s\n", ds)
	fmt.Printf(" Feed Down Time:  %.1fs\n", st.FeedDownSeconds)
	fmt.Printf(" Progress:        Day %d of %d (%.1f hours remaining)\n", st.DaysElapsed, totDays, rem.Hours())
	fmt.Printf(" Start Time:      %s\n", st.StartTime.Format(time.RFC3339))
	fmt.Printf(" Target End:      %s\n", st.TargetEndTime.Format(time.RFC3339))
	fmt.Printf(" Initial Capital: $%.2f USDT\n", st.InitialCapital)
	fmt.Printf(" Current Equity:  $%.2f USDT (%+.2f%%)\n", st.Equity, st.TotalReturnPct)
	if st.TaxRatePct > 0 {
		fmt.Printf(" Tax Reserve:     $%.2f USDT (%.1f%% estimated US/CA tax liability)\n", st.EstimatedTaxUSDT, st.TaxRatePct)
		fmt.Printf(" Post-Tax Equity: $%.2f USDT (Net Return: %+.2f%%)\n", st.AfterTaxEquity, st.AfterTaxReturnPct)
	}
	fmt.Printf(" Cash:            $%.2f USDT\n", st.Cash)
	fmt.Printf(" Realized PnL:    $%.2f USDT\n", st.RealizedPnL)
	fmt.Printf(" Unrealized PnL:  $%.2f USDT\n", st.UnrealizedPnL)
	fmt.Printf(" Peak Equity:     $%.2f USDT\n", st.PeakEquity)
	fmt.Printf(" Max Drawdown:    %.2f%%\n", st.MaxDrawdownPct)
	fmt.Printf(" Total Trades:    %d (Win Rate: %.1f%%)\n", st.TotalTrades, st.WinRate)

	if st.ShutdownCount > 0 {
		fmt.Printf(" Shutdown Recovery: %d resumes (%.1fh compensated downtime)\n", st.ShutdownCount, st.OfflineDowntimeSeconds/3600.0)
		if !st.LastResumeTime.IsZero() {
			fmt.Printf(" Last Resumed:    %s\n", st.LastResumeTime.Format(time.RFC3339))
		}
	}

	if st.CircuitHalted {
		fmt.Printf(" Circuit Halt:    %s\n", st.CircuitHaltReason)
	}
	if g := st.Goal; g.MonthlyTargetPct > 0 {
		fmt.Println("-------------------------------------------------------")
		fmt.Printf(" Goal Controller: %s\n", g.Status)
		fmt.Printf("   Target %.1f%%/mo | Return %+.2f%% vs pace %+.2f%% (gap %+.2f%%) | Projected %+.1f%%/mo\n",
			g.MonthlyTargetPct, g.ReturnPct, g.ExpectedByNowPct, g.PaceGapPct, g.ProjectedMonthlyPct)
		fmt.Printf("   Rolling: %d trades | win %.1f%% (target %.0f%%) | expectancy %+.2f bps\n",
			g.RollingTrades, g.RollingWinRatePct, g.TargetWinRatePct, g.RollingExpectancyBps)
		fmt.Printf("   Adjusters: leverage x%.2f | conviction %+.2f | %d adjustments\n",
			g.LeverageMultiplier, g.ConvictionAdjust, g.Adjustments)
		if g.BenchmarkStartPrice > 0 {
			fmt.Printf("   vs %s buy&hold: %+.2f%% (excess %+.2f%%)\n", g.BenchmarkSymbol, g.BenchmarkReturnPct, g.ExcessReturnPct)
		}
	}
	if l := st.Latency; l.Samples > 0 || l.EffectiveMs > 0 {
		fmt.Printf(" Latency:         feed %s p90 %.1fms | orders %s p90 %.1fms -> reaction %.1fms | regime %s\n",
			l.Host, l.P90Ms, l.OrderHost, l.OrderP90Ms, l.EffectiveMs, l.Mode)
	}

	if len(st.MFTDiagnostics) > 0 {
		fmt.Println("-------------------------------------------------------")
		fmt.Println(" Medium-Frequency Trading (MFT) Decision Matrix:")
		for sym, diag := range st.MFTDiagnostics {
			fmt.Printf("   [%s] Mid: $%.2f | Kalman: $%.2f (Vel: %+.2f bps/s) | Mode: %s\n",
				sym, diag.MidPrice, diag.KalmanPrice, diag.KalmanVelocityBpsPerSec, diag.QuotingMode)
			fmt.Printf("     Horizon Returns: 30s=%+.1fbps 5m=%+.1fbps 15m=%+.1fbps 1h=%+.1fbps | TrendScore: %+.2f\n",
				diag.Ret30sBps, diag.Ret5mBps, diag.Ret15mBps, diag.Ret1hBps, diag.TrendScore)
			fmt.Printf("     Strategy Blend:  Passive=%+.2f OBI=%+.2f Carry=%+.2f Trend=%+.2f -> Alpha: %+.2f\n",
				diag.PassiveScore, diag.OBIMomentumScore, diag.FundingCarryScore, diag.TrendScore, diag.BlendedAlpha)
			fmt.Printf("     Dominant Horizon: %s | Conviction: %.1f%%\n",
				diag.DominantHorizon, diag.DirectionalConviction*100.0)
			fmt.Printf("     Target Inventory: %+.4f (Current: %+.4f, Dev: %+.4f)\n",
				diag.TargetInventory, diag.CurrentInventory, diag.InvDeviation)
			if diag.TrailingStopPrice > 0 {
				fmt.Printf("     Trailing Ratchet: Stop=$%.2f Peak=$%.2f (Dist: %.1f bps)\n",
					diag.TrailingStopPrice, diag.PeakPositionPrice, diag.ActiveStopDistanceBps)
			}
			riskStatus := "PASS"
			if !diag.PreTradeRiskPassed {
				riskStatus = "FAIL (GATED)"
			}
			fmt.Printf("     Microstructure:  VPIN=%.2f Hawkes=%.2f CarryAPR=%.1f%% RiskCheck=%s\n",
				diag.VPIN, diag.HawkesRatio, diag.FundingAPR*100.0, riskStatus)
		}
	}

	fmt.Println("-------------------------------------------------------")
	fmt.Println(" Open Inventory Positions:")
	for sym, pos := range st.Positions {
		stopInfo := ""
		if pos.TrailingStop > 0 {
			stopInfo = fmt.Sprintf(" Stop=$%.2f Peak=$%.2f", pos.TrailingStop, pos.PeakPrice)
		}
		holdInfo := ""
		if pos.HoldingSec > 0 {
			holdInfo = fmt.Sprintf(" Hold=%.0fs", pos.HoldingSec)
		}
		fmt.Printf("   %s: Size=%.4f Entry=$%.2f Mark=$%.2f UnrealizedPnL=$%.2f Trades=%d%s%s\n",
			sym, pos.Size, pos.AvgEntryPrice, pos.MarkPrice, pos.UnrealizedPnL, pos.TotalTrades, stopInfo, holdInfo)
	}
	fmt.Println("=======================================================")
	return nil
}

func printDailyReport(stateFile, dDir string) error {
	var st paper.DryRunState
	if data, err := os.ReadFile(stateFile); err == nil && len(data) > 0 {
		_ = json.Unmarshal(data, &st)
	} else {
		// Provide default initialized institutional baseline if no state file exists yet
		st = paper.DryRunState{
			StartTime:      time.Now().Add(-24 * time.Hour),
			TargetEndTime:  time.Now().Add(13 * 24 * time.Hour),
			InitialCapital: 100000.00,
			Cash:           100000.00,
			Equity:         100000.00,
			PeakEquity:     100000.00,
			DaysElapsed:    1,
			HoursRemaining: 312.0,
			DataSource:     "live",
		}
	}

	gen := paper.NewDailyReportGenerator()
	now := time.Now()
	report := gen.GenerateReport(st, now)

	// Save to reports dir if possible
	reportsDir := filepath.Join(dDir, "paper", "reports")
	_ = gen.SaveReport(st, reportsDir, now)

	fmt.Print(report)
	return nil
}

// coinbaseProductsForSymbols maps every symbol to its Coinbase USD product, without duplicates. Symbols that
// have none are named in the error; the products returned with it cover the rest.
func coinbaseProductsForSymbols(symList []string) ([]string, error) {
	prods := make([]string, 0, len(symList))
	seen := make(map[string]bool, len(symList))
	var bad []string
	for _, s := range symList {
		prod := coinbaseProductForSymbol(s)
		if prod == "" {
			bad = append(bad, s)
			continue
		}
		if !seen[prod] {
			seen[prod] = true
			prods = append(prods, prod)
		}
	}
	if len(bad) > 0 {
		return prods, fmt.Errorf("no Coinbase USD product for %s (want a USD, USDT or USDC quote)", strings.Join(bad, ", "))
	}
	return prods, nil
}

// coinbaseProductForSymbol returns the Coinbase USD product for a symbol, or "" when the symbol is not quoted
// in dollars. A bare base such as AVAX is taken as AVAX-USD.
func coinbaseProductForSymbol(sym string) string {
	s := strings.ToUpper(strings.TrimSpace(sym))
	if s == "" {
		return ""
	}
	if base, quote, ok := strings.Cut(s, "-"); ok {
		if base == "" || (quote != "USD" && quote != "USDT" && quote != "USDC") {
			return ""
		}
		return base + "-USD"
	}
	for _, quote := range []string{"USDT", "USDC", "USD"} {
		if strings.HasSuffix(s, quote) && len(s) > len(quote) {
			return strings.TrimSuffix(s, quote) + "-USD"
		}
	}
	for _, quote := range []string{"BTC", "ETH", "BNB", "EUR", "GBP"} {
		if strings.HasSuffix(s, quote) && len(s) >= len(quote)+3 {
			return "" // a cross pair such as ETHBTC
		}
	}
	return s + "-USD"
}

func fallbackExperimentConfig(symList []string, feed string) *config.Config {
	venue := "binance"
	if strings.EqualFold(strings.TrimSpace(feed), "coinbase") {
		venue = "coinbase"
	}
	cfg := &config.Config{
		Symbols: make([]config.Symbol, 0, len(symList)),
		Targets: make(map[string][]string, len(symList)),
	}
	for _, raw := range symList {
		s := strings.ToUpper(strings.TrimSpace(raw))
		if s == "" {
			continue
		}
		base := s
		if b, _, ok := strings.Cut(s, "-"); ok && b != "" {
			base = b
		} else {
			for _, quote := range []string{"USDT", "USDC", "USD"} {
				if strings.HasSuffix(s, quote) && len(s) > len(quote) {
					base = strings.TrimSuffix(s, quote)
					break
				}
			}
		}
		venueSym := s
		if venue == "coinbase" {
			venueSym = base + "-USD"
		}
		cfg.Symbols = append(cfg.Symbols, config.Symbol{
			Name:     base,
			VenueSym: venueSym,
			Venue:    venue,
		})
		cfg.Targets[base] = append(cfg.Targets[base], venue+":"+venueSym)
	}
	return cfg
}

// resolveFeedVenue picks the primary market feed. US futures execute on Coinbase Derivatives, so 'auto'
// uses Coinbase spot (same venue family, deep USD flow) instead of Binance.US (<1% of US volume).
func resolveFeedVenue(flag, region, wsURL string) (string, error) {
	switch v := strings.ToLower(strings.TrimSpace(flag)); v {
	case "binance", "coinbase":
		return v, nil
	case "", "auto":
		if region == paper.RegionUSFutures && wsURL == "" {
			return "coinbase", nil
		}
		return "binance", nil
	default:
		return "", fmt.Errorf("unknown --feed-venue %q (want auto, binance or coinbase)", flag)
	}
}

// checkQuarantine refuses quarantined code paths unless --allow-quarantined is set (owner spec 2026-11-11:
// market making, Bybit and the global region stay behind an off switch; their tests are kept).
func checkQuarantine(f *dryRunFlags, region string) error {
	if f.allowQuarantined {
		return nil
	}
	switch {
	case f.mftEntries:
		return fmt.Errorf("--mft-entries is quarantined (market making failed PREREG8-10); add --allow-quarantined for research")
	case f.autoRecalibrate:
		return fmt.Errorf("--auto-recalibrate is quarantined (unregistered parameter search); add --allow-quarantined for research")
	case region != paper.RegionUS && math.Max(f.baseLev, f.maxLev) > paper.MaxUnquarantinedLeverage: // region us is locked to 1x
		return fmt.Errorf("leverage above %.1fx is quarantined (requested base %.2fx, max %.2fx); add --allow-quarantined for research",
			paper.MaxUnquarantinedLeverage, f.baseLev, f.maxLev)
	case region == paper.RegionGlobal:
		return fmt.Errorf("--region global is quarantined (not a US venue); add --allow-quarantined for research")
	}
	return nil
}
