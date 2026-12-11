// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"

	"dongie-ims/g722"
)

func wavPCM(rate uint32, ch uint16, pcm []int16) []byte {
	b := make([]byte, 44+2*len(pcm))
	copy(b, "RIFF")
	binary.LittleEndian.PutUint32(b[4:], uint32(36+2*len(pcm)))
	copy(b[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(b[16:], 16)
	binary.LittleEndian.PutUint16(b[20:], 1)
	binary.LittleEndian.PutUint16(b[22:], ch)
	binary.LittleEndian.PutUint32(b[24:], rate)
	binary.LittleEndian.PutUint16(b[34:], 16)
	copy(b[36:], "data")
	binary.LittleEndian.PutUint32(b[40:], uint32(2*len(pcm)))
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(b[44+2*i:], uint16(s))
	}
	return b
}

func TestVMConfig(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "vm.json")
	if c := readVMConfig(p); c.Mode != "off" || c.Greeting != "beep" || c.MaxSecs != 120 {
		t.Fatalf("defaults %+v", c)
	}
	_ = os.WriteFile(p, []byte(`{"mode":"delay","delay_secs":0,"greeting":"file","max_secs":9999,"persist":true}`), 0o644)
	c := readVMConfig(p)
	if c.Mode != "delay" || c.Delay != 1 || c.Greeting != "file" || c.MaxSecs != 300 || !c.Persist {
		t.Fatalf("clamped %+v", c)
	}
	_ = os.WriteFile(p, []byte(`{"mode":"rm -rf","greeting":"x"}`), 0o644)
	if c := readVMConfig(p); c.Mode != "off" || c.Greeting != "beep" {
		t.Fatalf("garbage %+v", c)
	}
}

func TestGreetingWAV(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "g.wav")
	_ = os.WriteFile(good, wavPCM(16000, 1, make([]int16, 16000)), 0o644)
	if pcm, err := readGreeting(good); err != nil || len(pcm) != 16000 {
		t.Fatalf("good: %d %v", len(pcm), err)
	}
	bad := filepath.Join(dir, "b.wav")
	_ = os.WriteFile(bad, wavPCM(44100, 2, make([]int16, 100)), 0o644)
	if _, err := readGreeting(bad); err == nil {
		t.Fatal("44.1 kHz stereo accepted")
	}
	long := filepath.Join(dir, "l.wav")
	_ = os.WriteFile(long, wavPCM(16000, 1, make([]int16, 16000*(greetMaxSecs+5))), 0o644)
	if pcm, _ := readGreeting(long); len(pcm) != 16000*greetMaxSecs {
		t.Fatalf("not capped: %d", len(pcm))
	}
}

func TestStoreWAVAndPrune(t *testing.T) {
	dir := t.TempDir()
	v := &voicemail{flashDir: dir}
	pcm := make([]int16, 16000) // 1 s
	code := g722.NewEncoder().Encode(nil, pcm)
	_ = os.WriteFile(filepath.Join(dir, "100-1.g722"), code, 0o640)
	_ = os.WriteFile(filepath.Join(dir, "100-1.json"), []byte(`{"id":"100-1","at":100,"secs":1}`), 0o640)
	w, err := v.wav("100-1")
	if err != nil || string(w[0:4]) != "RIFF" || binary.LittleEndian.Uint32(w[24:]) != 16000 || len(w) != 44+2*16000 {
		t.Fatalf("wav: %v len %d", err, len(w))
	}
	if _, err := v.wav("../etc/passwd"); err == nil {
		t.Fatal("path traversal accepted")
	}
	if l := v.list(); len(l) != 1 || l[0].ID != "100-1" {
		t.Fatalf("list %+v", l)
	}
	for i := 0; i < vmMaxCount+3; i++ {
		id := filepath.Join(dir, "200-"+string(rune('a'+i)))
		_ = os.WriteFile(id+".g722", []byte{1}, 0o640)
	}
	v.prune()
	n, _ := filepath.Glob(filepath.Join(dir, "*.g722"))
	if len(n) != vmMaxCount {
		t.Fatalf("prune left %d", len(n))
	}
	if !v.remove("100-1") && len(n) == vmMaxCount {
		// 100-1 may have been pruned as the oldest; either way it must be gone now
	}
	if _, ok := v.find("100-1"); ok {
		t.Fatal("still there")
	}
}

