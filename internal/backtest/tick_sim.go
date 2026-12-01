package backtest

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"piquant-live/internal/engine"
	"piquant-live/internal/event"
	"piquant-live/internal/macro"
	"piquant-live/internal/models/common"
	"piquant-live/internal/orderbook"
	"piquant-live/internal/paper"
)

// TickSimConfig holds operational parameters for high-resolution tick-by-tick simulation.
type TickSimConfig struct {
	Symbol                  string  `json:"symbol"`
	InitialCapital          float64 `json:"initial_capital"`
	Months                  int     `json:"months"`
	MakerFeeBps             float64 `json:"maker_fee_bps"`              // Negative = rebate (default 2.0, retail)
	TakerFeeBps             float64 `json:"taker_fee_bps"`              // Taker fee on stop-outs and flattens (default 5.0)
	SimulatedLatencyMs      float64 `json:"simulated_latency_ms"`       // Simulated tick-to-quote response latency (ms)
	CancelLatencyMs         float64 `json:"cancel_latency_ms"`          // In-flight cancel propagation delay (ms, default 5.0)
	AvgL1DepthBase          float64 `json:"avg_l1_depth_base"`          // Realistic top-of-book L1 depth ahead in base asset (default 1.5 BTC, 25.0 ETH)
	BaseSpreadBps           float64 `json:"base_spread_bps"`            // Base half-spread (bps)
	MinHalfSpreadBps        float64 `json:"min_half_spread_bps"`        // Minimum half-spread floor (bps, default 0.25)
	TargetProfitBps         float64 `json:"target_profit_bps"`          // Dynamic profit ratchet starting net margin (bps, default 12.5)
	StopLossBps             float64 `json:"stop_loss_bps"`              // Structural invalidation stop loss in bps (default 60.0)
	Gamma                   float64 `json:"gamma"`                      // GLFT inventory risk aversion parameter (default 0.001)
	ClipFraction            float64 `json:"clip_fraction"`              // Order clip fraction of active margin (default 0.35)
	BaseLeverage            float64 `json:"base_leverage"`              // Base leverage multiplier (default 1.00)
	MaxLeverage             float64 `json:"max_leverage"`               // Maximum dynamic leverage cap (default 2.00)
	KellyFraction           float64 `json:"kelly_fraction"`             // Fractional Kelly scaling (e.g. 0.35)
	WarningDrawdownPct      float64 `json:"warning_drawdown_pct"`       // Circuit breaker warning threshold (2.0%)
	TrippedDrawdownPct      float64 `json:"tripped_drawdown_pct"`       // Circuit breaker tripped threshold (3.5%)
	PortfolioMaxDrawdownPct float64 `json:"portfolio_max_drawdown_pct"` // Multi-day peak-to-trough drawdown cap in % (0 = disabled)
	EnableMacroShield       bool    `json:"enable_macro_shield"`        // Simulate Macro Guardian events (CPI, FOMC, NFP)
	SpotOnly                bool    `json:"spot_only"`                  // Spot-only cash mode: prevent shorting below 0 inventory
	DataDir                 string  `json:"data_dir"`                   // Directory for macro cache and persistent logs
}

// DefaultTickSimConfig returns institutional standard parameters for BTCUSDT tick backtesting.
func DefaultTickSimConfig() TickSimConfig {
	return TickSimConfig{
		Symbol:                  "BTCUSDT",
		InitialCapital:          1000.00,
		Months:                  24,
		MakerFeeBps:             2.00, // retail maker fee (a rebate needs a VIP tier)
		TakerFeeBps:             5.00, // retail taker fee
		SimulatedLatencyMs:      10.0, // 10ms local tick-to-quote engine delay
		CancelLatencyMs:         5.0,  // 5ms in-flight cancel propagation delay
		AvgL1DepthBase:          1.5,  // 1.5 BTC average top-of-book depth ahead
		BaseSpreadBps:           1.25, // 1.25 bps base spread
		MinHalfSpreadBps:        0.25, // 0.25 bps half-spread floor
		TargetProfitBps:         12.5, // 12.5 bps target profit ratchet starting margin
		StopLossBps:             60.0, // 60 bps structural stop-loss
		Gamma:                   1e-3, // GLFT inventory risk aversion
		ClipFraction:            0.35, // 35% clip fraction per quote leg
		BaseLeverage:            1.00,
		MaxLeverage:             paper.MaxUnquarantinedLeverage,
		KellyFraction:           0.35, // Conservative 35% fractional Kelly
		WarningDrawdownPct:      2.00,
		TrippedDrawdownPct:      3.50,
		PortfolioMaxDrawdownPct: 20.0,
		EnableMacroShield:       true,
		SpotOnly:                false,
		DataDir:                 "./data",
	}
}

// MonthlyTickMetric summarizes performance for one calendar month of high-resolution trade ticks.
type MonthlyTickMetric struct {
	Month               string  `json:"month"`
	StartEquity         float64 `json:"start_equity"`
	EndEquity           float64 `json:"end_equity"`
	NetReturnPct        float64 `json:"net_return_pct"`
	DollarProfit        float64 `json:"dollar_profit"`
	MaxDrawdownPct      float64 `json:"max_drawdown_pct"`
	SharpeRatio         float64 `json:"sharpe_ratio"`
	TotalTicks          int64   `json:"total_ticks"`
	TotalQuotesPlaced   int64   `json:"total_quotes_placed"`
	TotalFills          int64   `json:"total_fills"`
	ClosingFills        int64   `json:"closing_fills"`
	FillRatePct         float64 `json:"fill_rate_pct"`
	WinRatePct          float64 `json:"win_rate_pct"`
	MakerRebatesEarned  float64 `json:"maker_rebates_earned_usd"`
	TakerFeesPaid       float64 `json:"taker_fees_paid_usd"`
	NetFeesCapturedUSD  float64 `json:"net_fees_captured_usd"`
	MeanSpreadCapture   float64 `json:"mean_spread_capture_bps"`
	MeanVPIN            float64 `json:"mean_vpin"`
	HawkesCascades      int     `json:"hawkes_cascades_detected"`
	MeanLeverage        float64 `json:"mean_leverage"`
	CircuitBreakerTrips int     `json:"circuit_breaker_trips"`
}

// TickSimResult stores the complete institutional backtest results for high-resolution tick replay.
type TickSimResult struct {
	Symbol                string              `json:"symbol"`
	Timeframe             string              `json:"timeframe"`
	InitialCapital        float64             `json:"initial_capital"`
	FinalEquity           float64             `json:"final_equity"`
	TotalNetProfit        float64             `json:"total_net_profit"`
	TotalReturnPct        float64             `json:"total_return_pct"`
	CAGR                  float64             `json:"cagr_pct"`
	MaxDrawdownPct        float64             `json:"max_drawdown_pct"`
	SharpeRatio           float64             `json:"sharpe_ratio"`
	SortinoRatio          float64             `json:"sortino_ratio"`
	CalmarRatio           float64             `json:"calmar_ratio"`
	WinRatePct            float64             `json:"win_rate_pct"`
	FillRatePct           float64             `json:"fill_rate_pct"`
	TotalTicksProcessed   int64               `json:"total_ticks_processed"`
	TotalQuotesPlaced     int64               `json:"total_quotes_placed"`
	TotalFills            int64               `json:"total_fills"`
	ClosingFills          int64               `json:"closing_fills"` // fills and taker exits that reduced a position
	WinningCloses         int64               `json:"winning_closes"`
	MakerRebatesEarnedUSD float64             `json:"maker_rebates_earned_usd"`
	TakerFeesPaidUSD      float64             `json:"taker_fees_paid_usd"`
	NetFeesCapturedUSD    float64             `json:"net_fees_captured_usd"`
	TCASpreadCaptureBps   float64             `json:"tca_spread_capture_bps"`
	TCAMarkout1sBps       float64             `json:"tca_markout_1s_bps"`
	TCAMarkout5sBps       float64             `json:"tca_markout_5s_bps"`
	TCAMarkout10sBps      float64             `json:"tca_markout_10s_bps"`
	AdverseSelectionBps   float64             `json:"adverse_selection_bps"`
	CircuitBreakerTrips   int                 `json:"circuit_breaker_trips"`
	HawkesCascadeEvents   int                 `json:"hawkes_cascade_events"`
	AvgDynamicLeverage    float64             `json:"avg_dynamic_leverage"`
	MacroEventsEvaded     int                 `json:"macro_events_evaded"`
	MonthlyBreakdown      []MonthlyTickMetric `json:"monthly_breakdown"`
	CrashDefenseAudit     []string            `json:"crash_defense_audit"`
}

