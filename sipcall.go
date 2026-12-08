// SPDX-License-Identifier: GPL-3.0-only

package main

// One call between a phone app and the IMS: the SIP dialog, the RTP socket
// and the two audio pumps (app codec <-> 16 kHz PCM <-> AMR-WB / AMR).

import (
	"context"
	"net"
	"sync"
	"time"

	imsvoice "github.com/damonto/ims-go/ims/voice"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/pion/rtp"
)

type sipSession struct {
	srv     *sipServer
	user    string
	leg     *rtpLeg
	local   net.IP
	contact sip.ContactHeader
	callID  string
	uas     *sipgo.DialogServerSession // the app called us
	uac     *sipgo.DialogClientSession // we called the app
	ctx     context.Context
	cancel  context.CancelFunc
	keys    chan byte

	mu      sync.Mutex
	id      uint64
	call    voiceCall
	codec   *imsCodec
	imsOver bool // the IMS call ended by itself: no hang-up needed
	closing bool
	ssrc    uint32
	seq     uint16
	ts      uint32
}

func newSIPSession(srv *sipServer, user string, leg *rtpLeg, local net.IP, contact sip.ContactHeader) *sipSession {
	ctx, cancel := context.WithCancel(context.Background())
	return &sipSession{
		srv: srv, user: user, leg: leg, local: local, contact: contact, ctx: ctx, cancel: cancel,
		keys: make(chan byte, 32), ssrc: randU32(), seq: uint16(randU32()), ts: randU32(),
	}
}

func (x *sipSession) setID(id uint64) {
	x.mu.Lock()
	x.id = id
	x.mu.Unlock()
}

func (x *sipSession) getID() uint64 {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.id
}

func (x *sipSession) sipCallID() string { return x.callID }

func (x *sipSession) imsGone() {
	x.mu.Lock()
	x.imsOver = true
	x.mu.Unlock()
}

// sdp is our side of the media: the one codec in use.
func (x *sipSession) sdp(hold bool) []byte {
	_, codec, dtmf := x.leg.get()
	fmts := sipOffer
	if codec != nil {
		fmts = []appFmt{codec.appFmt}
	}
	return buildSDP(x.local, x.leg.port, x.getID(), fmts, dtmf, hold)
}

// attach connects the answered IMS call.
func (x *sipSession) attach(call voiceCall) error {
	codec, err := newIMSCodec(call.Media())
	x.mu.Lock()
	x.call, x.codec = call, codec
	x.mu.Unlock()
	if err != nil {
		return err
	}
	_, app, _ := x.leg.get()
	x.srv.be.note(x.getID(), x.user, codec.name()+" ⇄ "+app.name)
	return nil
}

func (x *sipSession) start() {
	go x.toApp()
	go x.fromApp()
	go x.sendKeys()
}

// toApp: IMS RTP (AMR) -> PCM -> the app's codec -> RTP.
func (x *sipSession) toApp() {
	x.mu.Lock()
	call, codec := x.call, x.codec
	x.mu.Unlock()
	var (
		in0     uint32
		have0   bool
		seq     = uint16(randU32())
		base    = randU32()
		ssrc    = randU32()
		divisor = uint32(codec.clock() / 8000) // G.722 and G.711 both count 8000 per second
		pt      = codec.media.PayloadType
		bad     int
	)
	for {
		raw, _, err := call.ReadRTP(x.ctx)
		if err != nil {
			return
		}
		var p imsvoice.RTPPacket
		if len(raw) < 12 || raw[0]>>6 != 2 || p.UnmarshalBinary(raw) != nil || p.PayloadType != pt {
			continue // RTCP, DTMF events, junk
		}
		frames, err := codec.decode(p.Payload)
		if err != nil {
			if bad++; bad <= 3 {
				x.srv.log.Warn("phone apps: AMR decode", "err", err)
			}
		}
		_, app, _ := x.leg.get()
		if app == nil {
			continue
		}
		first := !have0
		if first {
			in0, have0 = p.Timestamp, true
		}
		ts := base + (p.Timestamp-in0)/divisor
		for i, pcm := range frames {
			x.leg.write(&rtp.Packet{
				Header:  rtp.Header{Version: 2, PayloadType: app.pt, SequenceNumber: seq, Timestamp: ts + uint32(i*160), SSRC: ssrc, Marker: first && i == 0},
				Payload: app.encode(pcm),
			})
			seq++
		}
	}
}

