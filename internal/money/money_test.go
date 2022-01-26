package money

import (
	"math"
	"testing"
)

func TestP6_01_CheckedArithmetic(t *testing.T) {
	const top, bottom = math.MaxInt64, math.MinInt64
	for _, c := range []struct {
		a, b, want int64
		ok         bool
	}{
		{1, 2, 3, true}, {top, 0, top, true}, {top - 1, 1, top, true}, {top, 1, 0, false},
		{bottom, 0, bottom, true}, {bottom, -1, 0, false}, {top, bottom, -1, true}, {5, -5, 0, true}, {top, top, 0, false},
	} {
		if got, err := Add(c.a, c.b); (err == nil) != c.ok || got != c.want {
			t.Errorf("Add(%d, %d) = %d, %v", c.a, c.b, got, err)
		}
	}
	for _, c := range []struct {
		a, b, want int64
		ok         bool
	}{
		{0, top, 0, true}, {1, top, top, true}, {2, top, 0, false}, {1 << 32, 1 << 31, 0, false},
		{1 << 31, 1 << 31, 1 << 62, true}, {top, top, 0, false}, {-1, 2, 0, false},
	} {
		if got, err := Mul(c.a, c.b); (err == nil) != c.ok || got != c.want {
			t.Errorf("Mul(%d, %d) = %d, %v", c.a, c.b, got, err)
		}
	}
	for v, want := range map[int64]string{0: "CAD 0.00", 5: "CAD 0.05", 12500: "CAD 125.00", -7: "CAD -0.07", bottom: "CAD -92233720368547758.08"} {
		if got := Format("CAD", v); got != want {
			t.Errorf("Format(%d) = %q, want %q", v, got, want)
		}
	}
}
