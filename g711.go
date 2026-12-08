// SPDX-License-Identifier: GPL-3.0-only

package main

// G.711 (PCMU / PCMA) for phone apps that don't offer G.722. 8 kHz, one byte
// per sample; the 16 kHz side is resampled with the same simple filters as the
// AMR narrowband path.

func ulawEncode(s int16) byte {
	const bias, clip = 0x84, 32635
	v, sign := int(s), 0
	if v < 0 {
		v, sign = -v, 0x80
	}
	if v > clip {
		v = clip
	}
	v += bias
	exp := 7
	for mask := 0x4000; v&mask == 0 && exp > 0; mask >>= 1 {
		exp--
	}
	return ^byte(sign | exp<<4 | (v>>(exp+3))&0x0F)
}

func ulawDecode(u byte) int16 {
	u = ^u
	t := (int(u&0x0F)<<3 + 0x84) << ((u & 0x70) >> 4)
	if u&0x80 != 0 {
		return int16(0x84 - t)
	}
	return int16(t - 0x84)
}

func alawEncode(s int16) byte {
	v, sign := int(s), 0x80
	if v < 0 {
		v, sign = -v-1, 0
	}
	a := v >> 4
	if v >= 256 {
		exp := 7
		for mask := 0x4000; v&mask == 0 && exp > 1; mask >>= 1 {
			exp--
		}
		a = exp<<4 | (v>>(exp+3))&0x0F
	}
	return byte(a|sign) ^ 0x55
}

func alawDecode(a byte) int16 {
	a ^= 0x55
	t := int(a&0x0F) << 4
	switch seg := (a & 0x70) >> 4; seg {
	case 0:
		t += 8
	case 1:
		t += 0x108
	default:
		t = (t + 0x108) << (seg - 1)
	}
	if a&0x80 != 0 {
		return int16(t)
	}
	return int16(-t)
}

// resamp8 converts between 16 kHz and 8 kHz and keeps the filter state
// between frames.
type resamp8 struct {
	hist int16 // last 16 kHz input sample (down)
	last int16 // last 8 kHz input sample (up)
}

// down: 16 kHz -> 8 kHz with a [1 2 1]/4 low-pass before dropping samples.
func (r *resamp8) down(in []int16) []int16 {
	out := make([]int16, len(in)/2)
	prev := int32(r.hist)
	for i := range out {
		a, b := int32(in[2*i]), int32(in[2*i+1])
		out[i] = int16((prev + 2*a + b) / 4)
		prev = b
	}
	if len(in) > 0 {
		r.hist = in[len(in)-1]
	}
	return out
}

// up: 8 kHz -> 16 kHz by linear interpolation, appended to dst.
func (r *resamp8) up(dst []int16, in []int16) []int16 {
	prev := int32(r.last)
	for _, s := range in {
		v := int32(s)
		dst = append(dst, int16((prev+v)/2), s)
		prev = v
	}
	if len(in) > 0 {
		r.last = in[len(in)-1]
	}
	return dst
}