// TickSimulator drives the microsecond tick backtesting pipeline.
type TickSimulator struct {
	cfg TickSimConfig

	// Reusable quantitative components (0 allocs on hot loop)
	arena          *engine.EventArena
	spscRing       *engine.SPSCRing
	book           *orderbook.Book
	hawkes         *common.OnlineHawkesEstimator
	vpin           *common.VPINCalculator
	kyles          *common.KylesLambdaEstimator
	glft           *common.GLFTMarketMaker
	funding        *common.FundingCarryTracker
	tca            *paper.TCAMarkoutTracker
	queueModel     common.QueueReactiveModel
	circuitBreaker *paper.CircuitBreaker
	macroGuardian  *macro.MacroGuardian

	// Live portfolio state
	currentEquity     float64
	cashUSD           float64
	inventoryBase     float64
	avgEntryPrice     float64
	peakEquity        float64
	maxDrawdownPct    float64 // whole run, for reports
	periodMaxDDPct    float64 // since the last capital reset, for the portfolio halt
	macroEventsEvaded int

	// Resting quote state
	hasBidQuote   bool
	hasAskQuote   bool
	bidPrice      float64
	askPrice      float64
	bidSize       float64 // remaining after partial fills
	askSize       float64
	bidOrigSize   float64 // as placed
	askOrigSize   float64
	bidQueueAhead float64
	askQueueAhead float64
	bidQuoteTime  int64
	askQuoteTime  int64

	// In-flight stale quote awaiting cancel confirmation at matching engine (cancel race adverse selection)
	staleBidPrice    float64
	staleBidSize     float64
	staleBidQueue    float64
	staleBidCancelAt int64

	staleAskPrice    float64
	staleAskSize     float64
	staleAskQueue    float64
	staleAskCancelAt int64

	// Realized volatility variance tracker & position hold duration
	lastMidPrice float64 // last trade price
	preTradeMid  float64 // estimated mid before the trade being processed (0 = unknown)
	mid          float64 // estimated mid after the last trade
	halfSpread   float64 // smoothed half spread, from price changes between opposite-side trades
	lastWasSell  bool
	volVarBps    float64
	entryTimeNs  int64

	// Directional post-stop cooldown timers
	bidCooldownUntil int64
	askCooldownUntil int64

	// Running accumulators
	totalTicksProcessed int64
	totalQuotesPlaced   int64
	totalFillsCount     int64
	closingFillsCount   int64   // fills and taker exits that reduced a position
	winningFillsCount   int64   // of those, the ones with a net profit after entry and exit fees
	openFeesUSD         float64 // fees paid (rebates negative) on the open inventory
	makerRebatesUSD     float64
	takerFeesUSD        float64
	hawkesCascadesSeen  int
	circuitBreakerTrips int
	prevCBState         paper.RiskState
	portfolioHalted     bool
	sumDynamicLeverage  float64
	leverageSamples     int64
	sumVPIN             float64

	// Month checkpoint offsets for delta calculation
	lastMonthFills   int64
	lastMonthQuotes  int64
	lastMonthWins    int64
	lastMonthRebates float64
	lastMonthTaker   float64
	lastMonthTicks   int64
	lastMonthCBTrips int
	lastMonthCloses  int64
	lastMonthHawkes  int
	lastMonthDays    int // index into dailyReturns
	lastMonthLevSum  float64
	lastMonthLevN    int64
	lastMonthVPINSum float64
	lastMonthTCASum  float64
	lastMonthTCAN    int64
	monthPeakEquity  float64
	monthMaxDDPct    float64

	// Daily returns for Sharpe/Sortino
	dailyReturns []float64
	lastDayMs    int64
	dayStartEq   float64
	dayOpen      bool // ticks seen since the last recorded daily return

	// Capital reset tracking (for monthly / yearly reset backtests)
	cbCfg               paper.CircuitBreakerConfig
	resetAccumProfitUSD float64
	hasCapitalResets    bool
}

// NewTickSimulator creates and pre-allocates an institutional tick simulator.
func NewTickSimulator(cfg TickSimConfig) *TickSimulator {
	if cfg.InitialCapital <= 0 {
		cfg.InitialCapital = 1000.00
	}
	if cfg.BaseSpreadBps <= 0 {
		cfg.BaseSpreadBps = 1.25
	}
	if cfg.MinHalfSpreadBps <= 0 {
		cfg.MinHalfSpreadBps = 0.25
	}
	if cfg.CancelLatencyMs <= 0 {
		cfg.CancelLatencyMs = 5.0
	}
	if cfg.TargetProfitBps <= 0 {
		cfg.TargetProfitBps = 12.5
	}
	if cfg.Gamma <= 0 {
		cfg.Gamma = 1e-3
	}
	if cfg.ClipFraction <= 0 {
		cfg.ClipFraction = 0.35
	}
	if cfg.BaseLeverage <= 0 {
		cfg.BaseLeverage = 1.00
	}
	if cfg.MaxLeverage <= 0 {
		cfg.MaxLeverage = paper.MaxUnquarantinedLeverage
	}
	if cfg.KellyFraction <= 0 {
		cfg.KellyFraction = 0.35
	}
	if cfg.WarningDrawdownPct <= 0 {
		cfg.WarningDrawdownPct = 2.00
	}
	if cfg.TrippedDrawdownPct <= 0 {
		cfg.TrippedDrawdownPct = 3.50
	}

	cbCfg := paper.CircuitBreakerConfig{
		WarningDrawdownPct:       cfg.WarningDrawdownPct,
		TrippedDrawdownPct:       cfg.TrippedDrawdownPct,
		MaxInventory:             1.0, // Dynamic, updated in loop
		WarningConsecutiveLosses: 5,
		MaxSpreadBps:             50.0,
		VPINThreshold:            0.70,
		CooldownDuration:         5 * time.Minute,
	}

	var guardian *macro.MacroGuardian
	if cfg.EnableMacroShield {
		dataDir := cfg.DataDir
		if dataDir == "" {
			dataDir = "./data"
		}
		guardian = macro.NewMacroGuardian(dataDir, "")
	}

	sim := &TickSimulator{
		cfg:            cfg,
		arena:          engine.NewEventArena(4096),
		spscRing:       engine.NewSPSCRing(4096),
		book:           &orderbook.Book{Symbol: 1, Venue: 1},
		hawkes:         common.NewOnlineHawkesEstimator(5.0, 12.0, 20.0),
		vpin:           common.NewVPINCalculator(50.0, 50),
		kyles:          common.NewKylesLambdaEstimator(0.05, 0.30),
		glft:           common.NewGLFTMarketMaker(cfg.Gamma, 0.05, cfg.MakerFeeBps),
		funding:        common.NewFundingCarryTracker(0.05, 0.10),
		tca:            paper.NewTCAMarkoutTracker(),
		queueModel:     common.NewQueueReactiveModel(),
		circuitBreaker: paper.NewCircuitBreaker(cbCfg),
		cbCfg:          cbCfg,
		macroGuardian:  guardian,
		currentEquity:  cfg.InitialCapital,
		cashUSD:        cfg.InitialCapital,
		peakEquity:     cfg.InitialCapital,
		dayStartEq:     cfg.InitialCapital,

		monthPeakEquity: cfg.InitialCapital,
	}
	return sim
}

// ProcessTick executes one trade tick through the complete quantitative pipeline.
// Guaranteed 0 B/op and 0 allocs/op on the hot path.
func (s *TickSimulator) ProcessTick(tick *AggTradeTick) {
	s.totalTicksProcessed++
	tNs := tick.TimestampNs
	price := tick.Price
	qty := tick.Quantity
	isBuyerMaker := tick.IsBuyerMaker

	// 0. Online Realized Volatility Variance (EMA of squared price tick returns)
	// Validate price before use to prevent NaN/Inf propagation
	if price <= 0 || math.IsNaN(price) || math.IsInf(price, 0) {
		// Skip this tick if price is invalid
		return
	}
	if s.lastMidPrice > 0 {
		tickRetBps := math.Abs(price-s.lastMidPrice) / s.lastMidPrice * 1e4
		s.volVarBps = math.Sqrt(0.98*s.volVarBps*s.volVarBps + 0.02*tickRetBps*tickRetBps)
		if s.volVarBps < 0.25 {
			s.volVarBps = 0.25
		}
	} else if s.volVarBps <= 0 {
		s.volVarBps = 0.40
	}
	s.preTradeMid = s.mid
	s.updateMid(price, isBuyerMaker)
	s.lastMidPrice = price

	// 1. Memory Arena Allocation & Lock-Free SPSC Transfer
	ev := s.arena.Alloc()
	if ev != nil {
		*ev = tick.ToMarketEvent()
		s.spscRing.Push(*ev)
		popped, ok := s.spscRing.Pop()
		if ok {
			_ = popped
		}
		s.arena.Free(ev)
	}

	// 2. Order Book Update
	var env event.Envelope = tick.ToEnvelope()
	s.book.Apply(&env)

	// 3. Online Quantitative Model Updates
	isBuyAggressor := !isBuyerMaker
	s.hawkes.Update(tNs, isBuyAggressor, qty)
	s.vpin.UpdateTrade(price, qty, isBuyerMaker)
	s.kyles.UpdateTrade(price, qty, isBuyerMaker)

	perpEstPrice := price * (1.0 + s.hawkes.FlowImbalance()*0.0002)
	s.funding.UpdatePrices(perpEstPrice, price, tNs)

	// Post-fill TCA markouts
	s.tca.OnTick(s.cfg.Symbol, s.mid, tNs)

	// 4. Mark-To-Market Equity & Dynamic Leverage
	positionVal := s.inventoryBase * price
	s.currentEquity = s.cashUSD + positionVal
	s.trackDrawdown()

	// Dynamic capacity cap based on current equity and mid price
	maxPosBase := (s.currentEquity * s.cfg.MaxLeverage) / price
	if maxPosBase < 0.0001 || math.IsNaN(maxPosBase) || math.IsInf(maxPosBase, 0) {
		maxPosBase = 0.0001
	}

	// 5. Session Circuit Breaker & Day Rollover
	dayMs := tNs / 1_000_000 / 86400000
	if s.lastDayMs == 0 {
		s.lastDayMs = dayMs
		s.dayStartEq = s.currentEquity
		s.circuitBreaker.Reset(s.currentEquity)
		s.prevCBState = paper.StateNormal
	} else if dayMs > s.lastDayMs {
		s.closeDay()
		s.lastDayMs = dayMs
		// Daily session reset: re-anchor peak equity for new trading day
		s.circuitBreaker.Reset(s.currentEquity)
		s.prevCBState = paper.StateNormal
	}

	s.dayOpen = true

	spreadEstBps := s.cfg.BaseSpreadBps + math.Abs(s.hawkes.FlowImbalance())*1.5
	cbState, _ := s.circuitBreaker.OnTick(s.currentEquity, spreadEstBps, s.vpin.VPIN(), time.Unix(0, tNs))
	if cbState == paper.StateTripped && s.prevCBState != paper.StateTripped {
		s.circuitBreakerTrips++
	}
	s.prevCBState = cbState

	// Portfolio-level peak-to-trough drawdown cap (survives midnight UTC daily resets).
	if s.cfg.PortfolioMaxDrawdownPct > 0 && s.periodMaxDDPct >= s.cfg.PortfolioMaxDrawdownPct {
		if !s.portfolioHalted {
			s.portfolioHalted = true
			s.circuitBreakerTrips++
			s.pullQuotes(tNs)
		}
		// The cancels take time to reach the venue, so a quote can still fill; whatever it opens is closed too.
		s.evaluateFill(tick, price, qty, isBuyerMaker, tNs, maxPosBase)
		s.closeInventory(price)
		return
	}

	// 6. Check Execution of Resting Quotes Against Incoming Market Order
	s.evaluateFill(tick, price, qty, isBuyerMaker, tNs, maxPosBase)

	// 7. Inventory Aging & Emergency Risk Mitigation
	s.evaluateInventoryAging(price, tNs)

	// 8. Place / Refresh Quotes
	if cbState.CanEnterNewPositions() && !s.portfolioHalted {
		s.refreshQuotes(price, tNs, maxPosBase)
	} else {
		s.pullQuotes(tNs)
	}
}

