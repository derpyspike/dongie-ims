// SPDX-License-Identifier: GPL-3.0-only

package main

// The audio side of a phone-app call: SDP, the app's codec (G.722, or G.711
// as fallback) and the plain RTP socket. The IMS side is the same as for
// browser calls (transcode.go).

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"

	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"

	"dongie-ims/g722"
)

// appFmt is one audio format in an SDP: payload type and codec name.
type appFmt struct {
	pt   uint8
	name string // G722 | PCMA | PCMU
}

// what we offer to an app, best first
var sipOffer = []appFmt{{9, "G722"}, {8, "PCMA"}, {0, "PCMU"}}

const sipDTMFPT = 101

type appCodec struct {
	appFmt
	enc *g722.Encoder
	dec *g722.Decoder
	rs  resamp8
}

func newAppCodec(f appFmt) *appCodec {
	c := &appCodec{appFmt: f}
	if f.name == "G722" {
		c.enc, c.dec = g722.NewEncoder(), g722.NewDecoder()
	}
	return c
}

// encode: one 20 ms frame of 16 kHz PCM -> 160 payload bytes.
func (c *appCodec) encode(pcm []int16) []byte {
	if c.enc != nil {
		return c.enc.Encode(make([]byte, 0, 160), pcm)
	}
	pcm8 := c.rs.down(pcm)
	out := make([]byte, len(pcm8))
	for i, s := range pcm8 {
		if c.name == "PCMA" {
			out[i] = alawEncode(s)
		} else {
			out[i] = ulawEncode(s)
		}
	}
	return out
}

// decode appends the payload as 16 kHz PCM to dst.
func (c *appCodec) decode(dst []int16, payload []byte) []int16 {
	if c.dec != nil {
		return c.dec.Decode(dst, payload)
	}
	pcm8 := make([]int16, len(payload))
	for i, b := range payload {
		if c.name == "PCMA" {
			pcm8[i] = alawDecode(b)
		} else {
			pcm8[i] = ulawDecode(b)
		}
	}
	return c.rs.up(dst, pcm8)
}

// sdpInfo is what we need from an app's SDP.
type sdpInfo struct {
	remote *net.UDPAddr
	fmts   []appFmt // formats we support, in the app's order
	dtmfPT int      // telephone-event payload type, 0 = none
	hold   bool     // sendonly / inactive
}

func parseSDP(body []byte) (sdpInfo, error) {
	var out sdpInfo
	var sd sdp.SessionDescription
	if err := sd.Unmarshal(body); err != nil {
		return out, fmt.Errorf("SDP: %w", err)
	}
	for _, m := range sd.MediaDescriptions {
		if m.MediaName.Media != "audio" || m.MediaName.Port.Value == 0 {
			continue
		}
		if p := strings.Join(m.MediaName.Protos, "/"); p != "RTP/AVP" {
			return out, fmt.Errorf("media profile %s not supported (turn off SRTP in the app)", p)
		}
		conn := sd.ConnectionInformation
		if m.ConnectionInformation != nil {
			conn = m.ConnectionInformation
		}
		if conn == nil || conn.Address == nil {
			return out, errors.New("SDP without a connection address")
		}
		ip := net.ParseIP(strings.SplitN(conn.Address.Address, "/", 2)[0])
		if ip == nil {
			return out, errors.New("SDP connection address is not an IP address")
		}
		out.remote = &net.UDPAddr{IP: ip, Port: m.MediaName.Port.Value}
		named := map[string]string{} // payload type -> "NAME/rate"
		for _, a := range append(append([]sdp.Attribute(nil), sd.Attributes...), m.Attributes...) {
			switch a.Key {
			case "rtpmap":
				if pt, enc, ok := strings.Cut(a.Value, " "); ok {
					named[pt] = strings.ToUpper(strings.TrimSpace(enc))
				}
			case "sendonly", "inactive":
				out.hold = true
			case "sendrecv", "recvonly":
				out.hold = false
			}
		}
		for _, f := range m.MediaName.Formats {
			pt, err := strconv.Atoi(f)
			if err != nil || pt < 0 || pt > 127 {
				continue
			}
			enc := named[f]
			if enc == "" { // static payload types need no rtpmap
				enc = map[int]string{0: "PCMU/8000", 8: "PCMA/8000", 9: "G722/8000"}[pt]
			}
			switch {
			case enc == "G722/8000", enc == "PCMA/8000", enc == "PCMU/8000":
				out.fmts = append(out.fmts, appFmt{uint8(pt), strings.TrimSuffix(enc, "/8000")})
			case enc == "TELEPHONE-EVENT/8000" && out.dtmfPT == 0 && pt >= 96:
				out.dtmfPT = pt
			}
		}
		if len(out.fmts) == 0 {
			return out, errors.New("no common codec (G.722, PCMA or PCMU)")
		}
		return out, nil
	}
	return out, errors.New("SDP without audio")
}