func TestModemGreeting(t *testing.T) {
	a, b := modemGreeting(), modemGreeting()
	if secs := float64(len(a)) / 16000; secs < 5 || secs > 10 {
		t.Fatalf("modem greeting is %.1f s, want 5-10 s", secs)
	}
	peak := 0
	for i := range a {
		if a[i] != b[i] {
			t.Fatal("modem greeting is not deterministic")
		}
		peak = max(peak, abs(int(a[i])))
	}
	if peak < 4000 || peak > 30000 {
		t.Fatalf("modem greeting peak %d, want 4000-30000 (audible, no clipping)", peak)
	}
	if c := readVMConfigFrom(t, `{"greeting":"modem"}`); c.Greeting != "modem" {
		t.Fatalf("greeting modem read back as %q", c.Greeting)
	}
}

func TestFaxGreeting(t *testing.T) {
	g := faxGreeting()
	if secs := float64(len(g)) / 16000; secs < 10 || secs > 15 {
		t.Fatalf("fax greeting is %.1f s, want 10-15 s", secs)
	}
	if c := readVMConfigFrom(t, `{"greeting":"fax"}`); c.Greeting != "fax" {
		t.Fatalf("greeting fax read back as %q", c.Greeting)
	}
}

// The FCS must come out right: a receiver checks the residue of frame+FCS,
// which for CRC-16/X.25 is always 0xF0B8.
func TestHDLCFrame(t *testing.T) {
	bits := hdlcBits(1, []byte{0xff, 0x13, 0x84})
	// drop the flags and unstuff
	body := bits[8 : len(bits)-8]
	var un []byte
	ones := 0
	for _, b := range body {
		if ones == 5 {
			ones = 0
			if b != 0 {
				t.Fatal("missing stuffed zero")
			}
			continue
		}
		un = append(un, b)
		if b == 1 {
			ones++
		} else {
			ones = 0
		}
	}
	if len(un) != 5*8 {
		t.Fatalf("got %d bits, want 40", len(un))
	}
	crc := uint16(0xffff)
	for _, b := range un {
		if (crc^uint16(b))&1 != 0 {
			crc = crc>>1 ^ 0x8408
		} else {
			crc >>= 1
		}
	}
	if crc != 0xf0b8 {
		t.Fatalf("FCS residue %#x, want 0xf0b8", crc)
	}
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func readVMConfigFrom(t *testing.T, js string) vmConfig {
	p := filepath.Join(t.TempDir(), "vm.json")
	if err := os.WriteFile(p, []byte(js), 0o600); err != nil {
		t.Fatal(err)
	}
	return readVMConfig(p)
}

// The recording covers the greeting too; vmLead says where the message starts.
func TestVMLead(t *testing.T) {
	first := time.Unix(1000, 0)
	end := func(secs float64) int64 { return first.Add(time.Duration(secs * float64(time.Second))).UnixNano() }
	for _, c := range []struct {
		name    string
		first   time.Time
		end     int64
		samples int
		want    int
	}{
		{"message after a 12.9 s greeting", first, end(12.9), 30 * 16000, 206400},
		{"hung up during the greeting", first, 0, 5 * 16000, 5 * 16000},
		{"greeting ended after the last audio", first, end(12.9), 8 * 16000, 8 * 16000},
		{"first audio only after the greeting", first, end(-2), 9 * 16000, 0},
		{"no audio at all", time.Time{}, end(12.9), 0, 0},
	} {
		if got := vmLead(c.first, c.end, c.samples); got != c.want {
			t.Errorf("%s: lead %d, want %d", c.name, got, c.want)
		}
	}
}
