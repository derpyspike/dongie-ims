// SPDX-License-Identifier: GPL-3.0-only

package main

// Known callers for "voicemail for unknown callers only". dongie writes
// ims-known.json (the SIM's country code and the contacts' numbers) next to
// the voicemail settings; the matching rules are the same as dongie's
// (src/phone.rs, and sameNumber in its page). Keep them in step.

import (
	"encoding/json"
	"os"
	"strings"
)

type knownFile struct {
	HomeCC  string   `json:"home_cc"`
	Numbers []string `json:"numbers"`
}

func readKnown(path string) knownFile {
	var k knownFile
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &k)
	}
	return k
}

// isKnown: is the caller one of the contacts? An empty (hidden) caller ID never is.
func (k knownFile) isKnown(caller string) bool {
	for _, c := range k.Numbers {
		if numberMatches(c, caller, k.HomeCC) {
			return true
		}
	}
	return false
}

func onlyDigits(n string) string {
	var b strings.Builder
	for _, r := range n {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isInternational(n string) bool {
	return strings.HasPrefix(strings.TrimSpace(n), "+") || strings.HasPrefix(onlyDigits(n), "00")
}

// international form without '+', "" when it can't be known.
func internationalForm(n, cc string) string {
	d := onlyDigits(n)
	if strings.HasPrefix(strings.TrimSpace(n), "+") {
		return d
	}
	if strings.HasPrefix(d, "00") {
		return d[2:]
	}
	if cc == "" || len(d) <= 5 {
		return ""
	}
	switch {
	case cc == "39":
		return "39" + d
	case cc == "1" && len(d) == 11 && d[0] == '1':
		return d
	}
	return cc + strings.TrimPrefix(d, "0")
}

// numberMatches: does caller belong to the contact number? cc is the SIM's
// country code ("" when unknown).
func numberMatches(contact, caller, cc string) bool {
	dc, dn := onlyDigits(contact), onlyDigits(caller)
	if dc == "" || dn == "" {
		return false
	}
	if len(dc) <= 5 || len(dn) <= 5 {
		return dc == dn
	}
	if a, b := internationalForm(contact, cc), internationalForm(caller, cc); a != "" && a == b {
		return true
	}
	ic, in := isInternational(contact), isInternational(caller)
	if ic && !in {
		full := internationalForm(contact, cc)
		nsn := strings.TrimPrefix(dn, "0")
		diff := len(full) - len(nsn)
		return len(nsn) >= 7 && strings.HasSuffix(full, nsn) && diff >= 1 && diff <= 3
	}
	if cc == "" {
		s, l := dc, dn
		if len(s) > len(l) {
			s, l = l, s
		}
		return s == l || (len(s) >= 9 && strings.HasSuffix(l, s))
	}
	if !ic && !in {
		return strings.TrimLeft(dc, "0") == strings.TrimLeft(dn, "0")
	}
	return false
}