// buildSDP writes our offer or answer.
func buildSDP(ip net.IP, port int, id uint64, fmts []appFmt, dtmfPT int, hold bool) []byte {
	fam := "IP4"
	if ip.To4() == nil {
		fam = "IP6"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "v=0\r\no=- %d %d IN %s %s\r\ns=dongie\r\nc=IN %s %s\r\nt=0 0\r\n", id, id, fam, ip, fam, ip)
	fmt.Fprintf(&b, "m=audio %d RTP/AVP", port)
	for _, f := range fmts {
		fmt.Fprintf(&b, " %d", f.pt)
	}
	if dtmfPT > 0 {
		fmt.Fprintf(&b, " %d", dtmfPT)
	}
	b.WriteString("\r\n")
	for _, f := range fmts {
		fmt.Fprintf(&b, "a=rtpmap:%d %s/8000\r\n", f.pt, f.name)
	}
	if dtmfPT > 0 {
		fmt.Fprintf(&b, "a=rtpmap:%d telephone-event/8000\r\na=fmtp:%d 0-16\r\n", dtmfPT, dtmfPT)
	}
	b.WriteString("a=ptime:20\r\n")
	if hold {
		b.WriteString("a=recvonly\r\n")
	} else {
		b.WriteString("a=sendrecv\r\n")
	}
	return []byte(b.String())
}

// rtpLeg is the UDP socket for one app call. It uses the same port range as
// the browser calls (40100-40199), which dongie's firewall already opens.
type rtpLeg struct {
	conn *net.UDPConn
	port int

	mu     sync.Mutex
	remote *net.UDPAddr
	codec  *appCodec
	dtmfPT int
}

func newRTPLeg() (*rtpLeg, error) {
	start := int(randU32() % 100)
	for i := 0; i < 100; i++ {
		port := 40100 + (start+i)%100
		conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: port})
		if err == nil {
			return &rtpLeg{conn: conn, port: port}, nil
		}
	}
	return nil, errors.New("no free RTP port in 40100-40199")
}

func (l *rtpLeg) set(remote *net.UDPAddr, codec *appCodec, dtmfPT int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.remote, l.codec, l.dtmfPT = remote, codec, dtmfPT
}

func (l *rtpLeg) get() (*net.UDPAddr, *appCodec, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.remote, l.codec, l.dtmfPT
}

// latch: send to where the app's audio really comes from (same host only).
func (l *rtpLeg) latch(from *net.UDPAddr) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.remote == nil || !l.remote.IP.Equal(from.IP) {
		return false
	}
	l.remote = from
	return true
}

func (l *rtpLeg) write(p *rtp.Packet) {
	remote, _, _ := l.get()
	if remote == nil {
		return
	}
	if raw, err := p.Marshal(); err == nil {
		_, _ = l.conn.WriteToUDP(raw, remote)
	}
}

// dtmfDigit maps an RFC 4733 event number to its key.
func dtmfDigit(ev byte) (byte, bool) {
	const keys = "0123456789*#ABCD"
	if int(ev) < len(keys) {
		return keys[ev], true
	}
	return 0, false
}
