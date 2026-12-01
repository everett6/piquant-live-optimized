// Command piquant is the entry point for the PiQuant research system.
//
// Subcommands:
//
//	setup      guided first-run configuration (role detection, tokens, peering)
//	doctor     read-only diagnostics for the current board
//	dashboard  the read-only control panel served by the Pi 3B
//	agent      the status endpoint the research engine exposes to the panel
//	secrets    manage the local credential store
//	version    print build information
//
// The application supports live spot execution (`execute`), Schwab preview
// (`schwab`), and live exchange feeds. It can run autonomously with live
// public market data, execute spot orders on connected venues, and provide
// Charles Schwab read-only ETF rebalance previews.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"syscall"
	"time"
)

var (
	version = "0.2.0-dev"
	commit  = "unknown"
	builtAt = "unknown"
)

// Build-time information. Override with -ldflags "-X main.version=... -X main.commit=...".
func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := runCommand(ctx, cmd, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(2)
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runCommand(ctx context.Context, cmd string, args []string) error {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("piquant %s: panic: %v\n%s", cmd, r, debug.Stack())
			fmt.Fprintf(os.Stderr, "piquant %s: panic: %v\n%s\n", cmd, r, debug.Stack())
			os.Exit(1)
		}
	}()
	var err error

	switch cmd {
	case "setup":
		err = runSetup(ctx, args)
	case "doctor":
		err = runDoctor(ctx, args)
	case "dashboard":
		err = runDashboard(ctx, args)
	case "agent":
		err = runAgent(ctx, args)
	case "top", "monitor", "tui":
		err = runMonitor(ctx, args)
	case "dry-run", "dryrun":
		err = runDryRun(ctx, args)
	case "backtest-history", "backtest":
		err = runBacktestHistory(ctx, args)
	case "backtest-ticks", "ticks":
		err = runBacktestTicks(ctx, args)
	case "bench", "stress":
		err = runBench(ctx, args)
	case "secrets":
		err = runSecrets(args)
	case "tax":
		err = runTax(ctx, args)
	case "import-ticks":
		err = runImportTicks(args)
	case "carry":
		err = runCarry(args)
	case "alert-test":
		err = runAlertTest(args)
	case "unlock":
		err = runUnlock(args)
	case "collect":
		err = runCollect(ctx, args)
	case "backfill-gaps":
		err = runBackfillGaps(ctx, args)
	case "extract":
		err = runExtract(ctx, args)
	case "trend":
		err = runTrend(args)
	case "news":
		err = runNews(ctx, args)
	case "ping":
		err = runPing(ctx, args)
	case "schwab":
		err = runSchwab(ctx, args)
	case "execute":
		err = runExecute(ctx, args)
	case "version", "-v", "--version":
		printVersion()
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "piquant: unknown command %q\n\n", cmd)
		usage()
		return flag.ErrHelp
	}
	return err
}

func closeLog(f *os.File) {
	if f == nil {
		return
	}
	log.SetOutput(os.Stderr) // a late log line must not go to a closed file
	_ = f.Sync()
	_ = f.Close()
}

func usage() {
	fmt.Fprint(os.Stderr, `piquant - offline quantitative research system

  piquant setup       guided first-run configuration
  piquant doctor      check this board and its network peer
  piquant dashboard   serve the read-only control panel (Raspberry Pi 3B)
  piquant agent       expose engine status to the panel (Raspberry Pi 5)
  piquant top         live updating Bloomberg/HFT Terminal UI (aliases: monitor, tui)
  piquant dry-run          launch 14-day autonomous paper money dry run with live public feeds
  piquant backtest-history run 10–15+ year historical multi-regime simulation starting at $1,000
  piquant backtest-ticks   run 2-year microsecond monthly tick-by-tick market-making simulation
  piquant bench            run Pi 5 architecture stress test and micro-latency benchmark
  piquant secrets     manage the local credential store
  piquant tax         crypto capital gains, IRS Form 8949 CSV export & CA tax reserve
  piquant unlock      clear a kill-switch lock (engine stopped first)
  piquant import-ticks  download real Binance aggTrades months into .pqbin (--symbol --from --to)
  piquant carry       PREREG19 funding-carry paper ledger (monthly; --once to advance)
  piquant alert-test  send a test email using ~/.config/piquant/alert.env
  piquant collect     record live prices + news and backfill history (dev PC)
  piquant backfill-gaps  fetch trades missing from ticks/ (id gaps) into ticks_backfill/ (--dir --from --to --dry-run)
  piquant trend       PREREG6 forward paper test of the SMA50 trend filter (--once, --report)
  piquant extract     score stored headlines with a local LLM (Ollama)
  piquant news        macro & micro news intelligence oracle with exploit defense
  piquant ping        measure venue TCP/HTTP ping and compute latency-safe execution plan
  piquant schwab      Charles Schwab v1 OAuth2 + read-only ETF rebalance preview (IBIT/ETHA/SGOV)
  piquant execute     safe live-ready spot execution router (dry-run default; live requires dual arm)
  piquant version     print build information

Run "piquant <command> -h" for the options of one command.
`)
}

func printVersion() {
	fmt.Printf("piquant %s\ncommit %s\nbuilt %s (%s/%s, %s)\n",
		version, commit, builtAt, runtime.GOOS, runtime.GOARCH, runtime.Version())
}

// defaultDataDir is where captures and results live for this user.
func defaultDataDir() string {
	if d := os.Getenv("PIQUANT_DATA_DIR"); d != "" {
		return d
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, "piquant-data")
	}
	return "data"
}

// defaultTrendDir is where the forward trend ledger lives, preferring <data>/trend
// and falling back to ~/piquant-trend only when legacy state exists there while <data>/trend does not.
func defaultTrendDir() string {
	cand := filepath.Join(defaultDataDir(), "trend")
	if _, err := os.Stat(filepath.Join(cand, "trend_state.json")); err == nil {
		return cand
	}
	if home, err := os.UserHomeDir(); err == nil {
		legacy := filepath.Join(home, "piquant-trend")
		if _, err := os.Stat(filepath.Join(legacy, "trend_state.json")); err == nil {
			return legacy
		}
	}
	return cand
}

// defaultLogDir is where the services write their logs.
func defaultLogDir() string {
	if d := os.Getenv("PIQUANT_LOG_DIR"); d != "" {
		return d
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".local", "state", "piquant", "logs")
	}
	return "logs"
}

// openLog points the standard logger at stderr and a file, so the journal keeps
// every line even when the file is unreadable or full.
func openLog(dir, name string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("cannot create the log directory %s: %w", dir, err)
	}
	p := filepath.Join(dir, name)
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, fmt.Errorf("cannot open %s: %w", p, err)
	}
	log.SetOutput(io.MultiWriter(os.Stderr, f))
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	return f, nil
}

// waitForShutdown blocks until ctx is cancelled.
func waitForShutdown(ctx context.Context) {
	<-ctx.Done()
	time.Sleep(50 * time.Millisecond) // let in-flight writes finish
}
