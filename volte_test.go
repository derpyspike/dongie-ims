// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"context"
	"errors"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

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
	cmds, local, err := replaceCmds(volteIface, ims.PDNNetworkInfo{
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
	cmds, local, err := replaceCmds(volteIface, ims.PDNNetworkInfo{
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
	cmds, local, err := replaceCmds(volteIface, ims.PDNNetworkInfo{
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
	if _, _, err := replaceCmds(volteIface, ims.PDNNetworkInfo{}); err == nil {
		t.Fatal("expected error for a PDN without address and gateway")
	}
	if _, _, err := replaceCmds(volteIface, ims.PDNNetworkInfo{LocalIPv6: mustIP(t, "fd00:64::7")}); err == nil {
		t.Fatal("expected error for a PDN without gateway")
	}
}

func TestCleanupCmds(t *testing.T) {
	cmds := cleanupCmds(volteIface)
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

func TestSMDChannelForWwan(t *testing.T) {
	for in, want := range map[string]string{
		"wwan0": "DATA5_CNTL",
		"wwan1": "DATA6_CNTL",
		"wwan2": "DATA7_CNTL",
		"wwan3": "DATA8_CNTL",
		"wwan4": "DATA9_CNTL",
		"wwan5": "DATA12_CNTL",
		"wwan6": "DATA13_CNTL",
		"wwan7": "DATA14_CNTL",
	} {
		got, err := smdChannelForWwan(in)
		if err != nil || got != want {
			t.Fatalf("%q: got %q, %v (want %q)", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "eth0", "wwan", "wwan8", "wwan-1", "qmimux1"} {
		if _, err := smdChannelForWwan(bad); err == nil {
			t.Fatalf("expected error for %q", bad)
		}
	}
}

func TestHasGlobalAddr(t *testing.T) {
	ll := &net.IPNet{IP: mustIP(t, "fe80::1"), Mask: net.CIDRMask(64, 128)}
	lo := &net.IPNet{IP: mustIP(t, "127.0.0.1"), Mask: net.CIDRMask(8, 32)}
	if got := hasGlobalAddr([]net.Addr{ll, lo}); got != "" {
		t.Fatalf("link-local/loopback should not count as global: got %q", got)
	}
	v4 := &net.IPNet{IP: mustIP(t, "100.72.1.2"), Mask: net.CIDRMask(27, 32)}
	if got := hasGlobalAddr([]net.Addr{ll, v4}); got != "100.72.1.2" {
		t.Fatalf("got %q, want 100.72.1.2", got)
	}
	v6 := &net.IPNet{IP: mustIP(t, "2a0c:5a85::1"), Mask: net.CIDRMask(64, 128)}
	if got := hasGlobalAddr([]net.Addr{ll, v6}); got != "2a0c:5a85::1" {
		t.Fatalf("got %q, want 2a0c:5a85::1", got)
	}
}

func TestSelectVoLTEChannel(t *testing.T) {
	ctx := context.Background()
	allChannels := func(string) bool { return true }
	noErrEnsure := func(context.Context, string) error { return nil }

	t.Run("prefers_wwan1_when_free", func(t *testing.T) {
		iface, ch, err := selectVoLTEChannel(ctx, "", volteProbe{
			hasChannel: allChannels,
			ensure:     noErrEnsure,
			busyReason: func(context.Context, string) string { return "" },
		}, nil)
		if err != nil || iface != "wwan1" || ch != "DATA6_CNTL" {
			t.Fatalf("got (%q, %q, %v), want (wwan1, DATA6_CNTL, nil)", iface, ch, err)
		}
	})

	t.Run("skips_busy_wwan1_picks_wwan2", func(t *testing.T) {
		iface, ch, err := selectVoLTEChannel(ctx, "", volteProbe{
			hasChannel: allChannels,
			ensure:     noErrEnsure,
			busyReason: func(_ context.Context, name string) string {
				if name == "wwan1" {
					return "has address 100.72.0.5"
				}
				return ""
			},
		}, nil)
		if err != nil || iface != "wwan2" || ch != "DATA7_CNTL" {
			t.Fatalf("got (%q, %q, %v), want (wwan2, DATA7_CNTL, nil)", iface, ch, err)
		}
	})

	t.Run("skips_busy_wwan1_to_wwan4_picks_wwan5", func(t *testing.T) {
		iface, ch, err := selectVoLTEChannel(ctx, "", volteProbe{
			hasChannel: allChannels,
			ensure:     noErrEnsure,
			busyReason: func(_ context.Context, name string) string {
				switch name {
				case "wwan1", "wwan2", "wwan3", "wwan4":
					return "has address 100.72.0.5"
				}
				return ""
			},
		}, nil)
		if err != nil || iface != "wwan5" || ch != "DATA12_CNTL" {
			t.Fatalf("got (%q, %q, %v), want (wwan5, DATA12_CNTL, nil)", iface, ch, err)
		}
	})

	t.Run("refuses_explicit_busy_iface", func(t *testing.T) {
		_, _, err := selectVoLTEChannel(ctx, "wwan1", volteProbe{
			hasChannel: allChannels,
			ensure:     noErrEnsure,
			busyReason: func(context.Context, string) string { return "carries default route" },
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "refusing to use VoLTE interface wwan1") {
			t.Fatalf("expected refusal error, got %v", err)
		}
	})

	t.Run("explicit_free_wwan2", func(t *testing.T) {
		iface, ch, err := selectVoLTEChannel(ctx, "wwan2", volteProbe{
			hasChannel: allChannels,
			ensure:     noErrEnsure,
			busyReason: func(context.Context, string) string { return "" },
		}, nil)
		if err != nil || iface != "wwan2" || ch != "DATA7_CNTL" {
			t.Fatalf("got (%q, %q, %v), want (wwan2, DATA7_CNTL, nil)", iface, ch, err)
		}
	})

	t.Run("all_busy_fails_clearly", func(t *testing.T) {
		_, _, err := selectVoLTEChannel(ctx, "", volteProbe{
			hasChannel: allChannels,
			ensure:     noErrEnsure,
			busyReason: func(context.Context, string) string { return "has address 10.0.0.1" },
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "no free VoLTE wwan interface") {
			t.Fatalf("expected no-free error, got %v", err)
		}
	})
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

func TestLinkLost(t *testing.T) {
	addr := []net.Addr{&net.IPNet{IP: net.ParseIP("10.64.0.7"), Mask: net.CIDRMask(32, 32)}}
	ll := []net.Addr{&net.IPNet{IP: net.ParseIP("fe80::1"), Mask: net.CIDRMask(64, 128)}}
	up := net.FlagUp | net.FlagPointToPoint
	if r := linkLost(up, addr); r != "" {
		t.Errorf("up with the PDN address: %q", r)
	}
	if r := linkLost(net.FlagPointToPoint, addr); r != "interface is down" {
		t.Errorf("down (address still there, as after ModemManager's re-probe): %q", r)
	}
	if r := linkLost(up, ll); r != "interface lost its address" {
		t.Errorf("up with only a link-local address: %q", r)
	}
	if r := linkLost(up, nil); r != "interface lost its address" {
		t.Errorf("up without addresses: %q", r)
	}
}

func TestWaitModemSettled(t *testing.T) {
	ctx := context.Background()
	calls := 0
	ready := func(context.Context) error {
		calls++
		if calls < 3 {
			return errors.New("modem is \"\", not on LTE")
		}
		return nil
	}
	if err := waitModemSettled(ctx, time.Millisecond, time.Millisecond, time.Second, ready); err != nil || calls != 3 {
		t.Errorf("modem back on the third look: err %v, %d looks", err, calls)
	}
	never := func(context.Context) error { return errors.New("gone") }
	if err := waitModemSettled(ctx, time.Millisecond, time.Millisecond, 10*time.Millisecond, never); err == nil {
		t.Error("a modem that never comes back must be an error")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := waitModemSettled(cctx, time.Hour, time.Hour, time.Hour, never); err == nil {
		t.Error("a cancelled wait must return")
	}
}
