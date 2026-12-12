package tearsheet

import (
	"math"
	"testing"
)

func TestPct_FormatsAFractionAsAPercentage(t *testing.T) {
	if got := pct(0.1234, 2); got != "12.34%" {
		t.Errorf("expected 12.34%%, got %q", got)
	}
	if got := signedPct(0.1234, 2); got != "+12.34%" {
		t.Errorf("expected +12.34%%, got %q", got)
	}
	if got := signedPct(-0.1234, 2); got != "-12.34%" {
		t.Errorf("expected -12.34%%, got %q", got)
	}
}

// TestPct_ShowsADashForANumberThatIsNotOne checks that a percentage
// that cannot be written down is shown as a dash rather than as a NaN
// or an infinity.
func TestPct_ShowsADashForANumberThatIsNotOne(t *testing.T) {
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if got := pct(v, 2); got != "—" {
			t.Errorf("expected a dash for %v, got %q", v, got)
		}
		if got := signedPct(v, 2); got != "—" {
			t.Errorf("expected a dash for %v, got %q", v, got)
		}
	}
}
