package house

import "math"

// whiteSatThreshold is the saturation (0..1) below which the white channel
// is used to render a colour. At or above it the white channel stays off and
// the colour comes from R, G and B alone.
const whiteSatThreshold = 0.10

// RGBWToHSB converts R, G, B and W channel levels (0..255) to hue (0..360
// degrees), saturation (0..100 %) and brightness (0..100 %).
//
// The white channel is added to each of R, G and B before converting, so it
// acts as desaturation. For frames with W == 0 or R == G == B == 0 the
// brightness equals the largest channel, as the plan specifies. A fully dark
// light has hue 0, saturation 0 and brightness 0.
//
// The mapping is uncalibrated: it assumes the four channels are linear and of
// equal strength.
func RGBWToHSB(r, g, b, w byte) (hue, sat, bri float64) {
	fr := math.Min(255, float64(r)+float64(w))
	fg := math.Min(255, float64(g)+float64(w))
	fb := math.Min(255, float64(b)+float64(w))
	mx := math.Max(fr, math.Max(fg, fb))
	mn := math.Min(fr, math.Min(fg, fb))
	if mx == 0 {
		return 0, 0, 0
	}
	bri = mx / 255 * 100
	delta := mx - mn
	sat = delta / mx * 100
	if delta == 0 {
		return 0, sat, bri
	}
	switch mx {
	case fr:
		hue = math.Mod((fg-fb)/delta, 6)
	case fg:
		hue = (fb-fr)/delta + 2
	default:
		hue = (fr-fg)/delta + 4
	}
	hue *= 60
	if hue < 0 {
		hue += 360
	}
	return hue, sat, bri
}

// HSBToRGBW converts hue (degrees), saturation (0..100 %) and brightness
// (0..100 %) to R, G, B and W channel levels (0..255). The largest of the
// result's R, G, B equals the brightness except for low saturations, where
// white takes over the common part of the colour (W = min of the RGB colour)
// and RGBWToHSB gives the same hue, saturation and brightness back.
func HSBToRGBW(hue, sat, bri float64) (r, g, b, w byte) {
	s := clamp(sat, 0, 100) / 100
	v := clamp(bri, 0, 100) / 100 * 255
	fr, fg, fb := hsvToRGB(hue, s, v)
	var fw float64
	if s < whiteSatThreshold {
		fw = math.Min(fr, math.Min(fg, fb))
		fr, fg, fb = fr-fw, fg-fw, fb-fw
	}
	return round8(fr), round8(fg), round8(fb), round8(fw)
}

// hsvToRGB converts hue (degrees), s (0..1) and v (0..255) to RGB (0..255).
func hsvToRGB(hue, s, v float64) (r, g, b float64) {
	hue = math.Mod(hue, 360)
	if hue < 0 {
		hue += 360
	}
	c := v * s
	x := c * (1 - math.Abs(math.Mod(hue/60, 2)-1))
	m := v - c
	switch {
	case hue < 60:
		r, g, b = c, x, 0
	case hue < 120:
		r, g, b = x, c, 0
	case hue < 180:
		r, g, b = 0, c, x
	case hue < 240:
		r, g, b = 0, x, c
	case hue < 300:
		r, g, b = x, 0, c
	default:
		r, g, b = c, 0, x
	}
	return r + m, g + m, b + m
}

func clamp(v, lo, hi float64) float64 { return math.Max(lo, math.Min(hi, v)) }

func round8(v float64) byte { return byte(math.Round(clamp(v, 0, 255))) }

// pctToLevel converts a percentage (0..100) to a Rako level (0..255).
func pctToLevel(pct float64) byte { return round8(clamp(pct, 0, 100) * 255 / 100) }

// levelToPct converts a Rako level (0..255) to a whole percentage (0..100).
func levelToPct(level int) int64 { return int64(math.Round(float64(level) * 100 / 255)) }
