// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"encoding/json"
	"testing"

	ims "github.com/damonto/ims-go"
)

func TestHasCarrierProfile(t *testing.T) {
	var profiles ims.CarrierProfiles
	if err := json.Unmarshal(defaultCarriers, &profiles); err != nil {
		t.Fatalf("unmarshal defaultCarriers: %v", err)
	}
	for _, tc := range []struct {
		plmn string
		want bool
	}{
		{"21403", true},  // Orange ES (built-in)
		{"214003", true}, // 3-digit zero-padded MNC match
		{"26201", true},  // Telekom DE (built-in)
		{"21422", false}, // unknown PLMN -> triggers universal defaults
		{"21404", false}, // unknown PLMN -> triggers universal defaults
		{"", false},
		{"214", false},
	} {
		if got := hasCarrierProfile(&profiles, tc.plmn); got != tc.want {
			t.Errorf("hasCarrierProfile(%q) = %v, want %v", tc.plmn, got, tc.want)
		}
	}
}

func TestApplyUniversalDefaults(t *testing.T) {
	cfg := &ims.Config{
		Access: ims.VoWiFi(ims.VoWiFiConfig{}),
	}
	applyUniversalDefaults(cfg)

	if len(cfg.Access.VoWiFi.Tunnel.DHGroups) == 0 {
		t.Fatal("expected default DH groups")
	}
	if len(cfg.IMS.IPSecIntegrityAlgorithms) == 0 {
		t.Fatal("expected default IPsec integrity algorithms")
	}
	if len(cfg.IMS.IPSecEncryptionAlgorithms) == 0 {
		t.Fatal("expected default IPsec encryption algorithms")
	}
	if len(cfg.IMS.IPSecModes) == 0 {
		t.Fatal("expected default IPsec modes")
	}
	norm, err := cfg.IMS.Voice.Normalized()
	if err != nil {
		t.Fatalf("default voice config failed Normalized(): %v", err)
	}
	if len(norm.Codecs) != 6 {
		t.Fatalf("got %d normalized codecs, want 6", len(norm.Codecs))
	}
}
