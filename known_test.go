// SPDX-License-Identifier: GPL-3.0-only

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Same vectors as dongie's src/phone.rs number_matching.
func TestNumberMatches(t *testing.T) {
	cases := []struct {
		contact, caller, cc string
		want                bool
	}{
		{"+34 600 11 22 33", "600112233", "34", true},
		{"+34600112233", "+34600112233", "49", true},
		{"+34600112233", "600112233", "49", true},
		{"+34600112233", "0034600112233", "34", true},
		{"+491701234567", "01701234567", "49", true},
		{"+491701234567", "01701234567", "34", true},
		{"600112233", "+34600112233", "34", true},
		{"600112233", "+49600112233", "34", false},
		{"01701234567", "+491701234567", "49", true},
		{"01701234567", "+491701234567", "34", false},
		{"600112233", "600112233", "34", true},
		{"0612345678", "+390612345678", "39", true},
		{"2025550123", "+12025550123", "1", true},
		{"12025550123", "+12025550123", "1", true},
		{"+34600112233", "+34600112234", "34", false},
		{"+34600112233", "+49600112233", "34", false},
		{"22123", "22123", "34", true},
		{"1234", "+491234", "49", false},
		{"", "", "34", false},
		{"600112233", "+34600112233", "", true},
		{"+34600112233", "600112233", "", true},
		{"600112233", "600112234", "", false},
	}
	for _, c := range cases {
		if got := numberMatches(c.contact, c.caller, c.cc); got != c.want {
			t.Errorf("numberMatches(%q, %q, %q) = %v, want %v", c.contact, c.caller, c.cc, got, c.want)
		}
	}
}

func TestKnownFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ims-known.json")
	if readKnown(p).isKnown("+34600112233") {
		t.Fatal("no file: nobody is known")
	}
	if err := os.WriteFile(p, []byte(`{"home_cc":"34","numbers":["600112233","+491701234567"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	k := readKnown(p)
	for caller, want := range map[string]bool{"+34600112233": true, "01701234567": true, "+34600999999": false, "": false} {
		if k.isKnown(caller) != want {
			t.Errorf("isKnown(%q) = %v, want %v", caller, !want, want)
		}
	}
}
