<div align="center">

# 📞 dongie-ims

**Keeps an OpenStick LTE dongle registered for Wi-Fi calling (VoWiFi), as a small service with a socket API**

[![License: GPL-3.0](https://img.shields.io/badge/license-GPL--3.0-blue?style=flat-square)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.26-00ADD8?style=flat-square&logo=go&logoColor=white)](go.mod)
[![Hardware](https://img.shields.io/badge/hardware-MSM8916%20%C2%B7%20UZ801-8839ef?style=flat-square)](#hardware)
[![Nix flake](https://img.shields.io/badge/built%20with-Nix-5277C3?style=flat-square&logo=nixos&logoColor=white)](flake.nix)
[![Built with Claude Opus 5.5 & Fable 5.2](https://img.shields.io/badge/built%20with-Claude%20Opus%205.5%20%26%20Fable%205.2-D97757?style=flat-square&logo=claude&logoColor=white)](https://claude.com/claude-code)

</div>

dongie-ims uses [damonto/ims-go](https://github.com/damonto/ims-go) to register the SIM
with the carrier's IMS core over **VoWiFi**. It opens an IKEv2/SWu tunnel to the ePDG
through the stick's ordinary LTE data connection, while the modem handles only the SIM
authentication (EAP-AKA, through `qmi-proxy`). No routes, interfaces or modem profiles
are changed, because the tunnel runs in userspace.

It can also register over **VoLTE** (IMS over the LTE connection itself), and the
**mode** is chosen in dongie: VoWiFi only, VoLTE only, VoLTE with VoWiFi as fallback,
VoWiFi with VoLTE as fallback, or off. See [VoLTE](#volte).

[dongie](https://github.com/derpyspike/dongie-rs) (dongie-rs, the EUPL-1.2 web dashboard) displays the status and
call log, and lets you **take and make calls in the browser**. Any SMS the network
delivers over IMS is copied into dongie's Messages.

### Browser calls

```
phone network ⇄ ePDG ⇄ IMS RTP (AMR-WB / AMR) ⇄ dongie-ims: decode ⇄ 16 kHz PCM ⇄ G.722 ⇄ WebRTC (DTLS-SRTP) ⇄ browser
```

- Signalling (SDP offer/answer) goes browser → dongie (admin login + CSRF) → socket → dongie-ims
- Media: [pion/webrtc](https://github.com/pion/webrtc), UDP 40100-40199, only on tailnet (100.64/10),
  hotspot (192.168.4/24) and USB (192.168.5/24) addresses; no STUN/TURN
- G.722 (HD) to the browser, own pure-Go codec in [`g722/`](g722) (round-trip SNR 49 dB low band /
  30 dB wideband in tests). AMR-WB/AMR via ims-go's pure-Go codecs
- Measured on the stick (1 GHz Cortex-A53): AMR-WB encode ~35-38 % of one core, decode ~6-7 %
- Browsers allow the microphone only over HTTPS: `tailscale serve --bg --https=443 http://<ts-ip>:8040`
  (tailnet only, **no Funnel**)

### Phone apps (SIP)

```
phone network ⇄ IMS RTP (AMR-WB / AMR) ⇄ dongie-ims: decode ⇄ 16 kHz PCM ⇄ G.722 or G.711 ⇄ RTP ⇄ SIP app
```

A softphone (Linphone, Zoiper, … or an Asterisk) can register and take or make the SIM's
calls like the browser does. Off by default; dongie's Mobile tab turns it on and manages
the accounts.

- SIP over UDP and TCP on one port (5060), digest login, answered only for the tailnet,
  the hotspot, USB and the stick itself; other networks are let in with `-sip-allow`
  (CIDRs). SIP here has no TLS and audio is plain RTP, so any network passed to
  `-sip-allow` must be one you trust
- Audio: G.722 (HD), else PCMA / PCMU, plain RTP on UDP 40100-40199 (the browser calls' range)
- An incoming call rings in the browser and in every registered app; the first to answer
  gets it. Declining in an app (603) rejects the call
- Keys (DTMF) as RTP events (RFC 4733) or SIP INFO
- One call at a time. Android apps can stay registered in the background; iOS suspends
  SIP apps, so an iPhone rings only while the app is open
- SIP stack: [emiago/sipgo](https://github.com/emiago/sipgo) (BSD-2-Clause)

## Status

| | |
|---|---|
| Registration (Orange ES / Simyo) | ✅ ~2 s, re-registers on its own, watchdog restarts the session after 10 min without registration |
| Incoming calls | ✅ ring in dongie's call bar; answer in the **browser** (WebRTC) or reject; logged (answered / missed / rejected) |
| SMS over IMS | ✅ received and passed to dongie (sending still goes through ModemManager) |
| Outgoing calls | ✅ code done (dialer in dongie, charged to the SIM), not tested on the network yet |
| VoLTE (IMS PDN on the modem) | ✅ registration in ~1-1.5 s, incoming call answered with AMR-WB (echo test, 2026-11-26, Orange ES) |
| Fallback between VoWiFi and VoLTE | ✅ VoWiFi blocked → VoLTE registered ~10 s later; primary retried every 15 min while no call is up |
| Phone apps (SIP) | 🧪 new: tested against pjsua and in unit tests (register, calls both ways, audio, keys); not yet with a real call on the network |
| Voicemail on the stick | ✅ takes unanswered calls (after N s or at once), greeting (own WAV / dial-up modem or fax handshake / beep / none), records the whole call from the pick-up, the greeting's time too, until hang-up (max 10-300 s after the greeting); 16.5 s message from a 17.5 s call kept its pauses (2026-11-26) |

## VoLTE

The MSM8916 modem has several SMD QMI control channels, each paired with a bam-dmux
netdev: `DATA5_CNTL` → `wwan0`, `DATA6_CNTL` → `wwan1`, `DATA7_CNTL` → `wwan2`,
`DATA8_CNTL` → `wwan3`, `DATA9_CNTL` → `wwan4`, `DATA12_CNTL` → `wwan5`,
`DATA13_CNTL` → `wwan6`, `DATA14_CNTL` → `wwan7`. The channels are not contiguous:
`DATA10_CNTL` and `DATA11_CNTL` don't exist. ModemManager's internet connection uses
DATA5 (`wwan0qmi0` / `wwan0`); dongie-ims runs the IMS PDN on one of the others.
The approach is from [damonto/sigmo](https://github.com/damonto/sigmo)'s "Qualcomm
410" data path (MIT):

1. The chosen `DATA<N>_CNTL` channel as an rpmsg_char endpoint
   (`RPMSG_CREATE_EPT_IOCTL` on the modem edge's `/dev/rpmsg_ctrlN` → `/dev/rpmsgN`).
   The mainline kernel has no QMI device for it. ModemManager must ignore it:
   [`deploy/78-mm-ignore-rpmsg-ept.rules`](deploy/78-mm-ignore-rpmsg-ept.rules),
   otherwise it makes the channel its primary port and LTE data stops. Even with the
   rule, ModemManager probes the modem again when the endpoint first appears (once per
   channel and boot): the internet drops for about 10 s. dongie-ims waits until the
   modem is back on LTE before it opens the IMS PDN.
2. The endpoint resets the channel when closed, so one session keeps it open. rpmsg
   returns whole messages per `read()`; a small adapter feeds wwan-go's framing.
3. WDA link layer **raw-IP** (the SMD data channels default to 802.3), a persistent
   3GPP profile for APN `ims` with **dual-stack PDP (`ipv4v6`)** and **P-CSCF via
   PCO** (without it the modem returns no P-CSCF), the P-Access-Network-Info from the
   serving cell. wwan-go retries a dual-stack call with the family the network allows
   (verbose reasons 6,50 / 6,51), so IPv4-only and IPv6-only IMS APNs both work;
   `-volte-pdn-type` overrides the request (`ipv4v6` default, or `ipv4` / `ipv6`).
4. The paired `wwanN` (moved out of the `null` netns that OpenStick-Builder parks it
   in) gets the PDN address as a point-to-point link; sockets on it use routing table
   1006. The gateway host route goes into table 1006 before the default route (the
   kernel validates the default route's gateway against the same table). The main
   routing table isn't touched. While registered, dongie-ims checks the interface
   every 5 s; if something took it down or removed its address, the session is rebuilt.
5. IPsec (sec-agree) to the P-CSCF: ims-go does ESP in userspace over a raw socket, so
   no kernel xfrm/ESP is needed. [`patches/ims-go-esp-numeric.patch`](patches/ims-go-esp-numeric.patch)
   opens it as `ip4:50`: the static build can't resolve `ip4:esp` on the stick.

### Interface selection

By default dongie-ims scans `wwan1`..`wwan7` (skipping `wwan0`, which carries the
internet uplink) and uses the first interface whose SMD control channel exists on the
modem and which is not already carrying another uplink. Before and after moving the
interface out of the `null` netns it checks for a live non-IMS address or default
route, and skips a busy interface, so VoLTE never flushes the system's internet
connection. `-volte-iface` pins the interface (e.g. `-volte-iface wwan2`) and still
refuses it with an error if it is busy or its SMD channel is missing.

Auto-select only sees an interface as busy once the internet connection is already
up. On images where the internet uplink lands on `wwan1` (e.g. some
msm8916-openwrt boards), the scan can reach `wwan1` before ModemManager has brought
the uplink up and take it for VoLTE, racing the boot order. There, set
`-volte-iface` explicitly (e.g. `-volte-iface wwan2`) so the IMS PDN never competes
with the internet uplink.

### Modes

dongie writes the mode to `/var/lib/dongie/ims-mode` (`-mode-file`) and calls
`POST /v1/mode/reload`: `vowifi` (default when missing), `volte`, `volte+vowifi`,
`vowifi+volte`. With a fallback, the second access starts when the first ends or
can't register; the first is retried every 15 min, never during a call. "Off" is
dongie stopping the service.

## Build & install

The ims-go patch is applied to a vendored copy (`vendor/` isn't committed):

```bash
nix develop
scripts/vendor.sh   # go mod vendor + patches/
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -mod=vendor -trimpath -ldflags='-s -w' -o dongie-ims .
scp dongie-ims deploy/dongie-ims.service deploy/78-mm-ignore-rpmsg-ept.rules user@mystick:/tmp/
ssh user@mystick 'sudo install -m 0755 /tmp/dongie-ims /usr/local/bin/ &&
  sudo install -m 0644 /tmp/dongie-ims.service /etc/systemd/system/ &&
  sudo install -m 0644 /tmp/78-mm-ignore-rpmsg-ept.rules /etc/udev/rules.d/ &&
  sudo udevadm control --reload &&
  sudo systemctl daemon-reload && sudo systemctl enable --now dongie-ims'
```

The binary is a static ~18 MB build and uses ~11 MB of RAM when idle. The unit caps memory at
`MemoryMax=96M` with `GOMEMLIMIT=40MiB`.

## Flags

| flag | default | |
|---|---|---|
| `-socket` | `/run/dongie-ims/api.sock` | API socket, owned `root:<group>`, mode 0660 |
| `-group` | `dongie` | group allowed to use the socket |
| `-carriers` | built-in [`carriers.json`](carriers.json) | ims-go carrier profiles (ePDG, IKE DH groups, IPsec algorithms) |
| `-imei` | from ModemManager | terminal IMEI (the stick's own; no spoofing) |
| `-on-call` | `ring` | `ring` lets the network decide (voicemail / no answer); `reject` sends 486 Busy |
| `-mode-file` | `/var/lib/dongie/ims-mode` | access mode, written by dongie (see [Modes](#modes)) |
| `-voicemail-file` | `/var/lib/dongie/ims-voicemail.json` | voicemail settings, written by dongie: `mode` off/delay/now, `delay_secs`, `greeting` none/beep/modem/fax/file (modem: a synthesized ~8 s 56K dial-up handshake; fax: a ~12 s Group 3 fax answer with real T.30 frames; both then the beep), `max_secs`, `unknown_only` (calls from contacts are left alone; dongie writes their numbers and the SIM's country code to `ims-known.json` next to this file), `persist` (flash `<state-dir>/voicemail`, else RAM `/run/dongie-ims/voicemail`; 30 messages / 20 MB max) |
| `-sip-file` | `/var/lib/dongie/ims-sip.json` | phone apps, written by dongie: `enabled`, `port`, `accounts` as `{user, ha1}` with `ha1` = hex MD5 of `user:dongie:password` (the SIP digest hash; the password itself isn't stored). Accounts are read on every request |
| `-sip-allow` | `""` | extra CIDRs allowed to use the SIP server, comma-separated (e.g. `192.168.1.0/24,10.0.0.0/24`); added to the tailnet/hotspot/USB/loopback set; an invalid CIDR stops startup; a very wide one (IPv4 `/8` or wider, IPv6 `/16` or wider) logs a warning at startup, since SIP has no TLS and audio is plain RTP |
| `-bridge-allow` | `""` | extra CIDRs offered as WebRTC ICE candidates for browser calls, comma-separated (e.g. `192.168.1.0/24,10.0.0.0/24`); added to the tailnet/hotspot/USB set; an invalid CIDR stops startup |
| `-greeting` | `/var/lib/dongie/ims-greeting.wav` | the greeting: WAV PCM 16-bit mono 16 kHz, up to 60 s (dongie's page converts uploads/recordings) |
| `-log-level` | `info` | `debug` also turns on ims-go's SIP traces (these contain phone numbers) |
| `-volte-pdn-type` | `ipv4v6` | IMS PDN address family: `ipv4v6` (dual stack, falls back to the family the network allows) \| `ipv4` \| `ipv6` |
| `-volte-iface` | auto (`wwan1`..`wwan7`) | VoLTE interface; pins the bam-dmux netdev (e.g. `wwan2`), which still must be free. Auto-select skips `wwan0` and any interface already carrying an uplink |

## API (unix socket only)

```bash
curl --unix-socket /run/dongie-ims/api.sock http://x/v1/status
```

| | |
|---|---|
| `GET /v1/status` | `access` (vowifi/volte), `mode`, `fallback`, `registered`, `since`, `registrations`, `msisdn`, `inner_ip`, `pcscf`, `last_error`, … |
| `POST /v1/mode/reload` | re-read the mode file and switch now (ends the current session) |
| `GET /v1/voicemail` | recordings (`id`, `from`, `at`, `secs`, `greeting_secs`: where the message starts in the recording (equal to `secs`: the caller hung up during the greeting), `codec`, `stored`) + settings |
| `GET /v1/voicemail/{id}.wav` | a recording as WAV (16 kHz mono; stored as G.722) |
| `DELETE /v1/voicemail/{id}` | delete one |
| `GET /v1/sip` | phone apps: `enabled`, `listening`, `port`, `error`, `apps` (`user`, `agent`, `addr`, `transport`, `expires`), `call` / `call_user` |
| `POST /v1/sip/reload` | re-read the phone-app settings (on/off, port) |
| `GET /v1/calls` | RAM call log (last 50); `phone` = the app account that took or made the call |
| `GET /v1/messages?after=N` | SMS received over IMS with id > N (last 100) |
| `POST /v1/calls/{id}/reject` | reject a ringing call |
| `POST /v1/calls/{id}/answer` | `{"sdp": offer}` → `{"sdp": answer}`: answer and bridge to the browser |
| `POST /v1/calls/{id}/hangup` | hang up / cancel dialing / reject if ringing |
| `POST /v1/calls/{id}/dtmf` | `{"digits": "1#"}` |
| `POST /v1/dial` | `{"to": "+34…", "sdp": offer}` → `{"id", "sdp"}` |

No TCP listener is opened. Call log and SMS are kept in RAM only. In the logs, phone
numbers are masked (`+34•••••98`).

## Hardware

Tested on a UZ801 v3 (MSM8916) running Debian 13 with ModemManager and `qmi-proxy`,
using an Orange ES network (Simyo SIM). Measured Orange settings: ePDG
`epdg.epc.mnc003.mcc214.pub.3gppnetwork.org`, IKE DH 14 accepted, SIP sec-agree
`hmac-md5-96` / `ealg=null`, AMR-WB offered for HD voice.

## License

GPL-3.0-only, since it links ims-go (GPL-3.0). It runs as a separate process from
dongie (EUPL-1.2), and the two talk only over the socket.
