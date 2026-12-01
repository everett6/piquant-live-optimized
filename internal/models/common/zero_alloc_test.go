package common

import "testing"

// Every model call the live tick path makes, plus the ones alpha_loop.py may rewrite. An edit that allocates
// here fails `make test`, which is the gate alpha_loop.py runs before it deploys anything.
func TestHotPathModelsDoNotAllocate(t *testing.T) {
	var x [FeatureCount]float64
	for i := range x {
		x[i] = 0.1 * float64(i+1)
	}
	var preds [MaxEnsembleExperts]float64
	var rewards [NumMetaExperts]float64

	vpin := NewVPINCalculator(1, 50)
	kyle := NewKylesLambdaEstimator(0.05, 0.25)
	hedge := NewAdaHedgeEnsemble(7, 0.985)
	glft := NewGLFTMarketMaker(1e-3, 0.1, 1)
	cartea := NewCarteaJaimungalMM(0.1, 1.5, 0.02, 0.01, 0.001, 0.1, 60)
	conformal := NewSplitConformalCalibrator(0.1)
	funding := NewFundingCarryTracker(0.1, 0.0001)
	hawkes := NewOnlineHawkesEstimator(1, 0.5, 1)
	inv := NewInventoryAgingPolicy(1, 60, 0.1)
	leadlag := NewCrossVenueLeadLagTracker("A", "B")
	meta := NewAdaptiveMetaEnsemble(1e-3, 0.97, 0.1)

	px, ns := 90000.0, int64(1e18)
	for name, fn := range map[string]func(){
		"vpin":     func() { vpin.UpdateTrade(px, 0.3, true); _ = vpin.VPIN(); _ = vpin.CDF(); vpin.AdjustQuote(px-1, px+1) },
		"kyle":     func() { kyle.UpdateTrade(px, 0.3, false); _ = kyle.Lambda(); kyle.Impact(0.1) },
		"adahedge": func() { hedge.UpdateAndCombine(0.2, preds, preds); hedge.Combine(&preds) },
		"glft":     func() { glft.Quote(&x, 0.5); glft.Predict(&x) },
		"cartea":   func() { cartea.ComputeQuotes(px, 0.5, 0, 30, 0.1); cartea.Predict(&x) },
		"conformal": func() {
			conformal.Interval(1, 0.5)
			conformal.PassesConformalGate(1, 0.5, 0.1)
		},
		"funding": func() { funding.UpdatePrices(px, px-1, ns); funding.AnnualizedAPR(); funding.FundingSkewBps(1, 60) },
		"hawkes":  func() { hawkes.Update(ns, true, 0.3); hawkes.IntensityAt(ns); hawkes.BranchingRatio() },
		"inventory": func() {
			inv.OnFill(0.1, px, ns)
			inv.UrgencyPenalty(0.5, 60)
			inv.AdjustQuotes(px-1, px+1, px, 0.5, 60)
		},
		"leadlag": func() { leadlag.UpdatePrices(px, px-1, ns, ns); leadlag.Predict(&x) },
		"meta": func() {
			meta.UpdateSensors(1, 0.1, 0.5)
			meta.UpdateEdge(meta.Regime(), rewards)
			meta.Predict(&x)
		},
	} {
		tick := func() { px += 0.5; ns += 1e8; fn() }
		for range 1000 { // past warm-up, so lazily built buffers do not count
			tick()
		}
		if n := testing.AllocsPerRun(1000, tick); n != 0 {
			t.Errorf("%s: %v allocs per tick, want 0", name, n)
		}
	}
}