// trackDrawdown updates the peaks and the run, period and month drawdowns from the marked equity.
func (s *TickSimulator) trackDrawdown() {
	s.peakEquity = math.Max(s.peakEquity, s.currentEquity)
	s.monthPeakEquity = math.Max(s.monthPeakEquity, s.currentEquity)
	if s.peakEquity > 0 {
		dd := (s.peakEquity - s.currentEquity) / s.peakEquity * 100.0
		s.maxDrawdownPct = math.Max(s.maxDrawdownPct, dd)
		s.periodMaxDDPct = math.Max(s.periodMaxDDPct, dd)
	}
	if s.monthPeakEquity > 0 {
		s.monthMaxDDPct = math.Max(s.monthMaxDDPct, (s.monthPeakEquity-s.currentEquity)/s.monthPeakEquity*100.0)
	}
}

// closeDay records the return since the last close, so a final partial day is counted too.
func (s *TickSimulator) closeDay() {
	if s.dayOpen && s.dayStartEq > 0 {
		s.dailyReturns = append(s.dailyReturns, (s.currentEquity-s.dayStartEq)/s.dayStartEq)
	}
	s.dayOpen = false
	s.dayStartEq = s.currentEquity
}

// recordClose counts a fill or exit that reduced the position by closeQty. grossPnL and fee cover only that
// part; its share of the entry fees is taken off here.
func (s *TickSimulator) recordClose(closeQty, grossPnL, fee float64) float64 {
	held := math.Abs(s.inventoryBase)
	if closeQty <= 0 || held <= 0 {
		return 0
	}
	entryFees := s.openFeesUSD * math.Min(1.0, closeQty/held)
	s.openFeesUSD -= entryFees
	s.closingFillsCount++
	net := grossPnL - fee - entryFees
	if net > 0 {
		s.winningFillsCount++
	}
	return net
}

// pullQuotes sends cancels for both resting quotes.
func (s *TickSimulator) pullQuotes(tNs int64) {
	s.pullBid(tNs)
	s.pullAsk(tNs)
}

// pullBid sends a cancel for the resting bid. It stays fillable until the cancel reaches the venue.
func (s *TickSimulator) pullBid(tNs int64) {
	if !s.hasBidQuote {
		return
	}
	s.staleBidPrice = s.bidPrice
	s.staleBidSize = s.bidSize
	s.staleBidQueue = s.bidQueueAhead
	s.staleBidCancelAt = tNs + s.cancelDelayNs()
	s.hasBidQuote = false
}

// pullAsk is pullBid for the resting ask.
func (s *TickSimulator) pullAsk(tNs int64) {
	if !s.hasAskQuote {
		return
	}
	s.staleAskPrice = s.askPrice
	s.staleAskSize = s.askSize
	s.staleAskQueue = s.askQueueAhead
	s.staleAskCancelAt = tNs + s.cancelDelayNs()
	s.hasAskQuote = false
}

func (s *TickSimulator) cancelDelayNs() int64 {
	if d := int64(s.cfg.CancelLatencyMs * 1_000_000); d > 0 {
		return d
	}
	return 5 * 1_000_000 // 5ms default cancel propagation delay
}

// executeFill performs unified portfolio accounting for resting quote fills.
func (s *TickSimulator) executeFill(fillPrice, fillQty float64, isBid bool, tNs int64) {
	s.executeFillCore(fillPrice, fillQty, isBid, false, tNs)
}

func (s *TickSimulator) executeFillCore(fillPrice, fillQty float64, isBid, isStale bool, tNs int64) {
	if fillQty <= 0 {
		return
	}
	if s.cfg.SpotOnly && !isBid {
		maxClose := math.Max(0, s.inventoryBase)
		if fillQty > maxClose {
			fillQty = maxClose
		}
		if fillQty <= 1e-8 {
			return
		}
	}
	realizedUSD := 0.0 // net of both legs; the breaker counts losing closes
	tradeNotional := fillQty * fillPrice
	makerRebateUSD := tradeNotional * (-s.cfg.MakerFeeBps / 10000.0)

	if isBid {
		s.cashUSD -= tradeNotional
		s.cashUSD += makerRebateUSD
		s.makerRebatesUSD += makerRebateUSD

		// Position accounting & round-trip PnL check
		if s.inventoryBase < 0 {
			// Covering short
			coveredQty := math.Min(fillQty, -s.inventoryBase)
			realizedUSD = s.recordClose(coveredQty, (s.avgEntryPrice-fillPrice)*coveredQty, -makerRebateUSD*coveredQty/fillQty)
			s.openFeesUSD -= makerRebateUSD * (fillQty - coveredQty) / fillQty
		} else {
			s.openFeesUSD -= makerRebateUSD
		}
		// Update inventory and average entry price
		if s.inventoryBase >= 0 {
			newTotal := s.inventoryBase + fillQty
			if newTotal > 0 {
				s.avgEntryPrice = (s.inventoryBase*s.avgEntryPrice + fillQty*fillPrice) / newTotal
			}
		}
		wasShort := s.inventoryBase < -1e-6
		wasZero := math.Abs(s.inventoryBase) < 1e-6
		s.inventoryBase += fillQty
		if math.Abs(s.inventoryBase) < 1e-6 {
			s.inventoryBase = 0
			s.avgEntryPrice = 0
			s.entryTimeNs = 0
		} else if wasZero || (wasShort && s.inventoryBase > 0) {
			s.avgEntryPrice = fillPrice
			s.entryTimeNs = tNs
		}

		if isStale {
			s.staleBidSize -= fillQty
			if s.staleBidSize <= 1e-8 {
				s.staleBidSize = 0
				s.staleBidCancelAt = 0
			}
		} else {
			s.bidSize -= fillQty
			if s.bidSize <= 1e-8 {
				s.bidSize = 0
				s.hasBidQuote = false
				s.bidQueueAhead = 0
			}
		}
	} else {
		s.cashUSD += tradeNotional
		s.cashUSD += makerRebateUSD
		s.makerRebatesUSD += makerRebateUSD

		if s.inventoryBase > 0 {
			// Closing long: realize profit!
			closedQty := math.Min(fillQty, s.inventoryBase)
			realizedUSD = s.recordClose(closedQty, (fillPrice-s.avgEntryPrice)*closedQty, -makerRebateUSD*closedQty/fillQty)
			s.openFeesUSD -= makerRebateUSD * (fillQty - closedQty) / fillQty
		} else {
			s.openFeesUSD -= makerRebateUSD
		}
		if s.inventoryBase <= 0 {
			newTotal := -s.inventoryBase + fillQty
			if newTotal > 0 {
				s.avgEntryPrice = (-s.inventoryBase*s.avgEntryPrice + fillQty*fillPrice) / newTotal
			}
		}
		wasLong := s.inventoryBase > 1e-6
		wasZero := math.Abs(s.inventoryBase) < 1e-6
		s.inventoryBase -= fillQty
		if math.Abs(s.inventoryBase) < 1e-6 {
			s.inventoryBase = 0
			s.avgEntryPrice = 0
			s.entryTimeNs = 0
		} else if wasZero || (wasLong && s.inventoryBase < 0) {
			s.avgEntryPrice = fillPrice
			s.entryTimeNs = tNs
		}

		if isStale {
			s.staleAskSize -= fillQty
			if s.staleAskSize <= 1e-8 {
				s.staleAskSize = 0
				s.staleAskCancelAt = 0
			}
		} else {
			s.askSize -= fillQty
			if s.askSize <= 1e-8 {
				s.askSize = 0
				s.hasAskQuote = false
				s.askQueueAhead = 0
			}
		}
	}

	s.totalFillsCount++
	fillID := uint64(s.totalFillsCount)
	sideSign := int8(1)
	if !isBid {
		sideSign = -1
	}
	midAtFill := s.preTradeMid
	if midAtFill <= 0 {
		midAtFill = s.lastMidPrice
	}
	if midAtFill <= 0 {
		midAtFill = fillPrice
	}
	s.tca.RecordFill(fillID, s.cfg.Symbol, sideSign, fillPrice, midAtFill, tNs)
	s.circuitBreaker.OnFill(realizedUSD, s.inventoryBase)
}

