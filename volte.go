// SPDX-License-Identifier: GPL-3.0-only

package main

// VoLTE: IMS over the LTE data connection, through a modem SMD QMI control
// channel (DATA5_CNTL..DATA14_CNTL, rpmsg.go) and its paired bam-dmux netdev
// (wwanN; wwan1..wwan7 are scanned by default). Verified on a UZ801 with
// Orange ES (2026-11-26): registration in ~1 s, incoming call with AMR-WB.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"time"

	ims "github.com/damonto/ims-go"
	"github.com/damonto/ims-go/lte"
	"github.com/damonto/wwan-go/cdcwdm"
	"github.com/damonto/wwan-go/qcom"
	"github.com/damonto/wwan-go/qcom/qmi"
	simcard "github.com/damonto/wwan-go/sim/card"
)

const (
	volteIface    = "wwan1"
	volteAPN      = "ims"
	volteTable    = "1006" // policy routing table for sockets on wwan1
	volteNetns    = "null" // OpenStick-Builder parks wwan1-7 there (rc.local)
	volteDuplexTD = 36000  // EARFCN >= this (bands 33-48) is TDD, below FDD

	// defaultVoltePDNType is dual stack: wwan-go's OpenIMSPDN retries with the
	// family the network allows (verbose reasons 6,50 / 6,51) when the modem
	// restricts the call, so IPv4-only and IPv6-only IMS APNs both work.
	defaultVoltePDNType = "ipv4v6"
)

func run(ctx context.Context, args ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, args[0], args[1:]...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// mmKV reads `mmcli -m any -K` into a map.
func mmKV(ctx context.Context) map[string]string {
	out, _ := run(ctx, "mmcli", "-m", "any", "-K")
	m := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok {
			m[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return m
}

// lteReady: the modem is registered/connected on LTE (VoLTE needs it).
func lteReady(ctx context.Context) error {
	m := mmKV(ctx)
	st := m["modem.generic.state"]
	if st != "registered" && st != "connected" && st != "connecting" && st != "disconnecting" {
		return fmt.Errorf("modem is %q, not on LTE", st)
	}
	if m["modem.generic.access-technologies.value[1]"] != "lte" {
		return fmt.Errorf("modem uses %q, not LTE", m["modem.generic.access-technologies.value[1]"])
	}
	return nil
}

// waitModemSettled waits out ModemManager's reaction to a new rpmsg device
// node on the modem. Even with the ignore rule (deploy/78-mm-ignore-rpmsg-ept.rules)
// ModemManager probes the modem again: a few seconds after the node appears it
// drops its modem object, which takes the modem's network interfaces down
// (also the one the IMS PDN was just put on) and reconnects the internet a
// little later. So: give it time to start, then wait until the modem is back
// on LTE. Happens once per channel and boot; the node stays afterwards.
func waitModemSettled(ctx context.Context, start, poll, limit time.Duration, ready func(context.Context) error) error {
	sleep := func(d time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
			return nil
		}
	}
	if err := sleep(start); err != nil {
		return err
	}
	deadline := time.Now().Add(limit)
	for {
		err := ready(ctx)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("modem did not come back after the new QMI channel: %w", err)
		}
		if err := sleep(poll); err != nil {
			return err
		}
	}
}

// linkLost explains why an interface with these flags and addresses can't
// carry the IMS PDN any more ("" = it can).
func linkLost(flags net.Flags, addrs []net.Addr) string {
	if flags&net.FlagUp == 0 {
		return "interface is down"
	}
	if hasGlobalAddr(addrs) == "" {
		return "interface lost its address"
	}
	return ""
}

// volteLinkLost checks the IMS interface (see linkLost). Something else on
// the system can take it down under a registered session (ModemManager does
// when it probes the modem again); ims-go doesn't notice, and calls would
// have no route.
func volteLinkLost(iface string) string {
	ifi, err := net.InterfaceByName(iface)
	if err != nil {
		return "interface is gone"
	}
	addrs, err := ifi.Addrs()
	if err != nil {
		return ""
	}
	return linkLost(ifi.Flags, addrs)
}

// qmiValue returns the value of `label: 'value'` in qmicli output.
func qmiValue(out, label string) string {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, label+":"); ok {
			return strings.Trim(strings.TrimSpace(v), "'")
		}
	}
	return ""
}

