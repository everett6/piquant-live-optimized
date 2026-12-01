package alpha

import (
	"math/rand"
	"testing"
	"time"
)

func TestRangeWindowMatchesScan(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	var w RangeWindow
	var all []SnapshotPoint
	now := time.Unix(1_700_000_000, 0)
	px := 100.0
	for i := 0; i < 20000; i++ {
		now = now.Add(time.Duration(rng.Intn(1000)) * time.Millisecond)
		if rng.Intn(500) == 0 {
			now = now.Add(10 * time.Minute) // feed gap
		}
		px += float64(rng.Intn(5) - 2)
		w.Push(now, px)
		all = append(all, SnapshotPoint{now, px})
		cutoff := now.Add(-2 * time.Minute)
		cur := px + float64(rng.Intn(7)-3)
		wantHi, wantLo := cur, cur
		for j := len(all) - 1; j >= 0 && !all[j].Time.Before(cutoff); j-- {
			wantHi, wantLo = max(wantHi, all[j].Price), min(wantLo, all[j].Price)
		}
		if hi, lo := w.Range(cutoff, cur); hi != wantHi || lo != wantLo {
			t.Fatalf("step %d: %v %v want %v %v", i, hi, lo, wantHi, wantLo)
		}
	}
	if cap(w.hi.pts) > 4096 {
		t.Fatalf("queue grew to %d", cap(w.hi.pts))
	}
}

// The fine history holds about 8 minutes, so the longer horizons must come from the coarse one.
func TestMomentumTrackerLongHorizons(t *testing.T) {
	mt := NewMomentumTracker(2000)
	now := time.Unix(1_700_000_000, 0)
	price := 100.0
	var m MultiHorizonMomentum
	for i := 0; i < 25*3600*2; i++ { // 25 h, a tick every 500 ms, rising 1 bp of the start per minute
		now = now.Add(500 * time.Millisecond)
		price = 100 * (1 + 0.0001*float64(i)/120)
		m = mt.Update(price, now)
	}
	near := func(name string, got, minutes float64) {
		want := (price/(price-0.01*minutes) - 1) * 1e4
		if got < want*0.9 || got > want*1.1 {
			t.Errorf("%s = %.2f bps, want about %.2f", name, got, want)
		}
	}
	near("15m", m.Ret15mBps, 15)
	near("1h", m.Ret1hBps, 60)
	near("1d", m.Ret1dBps, 1440)
	near("range 15m", m.Atr15mBps, 15)
	if len(mt.coarse) > coarseCapacity+coarseCapacity/4 {
		t.Errorf("coarse history has %d points", len(mt.coarse))
	}
}
