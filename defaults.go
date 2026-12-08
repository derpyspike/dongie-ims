// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"encoding/json"
	"strings"

	ims "github.com/damonto/ims-go"
	imsvoice "github.com/damonto/ims-go/ims/voice"
	swutunnel "github.com/damonto/ims-go/swu/tunnel"
)

// hasCarrierProfile reports whether profiles contains an entry matching the
// SIM's MCC+MNC string (e.g. "21403", "21422", "310260").
func hasCarrierProfile(profiles *ims.CarrierProfiles, plmn string) bool {
	if profiles == nil || len(plmn) < 5 {
		return false
	}
	raw, err := profiles.MarshalJSON()
	if err != nil || len(raw) == 0 {
		return false
	}
	var entries []struct {
		MCC string `json:"mcc"`
		MNC string `json:"mnc"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		return false
	}
	simMCC, simMNC := plmn[:3], plmn[3:]
	for _, e := range entries {
		if strings.TrimSpace(e.MCC) != simMCC {
			continue
		}
		mnc := strings.TrimSpace(e.MNC)
		if mnc == simMNC || strings.TrimLeft(mnc, "0") == strings.TrimLeft(simMNC, "0") {
			return true
		}
	}
	return false
}

// applyUniversalDefaults populates standard 3GPP VoWiFi/IMS parameters so SIMs
// without an explicit carriers.json entry can still register against standard
// 3GPP ePDGs (derived automatically by ims-go from MCC/MNC) and negotiate calls.
// Explicit entries in carriers.json always take precedence when present.
func applyUniversalDefaults(cfg *ims.Config) {
	if cfg.Access.VoWiFi != nil && len(cfg.Access.VoWiFi.Tunnel.DHGroups) == 0 {
		cfg.Access.VoWiFi.Tunnel = swutunnel.Config{
			DHGroups: []uint16{14, 2, 5},
		}
	}
	if len(cfg.IMS.IPSecIntegrityAlgorithms) == 0 {
		cfg.IMS.IPSecIntegrityAlgorithms = []string{"hmac-sha-1-96", "hmac-md5-96"}
	}
	if len(cfg.IMS.IPSecEncryptionAlgorithms) == 0 {
		cfg.IMS.IPSecEncryptionAlgorithms = []string{"null", "aes-cbc"}
	}
	if len(cfg.IMS.IPSecModes) == 0 {
		cfg.IMS.IPSecModes = []string{"trans"}
	}
	if len(cfg.IMS.Voice.Codecs) == 0 {
		// Offer both octet-aligned and bandwidth-efficient payload types for
		// AMR-WB and AMR, preferring octet-aligned first: some IMS cores
		// (e.g. Ericsson MTAS on MasMovil/Yoigo) advertise both in INVITE
		// but send BYE right after ACK if answered with bandwidth-efficient.
		cfg.IMS.Voice.Codecs = []imsvoice.AudioCodecConfig{
			{Name: imsvoice.CodecAMRWB, PayloadTypes: []int{105}, ClockRate: 16000, OctetAlign: true},
			{Name: imsvoice.CodecAMRWB, PayloadTypes: []int{100}, ClockRate: 16000},
			{Name: imsvoice.CodecAMR, PayloadTypes: []int{103}, ClockRate: 8000, OctetAlign: true, ModeSet: "0,2,4,7"},
			{Name: imsvoice.CodecAMR, PayloadTypes: []int{98}, ClockRate: 8000, ModeSet: "0,2,4,7"},
			{Name: imsvoice.CodecTelephoneEvent, PayloadTypes: []int{96}, ClockRate: 16000},
			{Name: imsvoice.CodecTelephoneEvent, PayloadTypes: []int{97}, ClockRate: 8000},
		}
	}
}