// accessNetworkInfo builds the P-Access-Network-Info header value from the
// serving LTE cell, e.g. "3GPP-E-UTRAN-FDD;utran-cell-id-3gpp=21403" + TAC
// (4 hex) + E-UTRAN cell ID (7 hex). Format as in damonto/sigmo.
func accessNetworkInfo(ctx context.Context, qmiDev string) (string, error) {
	op := mmKV(ctx)["modem.3gpp.operator-code"]
	if len(op) < 5 || op == "--" {
		return "", errors.New("serving network code unknown")
	}
	ss, err := run(ctx, "qmicli", "-p", "-d", qmiDev, "--nas-get-serving-system")
	if err != nil {
		return "", fmt.Errorf("serving system: %w", err)
	}
	tac, err1 := strconv.ParseUint(qmiValue(ss, "LTE tracking area code"), 10, 16)
	cell, err2 := strconv.ParseUint(qmiValue(ss, "3GPP cell ID"), 10, 28)
	if err1 != nil || err2 != nil {
		return "", errors.New("serving LTE cell (TAC / cell ID) unknown")
	}
	duplex := "FDD"
	if rf, err := run(ctx, "qmicli", "-p", "-d", qmiDev, "--nas-get-rf-band-info"); err == nil {
		if ch, err := strconv.Atoi(qmiValue(rf, "Active Channel")); err == nil && ch >= volteDuplexTD && ch < 65536 {
			duplex = "TDD"
		}
	}
	return lte.NormalizeAccessNetworkInfo(fmt.Sprintf("3GPP-E-UTRAN-%s;utran-cell-id-3gpp=%s%04X%07X", duplex, op, tac, cell))
}

// ensureIface brings iface into the main network namespace if the image
// parked it in the "null" one (OpenStick-Builder).
func ensureIface(ctx context.Context, iface string) error {
	if _, err := run(ctx, "ip", "link", "show", iface); err == nil {
		return nil
	}
	if out, err := run(ctx, "ip", "netns", "exec", volteNetns, "ip", "link", "set", iface, "netns", "1"); err != nil {
		return fmt.Errorf("%s not found (also not in netns %s): %s", iface, volteNetns, out)
	}
	return nil
}

// isOwnedByVolte reports whether policy routing table volteTable already has an
// oif rule for iface (left behind by a previous dongie-ims session).
func isOwnedByVolte(ctx context.Context, iface string) bool {
	wantOif := "oif " + iface
	wantTbl := "lookup " + volteTable
	for _, isV6 := range []bool{false, true} {
		out, err := run(ctx, ipArgs(isV6, "rule", "show")...)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(out, "\n") {
			if strings.Contains(line, wantOif) && strings.Contains(line, wantTbl) {
				return true
			}
		}
	}
	return false
}

// hasGlobalAddr returns the first global unicast IP assigned to addrs, or "".
func hasGlobalAddr(addrs []net.Addr) string {
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip != nil && ip.IsGlobalUnicast() {
			return ip.String()
		}
	}
	return ""
}

// ifaceBusyReason returns a non-empty explanation when iface carries a live
// non-IMS address or default route so VoLTE will never flush the system uplink.
func ifaceBusyReason(ctx context.Context, iface string) string {
	if isOwnedByVolte(ctx, iface) {
		return ""
	}
	for _, isV6 := range []bool{false, true} {
		if out, err := run(ctx, ipArgs(isV6, "route", "show", "default", "dev", iface)...); err == nil && strings.TrimSpace(out) != "" {
			return "carries default route"
		}
	}
	ifi, err := net.InterfaceByName(iface)
	if err != nil {
		return ""
	}
	if addrs, err := ifi.Addrs(); err == nil {
		if ip := hasGlobalAddr(addrs); ip != "" {
			return "has address " + ip
		}
	}
	return ""
}

