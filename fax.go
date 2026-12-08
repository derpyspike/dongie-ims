// SPDX-License-Identifier: GPL-3.0-only

package main

// faxGreeting synthesizes a fax machine answering a call (T.30, Group 3),
// 16 kHz mono, about 12 s, both sides of the exchange: CED (plain 2100 Hz),
// then the answerer's DIS, the caller's DCS and V.29 training check (TCF),
// the answerer's CFR, and the start of a page at 9600 bit/s. The control
// frames are real HDLC frames (flags, bit stuffing, FCS) in V.21 channel 2
// FSK, which is exactly what fax detectors look for. Deterministic.

import (
	"math"
	"math/rand/v2"
)

// hdlcBits: preamble flags, then each frame with bit stuffing and its FCS
// (CRC-16/X.25), each followed by a flag. Bits LSB first, as on the line.
func hdlcBits(preambleFlags int, frames ...[]byte) []byte {
	var bits []byte
	flag := func() {
		for _, b := range []byte{0, 1, 1, 1, 1, 1, 1, 0} {
			bits = append(bits, b)
		}
	}
	for range preambleFlags {
		flag()
	}
	for _, f := range frames {
		crc := uint16(0xffff)
		for _, b := range f {
			crc ^= uint16(b)
			for range 8 {
				if crc&1 != 0 {
					crc = crc>>1 ^ 0x8408
				} else {
					crc >>= 1
				}
			}
		}
		crc = ^crc
		ones := 0
		for _, b := range append(append([]byte{}, f...), byte(crc), byte(crc>>8)) {
			for i := range 8 {
				bit := b >> i & 1
				bits = append(bits, bit)
				if bit == 1 {
					if ones++; ones == 5 {
						bits = append(bits, 0) // stuffing
						ones = 0
					}
				} else {
					ones = 0
				}
			}
		}
		flag()
	}
	return bits
}

// v21 sends bits in V.21 channel 2 (mark 1650 Hz = 1, space 1850 Hz = 0),
// 300 bit/s, continuous phase.
func v21(bits []byte) []float64 {
	out := make([]float64, samples(float64(len(bits))/300))
	ph := 0.0
	for i := range out {
		f := 1850.0
		if bits[min(int(float64(i)*300/modemRate), len(bits)-1)] == 1 {
			f = 1650
		}
		ph += 2 * math.Pi * f / modemRate
		out[i] = math.Sin(ph)
	}
	return out
}

func faxGreeting() []int16 {
	s := &synth{rng: rand.New(rand.NewPCG(3, 0xfa))}
	g := 0.28
	// DIS: address, control (final frame), FCF 0x80, then the capabilities
	// (V.29 + V.27ter, fine resolution, A4, 2-D coding). DCS/CFR alike.
	dis := []byte{0xff, 0x13, 0x80, 0x00, 0xce, 0xf4, 0x80}
	dcs := []byte{0xff, 0x13, 0x83, 0x00, 0xc6, 0x84}
	cfr := []byte{0xff, 0x13, 0x84}

	s.add(tones(3.2, 2100, 2100, 1), g) // CED: the long whistle
	s.silence(0.075)
	s.add(v21(hdlcBits(38, dis)), g) // answerer: 1 s of flags + DIS, "brrrrt"
	s.silence(0.35)
	s.add(v21(hdlcBits(38, dcs)), g*0.7) // caller: DCS (quieter, far end)
	s.silence(0.08)
	s.add(qam(s.rng, 1.55, 1700), g*0.8) // caller: TCF, 1.5 s training check at 9600
	s.silence(0.25)
	s.add(v21(hdlcBits(38, cfr)), g) // answerer: CFR, "confirmed"
	s.silence(0.08)
	s.add(qam(s.rng, 0.25, 1700), g*0.9) // caller: V.29 training
	s.add(qam(s.rng, 2.6, 1700), g)      // ... and the page data hiss
	s.silence(0.3)
	return s.pcm
}
