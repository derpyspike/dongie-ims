// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"net"
	"reflect"
	"strings"
	"testing"

	ims "github.com/damonto/ims-go"
)

func mustIP(t *testing.T, s string) net.IP {
	t.Helper()
	ip := net.ParseIP(s)
	if ip == nil {
		t.Fatalf("bad IP %q", s)
	}
	return ip
}

// assertNoEmptyArgs fails on an empty argument: ip(8) rejects "" as if it were
// an address family or address.
func assertNoEmptyArgs(t *testing.T, cmds [][]string) {
	t.Helper()
	for _, c := range cmds {
		for i, arg := range c {
			if arg == "" {
				t.Fatalf("command %q has empty argument at %d", c, i)
			}
		}
	}
}

func indexOf(t *testing.T, cmds [][]string, want []string) int {
	t.Helper()
	for i, c := range cmds {
		if reflect.DeepEqual(c, want) {
			return i
		}
	}
	t.Fatalf("command %q not in %q", want, cmds)
	return -1
}

func TestReplaceCmdsIPv4(t *testing.T) {
	gw := "10.64.0.1"
	cmds, local, err := replaceCmds(ims.PDNNetworkInfo{
		LocalIPv4:   mustIP(t, "10.64.0.7"),
		IPv4Gateway: mustIP(t, gw),
	})
	if err != nil {
		t.Fatal(err)
	}
	if local.String() != "10.64.0.7" {
		t.Fatalf("local = %s", local)
	}
	assertNoEmptyArgs(t, cmds)
	// Every command for an IPv4 PDN must stay in IPv4 (never pass -6).
	for _, c := range cmds {
		if len(c) > 1 && c[1] == "-6" {
			t.Fatalf("IPv4 command carries -6: %q", c)
		}
	}
	host := []string{"ip", "route", "replace", gw, "dev", volteIface, "table", volteTable}
	def := []string{"ip", "route", "replace", "default", "via", gw, "dev", volteIface, "table", volteTable}
	if hi, di := indexOf(t, cmds, host), indexOf(t, cmds, def); hi > di {
		t.Fatalf("gateway host route (%d) must precede default route (%d): %q", hi, di, cmds)
	}
	addr := []string{"ip", "addr", "add", "10.64.0.7", "peer", gw, "dev", volteIface}
	indexOf(t, cmds, addr)
	for _, rule := range [][]string{
		{"ip", "rule", "add", "oif", volteIface, "lookup", volteTable, "priority", volteTable},
		{"ip", "rule", "add", "from", "10.64.0.7", "lookup", volteTable, "priority", volteTable},
	} {
		indexOf(t, cmds, rule)
	}
}

func TestReplaceCmdsIPv6(t *testing.T) {
	gw := "fd00:64::1"
	cmds, local, err := replaceCmds(ims.PDNNetworkInfo{
		LocalIPv6:   mustIP(t, "fd00:64::7"),
		IPv6Gateway: mustIP(t, gw),
	})
	if err != nil {
		t.Fatal(err)
	}
	if local.String() != "fd00:64::7" {
		t.Fatalf("local = %s", local)
	}
	assertNoEmptyArgs(t, cmds)
	// Every addr/route/rule command for an IPv6 PDN must carry -6.
	for _, c := range cmds {
		if len(c) > 1 && c[1] == "link" {
			continue
		}
		if len(c) < 2 || c[1] != "-6" {
			t.Fatalf("IPv6 command missing -6: %q", c)
		}
	}
	host := []string{"ip", "-6", "route", "replace", gw, "dev", volteIface, "table", volteTable}
	def := []string{"ip", "-6", "route", "replace", "default", "via", gw, "dev", volteIface, "table", volteTable}
	if hi, di := indexOf(t, cmds, host), indexOf(t, cmds, def); hi > di {
		t.Fatalf("gateway host route (%d) must precede default route (%d): %q", hi, di, cmds)
	}
	indexOf(t, cmds, []string{"ip", "-6", "addr", "add", "fd00:64::7", "peer", gw, "dev", volteIface})
	indexOf(t, cmds, []string{"ip", "-6", "rule", "add", "oif", volteIface, "lookup", volteTable, "priority", volteTable})
	indexOf(t, cmds, []string{"ip", "-6", "rule", "add", "from", "fd00:64::7", "lookup", volteTable, "priority", volteTable})
}

func TestReplaceCmdsDualStackPrefersIPv4(t *testing.T) {
	cmds, local, err := replaceCmds(ims.PDNNetworkInfo{
		LocalIPv4:   mustIP(t, "10.64.0.7"),
		IPv4Gateway: mustIP(t, "10.64.0.1"),
		LocalIPv6:   mustIP(t, "fd00:64::7"),
		IPv6Gateway: mustIP(t, "fd00:64::1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if local.String() != "10.64.0.7" {
		t.Fatalf("local = %s", local)
	}
	indexOf(t, cmds, []string{"ip", "route", "replace", "default", "via", "10.64.0.1", "dev", volteIface, "table", volteTable})
}

func TestReplaceCmdsNoAddress(t *testing.T) {
	if _, _, err := replaceCmds(ims.PDNNetworkInfo{}); err == nil {
		t.Fatal("expected error for a PDN without address and gateway")
	}
	if _, _, err := replaceCmds(ims.PDNNetworkInfo{LocalIPv6: mustIP(t, "fd00:64::7")}); err == nil {
		t.Fatal("expected error for a PDN without gateway")
	}
}

func TestCleanupCmds(t *testing.T) {
	cmds := cleanupCmds()
	assertNoEmptyArgs(t, cmds)
	for _, isV6 := range []bool{false, true} {
		for range 4 {
			indexOf(t, cmds, ipArgs(isV6, "rule", "del", "lookup", volteTable))
		}
		indexOf(t, cmds, ipArgs(isV6, "route", "flush", "table", volteTable))
	}
	indexOf(t, cmds, []string{"ip", "addr", "flush", "dev", volteIface})
	for _, c := range cmds {
		if strings.Contains(strings.Join(c, " "), "-6 -6") {
			t.Fatalf("repeated -6: %q", c)
		}
	}
}

func TestIPArgs(t *testing.T) {
	if got := ipArgs(false, "route", "show"); !reflect.DeepEqual(got, []string{"ip", "route", "show"}) {
		t.Fatalf("IPv4: %q", got)
	}
	if got := ipArgs(true, "route", "show"); !reflect.DeepEqual(got, []string{"ip", "-6", "route", "show"}) {
		t.Fatalf("IPv6: %q", got)
	}
}

func TestVoltePDNType(t *testing.T) {
	for in, want := range map[string]string{
		"":       defaultVoltePDNType,
		"ipv4":   "ipv4",
		"ipv6":   "ipv6",
		"ipv4v6": "ipv4v6",
	} {
		if got, err := voltePDNType(in); err != nil || got != want {
			t.Fatalf("%q: got %q, %v", in, got, err)
		}
	}
	if _, err := voltePDNType("ipv5"); err == nil {
		t.Fatal("expected error for unknown PDN type")
	}
}