// evaluateFill matches incoming aggressive volume against resting limit orders and in-flight stale cancels.
func (s *TickSimulator) evaluateFill(tick *AggTradeTick, price, qty float64, isBuyerMaker bool, tNs int64, maxPosBase float64) {
	tickTol := 0.05
	if strings.Contains(strings.ToUpper(s.cfg.Symbol), "ETH") {
		tickTol = 0.005
	}

	// Buyer maker = true => Aggressor is SELLER hitting BID side
	if isBuyerMaker {
		// 1. Check in-flight stale bid awaiting cancel confirmation at exchange (cancel-race adverse selection)
		if s.staleBidCancelAt > tNs {
			if price <= s.staleBidPrice+tickTol {
				fillQty := math.Min(s.staleBidSize, qty)
				s.executeFillCore(s.staleBidPrice, fillQty, true, true, tNs)
				qty -= fillQty
				if qty <= 0 {
					return
				}
			}
		}

		// 2. Check active resting bid quote
		if s.hasBidQuote && tNs-s.bidQuoteTime >= int64(s.cfg.SimulatedLatencyMs*1_000_000) {
			if price < s.bidPrice-tickTol {
				// Market swept completely through our resting bid price level
				s.bidQueueAhead = 0
				fillQty := math.Min(s.bidSize, qty)
				s.executeFillCore(s.bidPrice, fillQty, true, false, tNs)
			} else if math.Abs(price-s.bidPrice) <= tickTol {
				// Trades at our bid price: consume book depth / FIFO queue ahead
				// Only volume left after the queue reaches us.
				if avail := qty - s.bidQueueAhead; avail < 0 {
					s.bidQueueAhead -= qty
				} else {
					s.bidQueueAhead = 0
					if fillQty := math.Min(s.bidSize, avail); fillQty > 0 {
						s.executeFillCore(s.bidPrice, fillQty, true, false, tNs)
					}
				}
			}
		}
	}

	// Buyer maker = false => Aggressor is BUYER hitting ASK side
	if !isBuyerMaker {
		// 1. Check in-flight stale ask awaiting cancel confirmation at exchange (cancel-race adverse selection)
		if s.staleAskCancelAt > tNs {
			if price >= s.staleAskPrice-tickTol {
				fillQty := math.Min(s.staleAskSize, qty)
				s.executeFillCore(s.staleAskPrice, fillQty, false, true, tNs)
				qty -= fillQty
				if qty <= 0 {
					return
				}
			}
		}

		// 2. Check active resting ask quote
		if s.hasAskQuote && tNs-s.askQuoteTime >= int64(s.cfg.SimulatedLatencyMs*1_000_000) {
			if price > s.askPrice+tickTol {
				// Market swept completely through our resting ask price level
				s.askQueueAhead = 0
				fillQty := math.Min(s.askSize, qty)
				s.executeFillCore(s.askPrice, fillQty, false, false, tNs)
			} else if math.Abs(price-s.askPrice) <= tickTol {
				// Trades at our ask price: consume book depth / FIFO queue ahead
				// Only volume left after the queue reaches us.
				if avail := qty - s.askQueueAhead; avail < 0 {
					s.askQueueAhead -= qty
				} else {
					s.askQueueAhead = 0
					if fillQty := math.Min(s.askSize, avail); fillQty > 0 {
						s.executeFillCore(s.askPrice, fillQty, false, false, tNs)
					}
				}
			}
		}
	}
}

// evaluateInventoryAging applies inventory duration decay to prevent holding stale risk.
func (s *TickSimulator) evaluateInventoryAging(midPrice float64, tNs int64) {
	if math.Abs(s.inventoryBase) < 1e-6 {
		return
	}

	// Emergency circuit breaker stop: exit if position drawdown exceeds StopLossBps
	if s.avgEntryPrice > 0 {
		posDD := 0.0
		if s.inventoryBase > 0 {
			posDD = (midPrice - s.avgEntryPrice) / s.avgEntryPrice
		} else {
			posDD = (s.avgEntryPrice - midPrice) / s.avgEntryPrice
		}

		posDDBps := posDD * 10000.0
		if posDDBps < -s.cfg.StopLossBps {
			closeQty := math.Abs(s.inventoryBase)
			if s.inventoryBase > 0 {
				s.bidCooldownUntil = tNs + int64(30*time.Second) // 30s post-stop cooldown against cascade
			} else {
				s.askCooldownUntil = tNs + int64(30*time.Second) // 30s post-stop cooldown against cascade
			}
			s.closeInventory(midPrice)
			s.circuitBreaker.OnFill(posDD*closeQty*midPrice, 0)
		}
	}
}

