// SPDX-License-Identifier: GPL-3.0-only

package main

// The MSM8916 modem has a second QMI control channel, DATA6_CNTL, whose data
// goes to bam-dmux channel 1 (wwan1). VoLTE runs its IMS PDN there, separate
// from ModemManager's internet connection on DATA5 (wwan0qmi0 / wwan0).
// The mainline kernel has no QMI device for it, so we open one through
// rpmsg_char: RPMSG_CREATE_EPT_IOCTL on the modem edge's /dev/rpmsg_ctrlN gives
// /dev/rpmsgN. Idea from damonto/sigmo's "Qualcomm 410" layout (MIT), which
// uses downstream kernels' /dev/qmi_rmnet1.
//
// The endpoint resets the channel (clients, data format, calls) when the last
// file descriptor closes, so one session keeps it open the whole time.
// ModemManager must ignore /dev/rpmsgN (deploy/78-mm-ignore-rpmsg-ept.rules),
// otherwise it makes DATA6 its primary port and LTE data stops.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/damonto/wwan-go/cdcwdm"
	"golang.org/x/sys/unix"
)

// wwanSMDChannels maps a bam-dmux channel index (wwanN) to its paired MSM8916
// SMD QMI control channel. The SMD control channels are not contiguous:
// DATA10_CNTL and DATA11_CNTL do not exist.
var wwanSMDChannels = [...]string{
	"DATA5_CNTL",  // wwan0
	"DATA6_CNTL",  // wwan1
	"DATA7_CNTL",  // wwan2
	"DATA8_CNTL",  // wwan3
	"DATA9_CNTL",  // wwan4
	"DATA12_CNTL", // wwan5
	"DATA13_CNTL", // wwan6
	"DATA14_CNTL", // wwan7
}

const volteMaxWwan = len(wwanSMDChannels) - 1 // bam-dmux exposes wwan0..wwan7

// smdChannelForWwan maps a bam-dmux netdev name (wwan0..wwan7) to its paired
// MSM8916 SMD QMI control channel (wwanSMDChannels).
func smdChannelForWwan(iface string) (string, error) {
	raw, ok := strings.CutPrefix(iface, "wwan")
	if !ok || raw == "" {
		return "", fmt.Errorf("unsupported VoLTE interface %q (expected wwan0..wwan%d)", iface, volteMaxWwan)
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 || n > volteMaxWwan {
		return "", fmt.Errorf("unsupported VoLTE interface %q (expected wwan0..wwan%d)", iface, volteMaxWwan)
	}
	return wwanSMDChannels[n], nil
}

// hasSMDChannel reports whether the modem exposes the given SMD channel.
func hasSMDChannel(channel string) bool {
	devs, _ := filepath.Glob("/sys/bus/rpmsg/devices/*." + channel + ".*")
	return len(devs) > 0
}

// _IOW(0xb5, 0x1, struct rpmsg_endpoint_info{char name[32]; u32 src; u32 dst;})
const rpmsgCreateEptIoctl = 1<<30 | 40<<16 | 0xb5<<8 | 1

type rpmsgEndpointInfo struct {
	Name [32]byte
	Src  uint32
	Dst  uint32
}

func readTrim(path string) string {
	b, _ := os.ReadFile(path)
	return strings.TrimSpace(strings.TrimRight(string(b), "\x00"))
}

// existingEndpoint returns /dev/rpmsgN if an endpoint for channel exists.
func existingEndpoint(channel string) string {
	paths, _ := filepath.Glob("/sys/class/rpmsg/rpmsg[0-9]*")
	for _, p := range paths {
		if readTrim(filepath.Join(p, "name")) == channel {
			return "/dev/" + filepath.Base(p)
		}
	}
	return ""
}

// modemCtrl finds the rpmsg_ctrl device of the SMD edge that carries channel
// (e.g. remoteproc0:smd-edge.DATA6_CNTL.-1.-1 -> the ctrl of remoteproc0:smd-edge).
func modemCtrl(channel string) (string, error) {
	devs, _ := filepath.Glob("/sys/bus/rpmsg/devices/*." + channel + ".*")
	if len(devs) == 0 {
		return "", fmt.Errorf("no %s channel on the modem", channel)
	}
	edge := strings.SplitN(filepath.Base(devs[0]), "."+channel+".", 2)[0]
	ctrls, _ := filepath.Glob("/sys/class/rpmsg/rpmsg_ctrl*")
	for _, c := range ctrls {
		target, err := filepath.EvalSymlinks(filepath.Join(c, "device"))
		if err == nil && strings.HasPrefix(filepath.Base(target), edge+".rpmsg_ctrl") {
			return "/dev/" + filepath.Base(c), nil
		}
	}
	return "", fmt.Errorf("no rpmsg_ctrl for edge %s", edge)
}

// rpmsgEndpoint returns the /dev/rpmsgN for channel, creating it if needed.
// created tells the caller that the device node is new: ModemManager reacts
// to a new node on the modem (see waitModemSettled).
func rpmsgEndpoint(channel string) (dev string, created bool, err error) {
	if dev := existingEndpoint(channel); dev != "" {
		return dev, false, nil
	}
	ctrl, err := modemCtrl(channel)
	if err != nil {
		return "", false, err
	}
	fd, err := unix.Open(ctrl, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", false, fmt.Errorf("opening %s: %w", ctrl, err)
	}
	defer unix.Close(fd)
	info := rpmsgEndpointInfo{Src: 0xffffffff, Dst: 0xffffffff}
	copy(info.Name[:], channel)
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), rpmsgCreateEptIoctl, uintptr(unsafe.Pointer(&info))); errno != 0 {
		return "", false, fmt.Errorf("creating %s endpoint on %s: %w", channel, ctrl, errno)
	}
	for i := 0; i < 50; i++ {
		if dev := existingEndpoint(channel); dev != "" {
			if _, err := os.Stat(dev); err == nil {
				return dev, true, nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return "", false, errors.New("endpoint created but its device node never appeared")
}

// rpmsgConn adapts an rpmsg endpoint to wwan-go's QMI framing: rpmsg returns
// one whole message per read() and drops what doesn't fit, while wwan-go
// reads a 3-byte header first and then the rest.
type rpmsgConn struct {
	*cdcwdm.Conn
	mu  sync.Mutex
	buf []byte
}

func (c *rpmsgConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.buf) == 0 {
		b := make([]byte, 65536)
		n, err := c.Conn.Read(b)
		if err != nil {
			return 0, err
		}
		c.buf = b[:n]
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}
