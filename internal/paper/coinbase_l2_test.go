package paper

import (
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"

	"piquant-live/internal/engine"
	"piquant-live/internal/marketdata"
)

func l2SnapshotPayload(levels int) []byte {
	var bids, asks []string
	for i := 0; i < levels; i++ {
		bids = append(bids, fmt.Sprintf(`["%.2f","1.5"]`, 60000-float64(i)*0.5))
		asks = append(asks, fmt.Sprintf(`["%.2f","1.5"]`, 60001+float64(i)*0.5))
	}
	return []byte(`{"type":"snapshot","product_id":"BTC-USD","bids":[` + strings.Join(bids, ",") + `],"asks":[` + strings.Join(asks, ",") + `]}`)
}

func l2Ingestor() *CoinbaseStreamIngestor {
	c := NewCoinbaseStreamIngestor(CoinbaseStreamConfig{Products: []string{"BTC-USD"}}, engine.NewSPSCRing(64), nil)
	c.SetSymbolOrder([]string{"BTCUSDT"})
	return c
}

// A live BTC-USD book holds tens of thousands of levels, and an update arrives every 50 ms.
func BenchmarkCoinbaseL2Update(b *testing.B) {
	c := l2Ingestor()
	c.HandleStreamPayload(l2SnapshotPayload(20000))
	ups := make([][]byte, 64)
	rng := rand.New(rand.NewSource(1))
	for i := range ups {
		var ch []string
		for j := 0; j < 20; j++ {
			d := float64(rng.Intn(200)) * 0.5
			if j%2 == 0 {
				ch = append(ch, fmt.Sprintf(`["buy","%.2f","%d"]`, 60000-d, rng.Intn(3)))
			} else {
				ch = append(ch, fmt.Sprintf(`["sell","%.2f","%d"]`, 60001+d, rng.Intn(3)))
			}
		}
		ups[i] = []byte(`{"type":"l2update","product_id":"BTC-USD","changes":[` + strings.Join(ch, ",") + `]}`)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.HandleStreamPayload(ups[i%len(ups)])
	}
}

// The incremental book must show exactly what re-sorting a price->size map would.
func TestCoinbaseL2MatchesMapReference(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for round := 0; round < 20; round++ {
		c := l2Ingestor()
		ref := map[bool]map[string]float64{true: {}, false: {}}
		msg := func(n int, snap bool) string {
			var parts [2][]string
			var ch []string
			for i := 0; i < n; i++ {
				buy := rng.Intn(2) == 0
				side, px := "sell", fmt.Sprintf("%.2f", 101+float64(rng.Intn(150))*0.5)
				if buy {
					side, px = "buy", fmt.Sprintf("%.2f", 100-float64(rng.Intn(150))*0.5)
				}
				sz := float64(rng.Intn(4))
				if sz <= 0 {
					if !snap {
						delete(ref[buy], px)
					}
				} else {
					ref[buy][px] = sz
				}
				ch = append(ch, fmt.Sprintf(`["%s","%s","%g"]`, side, px, sz))
				k := 1
				if buy {
					k = 0
				}
				parts[k] = append(parts[k], fmt.Sprintf(`["%s","%g"]`, px, sz))
			}
			if snap {
				return `{"type":"snapshot","product_id":"BTC-USD","bids":[` + strings.Join(parts[0], ",") + `],"asks":[` + strings.Join(parts[1], ",") + `]}`
			}
			return `{"type":"l2update","product_id":"BTC-USD","changes":[` + strings.Join(ch, ",") + `]}`
		}
		c.HandleStreamPayload([]byte(msg(120, true))) // unsorted, with repeated prices
		for step := 0; step < 60; step++ {
			c.HandleStreamPayload([]byte(msg(1+rng.Intn(12), false)))
			got, ok := c.GetL2Book("BTCUSDT")
			if !ok {
				t.Fatal("no book")
			}
			check := func(buy bool, have []marketdata.PriceLevel) {
				var want []marketdata.PriceLevel
				for p, s := range ref[buy] {
					var f float64
					fmt.Sscanf(p, "%g", &f)
					want = append(want, marketdata.PriceLevel{Price: f, Size: s})
				}
				sort.Slice(want, func(i, j int) bool { return (want[i].Price > want[j].Price) == buy })
				if len(want) > marketdata.BookDepth {
					want = want[:marketdata.BookDepth]
				}
				if fmt.Sprint(want) != fmt.Sprint(have) {
					t.Fatalf("round %d step %d buy=%v\nwant %v\nhave %v", round, step, buy, want, have)
				}
			}
			check(true, got.Bids[:got.NumBids])
			check(false, got.Asks[:got.NumAsks])
		}
	}
}