// refreshQuotes computes the optimal Avellaneda-Stoikov / GLFT quotes with dynamic leverage,
// in-flight cancel latency tracking, and dynamic profit ratchet exits.
func (s *TickSimulator) refreshQuotes(midPrice float64, tNs int64, maxPosBase float64) {
	if midPrice <= 0 || s.currentEquity <= 10.0 {
		return
	}

	// 0. Macro News Shield: check economic calendar and evade high-impact toxicity
	macroSpreadMult := 1.0
	macroLevMult := 1.0
	if s.macroGuardian != nil {
		macroSt := s.macroGuardian.Evaluate(time.Unix(0, tNs).UTC())
		if !macroSt.AllowQuoting {
			if s.hasBidQuote || s.hasAskQuote {
				s.macroEventsEvaded++
			}
			s.pullQuotes(tNs)
			return
		}
		if macroSt.SpreadMultiplier > 1.0 {
			macroSpreadMult = macroSt.SpreadMultiplier
		}
		if macroSt.LeverageMultiplier < 1.0 && macroSt.LeverageMultiplier > 0.0 {
			macroLevMult = macroSt.LeverageMultiplier
		}
	}

	// 1. Dynamic Leverage Distribution: Fractional Kelly scaled by volatility variance
	localVolBps := math.Max(0.35, s.volVarBps)
	if s.hawkes.IsCascadeRisk() {
		s.hawkesCascadesSeen++
		localVolBps *= 2.0
	}

	baseLev := s.cfg.BaseLeverage
	if baseLev <= 0 {
		baseLev = 1.00
	}
	vpinVal := s.vpin.VPIN()
	targetLev := math.Max(0.5, math.Min(s.cfg.MaxLeverage, baseLev*(0.90/math.Max(0.65, localVolBps))*s.cfg.KellyFraction*1.5)) * macroLevMult
	if vpinVal > 0.60 || s.hawkes.IsCascadeRisk() || s.volVarBps > 1.5 {
		targetLev = math.Min(targetLev, 1.25)
	}
	s.sumDynamicLeverage += targetLev
	s.leverageSamples++
	s.sumVPIN += vpinVal

	// 2. Order Sizing: configurable clip fraction of active margin per leg
	clipFrac := s.cfg.ClipFraction
	if clipFrac <= 0 {
		clipFrac = 0.35
	}
	orderNotional := (s.currentEquity * targetLev) * clipFrac
	quoteQty := orderNotional / midPrice
	if quoteQty <= 0 {
		return
	}
	if quoteQty > maxPosBase*0.35 {
		quoteQty = maxPosBase * 0.35
	}

	// 3. GLFT Reservation Price & Inventory Skew
	qNorm := s.inventoryBase / maxPosBase
	if math.IsNaN(qNorm) || math.IsInf(qNorm, 0) {
		qNorm = 0
	}
	if qNorm > 1.0 {
		qNorm = 1.0
	} else if qNorm < -1.0 {
		qNorm = -1.0
	}

	gammaScale := s.cfg.Gamma / 1e-3
	if gammaScale <= 0 {
		gammaScale = 1.0
	}
	inventorySkewBps := qNorm * 3.5 * math.Sqrt(gammaScale)

	// Flow toxicity widening (VPIN + Hawkes + realized tick vol floor)
	toxicityWidenBps := 0.0
	if vpinVal > 0.55 {
		toxicityWidenBps = (vpinVal - 0.55) * 10.0
	}
	if s.hawkes.IsCascadeRisk() {
		toxicityWidenBps += 6.0
	}

	// 4. Directional Microstructure Alpha (Hawkes Flow Imbalance + Kyle's Lambda)
	flowImbalance := s.hawkes.FlowImbalance()
	alphaBps := flowImbalance * 2.0
	blendedSkewBps := alphaBps - inventorySkewBps

	volSpreadFloor := math.Max(s.cfg.BaseSpreadBps, s.volVarBps*3.0)
	halfSpreadBps := (volSpreadFloor + toxicityWidenBps) * macroSpreadMult
	bidOffsetBps := halfSpreadBps - blendedSkewBps
	askOffsetBps := halfSpreadBps + blendedSkewBps

	minFloor := math.Max(s.cfg.MinHalfSpreadBps, s.cfg.BaseSpreadBps*0.5)
	if minFloor <= 0 {
		minFloor = 0.25
	}
	if s.volVarBps > 0.60 || vpinVal > 0.55 {
		minFloor = math.Max(minFloor, s.cfg.BaseSpreadBps)
	}
	if s.cfg.MakerFeeBps > 0 {
		minFloor = math.Max(minFloor, s.cfg.MakerFeeBps*2.5+3.0)
	}
	if bidOffsetBps < minFloor {
		bidOffsetBps = minFloor
	}
	if askOffsetBps < minFloor {
		askOffsetBps = minFloor
	}

	newBidPrice := midPrice * (1.0 - bidOffsetBps/10000.0)
	newAskPrice := midPrice * (1.0 + askOffsetBps/10000.0)
	bidSize := quoteQty
	askSize := quoteQty

	baseTargetProfitBps := s.cfg.TargetProfitBps
	if baseTargetProfitBps <= 0 {
		baseTargetProfitBps = 12.5
	}
	minNetFloorBps := math.Max(1.5, s.cfg.MinHalfSpreadBps)
	if s.cfg.MakerFeeBps > 0 {
		minNetFloorBps = math.Max(minNetFloorBps, s.cfg.MakerFeeBps*2.0+2.0)
	}
	targetProfitBps := minNetFloorBps
	holdSec := 0.0
	if s.entryTimeNs > 0 {
		holdSec = float64(tNs-s.entryTimeNs) / 1e9
		if holdSec > 600.0 {
			// Held over 10 minutes: exit at breakeven
			targetProfitBps = 0.0
		} else {
			decayFactor := math.Exp(-holdSec / 180.0) // 3-minute half-life decay towards minNetFloorBps
			targetProfitBps = minNetFloorBps + (baseTargetProfitBps-minNetFloorBps)*decayFactor
		}
	} else {
		targetProfitBps = baseTargetProfitBps
	}

	canQuoteBid := qNorm < 0.75
	canQuoteAsk := qNorm > -0.75 && (!s.cfg.SpotOnly || s.inventoryBase > 1e-6)

	// Directional post-stop cooldown: do not immediately re-enter into an adverse cascade
	if tNs < s.bidCooldownUntil {
		canQuoteBid = false
	}
	if tNs < s.askCooldownUntil {
		canQuoteAsk = false
	}

	// Toxic cascade defense: pull exposed side earlier before toxic fills accumulate
	if s.hawkes.IsCascadeRisk() || vpinVal > 0.60 {
		if flowImbalance < -0.25 {
			canQuoteBid = false // Selling pressure: pull bids
		} else if flowImbalance > 0.25 {
			canQuoteAsk = false // Buying pressure: pull asks
		}
	} else if flowImbalance < -0.35 {
		canQuoteBid = false
	} else if flowImbalance > 0.35 {
		canQuoteAsk = false
	}

	scratchHoldSec := math.Max(180.0, s.cfg.BaseSpreadBps*180.0)
	scratchHardDDBps := math.Max(15.0, s.cfg.BaseSpreadBps*5.0)
	scratchFlowDDBps := math.Max(8.0, s.cfg.BaseSpreadBps*3.0)

	if s.inventoryBase > 1e-6 {
		// Long inventory: ensure ask quote closes at target profit ratchet
		minProfitAsk := s.avgEntryPrice * (1.0 + targetProfitBps/10000.0)
		posDDBps := (midPrice - s.avgEntryPrice) / s.avgEntryPrice * 1e4
		if holdSec > scratchHoldSec || posDDBps < -scratchHardDDBps || (posDDBps < -scratchFlowDDBps && flowImbalance < -0.25) {
			// Dynamic Adverse Scratch: clamp ask quote to inside market touch so it fills passively and avoids taker stop loss!
			if newAskPrice > midPrice {
				newAskPrice = midPrice
			}
		} else if newAskPrice < minProfitAsk {
			newAskPrice = minProfitAsk
		}
		askSize = math.Max(quoteQty, s.inventoryBase)
		if s.cfg.SpotOnly {
			askSize = s.inventoryBase
		}
	} else if s.inventoryBase < -1e-6 {
		// Short inventory: ensure bid quote covers at target profit ratchet
		minProfitBid := s.avgEntryPrice * (1.0 - targetProfitBps/10000.0)
		posDDBps := (s.avgEntryPrice - midPrice) / s.avgEntryPrice * 1e4
		if holdSec > scratchHoldSec || posDDBps < -scratchHardDDBps || (posDDBps < -scratchFlowDDBps && flowImbalance > 0.25) {
			// Dynamic Adverse Scratch: clamp bid quote to inside market touch so it fills passively and avoids taker stop loss!
			if newBidPrice < midPrice {
				newBidPrice = midPrice
			}
		} else if newBidPrice > minProfitBid {
			newBidPrice = minProfitBid
		}
		bidSize = math.Max(quoteQty, -s.inventoryBase)
	}

	depthBase := s.cfg.AvgL1DepthBase
	if depthBase <= 0 {
		if strings.Contains(strings.ToUpper(s.cfg.Symbol), "ETH") {
			depthBase = 20.0
		} else {
			depthBase = 1.5
		}
	}

	// Place / Refresh Quotes with in-flight cancel tracking
	// Preserve FIFO queue priority:
	// Only cancel and replace if:
	// 1. We don't have a quote yet
	// 2. Market drifted AWAY from our quote by > 1.5 * BaseSpreadBps (leaving order stranded)
	// 3. Or toxicity / adverse move requires pulling quotes (> 3.0 * BaseSpreadBps)
	if canQuoteBid {
		shouldReplace := !s.hasBidQuote
		if s.hasBidQuote {
			awayBps := (newBidPrice - s.bidPrice) / midPrice * 1e4
			adverseBps := (s.bidPrice - newBidPrice) / midPrice * 1e4
			if awayBps > 1.5*s.cfg.BaseSpreadBps || adverseBps > 3.0*s.cfg.BaseSpreadBps || sizeMoved(bidSize, s.bidOrigSize, s.bidSize) {
				shouldReplace = true
			}
		}
		if shouldReplace {
			s.pullBid(tNs)
			s.bidPrice = newBidPrice
			s.bidSize = bidSize
			s.bidOrigSize = bidSize
			s.bidQuoteTime = tNs
			s.bidQueueAhead = depthBase * (0.8 + 0.4*(bidOffsetBps/s.cfg.BaseSpreadBps))
			s.hasBidQuote = true
			s.totalQuotesPlaced++
		}
	} else {
		s.pullBid(tNs)
	}

	if canQuoteAsk {
		shouldReplace := !s.hasAskQuote
		if s.hasAskQuote {
			awayBps := (s.askPrice - newAskPrice) / midPrice * 1e4
			adverseBps := (newAskPrice - s.askPrice) / midPrice * 1e4
			if awayBps > 1.5*s.cfg.BaseSpreadBps || adverseBps > 3.0*s.cfg.BaseSpreadBps || sizeMoved(askSize, s.askOrigSize, s.askSize) {
				shouldReplace = true
			}
		}
		if shouldReplace {
			s.pullAsk(tNs)
			s.askPrice = newAskPrice
			s.askSize = askSize
			s.askOrigSize = askSize
			s.askQuoteTime = tNs
			s.askQueueAhead = depthBase * (0.8 + 0.4*(askOffsetBps/s.cfg.BaseSpreadBps))
			s.hasAskQuote = true
			s.totalQuotesPlaced++
		}
	} else {
		s.pullAsk(tNs)
	}
}

// sizeMoved reports whether the target size calls for replacing a resting order. A partial fill alone must
// not: it changes the remaining size (and, through inventory, the target), but the order keeps its queue place.
func sizeMoved(target, placed, remaining float64) bool {
	return math.Abs(target-placed)/target > 0.15 && math.Abs(target-remaining)/target > 0.15
}

// updateMid estimates the mid from trade prints: a seller-initiated trade prints at the bid, a
// buyer-initiated one at the ask, and consecutive opposite-side prints are one spread apart.
func (s *TickSimulator) updateMid(price float64, sellAggressor bool) {
	minHalf := 0.05 // half of the BTC tick
	if strings.HasPrefix(strings.ToUpper(s.cfg.Symbol), "ETH") {
		minHalf = 0.005
	}
	if s.halfSpread < minHalf {
		s.halfSpread = minHalf
	}
	if s.mid > 0 && sellAggressor != s.lastWasSell {
		d := math.Min(math.Abs(price-s.lastMidPrice)/2, 5*s.halfSpread) // a price jump is not a spread
		s.halfSpread = math.Max(minHalf, 0.95*s.halfSpread+0.05*d)
	}
	s.lastWasSell = sellAggressor
	if sellAggressor {
		s.mid = price + s.halfSpread
	} else {
		s.mid = price - s.halfSpread
	}
}

// FlattenToCash closes any open inventory at the current mark price to lock equity into cash at session boundaries,
// and unconditionally purges all resting limit orders and stale cancel timers.
func (s *TickSimulator) FlattenToCash(markPrice float64) {
	s.hasBidQuote = false
	s.hasAskQuote = false
	s.staleBidCancelAt = 0
	s.staleAskCancelAt = 0
	s.bidPrice = 0
	s.askPrice = 0
	s.bidQueueAhead = 0
	s.askQueueAhead = 0
	s.lastMidPrice = 0
	s.preTradeMid = 0
	s.mid = 0
	s.halfSpread = 0
	s.bidCooldownUntil = 0
	s.askCooldownUntil = 0

	s.closeInventory(markPrice)
	s.currentEquity = s.cashUSD
	s.trackDrawdown() // the exit fee counts
}

// closeInventory sells or covers the whole position at price as a taker.
func (s *TickSimulator) closeInventory(price float64) {
	closeQty := math.Abs(s.inventoryBase)
	if closeQty < 1e-8 || price <= 0 {
		return
	}
	takerFee := (closeQty * price) * (s.cfg.TakerFeeBps / 10000.0)
	s.recordClose(closeQty, (price-s.avgEntryPrice)*s.inventoryBase, takerFee)
	s.cashUSD += s.inventoryBase*price - takerFee
	s.takerFeesUSD += takerFee
	s.inventoryBase = 0
	s.avgEntryPrice = 0
	s.entryTimeNs = 0
	s.openFeesUSD = 0
	s.currentEquity = s.cashUSD
}

// ResetCapitalTo banks realized P&L since the prior reset and resets trading capital,
// peak equity, and circuit-breaker state back to capUSD for independent period testing.
func (s *TickSimulator) ResetCapitalTo(capUSD float64) {
	if capUSD <= 0 {
		capUSD = s.cfg.InitialCapital
	}
	s.closeDay()
	s.hasCapitalResets = true
	s.resetAccumProfitUSD += s.currentEquity - capUSD
	s.cashUSD = capUSD
	s.currentEquity = capUSD
	s.peakEquity = capUSD
	s.monthPeakEquity = capUSD
	s.monthMaxDDPct = 0
	s.openFeesUSD = 0
	s.dayStartEq = capUSD
	s.inventoryBase = 0
	s.avgEntryPrice = 0
	s.entryTimeNs = 0
	s.circuitBreaker = paper.NewCircuitBreaker(s.cbCfg)
	s.prevCBState = paper.StateNormal
	s.portfolioHalted = false
	s.periodMaxDDPct = 0
}