type volteProbe struct {
	hasChannel func(channel string) bool
	ensure     func(ctx context.Context, iface string) error
	busyReason func(ctx context.Context, iface string) string
}

// selectVoLTEChannel picks the bam-dmux netdev and paired SMD QMI control
// channel for VoLTE. When requested is empty, it scans wwan1..wwan7 and picks
// the first free channel whose interface is not carrying another uplink.
func selectVoLTEChannel(ctx context.Context, requested string, p volteProbe, log *slog.Logger) (string, string, error) {
	if requested != "" {
		ch, err := smdChannelForWwan(requested)
		if err != nil {
			return "", "", err
		}
		if !p.hasChannel(ch) {
			return "", "", fmt.Errorf("VoLTE interface %s requires SMD channel %s, which is not present", requested, ch)
		}
		if err := p.ensure(ctx, requested); err != nil {
			return "", "", err
		}
		if reason := p.busyReason(ctx, requested); reason != "" {
			return "", "", fmt.Errorf("refusing to use VoLTE interface %s: %s", requested, reason)
		}
		return requested, ch, nil
	}
	var skipped []string
	for n := 1; n <= volteMaxWwan; n++ {
		iface := fmt.Sprintf("wwan%d", n)
		ch := wwanSMDChannels[n]
		if !p.hasChannel(ch) {
			continue
		}
		if reason := p.busyReason(ctx, iface); reason != "" {
			if log != nil {
				log.Info("skipping busy VoLTE interface", "iface", iface, "smd", ch, "reason", reason)
			}
			skipped = append(skipped, fmt.Sprintf("%s (%s)", iface, reason))
			continue
		}
		if err := p.ensure(ctx, iface); err != nil {
			skipped = append(skipped, fmt.Sprintf("%s (%v)", iface, err))
			continue
		}
		if reason := p.busyReason(ctx, iface); reason != "" {
			skipped = append(skipped, fmt.Sprintf("%s (%s)", iface, reason))
			continue
		}
		return iface, ch, nil
	}
	if len(skipped) > 0 {
		return "", "", fmt.Errorf("no free VoLTE wwan interface found (tried: %s)", strings.Join(skipped, ", "))
	}
	return "", "", errors.New("no VoLTE SMD control channels (DATA6_CNTL..DATA9_CNTL, DATA12_CNTL..DATA14_CNTL) found on the modem")
}

// ipArgs builds an ip(8) command line, adding "-6" for the IPv6 family. The
// family is never passed as an empty argument.
func ipArgs(isV6 bool, args ...string) []string {
	cmd := make([]string, 0, len(args)+2)
	cmd = append(cmd, "ip")
	if isV6 {
		cmd = append(cmd, "-6")
	}
	return append(cmd, args...)
}

// replaceCmds builds the ip(8) commands that put the IMS PDN address on iface
// as a point-to-point link to the WDS gateway (raw-IP: no ARP) and route
// sockets bound to iface, or using its address, through their own table. The
// main routing table is not touched. IPv4 is preferred when the PDN has both
// families; IPv6 is used when it is the only one.
func replaceCmds(iface string, info ims.PDNNetworkInfo) ([][]string, net.IP, error) {
	if iface == "" {
		iface = volteIface
	}
	local, gw, isV6 := info.LocalIPv4, info.IPv4Gateway, false
	if local == nil || gw == nil {
		local, gw, isV6 = info.LocalIPv6, info.IPv6Gateway, true
	}
	if local == nil || gw == nil {
		return nil, nil, errors.New("IMS PDN without IPv4 or IPv6 address and gateway")
	}
	cmds := [][]string{
		{"ip", "link", "set", iface, "up"},
		ipArgs(isV6, "addr", "add", local.String(), "peer", gw.String(), "dev", iface),
		// The kernel validates a default route's gateway against the same
		// routing table, so the host route to the gateway must exist in table
		// 1006 first (an IPv6 default route otherwise fails with EHOSTUNREACH).
		ipArgs(isV6, "route", "replace", gw.String(), "dev", iface, "table", volteTable),
		ipArgs(isV6, "route", "replace", "default", "via", gw.String(), "dev", iface, "table", volteTable),
		ipArgs(isV6, "rule", "add", "oif", iface, "lookup", volteTable, "priority", volteTable),
		ipArgs(isV6, "rule", "add", "from", local.String(), "lookup", volteTable, "priority", volteTable),
	}
	return cmds, local, nil
}

