package marketdata

import (
	"fmt"
	"math"
	"math/rand"
	"strconv"
	"testing"
)

func checkFloat(t *testing.T, s string) {
	t.Helper()
	got, ok := ParseFastFloat([]byte(s))
	want, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsInf(want, 0) {
		if ok {
			t.Fatalf("%q: accepted as %v, strconv says %v", s, got, err)
		}
		return
	}
	if !ok || math.Float64bits(got) != math.Float64bits(want) {
		t.Fatalf("%q: got %v %v want %v", s, got, ok, want)
	}
}

func TestParseFastFloatMatchesStrconv(t *testing.T) {
	for _, s := range []string{"0", "-0", "0.1", "0.3", "1.", ".5", "00012.50", "59531.00", "0.00017308", "11379.60000000",
		"9007199254740993", "18446744073709551617", "123456789012345678901234.5", "0.000000000000000000000000012345",
		"1e22", "1e23", "1.7976931348623157e308", "-12.5e-3", "99999999999999999999.99999999"} {
		checkFloat(t, s)
	}
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 300000; i++ {
		switch i % 4 {
		case 0:
			checkFloat(t, strconv.FormatFloat(rng.ExpFloat64()*60000, 'f', rng.Intn(12), 64))
		case 1:
			checkFloat(t, fmt.Sprintf("%d.%d", rng.Uint64()>>uint(rng.Intn(64)), rng.Uint64()>>uint(rng.Intn(64))))
		case 2:
			checkFloat(t, strconv.FormatFloat(math.Exp(rng.NormFloat64()*40), 'g', -1, 64))
		case 3:
			checkFloat(t, strconv.FormatFloat(-rng.Float64(), 'f', -1, 64))
		}
	}
	for _, s := range []string{"", ".", "-", "1.2.3", "1e", "1e+", "abc", "1_0", "0x10", "NaN", "Inf", "1 2"} {
		if v, ok := ParseFastFloat([]byte(s)); ok {
			t.Fatalf("%q accepted as %v", s, v)
		}
	}
}

func TestParseFastIntegersRefuseOverflow(t *testing.T) {
	if v, ok := ParseFastUint([]byte("18446744073709551615")); !ok || v != math.MaxUint64 {
		t.Fatal(v, ok)
	}
	for _, s := range []string{"18446744073709551616", "99999999999999999999999"} {
		if v, ok := ParseFastUint([]byte(s)); ok {
			t.Fatalf("%s wrapped to %d", s, v)
		}
	}
	if v, ok := ParseFastInt([]byte("9223372036854775808")); ok {
		t.Fatalf("wrapped to %d", v)
	}
}