// MonthlySnapshot takes a snapshot of performance metrics for the current calendar month.
func (s *TickSimulator) MonthlySnapshot(month string, startEq float64) MonthlyTickMetric {
	s.closeDay()
	s.trackDrawdown()
	endEq := s.currentEquity
	dollarProfit := endEq - startEq
	retPct := 0.0
	if startEq > 0 {
		retPct = (dollarProfit / startEq) * 100.0
	}

	monthFills := s.totalFillsCount - s.lastMonthFills
	monthQuotes := s.totalQuotesPlaced - s.lastMonthQuotes
	monthCloses := s.closingFillsCount - s.lastMonthCloses
	monthHawkes := s.hawkesCascadesSeen - s.lastMonthHawkes
	monthDays := s.dailyReturns[s.lastMonthDays:]
	monthDD := s.monthMaxDDPct
	monthLev, monthVPIN := 0.0, 0.0
	if n := s.leverageSamples - s.lastMonthLevN; n > 0 {
		monthLev = (s.sumDynamicLeverage - s.lastMonthLevSum) / float64(n)
		monthVPIN = (s.sumVPIN - s.lastMonthVPINSum) / float64(n)
	}
	tcaSnap := s.tca.Snapshot()
	tcaN := int64(tcaSnap.TotalFillsAnalyzed)
	tcaSum := tcaSnap.MeanSpreadCaptureBps * float64(tcaN)
	monthSpread := 0.0
	if n := tcaN - s.lastMonthTCAN; n > 0 {
		monthSpread = (tcaSum - s.lastMonthTCASum) / float64(n)
	}
	monthWins := s.winningFillsCount - s.lastMonthWins
	monthRebates := s.makerRebatesUSD - s.lastMonthRebates
	monthTaker := s.takerFeesUSD - s.lastMonthTaker
	monthTicks := s.totalTicksProcessed - s.lastMonthTicks
	monthCBTrips := s.circuitBreakerTrips - s.lastMonthCBTrips

	s.lastMonthFills = s.totalFillsCount
	s.lastMonthQuotes = s.totalQuotesPlaced
	s.lastMonthWins = s.winningFillsCount
	s.lastMonthRebates = s.makerRebatesUSD
	s.lastMonthTaker = s.takerFeesUSD
	s.lastMonthTicks = s.totalTicksProcessed
	s.lastMonthCBTrips = s.circuitBreakerTrips
	s.lastMonthCloses = s.closingFillsCount
	s.lastMonthHawkes = s.hawkesCascadesSeen
	s.lastMonthDays = len(s.dailyReturns)
	s.lastMonthLevSum, s.lastMonthLevN = s.sumDynamicLeverage, s.leverageSamples
	s.lastMonthVPINSum = s.sumVPIN
	s.lastMonthTCASum, s.lastMonthTCAN = tcaSum, tcaN
	s.monthPeakEquity = endEq
	s.monthMaxDDPct = 0

	fillRate := 0.0
	if monthQuotes > 0 {
		fillRate = float64(monthFills) / float64(monthQuotes) * 100.0
	}
	winRate := 0.0
	if monthCloses > 0 {
		winRate = float64(monthWins) / float64(monthCloses) * 100.0
	}

	return MonthlyTickMetric{
		Month:               month,
		StartEquity:         startEq,
		EndEquity:           endEq,
		NetReturnPct:        retPct,
		DollarProfit:        dollarProfit,
		MaxDrawdownPct:      monthDD,
		SharpeRatio:         computeSharpeRatio(monthDays),
		TotalTicks:          monthTicks,
		TotalQuotesPlaced:   monthQuotes,
		TotalFills:          monthFills,
		ClosingFills:        monthCloses,
		FillRatePct:         fillRate,
		WinRatePct:          winRate,
		MakerRebatesEarned:  monthRebates,
		TakerFeesPaid:       monthTaker,
		NetFeesCapturedUSD:  monthRebates - monthTaker,
		MeanSpreadCapture:   monthSpread,
		MeanVPIN:            monthVPIN,
		HawkesCascades:      monthHawkes,
		MeanLeverage:        monthLev,
		CircuitBreakerTrips: monthCBTrips,
	}
}

// computeSharpeRatio calculates annualized Sharpe ratio from daily returns.
func computeSharpeRatio(returns []float64) float64 {
	if len(returns) < 5 {
		return 0.0
	}
	return annualizedSharpe(returns, math.Sqrt(365.0))
}

// annualizedSharpe is the mean over the sample standard deviation (n-1), times annScale. It is 0 when there
// are too few returns or they barely vary.
func annualizedSharpe(returns []float64, annScale float64) float64 {
	n := float64(len(returns))
	if n < 2 {
		return 0.0
	}
	var sum, sumSq float64
	for _, r := range returns {
		sum += r
	}
	mean := sum / n
	for _, r := range returns {
		sumSq += (r - mean) * (r - mean)
	}
	variance := sumSq / (n - 1)
	if variance <= 1e-12 {
		return 0.0
	}
	return mean / math.Sqrt(variance) * annScale
}

// FinalizeResult compiles the final multi-year tick simulation report.
func (s *TickSimulator) FinalizeResult(monthlyMetrics []MonthlyTickMetric) TickSimResult {
	s.closeDay()
	tcaSnap := s.tca.Snapshot()

	profit := s.currentEquity - s.cfg.InitialCapital
	if s.hasCapitalResets {
		profit = s.resetAccumProfitUSD + (s.currentEquity - s.cfg.InitialCapital)
	}
	totalRetPct := (profit / s.cfg.InitialCapital) * 100.0
	endEqForCAGR := s.cfg.InitialCapital + profit
	if endEqForCAGR <= 0 {
		endEqForCAGR = 1e-6
	}
	cagr := 0.0 // unknown without a period
	if years := float64(len(monthlyMetrics)) / 12.0; years > 0 {
		cagr = (math.Pow(endEqForCAGR/s.cfg.InitialCapital, 1.0/years) - 1.0) * 100.0
	}

	// Compute monthly returns when dailyReturns has < 5 samples or capital resets occurred
	useMonthlySharpe := (len(s.dailyReturns) < 5 || s.hasCapitalResets) && len(monthlyMetrics) >= 2
	evalRets := s.dailyReturns
	if useMonthlySharpe {
		evalRets = make([]float64, 0, len(monthlyMetrics))
		for _, m := range monthlyMetrics {
			evalRets = append(evalRets, m.NetReturnPct/100.0)
		}
	}
	sharpe := computeSharpeRatio(evalRets)
	annScale := math.Sqrt(365.0)
	if useMonthlySharpe {
		annScale = math.Sqrt(12.0)
		sharpe = annualizedSharpe(evalRets, annScale)
	}
	sortino := computeSortinoRatio(evalRets, annScale)
	calmar := 0.0
	if s.maxDrawdownPct > 0 {
		calmar = cagr / s.maxDrawdownPct
	}

	fillRate := 0.0
	if s.totalQuotesPlaced > 0 {
		fillRate = float64(s.totalFillsCount) / float64(s.totalQuotesPlaced) * 100.0
	}
	winRate := 0.0
	if s.closingFillsCount > 0 {
		winRate = float64(s.winningFillsCount) / float64(s.closingFillsCount) * 100.0
	}

	meanLev := 0.0
	if s.leverageSamples > 0 {
		meanLev = s.sumDynamicLeverage / float64(s.leverageSamples)
	}

	timeframe := ""
	if len(monthlyMetrics) > 0 {
		timeframe = fmt.Sprintf("%s to %s", monthlyMetrics[0].Month, monthlyMetrics[len(monthlyMetrics)-1].Month)
	}

	return TickSimResult{
		Symbol:                s.cfg.Symbol,
		Timeframe:             timeframe,
		InitialCapital:        s.cfg.InitialCapital,
		FinalEquity:           s.cfg.InitialCapital + profit,
		TotalNetProfit:        profit,
		TotalReturnPct:        totalRetPct,
		CAGR:                  cagr,
		MaxDrawdownPct:        s.maxDrawdownPct,
		SharpeRatio:           sharpe,
		SortinoRatio:          sortino,
		CalmarRatio:           calmar,
		WinRatePct:            winRate,
		FillRatePct:           fillRate,
		TotalTicksProcessed:   s.totalTicksProcessed,
		TotalQuotesPlaced:     s.totalQuotesPlaced,
		TotalFills:            s.totalFillsCount,
		ClosingFills:          s.closingFillsCount,
		WinningCloses:         s.winningFillsCount,
		MakerRebatesEarnedUSD: s.makerRebatesUSD,
		TakerFeesPaidUSD:      s.takerFeesUSD,
		NetFeesCapturedUSD:    s.makerRebatesUSD - s.takerFeesUSD,
		TCASpreadCaptureBps:   tcaSnap.MeanSpreadCaptureBps,
		TCAMarkout1sBps:       tcaSnap.MeanMarkout1sBps,
		TCAMarkout5sBps:       tcaSnap.MeanMarkout5sBps,
		TCAMarkout10sBps:      tcaSnap.MeanMarkout10sBps,
		AdverseSelectionBps:   tcaSnap.AdverseSelectionBps,
		CircuitBreakerTrips:   s.circuitBreakerTrips,
		HawkesCascadeEvents:   s.hawkesCascadesSeen,
		AvgDynamicLeverage:    meanLev,
		MacroEventsEvaded:     s.macroEventsEvaded,
		MonthlyBreakdown:      monthlyMetrics,
		CrashDefenseAudit: []string{
			fmt.Sprintf("Quote refreshes with the Hawkes cascade flag on: %d.", s.hawkesCascadesSeen),
			fmt.Sprintf("Circuit breaker and portfolio halt trips: %d.", s.circuitBreakerTrips),
			fmt.Sprintf("Resting quotes pulled for a macro release: %d.", s.macroEventsEvaded),
		},
	}
}

