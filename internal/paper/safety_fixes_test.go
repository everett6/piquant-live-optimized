package paper

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"piquant-live/internal/engine"
)

func TestHotReloadNeverExceedsConfiguredCapOrPins(t *testing.T) {
	c := NewDynamicLeverageController(DynamicLeverageConfig{BaseLeverage: 1, MaxLeverage: 2, ClipFraction: 0.2})
	c.UpdateCloudParams(4, 5, 0.3)
	if c.cfg.MaxLeverage != 2 || c.cfg.BaseLeverage != 2 {
		t.Fatalf("cap exceeded: %+v", c.cfg)
	}
	c.UpdateCloudParams(0, 1.5, 0) // lowering the cap pulls the base down with it
	if c.cfg.MaxLeverage != 1.5 || c.cfg.BaseLeverage != 1.5 {
		t.Fatalf("lower cap not applied: %+v", c.cfg)
	}
	c.UpdateCloudParams(0, 5, 0)
	if c.cfg.MaxLeverage != 2 {
		t.Fatalf("cap must recover only to the configured value: %+v", c.cfg)
	}

	dir := t.TempDir()
	cfg := testDryRunConfig(dir)
	cfg.Symbols = []string{"BTCUSDT"}
	cfg.BaseLeverage, cfg.MaxLeverage, cfg.ClipFraction = 1, 2, 0.1
	cfg.PinBaseLeverage, cfg.PinMaxLeverage, cfg.PinClipFraction = true, true, true
	eng, err := NewDryRunEngine(cfg, engine.NewSPSCRing(64), nil)
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"min_half_spread_bps": 7.5, "base_leverage": 1.9, "max_leverage_cap": 1.95, "clip_fraction": 0.3}`)
	if err := os.WriteFile(filepath.Join(dir, "optimal_params.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	eng.maybeReloadCloudParams()
	if eng.minHalfSpreadFloorBps != 7.5 {
		t.Fatal("file was not loaded, so the pins were not tested")
	}
	if l := eng.leverageCtrl.cfg; l.BaseLeverage != 1 || l.MaxLeverage != 2 || l.ClipFraction != 0.1 {
		t.Fatalf("explicit flags overridden by the file: %+v", l)
	}
}

func matchOne(eng *DryRunEngine, ords []*ActiveMakerOrder, price, size float64) {
	now := time.Now()
	eng.mu.Lock()
	eng.lastTickTime = now
	eng.activeOrders["BTCUSDT"] = ords
	eng.mu.Unlock()
	eng.matchMakerOrders("BTCUSDT", price, size, 2, now)
}

func bid(size, queue float64) *ActiveMakerOrder {
	return &ActiveMakerOrder{Symbol: "BTCUSDT", Side: "BUY", Price: 50000, Size: size, QueueAhead: queue}
}

func posSize(eng *DryRunEngine) float64 {
	if p := eng.state.Positions["BTCUSDT"]; p != nil {
		return p.Size
	}
	return 0
}

func TestMakerOrdersFillOnlyVolumeLeftAfterQueue(t *testing.T) {
	eng := newExitTestEngine(t, nil)
	o := bid(0.01, 1.0)
	matchOne(eng, []*ActiveMakerOrder{o}, 50000, 0.6)
	if posSize(eng) != 0 || math.Abs(o.QueueAhead-0.4) > 1e-9 {
		t.Fatalf("filled inside the queue: pos=%v queue=%v", posSize(eng), o.QueueAhead)
	}
	matchOne(eng, []*ActiveMakerOrder{o}, 50000, 0.404)
	if math.Abs(posSize(eng)-0.004) > 1e-9 || math.Abs(o.Size-0.006) > 1e-9 || o.QueueAhead != 0 {
		t.Fatalf("want 0.004 filled, 0.006 left at the front: pos=%v %+v", posSize(eng), o)
	}
	if n := len(eng.activeOrders["BTCUSDT"]); n != 1 {
		t.Fatalf("remainder dropped, %d orders", n)
	}
	matchOne(eng, []*ActiveMakerOrder{o}, 50000, 5)
	if math.Abs(posSize(eng)-0.01) > 1e-9 || len(eng.activeOrders["BTCUSDT"]) != 0 {
		t.Fatalf("order not completed: pos=%v", posSize(eng))
	}
}

func TestMakerOrdersShareTradeVolumeAndSweepsFillFully(t *testing.T) {
	eng := newExitTestEngine(t, nil)
	matchOne(eng, []*ActiveMakerOrder{bid(0.01, 0), bid(0.01, 0)}, 50000, 0.015)
	if math.Abs(posSize(eng)-0.015) > 1e-9 {
		t.Fatalf("filled more than traded: %v", posSize(eng))
	}
	eng = newExitTestEngine(t, nil)
	matchOne(eng, []*ActiveMakerOrder{bid(0.01, 3)}, 49990, 0.001)
	if math.Abs(posSize(eng)-0.01) > 1e-9 {
		t.Fatalf("a print below our bid means we were filled: %v", posSize(eng))
	}
}

func TestMakerOrdersFillWholeContractsOnly(t *testing.T) {
	eng := newExitTestEngine(t, func(c *DryRunConfig) {
		if err := ApplyRegionProfile(c, RegionUSFutures); err != nil {
			t.Fatal(err)
		}
	})
	o := bid(0.02, 0)
	matchOne(eng, []*ActiveMakerOrder{o}, 50000, 0.006)
	if posSize(eng) != 0 || math.Abs(o.PendingFill-0.006) > 1e-9 {
		t.Fatalf("fractional contract filled: pos=%v %+v", posSize(eng), o)
	}
	matchOne(eng, []*ActiveMakerOrder{o}, 50000, 0.006)
	if math.Abs(posSize(eng)-0.01) > 1e-9 || math.Abs(o.Size-0.01) > 1e-9 || math.Abs(o.PendingFill-0.002) > 1e-9 {
		t.Fatalf("want one contract: pos=%v %+v", posSize(eng), o)
	}
	matchOne(eng, []*ActiveMakerOrder{o}, 50000, 0.008)
	if math.Abs(posSize(eng)-0.02) > 1e-9 || len(eng.activeOrders["BTCUSDT"]) != 0 {
		t.Fatalf("second contract missing: pos=%v %+v", posSize(eng), o)
	}
}