// cleanupCmds builds the ip(8) commands that undo replaceCmds: delete the
// IPv4 and IPv6 policy rules for table 1006, flush its routes in both
// families and drop every address on iface. Errors are ignored by the caller.
func cleanupCmds(iface string) [][]string {
	if iface == "" {
		iface = volteIface
	}
	var cmds [][]string
	for _, isV6 := range []bool{false, true} {
		// Two rules per family (oif and from); extra deletes fail harmlessly.
		for range 4 {
			cmds = append(cmds, ipArgs(isV6, "rule", "del", "lookup", volteTable))
		}
		cmds = append(cmds, ipArgs(isV6, "route", "flush", "table", volteTable))
	}
	return append(cmds, []string{"ip", "addr", "flush", "dev", iface})
}

type p2pNetwork struct {
	iface string
	st    *state
}

func (n p2pNetwork) ifaceName() string {
	if n.iface == "" {
		return volteIface
	}
	return n.iface
}

func (n p2pNetwork) Replace(ctx context.Context, info ims.PDNNetworkInfo) (string, error) {
	iface := n.ifaceName()
	n.cleanup()
	cmds, local, err := replaceCmds(iface, info)
	if err != nil {
		return "", err
	}
	for _, c := range cmds {
		if out, err := run(ctx, c...); err != nil {
			return "", fmt.Errorf("%s: %s", strings.Join(c, " "), out)
		}
	}
	if n.st != nil {
		var pc []string
		for _, ip := range info.PCSCFIPs {
			pc = append(pc, ip.String())
		}
		n.st.setPDN(local.String(), pc)
	}
	return iface, nil
}

func (n p2pNetwork) cleanup() {
	ctx := context.Background()
	for _, c := range cleanupCmds(n.ifaceName()) {
		_, _ = run(ctx, c...)
	}
}

func (n p2pNetwork) Close() error {
	n.cleanup()
	_, _ = run(context.Background(), "ip", "link", "set", n.ifaceName(), "down")
	return nil
}

// lenientQCOMClient is lenientSIM for the VoLTE reader (which also opens the
// IMS PDN, a method of the embedded *ims.QCOMClient).
type lenientQCOMClient struct {
	*ims.QCOMClient
}

func (r lenientQCOMClient) ReadRecord(ctx context.Context, req simcard.RecordRead) ([]byte, error) {
	return lenientReadRecord(ctx, r.QCOMClient, req)
}

func (r lenientQCOMClient) ListApplications(ctx context.Context) ([]simcard.Application, error) {
	return lenientListApplications(ctx, r)
}

// voltePDNType validates the IMS PDN address family requested by ims-go:
// "ipv4v6" (dual stack, network restriction fallback in wwan-go), "ipv4" or
// "ipv6". An empty value means defaultVoltePDNType.
func voltePDNType(pdnType string) (string, error) {
	switch pdnType {
	case "":
		return defaultVoltePDNType, nil
	case "ipv4", "ipv6", "ipv4v6":
		return pdnType, nil
	default:
		return "", fmt.Errorf("invalid VoLTE PDN type %q (want ipv4, ipv6 or ipv4v6)", pdnType)
	}
}

