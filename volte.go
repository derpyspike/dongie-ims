// SPDX-License-Identifier: GPL-3.0-only

package main

// VoLTE: IMS over the LTE data connection, through the modem's DATA6_CNTL QMI
// channel (rpmsg.go) and bam-dmux channel 1 (wwan1). Verified on a UZ801 with
// Orange ES (2026-11-26): registration in ~1 s, incoming call with AMR-WB.

import (
	"context"
	"errors"
	"fmt"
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

// ensureIface brings wwan1 into the main network namespace if the image
// parked it in the "null" one.
func ensureIface(ctx context.Context) error {
	if _, err := run(ctx, "ip", "link", "show", volteIface); err == nil {
		return nil
	}
	if out, err := run(ctx, "ip", "netns", "exec", volteNetns, "ip", "link", "set", volteIface, "netns", "1"); err != nil {
		return fmt.Errorf("%s not found (also not in netns %s): %s", volteIface, volteNetns, out)
	}
	return nil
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

// replaceCmds builds the ip(8) commands that put the IMS PDN address on wwan1
// as a point-to-point link to the WDS gateway (raw-IP: no ARP) and route
// sockets bound to wwan1, or using its address, through their own table. The
// main routing table is not touched. IPv4 is preferred when the PDN has both
// families; IPv6 is used when it is the only one.
func replaceCmds(info ims.PDNNetworkInfo) ([][]string, net.IP, error) {
	local, gw, isV6 := info.LocalIPv4, info.IPv4Gateway, false
	if local == nil || gw == nil {
		local, gw, isV6 = info.LocalIPv6, info.IPv6Gateway, true
	}
	if local == nil || gw == nil {
		return nil, nil, errors.New("IMS PDN without IPv4 or IPv6 address and gateway")
	}
	cmds := [][]string{
		{"ip", "link", "set", volteIface, "up"},
		ipArgs(isV6, "addr", "add", local.String(), "peer", gw.String(), "dev", volteIface),
		// The kernel validates a default route's gateway against the same
		// routing table, so the host route to the gateway must exist in table
		// 1006 first (an IPv6 default route otherwise fails with EHOSTUNREACH).
		ipArgs(isV6, "route", "replace", gw.String(), "dev", volteIface, "table", volteTable),
		ipArgs(isV6, "route", "replace", "default", "via", gw.String(), "dev", volteIface, "table", volteTable),
		ipArgs(isV6, "rule", "add", "oif", volteIface, "lookup", volteTable, "priority", volteTable),
		ipArgs(isV6, "rule", "add", "from", local.String(), "lookup", volteTable, "priority", volteTable),
	}
	return cmds, local, nil
}

// cleanupCmds builds the ip(8) commands that undo replaceCmds: delete the
// IPv4 and IPv6 policy rules for table 1006, flush its routes in both
// families and drop every address on wwan1. Errors are ignored by the caller.
func cleanupCmds() [][]string {
	var cmds [][]string
	for _, isV6 := range []bool{false, true} {
		// Two rules per family (oif and from); extra deletes fail harmlessly.
		for range 4 {
			cmds = append(cmds, ipArgs(isV6, "rule", "del", "lookup", volteTable))
		}
		cmds = append(cmds, ipArgs(isV6, "route", "flush", "table", volteTable))
	}
	return append(cmds, []string{"ip", "addr", "flush", "dev", volteIface})
}

type p2pNetwork struct {
	st *state
}

func (n p2pNetwork) Replace(ctx context.Context, info ims.PDNNetworkInfo) (string, error) {
	n.cleanup()
	cmds, local, err := replaceCmds(info)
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
	return volteIface, nil
}

func (p2pNetwork) cleanup() {
	ctx := context.Background()
	for _, c := range cleanupCmds() {
		_, _ = run(ctx, c...)
	}
}

func (n p2pNetwork) Close() error {
	n.cleanup()
	_, _ = run(context.Background(), "ip", "link", "set", volteIface, "down")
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

// openVoLTE prepares DATA6 and returns the SIM/PDN reader and the access
// config for ims-go. close releases the QMI channel (which also drops the PDN).
func openVoLTE(ctx context.Context, st *state, c sessionConfig) (simcard.Reader, ims.AccessConfig, func(), error) {
	pdnType, err := voltePDNType(c.voltePDNType)
	if err != nil {
		return nil, ims.AccessConfig{}, nil, err
	}
	fail := func(err error) (simcard.Reader, ims.AccessConfig, func(), error) {
		return nil, ims.AccessConfig{}, nil, err
	}
	if err := lteReady(ctx); err != nil {
		return fail(err)
	}
	pani, err := accessNetworkInfo(ctx, c.qmiDev)
	if err != nil {
		return fail(err)
	}
	if err := ensureIface(ctx); err != nil {
		return fail(err)
	}
	dev, err := data6Endpoint()
	if err != nil {
		return fail(fmt.Errorf("DATA6 QMI channel: %w", err))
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
		return fail(fmt.Errorf("raw-IP on DATA6: %w", err))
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
	client, err := ims.NewQCOMClient(qc, ims.QCOMClientConfig{Network: p2pNetwork{st: st}})
	if err != nil {
		_ = qc.Close()
		return fail(fmt.Errorf("IMS QCOM client: %w", err))
	}
	reader := lenientQCOMClient{client}
	access := ims.VoLTE(lte.Config{APN: volteAPN, PDNType: pdnType, ProfileIndex: idx, AccessNetworkInfo: pani})
	return reader, access, func() { _ = reader.Close(); p2pNetwork{}.Close() }, nil
}