func computeSortinoRatio(returns []float64, annScale float64) float64 {
	if len(returns) < 2 {
		return 0.0
	}
	var sum, downSq float64
	for _, r := range returns {
		sum += r
		if r < 0 {
			downSq += r * r
		}
	}
	mean := sum / float64(len(returns))
	downDev := math.Sqrt(downSq / float64(len(returns)))
	if downDev <= 1e-12 {
		return 0.0
	}
	return (mean / downDev) * annScale
}

func formatSignedUSD(v float64) string {
	if v < 0 {
		return fmt.Sprintf("-$%.2f", -v)
	}
	return fmt.Sprintf("+$%.2f", v)
}

// GenerateTickReports serializes Markdown and JSON reports into reportsDir.
func GenerateTickReports(reportsDir string, res TickSimResult) (mdPath, jsonPath string, err error) {
	_ = os.MkdirAll(reportsDir, 0755)

	mdPath = filepath.Join(reportsDir, "tick_simulation_2yr.md")
	jsonPath = filepath.Join(reportsDir, "tick_simulation_2yr.json")

	// 1. JSON Report
	jb, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return "", "", fmt.Errorf("json marshal: %w", err)
	}
	if err := os.WriteFile(jsonPath, jb, 0644); err != nil {
		return "", "", fmt.Errorf("write json report %s: %w", jsonPath, err)
	}

	timeframe := res.Timeframe
	if timeframe == "" {
		timeframe = fmt.Sprintf("%d Months", len(res.MonthlyBreakdown))
	}
	monthCount := len(res.MonthlyBreakdown)

	// 2. Markdown Report
	var b strings.Builder
	fmt.Fprintf(&b, "# PiQuant High-Resolution Tick-by-Tick Simulation Report (%s)\n\n", timeframe)
	b.WriteString("**Generated:** " + time.Now().UTC().Format("2006-01-02 15:04:05 MST") + "\n\n")
	fmt.Fprintf(&b, "This report presents the %d-month tick simulation of the **PiQuant Market-Making Engine** on **%s** starting with **$%.2f initial capital**.\n\n", monthCount, res.Symbol, res.InitialCapital)

	b.WriteString("### Model Assumptions\n")
	b.WriteString("- **Orders:** passive limit orders with an assumed average queue ahead; only trade volume left after that queue fills them. A trade through the price is a full fill.\n")
	b.WriteString("- **Book:** the mid and spread are estimated from trade prints; no recorded order book is used.\n")
	b.WriteString("- **Sizing:** volatility-scaled fractional Kelly within the configured leverage cap.\n")
	b.WriteString("- **Latency:** fixed quote and cancel delays; a quote stays fillable until its cancel arrives.\n\n")

	fmt.Fprintf(&b, "## Executive Summary: $%.2f Starting Capital (%s)\n\n", res.InitialCapital, timeframe)
	b.WriteString("| Metric | Value | Interpretation |\n")
	b.WriteString("|---|---|---|\n")
	fmt.Fprintf(&b, "| **Initial Capital** | $%.2f | Starting test deposit |\n", res.InitialCapital)
	fmt.Fprintf(&b, "| **Final Portfolio Value** | **$%.2f** | **Compounded equity across %d months** |\n", res.FinalEquity, monthCount)
	fmt.Fprintf(&b, "| **Total Net Profit** | **%s** | Net trading P&L after fees |\n", formatSignedUSD(res.TotalNetProfit))
	fmt.Fprintf(&b, "| **Total Net Return** | **%+.2f%%** | %+.1f%% Annualized CAGR |\n", res.TotalReturnPct, res.CAGR)
	fmt.Fprintf(&b, "| **Max Drawdown** | **%.2f%%** | Peak to trough on marked equity |\n", res.MaxDrawdownPct)
	fmt.Fprintf(&b, "| **Sharpe Ratio** | **%.2f** | Annualized risk-adjusted return |\n", res.SharpeRatio)
	fmt.Fprintf(&b, "| **Sortino Ratio** | **%.2f** | Return per unit of downside deviation |\n", res.SortinoRatio)
	fmt.Fprintf(&b, "| **Calmar Ratio** | **%.2f** | CAGR / Max Drawdown ratio |\n", res.CalmarRatio)
	fmt.Fprintf(&b, "| **Win Rate** | **%.2f%%** | %d of %d closing fills with a net profit after entry and exit fees |\n", res.WinRatePct, res.WinningCloses, res.ClosingFills)
	fmt.Fprintf(&b, "| **Passive Fill Rate** | **%.2f%%** | Fills / quotes placed |\n", res.FillRatePct)
	fmt.Fprintf(&b, "| **Total Fills Executed** | %d | Passive fills |\n", res.TotalFills)
	fmt.Fprintf(&b, "| **Maker Fee Impact** | **%s** | Exchange maker rebates (+) / fees (-) |\n", formatSignedUSD(res.MakerRebatesEarnedUSD))
	fmt.Fprintf(&b, "| **Taker Fees Paid** | $%.2f | Hedging and stop-out fees |\n", res.TakerFeesPaidUSD)
	fmt.Fprintf(&b, "| **Net Fees Captured** | **%s** | Net exchange fee P&L |\n", formatSignedUSD(res.NetFeesCapturedUSD))
	fmt.Fprintf(&b, "| **Average Dynamic Leverage** | **%.2fx** | Mean applied leverage across active periods |\n\n", res.AvgDynamicLeverage)

	b.WriteString("### TCA Markout Edge Decomposition\n\n")
	b.WriteString("| Markout Horizon | Edge (bps) | Description |\n")
	b.WriteString("|---|---|---|\n")
	fmt.Fprintf(&b, "| **Gross Spread Capture** | **%+.2f bps** | Half-spread captured upon initial passive fill |\n", res.TCASpreadCaptureBps)
	fmt.Fprintf(&b, "| **+1s Post-Fill Markout** | **%+.2f bps** | Price drift 1 second after execution |\n", res.TCAMarkout1sBps)
	fmt.Fprintf(&b, "| **+5s Post-Fill Markout** | **%+.2f bps** | Price drift 5 seconds after execution |\n", res.TCAMarkout5sBps)
	fmt.Fprintf(&b, "| **+10s Post-Fill Markout** | **%+.2f bps** | Price drift 10 seconds after execution |\n", res.TCAMarkout10sBps)
	fmt.Fprintf(&b, "| **Adverse Selection Net** | **%.2f bps** | Spread capture minus the +10s markout |\n\n", res.AdverseSelectionBps)

	fmt.Fprintf(&b, "### Month-by-Month Breakdown (%s)\n\n", timeframe)
	b.WriteString("| Month | Start Equity | End Equity | Return % | Max DD % | Fills | Win Rate | Net Fees | VPIN | Mean Lev |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|---|---|\n")

	for _, m := range res.MonthlyBreakdown {
		fmt.Fprintf(&b, "| **%s** | $%.2f | $%.2f | %+.2f%% | %.2f%% | %d | %.1f%% | %s | %.2f | %.2fx |\n",
			m.Month, m.StartEquity, m.EndEquity, m.NetReturnPct, m.MaxDrawdownPct, m.TotalFills, m.WinRatePct, formatSignedUSD(m.NetFeesCapturedUSD), m.MeanVPIN, m.MeanLeverage)
	}
	b.WriteString("\n")

	b.WriteString("### Event Counts\n\n")
	for _, c := range res.CrashDefenseAudit {
		b.WriteString("- " + c + "\n")
	}
	b.WriteString("\n")

	if err := os.WriteFile(mdPath, []byte(b.String()), 0644); err != nil {
		return "", "", fmt.Errorf("write md report %s: %w", mdPath, err)
	}

	return mdPath, jsonPath, nil
}

// MonthlyTickPartition stores pre-loaded ticks for one calendar month in memory for zero-I/O parallel replay.
type MonthlyTickPartition struct {
	Month string
	File  string
	Ticks []AggTradeTick
}

// ExtractMonthLabel extracts "YYYY-MM" from a partition filename like "BTCUSDT-2024-01.pqbin" or "….pqbin.zst".
func ExtractMonthLabel(p string) string {
	base := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(p), ".zst"), ".pqbin")
	parts := strings.Split(base, "-")
	if len(parts) >= 3 {
		return fmt.Sprintf("%s-%s", parts[1], parts[2])
	}
	return base
}

// FindTickPartitions lists the monthly partitions of a symbol in dir, oldest first. A month stored both raw
// and compressed is listed once, compressed.
func FindTickPartitions(dir, sym string) ([]string, error) {
	byStem := make(map[string]string)
	for _, ext := range []string{".pqbin", ".pqbin.zst"} {
		files, err := filepath.Glob(filepath.Join(dir, sym+"-*"+ext))
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			byStem[strings.TrimSuffix(filepath.Base(f), ext)] = f
		}
	}
	out := make([]string, 0, len(byStem))
	for _, f := range byStem {
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return ExtractMonthLabel(out[i]) < ExtractMonthLabel(out[j]) })
	return out, nil
}