// volteAccess is what openVoLTE hands to the session.
type volteAccess struct {
	reader   simcard.Reader
	config   ims.AccessConfig
	close    func()        // releases the QMI channel (which also drops the PDN)
	linkLost func() string // why the IMS interface can't carry traffic ("" = fine)
}

// openVoLTE prepares the modem channel and the interface and returns the
// SIM/PDN reader and the access config for ims-go.
func openVoLTE(ctx context.Context, st *state, c sessionConfig) (volteAccess, error) {
	pdnType, err := voltePDNType(c.voltePDNType)
	if err != nil {
		return volteAccess{}, err
	}
	fail := func(err error) (volteAccess, error) {
		return volteAccess{}, err
	}
	if err := lteReady(ctx); err != nil {
		return fail(err)
	}
	pani, err := accessNetworkInfo(ctx, c.qmiDev)
	if err != nil {
		return fail(err)
	}
	iface, channel, err := selectVoLTEChannel(ctx, c.volteIface, volteProbe{
		hasChannel: hasSMDChannel,
		ensure:     ensureIface,
		busyReason: ifaceBusyReason,
	}, c.log)
	if err != nil {
		return fail(err)
	}
	c.log.Info("selected VoLTE channel", "iface", iface, "smd", channel)
	dev, created, err := rpmsgEndpoint(channel)
	if err != nil {
		return fail(fmt.Errorf("%s QMI channel: %w", channel, err))
	}
	if created {
		c.log.Info("new QMI channel on the modem, waiting for ModemManager to settle", "smd", channel, "dev", dev)
		t := time.Now()
		if err := waitModemSettled(ctx, 8*time.Second, 2*time.Second, 90*time.Second, lteReady); err != nil {
			return fail(err)
		}
		c.log.Info("modem is back on LTE", "after", time.Since(t).Round(time.Second))
	}
	conn, err := cdcwdm.Open(dev)
	if err != nil {
		return fail(fmt.Errorf("opening %s: %w", dev, err))
	}
	qc, err := qcom.NewClient(qmi.New(&rpmsgConn{Conn: conn}), qcom.WithSlot(1))
	if err != nil {
		_ = conn.Close()
		return fail(fmt.Errorf("QMI client on %s: %w", dev, err))
	}
	if err := qc.SetWDALinkLayerProtocol(ctx, qcom.WDALinkLayerRawIP); err != nil {
		_ = qc.Close()
		return fail(fmt.Errorf("raw-IP on %s: %w", channel, err))
	}
	// persistent modem profile for the IMS APN; the P-CSCF comes via PCO only
	// when the profile asks for it
	idx, err := qc.WDSProfileIndex(ctx, volteAPN)
	if err != nil {
		id, cerr := qc.WDSCreateProfileWithConfig(ctx, qcom.WDSProfileConfig{Name: "ims", APN: volteAPN, PDPType: qcom.WDSPDPTypeIPv4v6})
		if cerr != nil {
			_ = qc.Close()
			return fail(fmt.Errorf("creating IMS profile: %w", cerr))
		}
		idx = id.Index
		c.log.Info("created modem profile for the IMS APN", "index", idx)
	}
	if err := qc.WDSModifyProfile(ctx, qcom.WDSProfileID{Type: qcom.WDSProfileType3GPP, Index: idx}, true); err != nil {
		c.log.Warn("IMS profile: P-CSCF via PCO not set", "err", err)
	}
	netDev := p2pNetwork{iface: iface, st: st}
	client, err := ims.NewQCOMClient(qc, ims.QCOMClientConfig{Network: netDev})
	if err != nil {
		_ = qc.Close()
		return fail(fmt.Errorf("IMS QCOM client: %w", err))
	}
	reader := lenientQCOMClient{client}
	access := ims.VoLTE(lte.Config{APN: volteAPN, PDNType: pdnType, ProfileIndex: idx, AccessNetworkInfo: pani})
	return volteAccess{
		reader:   reader,
		config:   access,
		close:    func() { _ = reader.Close(); netDev.Close() },
		linkLost: func() string { return volteLinkLost(iface) },
	}, nil
}
