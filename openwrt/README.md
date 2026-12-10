# dongie-ims on OpenWrt (VoWiFi only)

This folder packages `dongie-ims` as an OpenWrt service. It is deliberately
**VoWiFi only**: the daemon registers the SIM with the carrier's IMS core over
Wi-Fi calling, which runs entirely in userspace and touches no interface,
route or modem profile. The VoLTE path (`-volte-iface`, the `ims` PDN) is not
enabled here yet.

The package is off by default.

## Files

| Path | Purpose |
| --- | --- |
| `Makefile` | OpenWrt package definition |
| `files/dongie-ims.config` | UCI config (`/etc/config/dongie-ims`) |
| `files/dongie-ims.init` | procd init script (`/etc/init.d/dongie-ims`) |
| `files/mode` | seed for the mode file, pinned to `vowifi` |

## Requirements

- ModemManager running and owning the modem's QMI port (dongie-ims reaches it
  through `qmi-proxy`, so it does not need exclusive access).
- The modem's QMI device, normally `/dev/wwan0qmi0` (configurable).
- A SIM whose carrier supports Wi-Fi Calling. The ePDG decides at the EAP-AKA
  step; a SIM not provisioned for Wi-Fi Calling will not register.

## Install

Drop this folder into a feed as `package/dongie-ims` (or symlink it), then:

```sh
make package/dongie-ims/compile V=s
make package/dongie-ims/install
```

`scripts/vendor.sh` is run during the build, so the build host needs network
access to fetch the Go modules and `patch`. The tree's Go must be at least
**1.26.3** (the floor required by `ims-go`/`wwan-go`). Upstream `go.mod` asks
for a newer patch release than some trees ship, so the Makefile pins the `go`
directive to `1.26.3` before building; drop that `sed` once a release ships a
`go.mod` that matches the tree's toolchain.

## Enable

```sh
uci set dongie-ims.main.enabled='1'
uci commit dongie-ims
/etc/init.d/dongie-ims enable
/etc/init.d/dongie-ims start
```

## UCI options

| Option | Default | Meaning |
| --- | --- | --- |
| `enabled` | `0` | start the service |
| `socket` | `/var/run/dongie-ims/api.sock` | JSON API socket |
| `group` | `dongie` | group that may use the socket (0660) |
| `state_dir` | `/etc/dongie-ims` | persistent state (mode file) |
| `qmi` | `/dev/wwan0qmi0` | modem QMI device |
| `carriers` | (empty) | extra carrier profile JSON; empty uses the built-in `carriers.json` |
| `log_level` | `info` | `debug` also logs SIP traces (they contain phone numbers) |
| `on_call` | `ring` | incoming calls: `ring` or `reject` |

## Check it

```sh
curl --unix-socket /var/run/dongie-ims/api.sock http://x/v1/status
```

`access` should read `vowifi`, `mode` `vowifi`, and `registered` should become
`true` once the tunnel to the ePDG is up. Logs go to syslog (`logread -e dongie-ims`).

## Notes

- The daemon runs as root: it needs the QMI device and, for the tunnel, raw
  sockets. The `dongie` user/group exists so the API socket can be shared with
  an unprivileged dashboard.
- State is kept under `/etc/dongie-ims` so it survives a reboot. Voicemail and
  SIP files stay at their upstream defaults (`/var/lib/dongie/...`), which means
  those features are off unless configured.
- No udev rule is needed: OpenWrt has no udevd and does not offer rpmsg
  endpoints to ModemManager, so the Debian `78-mm-ignore-rpmsg-ept.rules` does
  not apply.
