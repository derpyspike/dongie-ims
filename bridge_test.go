// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"net"
	"testing"
)

func TestBridgeAllow(t *testing.T) {
	ip := func(s string) net.IP { return net.ParseIP(s) }

	// default: bridgeNets only
	def := bridgeIPFilter(nil)
	for _, c := range []struct {
		ip   string
		want bool
	}{
		{"100.64.1.2", true}, {"fd7a:115c:a1e0::1", true}, {"192.168.4.10", true}, {"192.168.5.10", true},
		{"10.0.0.251", false}, {"192.168.1.50", false}, {"127.0.0.1", false}, {"8.8.8.8", false},
	} {
		if got := def(ip(c.ip)); got != c.want {
			t.Errorf("default: %s allowed=%v, want %v", c.ip, got, c.want)
		}
	}
	if def(nil) {
		t.Error("nil IP allowed")
	}

	// extra CIDRs from -bridge-allow are added to bridgeNets
	extra, err := parseCIDRs([]string{"10.0.0.0/24", " 192.168.1.0/24 ", ""})
	if err != nil {
		t.Fatalf("-bridge-allow: %v", err)
	}
	f := bridgeIPFilter(extra)
	for _, c := range []struct {
		ip   string
		want bool
	}{
		{"10.0.0.251", true}, {"192.168.1.50", true}, {"100.64.1.2", true}, {"192.168.4.10", true},
		{"10.71.163.9", false}, {"8.8.8.8", false},
	} {
		if got := f(ip(c.ip)); got != c.want {
			t.Errorf("-bridge-allow: %s allowed=%v, want %v", c.ip, got, c.want)
		}
	}
}