// fromApp: the app's RTP -> PCM -> AMR -> IMS RTP; keys sent as RTP events
// (RFC 4733) go to the network as DTMF.
func (x *sipSession) fromApp() {
	var (
		pcm     []int16
		buf     = make([]byte, 1500)
		lastKey uint32
		haveKey bool
	)
	for {
		n, from, err := x.leg.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if !x.leg.latch(from) {
			continue // not from the app's address
		}
		var p rtp.Packet
		if p.Unmarshal(buf[:n]) != nil {
			continue
		}
		_, app, dtmfPT := x.leg.get()
		switch {
		case dtmfPT > 0 && int(p.PayloadType) == dtmfPT:
			if len(p.Payload) >= 4 && (!haveKey || p.Timestamp != lastKey) {
				lastKey, haveKey = p.Timestamp, true
				if k, ok := dtmfDigit(p.Payload[0]); ok {
					x.key(k)
				}
			}
		case app != nil && p.PayloadType == app.pt:
			pcm = app.decode(pcm, p.Payload)
			for len(pcm) >= frame16k {
				x.sendToIMS(pcm[:frame16k])
				pcm = append(pcm[:0], pcm[frame16k:]...)
			}
		}
	}
}

func (x *sipSession) sendToIMS(frame []int16) {
	x.mu.Lock()
	call, codec := x.call, x.codec
	if call == nil || codec == nil {
		x.mu.Unlock()
		return
	}
	payload, err := codec.encode(frame)
	if err != nil {
		x.mu.Unlock()
		return
	}
	pkt := imsvoice.RTPPacket{PayloadType: codec.media.PayloadType, SequenceNumber: x.seq, Timestamp: x.ts, SSRC: x.ssrc, Payload: payload}
	x.seq++
	x.ts += uint32(codec.clock() / 50)
	x.mu.Unlock()
	if raw, err := pkt.MarshalBinary(); err == nil {
		_ = call.WriteRTP(x.ctx, raw)
	}
}

func (x *sipSession) key(k byte) {
	select {
	case x.keys <- k:
	default:
	}
}

// sendKeys passes pressed keys to the network one after the other.
func (x *sipSession) sendKeys() {
	for {
		select {
		case <-x.ctx.Done():
			return
		case k := <-x.keys:
			x.mu.Lock()
			call := x.call
			x.mu.Unlock()
			if call == nil {
				continue
			}
			ctx, cancel := context.WithTimeout(x.ctx, 10*time.Second)
			if err := call.SendDTMF(ctx, imsvoice.DTMFRequest{Digits: string(k)}); err != nil {
				x.srv.log.Debug("phone apps: DTMF", "err", err)
			}
			cancel()
		}
	}
}

// release frees what a session holds that never became the app call.
func (x *sipSession) release() {
	x.cancel()
	_ = x.leg.conn.Close()
	if x.uac != nil {
		_ = x.uac.Close()
	}
}

// close ends the call on both sides. bye: also tell the app.
func (x *sipSession) close(reason string, bye bool) {
	x.mu.Lock()
	if x.closing {
		x.mu.Unlock()
		return
	}
	x.closing = true
	call, imsOver, id := x.call, x.imsOver, x.id
	x.mu.Unlock()
	x.srv.log.Info("phone apps: call closed", "id", id, "user", x.user, "reason", reason)
	x.cancel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if call != nil && !imsOver {
		_ = call.Hangup(ctx)
	}
	if bye {
		if x.uas != nil {
			_ = x.uas.Bye(ctx)
		} else if x.uac != nil {
			_ = x.uac.Bye(ctx)
		}
	}
	if x.uas != nil {
		_ = x.uas.Close()
	}
	if x.uac != nil {
		_ = x.uac.Close()
	}
	_ = x.leg.conn.Close()
	x.srv.mu.Lock()
	if x.srv.sess == x {
		x.srv.sess = nil
	}
	x.srv.mu.Unlock()
}
