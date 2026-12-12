package house

import (
	"math"
	"testing"
)

func near(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

func TestRGBWToHSBPrimaries(t *testing.T) {
	tests := []struct {
		name       string
		r, g, b, w byte
		hue, sat   float64
		bri        float64
	}{
		{"off", 0, 0, 0, 0, 0, 0, 0},
		{"red", 255, 0, 0, 0, 0, 100, 100},
		{"green", 0, 255, 0, 0, 120, 100, 100},
		{"blue", 0, 0, 255, 0, 240, 100, 100},
		{"yellow", 255, 255, 0, 0, 60, 100, 100},
		{"white only", 0, 0, 0, 255, 0, 0, 100},
		{"half white", 0, 0, 0, 128, 0, 0, 50.2},
		{"half red", 128, 0, 0, 0, 0, 100, 50.2},
		{"all rgb", 255, 255, 255, 0, 0, 0, 100},
	}
	for _, tt := range tests {
		h, s, b := RGBWToHSB(tt.r, tt.g, tt.b, tt.w)
		if !near(s, tt.sat, 0.01) || !near(b, tt.bri, 0.1) || (tt.sat > 0 && !near(h, tt.hue, 0.01)) {
			t.Errorf("%s: got h=%.2f s=%.2f b=%.2f, want h=%.0f s=%.0f b=%.1f", tt.name, h, s, b, tt.hue, tt.sat, tt.bri)
		}
	}
}

func TestHSBToRGBWPrimaries(t *testing.T) {
	tests := []struct {
		name        string
		h, s, b     float64
		r, g, bl, w byte
	}{
		{"off", 0, 0, 0, 0, 0, 0, 0},
		{"red", 0, 100, 100, 255, 0, 0, 0},
		{"green", 120, 100, 100, 0, 255, 0, 0},
		{"blue", 240, 100, 100, 0, 0, 255, 0},
		{"white", 0, 0, 100, 0, 0, 0, 255},
		{"half white", 200, 0, 50, 0, 0, 0, 128},
		{"half green", 120, 100, 50, 0, 128, 0, 0},
	}
	for _, tt := range tests {
		r, g, b, w := HSBToRGBW(tt.h, tt.s, tt.b)
		if r != tt.r || g != tt.g || b != tt.bl || w != tt.w {
			t.Errorf("%s: got %d,%d,%d,%d want %d,%d,%d,%d", tt.name, r, g, b, w, tt.r, tt.g, tt.bl, tt.w)
		}
	}
}

func TestWhiteOnlyBelowThreshold(t *testing.T) {
	if _, _, _, w := HSBToRGBW(0, 50, 100); w != 0 {
		t.Errorf("saturated colour used white: %d", w)
	}
	if _, _, _, w := HSBToRGBW(0, 10, 100); w != 0 {
		t.Errorf("sat at the threshold used white: %d", w)
	}
	if _, _, _, w := HSBToRGBW(0, 5, 100); w == 0 {
		t.Error("desaturated colour did not use white")
	}
}

func TestHSBRoundTrip(t *testing.T) {
	for hue := 0.0; hue < 360; hue += 15 {
		for _, sat := range []float64{0, 4, 9, 10, 11, 25, 50, 75, 100} {
			for _, bri := range []float64{20, 50, 80, 100} {
				r, g, b, w := HSBToRGBW(hue, sat, bri)
				h2, s2, b2 := RGBWToHSB(r, g, b, w)
				// One 8-bit step in the largest channel is about 1/(2.55*bri)
				// of the range.
				step := 100 / (255 * bri / 100)
				if !near(b2, bri, 0.6) || !near(s2, sat, 1+2*step) {
					t.Errorf("h=%.0f s=%.0f b=%.0f -> %d,%d,%d,%d -> s=%.1f b=%.1f", hue, sat, bri, r, g, b, w, s2, b2)
				}
				// Hue is meaningless on a nearly grey colour.
				if sat >= 25 && math.Min(math.Abs(h2-hue), 360-math.Abs(h2-hue)) > 1+4*step {
					t.Errorf("h=%.0f s=%.0f b=%.0f -> %d,%d,%d,%d -> hue %.1f", hue, sat, bri, r, g, b, w, h2)
				}
			}
		}
	}
}

func TestRGBWRoundTripFromApp(t *testing.T) {
	// A test colour observed as "pinkish": R 60%, G 12%, B 30%, W 0.
	r, g, b := pctToLevel(60), pctToLevel(12), pctToLevel(30)
	h, s, br := RGBWToHSB(r, g, b, 0)
	r2, g2, b2, w2 := HSBToRGBW(h, s, br)
	for _, d := range []int{int(r2) - int(r), int(g2) - int(g), int(b2) - int(b)} {
		if d < -1 || d > 1 {
			t.Fatalf("got %d,%d,%d,%d from %d,%d,%d", r2, g2, b2, w2, r, g, b)
		}
	}
	if w2 != 0 {
		t.Errorf("saturated colour used white: %d", w2)
	}
}

func TestLevelPct(t *testing.T) {
	if got := pctToLevel(50); got != 128 {
		t.Errorf("pctToLevel(50) = %d", got)
	}
	if pctToLevel(0) != 0 || pctToLevel(100) != 255 || pctToLevel(150) != 255 || pctToLevel(-5) != 0 {
		t.Error("pctToLevel bounds")
	}
	if levelToPct(0) != 0 || levelToPct(255) != 100 || levelToPct(128) != 50 {
		t.Error("levelToPct")
	}
}