// LoadMonthlyPartitions loads all monthly .pqbin partition files concurrently into memory once.
func LoadMonthlyPartitions(files []string) ([]MonthlyTickPartition, error) {
	partitions := make([]MonthlyTickPartition, len(files))
	errs := make([]error, len(files))

	workers := runtime.NumCPU()
	if workers < 1 {
		workers = 1
	}
	if workers > len(files) && len(files) > 0 {
		workers = len(files)
	}

	jobs := make(chan int, len(files))
	for i := range files {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				fpath := files[idx]
				if err := RequireRealPartitions(files[idx : idx+1]); err != nil {
					errs[idx] = err
					continue
				}
				var ticks []AggTradeTick
				hdr, err := LoadPQBinFile(fpath, func(t *AggTradeTick) error {
					if ticks == nil {
						ticks = make([]AggTradeTick, 0, 45000)
					}
					ticks = append(ticks, *t)
					return nil
				})
				if err != nil {
					errs[idx] = fmt.Errorf("load %s: %w", fpath, err)
					continue
				}
				_ = hdr
				partitions[idx] = MonthlyTickPartition{
					Month: ExtractMonthLabel(fpath),
					File:  fpath,
					Ticks: ticks,
				}
			}
		}()
	}
	wg.Wait()

	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return partitions, nil
}

// ReplayPartitions replays pre-loaded monthly tick partitions through a fresh TickSimulator instance.
func ReplayPartitions(cfg TickSimConfig, partitions []MonthlyTickPartition) TickSimResult {
	sim := NewTickSimulator(cfg)
	monthlyMetrics := make([]MonthlyTickMetric, 0, len(partitions))

	for idx, part := range partitions {
		monthStartEquity := sim.currentEquity
		if idx == 0 {
			monthStartEquity = cfg.InitialCapital
			if monthStartEquity <= 0 {
				monthStartEquity = 1000.0
			}
		}
		var lastPrice float64
		for i := range part.Ticks {
			sim.ProcessTick(&part.Ticks[i])
			lastPrice = part.Ticks[i].Price
		}
		if lastPrice > 0 {
			sim.FlattenToCash(lastPrice)
		}
		m := sim.MonthlySnapshot(part.Month, monthStartEquity)
		monthlyMetrics = append(monthlyMetrics, m)
	}
	return sim.FinalizeResult(monthlyMetrics)
}

// GridSearchCandidate holds the evaluation metrics and composite score for a candidate parameter configuration.
type GridSearchCandidate struct {
	Rank              int           `json:"rank"`
	Config            TickSimConfig `json:"config"`
	Result            TickSimResult `json:"result"`
	CompositeScore    float64       `json:"composite_score"`
	PassesDrawdownCap bool          `json:"passes_drawdown_cap"`
}

// OptimalParamsConfig defines the serialized optimal parameter configuration consumed by live/paper engines.
type OptimalParamsConfig struct {
	Symbol           string  `json:"symbol"`
	Gamma            float64 `json:"gamma"`
	MinHalfSpreadBps float64 `json:"min_half_spread_bps"`
	ClipFraction     float64 `json:"clip_fraction"`
	BaseLeverage     float64 `json:"base_leverage"`
	MaxLeverageCap   float64 `json:"max_leverage_cap"`
	CompositeScore   float64 `json:"composite_score"`
	SharpeRatio      float64 `json:"sharpe_ratio"`
	MaxDrawdownPct   float64 `json:"max_drawdown_pct"`
	TotalReturnPct   float64 `json:"total_return_pct"`
	CAGR             float64 `json:"cagr_pct"`
	UpdatedAt        string  `json:"updated_at"`
}

// DefaultGridSearchCandidates varies gamma, min_half_spread_bps, clip_fraction and base_leverage around the
// baseline config. Base leverages above the configured cap are skipped and the cap is never raised.
func DefaultGridSearchCandidates(baseCfg TickSimConfig) []TickSimConfig {
	gammas := []float64{0.0005, 0.0015}
	minSpreads := []float64{0.85, 1.35}
	clipFracs := []float64{0.12, 0.20}
	levCap := baseCfg.MaxLeverage
	if levCap <= 0 {
		levCap = paper.MaxUnquarantinedLeverage
	}
	var baseLevs []float64
	for _, bl := range []float64{1.50, 2.40} {
		if bl <= levCap {
			baseLevs = append(baseLevs, bl)
		}
	}
	if len(baseLevs) == 0 {
		baseLevs = []float64{levCap}
	}

	candidates := make([]TickSimConfig, 0, len(gammas)*len(minSpreads)*len(clipFracs)*len(baseLevs))
	for _, g := range gammas {
		for _, ms := range minSpreads {
			for _, cf := range clipFracs {
				for _, bl := range baseLevs {
					c := baseCfg
					c.Gamma = g
					c.MinHalfSpreadBps = ms
					c.ClipFraction = cf
					c.BaseLeverage = bl
					c.MaxLeverage = levCap
					candidates = append(candidates, c)
				}
			}
		}
	}
	return candidates
}

func splitWalkForwardPartitions(partitions []MonthlyTickPartition) (trainParts, oosParts []MonthlyTickPartition) {
	if len(partitions) >= 4 {
		splitIdx := (len(partitions) * 2) / 3
		return partitions[:splitIdx], partitions[splitIdx+1:]
	}
	if len(partitions) >= 3 {
		splitIdx := (len(partitions) * 2) / 3
		return partitions[:splitIdx], partitions[splitIdx:]
	}
	return nil, nil // too few months for an out-of-sample test
}

// RunParallelGridSearch evaluates all candidate parameter configurations using Purged Walk-Forward
// Out-of-Sample (OOS) Validation (first 67% partitions = In-Sample calibration, last 33% partitions =
// strictly unseen Out-of-Sample test with a 1-partition purge gap) across runtime.NumCPU() workers.
// It returns nil with fewer than 3 partitions, which leave no unseen data to score on.
// Candidates are ranked by their Out-of-Sample Sharpe & Drawdown so in-sample overfitted models are rejected.
func RunParallelGridSearch(partitions []MonthlyTickPartition, candidates []TickSimConfig) []GridSearchCandidate {
	n := len(candidates)
	if n == 0 {
		return nil
	}

	// Split partitions into In-Sample (Train) and Out-of-Sample (OOS Test) with a 1-partition purge gap when >= 4 partitions exist
	trainParts, oosParts := splitWalkForwardPartitions(partitions)
	if len(trainParts) == 0 || len(oosParts) == 0 {
		return nil
	}

	results := make([]GridSearchCandidate, n)
	workers := runtime.NumCPU()
	if workers < 1 {
		workers = 1
	}
	if workers > n {
		workers = n
	}

	jobs := make(chan int, n)
	for i := 0; i < n; i++ {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				cfg := candidates[idx]
				trainRes := ReplayPartitions(cfg, trainParts)
				oosRes := ReplayPartitions(cfg, oosParts)
				fullRes := ReplayPartitions(cfg, partitions)

				// Strictly evaluate Out-of-Sample metrics: require positive OOS Sharpe and acceptable DD
				passesCap := oosRes.MaxDrawdownPct <= 12.0 && fullRes.MaxDrawdownPct <= 12.0 && oosRes.SharpeRatio > 0.0

				// Strict Out-of-Sample Overfitting Penalty (Bailey & López de Prado PBO formulation):
				// Never reward in-sample Sharpe! Penalize candidates whose in-sample performance diverges
				// from out-of-sample test performance (indicator of data snooping / curve-fitting).
				overfitRatio := 0.0
				if trainRes.SharpeRatio > oosRes.SharpeRatio && trainRes.SharpeRatio > 0.1 {
					overfitRatio = (trainRes.SharpeRatio - oosRes.SharpeRatio) / trainRes.SharpeRatio
				}
				// Composite score is strictly based on Out-Of-Sample Sharpe discounted by the overfit ratio
				oosScore := oosRes.SharpeRatio * (1.0 - math.Min(0.85, overfitRatio)) * (1.0 - oosRes.MaxDrawdownPct/100.0)
				if !passesCap {
					oosScore = -100.0
				}
				results[idx] = GridSearchCandidate{
					Config:            cfg,
					Result:            fullRes,
					CompositeScore:    oosScore,
					PassesDrawdownCap: passesCap,
				}
			}
		}()
	}
	wg.Wait()

	sort.SliceStable(results, func(i, j int) bool {
		if results[i].PassesDrawdownCap != results[j].PassesDrawdownCap {
			return results[i].PassesDrawdownCap
		}
		if math.Abs(results[i].CompositeScore-results[j].CompositeScore) > 1e-9 {
			return results[i].CompositeScore > results[j].CompositeScore
		}
		return results[i].Result.TotalReturnPct > results[j].Result.TotalReturnPct
	})

	for i := range results {
		results[i].Rank = i + 1
	}
	return results
}

// ErrNoQualifyingParams is returned when the best configuration fails the drawdown cap or has no positive
// out-of-sample Sharpe. Its leverage must never reach an engine, so nothing is written.
var ErrNoQualifyingParams = errors.New("no configuration passes the drawdown cap with a positive out-of-sample Sharpe")

// SaveOptimalParams writes the winning grid search configuration to JSON for hot-reload by live/paper engines.
// It refuses a configuration that did not pass, leaving any earlier file untouched.
func SaveOptimalParams(outPath string, winner GridSearchCandidate) error {
	if !winner.PassesDrawdownCap {
		return ErrNoQualifyingParams
	}
	if outPath == "" {
		return nil
	}
	_ = os.MkdirAll(filepath.Dir(outPath), 0755)
	payload := OptimalParamsConfig{
		Symbol:           winner.Config.Symbol,
		Gamma:            winner.Config.Gamma,
		MinHalfSpreadBps: winner.Config.MinHalfSpreadBps,
		ClipFraction:     winner.Config.ClipFraction,
		BaseLeverage:     winner.Config.BaseLeverage,
		MaxLeverageCap:   winner.Config.MaxLeverage,
		CompositeScore:   winner.CompositeScore,
		SharpeRatio:      winner.Result.SharpeRatio,
		MaxDrawdownPct:   winner.Result.MaxDrawdownPct,
		TotalReturnPct:   winner.Result.TotalReturnPct,
		CAGR:             winner.Result.CAGR,
		UpdatedAt:        time.Now().UTC().Format(time.RFC3339),
	}
	b, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	return AtomicWriteFile(outPath, b, 0644)
}
