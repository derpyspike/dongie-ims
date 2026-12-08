// SPDX-License-Identifier: GPL-3.0-only

package main

// modemGreeting synthesizes the sound of a dial-up modem answering a call
// (the "56K handshake"), 16 kHz mono, about 7 s. It is built from the real
// signals, simplified: V.25 answer tone with phase reversals (ANSam), V.8
// CM/JM in V.21 FSK, V.34 INFO0 in DPSK, the line probing tone comb, tone A/B
// and then the scrambled QAM training hiss. Deterministic (fixed seed), so it
// sounds the same on every call.

import (
	"math"
	"math/rand/v2"
)

const modemRate = 16000.0

type synth struct {
	pcm []int16
	rng *rand.Rand
}

func (s *synth) add(buf []float64, gain float64) {
	for i, x := range buf {
		// soft 5 ms edges so the segments don't click
		e := math.Min(1, math.Min(float64(i), float64(len(buf)-1-i))/80)
		s.pcm = append(s.pcm, int16(math.Max(-32767, math.Min(32767, x*gain*e*32767))))
	}
}

func (s *synth) silence(secs float64) { s.pcm = append(s.pcm, make([]int16, int(secs*modemRate))...) }

func samples(secs float64) int { return int(secs * modemRate) }

// ansam: 2100 Hz, 15 Hz amplitude modulation (20 %), phase reversal every 450 ms.
func ansam(secs float64) []float64 {
	out := make([]float64, samples(secs))
	for i := range out {
		t := float64(i) / modemRate
		ph := 0.0
		if int(t/0.45)%2 == 1 {
			ph = math.Pi
		}
		out[i] = (1 + 0.2*math.Sin(2*math.Pi*15*t)) / 1.2 * math.Sin(2*math.Pi*2100*t+ph)
	}
	return out
}

// fsk: V.21 at 300 baud, continuous phase, random bits.
func fsk(rng *rand.Rand, secs, mark, space float64) []float64 {
	out := make([]float64, samples(secs))
	ph, f, sym := 0.0, mark, -1
	for i := range out {
		if k := int(float64(i) * 300 / modemRate); k != sym {
			sym = k
			f = mark
			if rng.IntN(2) == 0 {
				f = space
			}
		}
		ph += 2 * math.Pi * f / modemRate
		out[i] = math.Sin(ph)
	}
	return out
}

// dpsk: carrier with a random 0/180° phase per symbol (V.34 INFO at 600 baud).
func dpsk(rng *rand.Rand, secs, carrier float64) []float64 {
	out := make([]float64, samples(secs))
	ph, sym := 0.0, -1
	for i := range out {
		if k := int(float64(i) * 600 / modemRate); k != sym {
			sym = k
			if rng.IntN(2) == 0 {
				ph += math.Pi
			}
		}
		out[i] = math.Sin(2*math.Pi*carrier*float64(i)/modemRate + ph)
	}
	return out
}

// probe: V.34 line probing, cosines at 150 Hz steps from 150 to 3750 Hz
// (without 900, 1200, 1800, 2400), the whole comb reversed every 160 ms
// when reverse is set.
func probe(secs float64, reverse bool) []float64 {
	out := make([]float64, samples(secs))
	var freqs []float64
	for f := 150.0; f <= 3750; f += 150 {
		if f != 900 && f != 1200 && f != 1800 && f != 2400 {
			freqs = append(freqs, f)
		}
	}
	for i := range out {
		t := float64(i) / modemRate
		sign := 1.0
		if reverse && int(t/0.16)%2 == 1 {
			sign = -1
		}
		v := 0.0
		for k, f := range freqs {
			// spread the phases so the comb doesn't add up into one click
			v += math.Cos(2*math.Pi*f*t + float64(k*k)*math.Pi/float64(len(freqs)))
		}
		out[i] = sign * v / math.Sqrt(float64(len(freqs))) / 2.5
	}
	return out
}

// tones: alternating pure tones (tone A 2400 Hz / tone B 1200 Hz).
func tones(secs, f1, f2, step float64) []float64 {
	out := make([]float64, samples(secs))
	for i := range out {
		t := float64(i) / modemRate
		f := f1
		if int(t/step)%2 == 1 {
			f = f2
		}
		out[i] = math.Sin(2 * math.Pi * f * t)
	}
	return out
}

// qam: scrambled data, random 16-QAM symbols at 2400 baud on a carrier
// (1800 Hz V.34-ish, 1700 Hz V.29 fax), raised-cosine interpolation between symbols: the familiar hiss.
func qam(rng *rand.Rand, secs, carrier float64) []float64 {
	out := make([]float64, samples(secs))
	per := modemRate / 2400
	lv := []float64{-3, -1, 1, 3}
	n := int(float64(len(out))/per) + 2
	si, sq := make([]float64, n), make([]float64, n)
	for k := range si {
		si[k], sq[k] = lv[rng.IntN(4)], lv[rng.IntN(4)]
	}
	for i := range out {
		x := float64(i) / per
		k := int(x)
		w := (1 - math.Cos(math.Pi*(x-float64(k)))) / 2
		iv, qv := si[k]*(1-w)+si[k+1]*w, sq[k]*(1-w)+sq[k+1]*w
		t := float64(i) / modemRate
		out[i] = (iv*math.Cos(2*math.Pi*carrier*t) - qv*math.Sin(2*math.Pi*carrier*t)) / 4.5
	}
	return out
}

func mix(a, b []float64, gb float64) []float64 {
	out := make([]float64, max(len(a), len(b)))
	for i := range out {
		if i < len(a) {
			out[i] += a[i]
		}
		if i < len(b) {
			out[i] += gb * b[i]
		}
	}
	return out
}

func modemGreeting() []int16 {
	s := &synth{rng: rand.New(rand.NewPCG(56, 0xdead))}
	g := 0.28
	s.add(ansam(2.2), g)                                                          // answer tone, "eeeee" with the wobbles
	s.add(mix(fsk(s.rng, 0.45, 1650, 1850), fsk(s.rng, 0.45, 980, 1180), 0.8), g) // V.8 JM over CM
	s.add(fsk(s.rng, 0.25, 1650, 1850), g)                                        // JM alone
	s.silence(0.08)
	s.add(dpsk(s.rng, 0.18, 2400), g)      // INFO0 answerer
	s.add(dpsk(s.rng, 0.18, 1200), g)      // INFO0 caller
	s.add(tones(0.3, 2400, 1200, 0.06), g) // tone A / tone B "bing-bong"
	s.add(probe(0.16, true), g)            // L1: the "bong"
	s.add(probe(0.55, false), g)           // L2
	s.silence(0.05)
	s.add(probe(0.16, true), g*0.8) // caller's probe
	s.add(probe(0.4, false), g*0.8)
	s.add(tones(0.2, 1200, 2400, 0.05), g)
	s.add(qam(s.rng, 0.9, 1800), g*1.1) // training: "kshhhh"
	s.add(mix(qam(s.rng, 0.35, 1800), dpsk(s.rng, 0.35, 1800), 0.4), g)
	s.add(qam(s.rng, 1.1, 1800), g*1.2) // final training, loudest
	s.silence(0.3)
	return s.pcm
}