func TestCoinbaseL2IgnoresBadLevelsAndDropsBookOnInvalidate(t *testing.T) {
	c := l2Ingestor()
	c.HandleStreamPayload([]byte(`{"type":"snapshot","product_id":"BTC-USD","bids":[["100","1"],["Inf","1"],["x","1"],["99","-1"]],"asks":[["101","1"],["NaN","1"],["0","1"]]}`))
	c.HandleStreamPayload([]byte(`{"type":"l2update","product_id":"BTC-USD","changes":[["buy","Inf","1"],["sell","-5","1"],["buy","98","0"]]}`))
	b, ok := c.GetL2Book("BTCUSDT")
	if !ok || b.NumBids != 1 || b.NumAsks != 1 || b.Bids[0].Price != 100 || b.Asks[0].Price != 101 {
		t.Fatalf("%v %+v", ok, b)
	}
	c.invalidateBooks()
	c.HandleStreamPayload([]byte(`{"type":"l2update","product_id":"BTC-USD","changes":[["buy","97","1"]]}`))
	if b, _ := c.GetL2Book("BTCUSDT"); b.Initialized || c.isL2Ready("BTCUSDT") {
		t.Fatal("an update must not revive a book without a new snapshot")
	}
	c.HandleStreamPayload(l2SnapshotPayload(3))
	if b, _ := c.GetL2Book("BTCUSDT"); b.NumBids != 3 || b.Bids[0].Price != 60000 {
		t.Fatalf("stale levels survived: %+v", b)
	}
}

// The fast parser may only ever say what encoding/json says, or decline.
func checkL2Parse(t *testing.T, p []byte) bool {
	t.Helper()
	prod, ch, ok := parseL2Update(p, nil)
	if !ok {
		return false
	}
	wantProd, want, wantOK := decodeL2Update(p, nil)
	if !wantOK || string(prod) != string(wantProd) || fmt.Sprint(ch) != fmt.Sprint(want) {
		t.Fatalf("%q\nfast %s %v\njson %s %v %v", p, prod, ch, wantProd, want, wantOK)
	}
	return true
}

func TestCoinbaseL2FastParseMatchesJSON(t *testing.T) {
	real := `{"type":"l2update","product_id":"SOL-USD","changes":[["buy","72.390","721.57248383"],["sell","63.370","0.00000000"]],"time":"2026-11-30T23:34:22.482584Z"}`
	for _, s := range []string{real, `{"type":"l2update","product_id":"BTC-USD","changes":[]}`,
		`{"type":"l2update","product_id":"BTC-USD","changes":[["buy","0","1"],["buy","1","0"]]}`} {
		if !checkL2Parse(t, []byte(s)) {
			t.Fatalf("fast path must take %s", s)
		}
	}
	rng := rand.New(rand.NewSource(3))
	taken := 0
	for i := 0; i < 200000; i++ { // mutate a real message
		b := []byte(real)
		for k := 1 + rng.Intn(3); k > 0 && len(b) > 0; k-- {
			j := rng.Intn(len(b))
			switch rng.Intn(4) {
			case 0:
				b[j] = `0123456789.,"[]{}:-eE buysl\`[rng.Intn(28)]
			case 1:
				b = append(b[:j], b[j+1:]...)
			case 2:
				b = append(b[:j], append([]byte{b[j]}, b[j:]...)...)
			case 3:
				b = b[:j+1]
			}
		}
		if checkL2Parse(t, b) {
			taken++
		}
	}
	if taken < 1000 {
		t.Fatalf("only %d mutants reached the fast path", taken)
	}
	if _, _, ok := parseL2Update([]byte(strings.Replace(real, `","`, `", "`, 1)), nil); ok {
		t.Fatal("another layout must go to encoding/json")
	}
}

func TestCoinbaseL2UpdateDoesNotAllocate(t *testing.T) {
	c := l2Ingestor()
	c.HandleStreamPayload(l2SnapshotPayload(50))
	up := []byte(`{"type":"l2update","product_id":"BTC-USD","changes":[["buy","60000.00","2.5"],["sell","60001.00","3"]],"time":"2026-11-30T23:34:22.482584Z"}`)
	c.HandleStreamPayload(up)
	if n := testing.AllocsPerRun(200, func() { c.HandleStreamPayload(up); c.ring.Pop() }); n > 0 {
		t.Fatalf("%v allocs", n)
	}
}

// A layout the fast parser declines must still update the book.
func TestCoinbaseL2UpdateFallsBackToJSON(t *testing.T) {
	c := l2Ingestor()
	c.HandleStreamPayload(l2SnapshotPayload(3))
	c.HandleStreamPayload([]byte(`{"product_id":"BTC-USD", "changes":[["buy","60000.50","7"]], "type":"l2update"}`))
	if b, _ := c.GetL2Book("BTCUSDT"); b.Bids[0].Price != 60000.5 || b.Bids[0].Size != 7 {
		t.Fatalf("%+v", b.Bids[0])
	}
}
