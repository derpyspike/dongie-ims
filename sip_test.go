// SPDX-License-Identifier: GPL-3.0-only

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	imsvoice "github.com/damonto/ims-go/ims/voice"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/pion/rtp"

	"dongie-ims/g722"
)

func TestG711(t *testing.T) {
	for _, c := range []struct {
		name string
		enc  func(int16) byte
		dec  func(byte) int16
	}{{"ulaw", ulawEncode, ulawDecode}, {"alaw", alawEncode, alawDecode}} {
		var sig, noise float64
		for i := 0; i < 8000; i++ {
			s := int16(12000 * math.Sin(2*math.Pi*440*float64(i)/8000))
			d := c.dec(c.enc(s))
			sig += float64(s) * float64(s)
			noise += float64(s-d) * float64(s-d)
		}
		if snr := 10 * math.Log10(sig/noise); snr < 30 {
			t.Errorf("%s: round-trip SNR %.1f dB, want >= 30", c.name, snr)
		}
		for _, s := range []int16{0, 1, -1, 100, -100, 32767, -32768} {
			if d := int(c.dec(c.enc(s))); math.Abs(float64(d-int(s))) > 1100 {
				t.Errorf("%s: %d -> %d", c.name, s, d)
			}
		}
	}
}

func TestDigest(t *testing.T) {
	ha1 := md5hex("alice:" + sipRealm + ":s3cret")
	a := parseDigest(`Digest username="alice", realm="dongie", nonce="abc", uri="sip:dongie", response="x", algorithm=MD5, cnonce="0a4f113b", qop=auth, nc=00000001`)
	if a["username"] != "alice" || a["qop"] != "auth" || a["nc"] != "00000001" || a["algorithm"] != "MD5" {
		t.Fatalf("parsed %v", a)
	}
	a["response"] = md5hex(ha1 + ":abc:00000001:0a4f113b:auth:" + md5hex("REGISTER:sip:dongie"))
	if !digestOK(a, "REGISTER", ha1) {
		t.Error("right response refused")
	}
	if digestOK(a, "INVITE", ha1) || digestOK(a, "REGISTER", md5hex("alice:dongie:other")) || digestOK(a, "REGISTER", "") {
		t.Error("wrong response accepted")
	}
	s := newSIPServer(nil, "", nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if ok, _ := s.nonceState(s.nonce(time.Now())); !ok {
		t.Error("fresh nonce refused")
	}
	if ok, stale := s.nonceState(s.nonce(time.Now().Add(-time.Hour))); ok || !stale {
		t.Error("old nonce must be stale")
	}
	if ok, stale := s.nonceState("1234.deadbeef"); ok || stale {
		t.Error("foreign nonce accepted")
	}
}

func TestSDP(t *testing.T) {
	offer := "v=0\r\no=- 1 1 IN IP4 100.64.0.7\r\ns=-\r\nc=IN IP4 100.64.0.7\r\nt=0 0\r\n" +
		"m=audio 7078 RTP/AVP 96 0 8 9 101\r\na=rtpmap:96 opus/48000/2\r\na=rtpmap:101 telephone-event/8000\r\na=sendonly\r\n"
	info, err := parseSDP([]byte(offer))
	if err != nil {
		t.Fatal(err)
	}
	if info.remote.String() != "100.64.0.7:7078" || info.dtmfPT != 101 || !info.hold ||
		fmt.Sprint(info.fmts) != "[{0 PCMU} {8 PCMA} {9 G722}]" {
		t.Errorf("parsed %+v", info)
	}
	if _, err := parseSDP([]byte(strings.Replace(offer, "RTP/AVP", "RTP/SAVP", 1))); err == nil {
		t.Error("SRTP offer accepted")
	}
	if _, err := parseSDP([]byte(strings.Replace(offer, " 0 8 9 101", "", 1))); err == nil {
		t.Error("offer without a common codec accepted")
	}
	back, err := parseSDP(buildSDP(net.ParseIP("100.64.0.1"), 40123, 5, sipOffer, sipDTMFPT, false))
	if err != nil || back.remote.Port != 40123 || len(back.fmts) != 3 || back.fmts[0].name != "G722" || back.dtmfPT != 101 || back.hold {
		t.Errorf("own SDP: %+v %v", back, err)
	}
}

// ---- a fake IMS side ----

var testMedia = imsvoice.NegotiatedMedia{AudioFormat: imsvoice.AudioFormat{Codec: imsvoice.CodecAMRWB, PayloadType: 97, ClockRate: 16000, Channels: 1, OctetAlign: true}}

type fakeCall struct {
	mu     sync.Mutex
	hung   bool
	keys   string
	energy float64 // of the audio the app sent, after AMR-WB
	frames int
	dec    *imsCodec
}

func (c *fakeCall) Media() imsvoice.NegotiatedMedia { return testMedia }

func (c *fakeCall) WriteRTP(ctx context.Context, data []byte) error {
	var p imsvoice.RTPPacket
	if err := p.UnmarshalBinary(data); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	frames, err := c.dec.decode(p.Payload)
	if err != nil {
		return err
	}
	for _, f := range frames {
		c.frames++
		for _, s := range f {
			c.energy += float64(s) * float64(s)
		}
	}
	return nil
}

func (c *fakeCall) Hangup(ctx context.Context) error {
	c.mu.Lock()
	c.hung = true
	c.mu.Unlock()
	return nil
}

func (c *fakeCall) SendDTMF(ctx context.Context, req imsvoice.DTMFRequest) error {
	c.mu.Lock()
	c.keys += req.Digits
	c.mu.Unlock()
	return nil
}

// toneCall wraps fakeCall with a ReadRTP that produces the tone in real time.
type toneCall struct {
	*fakeCall
	enc  *imsCodec
	n    int
	seq  uint16
	tick *time.Ticker
}

func newToneCall() *toneCall {
	enc, _ := newIMSCodec(testMedia)
	dec, _ := newIMSCodec(testMedia)
	return &toneCall{fakeCall: &fakeCall{dec: dec}, enc: enc, tick: time.NewTicker(20 * time.Millisecond)}
}

func tone(n int) []int16 {
	out := make([]int16, frame16k)
	for i := range out {
		out[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(n*frame16k+i)/16000))
	}
	return out
}

func (c *toneCall) ReadRTP(ctx context.Context) ([]byte, net.Addr, error) {
	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case <-c.tick.C:
	}
	payload, err := c.enc.encode(tone(c.n))
	if err != nil {
		return nil, nil, err
	}
	p := imsvoice.RTPPacket{PayloadType: 97, SequenceNumber: c.seq, Timestamp: uint32(c.n * frame16k), SSRC: 1, Payload: payload}
	c.n++
	c.seq++
	raw, err := p.MarshalBinary()
	return raw, nil, err
}

type fakeBackend struct {
	mu       sync.Mutex
	call     *toneCall
	ringID   uint64
	rejected bool
	dialed   string
	phone    string
	codec    string
	dialErr  error
}

func (b *fakeBackend) registered() bool { return true }
func (b *fakeBackend) busy() bool       { return false }
func (b *fakeBackend) bridged() bool    { return false }
func (b *fakeBackend) ringing(id uint64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ringID == id
}
func (b *fakeBackend) answer(ctx context.Context, id uint64) (voiceCall, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ringID != id {
		return nil, errors.New("not ringing")
	}
	b.ringID = 0
	b.call = newToneCall()
	return b.call, nil
}
func (b *fakeBackend) reject(id uint64) {
	b.mu.Lock()
	b.rejected, b.ringID = true, 0
	b.mu.Unlock()
}
func (b *fakeBackend) outgoing(to string) uint64 { return 41 }
func (b *fakeBackend) dial(ctx context.Context, id uint64, to string) (voiceCall, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.dialErr != nil {
		return nil, b.dialErr
	}
	b.dialed = to
	b.call = newToneCall()
	return b.call, nil
}
func (b *fakeBackend) note(id uint64, phone, codec string) {
	b.mu.Lock()
	b.phone = phone
	if codec != "" {
		b.codec = codec
	}
	b.mu.Unlock()
}
func (b *fakeBackend) theCall() *toneCall {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.call
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 250; i++ {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func freePort(t *testing.T) int {
	l, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.LocalAddr().(*net.UDPAddr).Port
}

// appAudio plays the app's side of the media on conn: sends a G.722 tone to
// the server and counts what comes back.
type appAudio struct {
	conn *net.UDPConn
	mu   sync.Mutex
	got  int
	pt   uint8
	loud float64
}

func (a *appAudio) run(ctx context.Context, to *net.UDPAddr, key bool) {
	go func() {
		dec := g722.NewDecoder()
		buf := make([]byte, 1500)
		for {
			// The test's calls share one socket. A reader that outlived its
			// call would take the next call's packets (all of them on one
			// CPU), so it wakes up regularly and leaves when its call is over.
			_ = a.conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
			n, _, err := a.conn.ReadFromUDP(buf)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					continue
				}
				return
			}
			var p rtp.Packet
			if p.Unmarshal(buf[:n]) != nil {
				continue
			}
			pcm := dec.Decode(nil, p.Payload)
			a.mu.Lock()
			a.got++
			a.pt = p.PayloadType
			for _, s := range pcm {
				a.loud += float64(s) * float64(s)
			}
			a.mu.Unlock()
		}
	}()
	enc := g722.NewEncoder()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for n := 0; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		p := rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 9, SequenceNumber: uint16(n), Timestamp: uint32(n * 160), SSRC: 7}, Payload: enc.Encode(nil, tone(n))}
		raw, _ := p.Marshal()
		_, _ = a.conn.WriteToUDP(raw, to)
		if key && n == 10 { // key "5" as an RTP event, sent three times like real apps do
			for i := 0; i < 3; i++ {
				e := rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 101, SequenceNumber: uint16(1000 + i), Timestamp: 99999, SSRC: 7}, Payload: []byte{5, 0x80, 0, 160}}
				raw, _ := e.Marshal()
				_, _ = a.conn.WriteToUDP(raw, to)
			}
		}
	}
}

func (a *appAudio) stats() (int, uint8, float64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.got, a.pt, a.loud
}

func TestSIPCalls(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "ims-sip.json")
	port := freePort(t)
	cfg := sipConfig{Enabled: true, Port: port, Accounts: []sipAccount{{User: "alice", HA1: md5hex("alice:" + sipRealm + ":s3cret")}}}
	b, _ := json.Marshal(cfg)
	if err := os.WriteFile(cfgPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	be := &fakeBackend{}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	srv := newSIPServer(be, cfgPath, nil, log)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go srv.run(ctx)
	waitFor(t, "the SIP server", func() bool { return srv.status().Listening })

	// ---- the "phone app" ----
	appPort := freePort(t)
	ua, err := sipgo.NewUA(sipgo.WithUserAgent("testphone"))
	if err != nil {
		t.Fatal(err)
	}
	defer ua.Close()
	appSrv, _ := sipgo.NewServer(ua)
	client, _ := sipgo.NewClient(ua, sipgo.WithClientHostname("127.0.0.1"), sipgo.WithClientPort(appPort))
	contact := sip.ContactHeader{Address: sip.Uri{Scheme: "sip", User: "alice", Host: "127.0.0.1", Port: appPort}}
	dua := &sipgo.DialogUA{Client: client, ContactHDR: contact}
	media, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer media.Close()
	mediaPort := media.LocalAddr().(*net.UDPAddr).Port
	appSDP := []byte(fmt.Sprintf("v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio %d RTP/AVP 9 0 101\r\na=rtpmap:101 telephone-event/8000\r\na=sendrecv\r\n", mediaPort))

	var (
		inMu   sync.Mutex
		inDlg  *sipgo.DialogServerSession
		inFrom string
		inSrc  string
		gotBye = make(chan struct{}, 1)
		outDlg *sipgo.DialogClientSession
		answer = 200
	)
	appSrv.OnInvite(func(req *sip.Request, tx sip.ServerTransaction) {
		d, err := dua.ReadInvite(req, tx)
		if err != nil {
			t.Error(err)
			return
		}
		inMu.Lock()
		inDlg, inFrom, inSrc = d, req.From().Address.User, req.Source()+" via "+req.Via().Host+":"+fmt.Sprint(req.Via().Port)
		code := answer
		inMu.Unlock()
		_ = d.Respond(180, "Ringing", nil)
		if code != 200 {
			_ = d.Respond(code, "Decline", nil)
			return
		}
		_ = d.RespondSDP(appSDP)
	})
	appSrv.OnAck(func(req *sip.Request, tx sip.ServerTransaction) {
		inMu.Lock()
		d := inDlg
		inMu.Unlock()
		if d != nil {
			_ = d.ReadAck(req, tx)
		}
	})
	appSrv.OnBye(func(req *sip.Request, tx sip.ServerTransaction) {
		inMu.Lock()
		d, o := inDlg, outDlg
		inMu.Unlock()
		if o != nil && o.ReadBye(req, tx) == nil {
		} else if d != nil {
			_ = d.ReadBye(req, tx)
		}
		select {
		case gotBye <- struct{}{}:
		default:
		}
	})
	go func() { _ = appSrv.ListenAndServe(ctx, "udp", fmt.Sprintf("127.0.0.1:%d", appPort)) }()
	time.Sleep(200 * time.Millisecond)

	server := sip.Uri{Scheme: "sip", Host: "127.0.0.1", Port: port}
	register := func(password string, expires int) int {
		req := sip.NewRequest(sip.REGISTER, server)
		aor := sip.Uri{Scheme: "sip", User: "alice", Host: "127.0.0.1"}
		from := &sip.FromHeader{Address: aor, Params: sip.NewParams()}
		from.Params.Add("tag", sip.GenerateTagN(8))
		req.AppendHeader(from)
		req.AppendHeader(&sip.ToHeader{Address: aor})
		req.AppendHeader(&contact)
		req.AppendHeader(sip.NewHeader("Expires", fmt.Sprint(expires)))
		req.AppendHeader(sip.NewHeader("User-Agent", "testphone"))
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		res, err := client.Do(rctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != 401 {
			return res.StatusCode
		}
		res, err = client.DoDigestAuth(rctx, req, res, sipgo.DigestAuth{Username: "alice", Password: password})
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode
	}
	if code := register("wrong", 600); code != 401 {
		t.Fatalf("wrong password: %d, want 401", code)
	}
	if n := len(srv.status().Apps); n != 0 {
		t.Fatalf("%d apps registered after a wrong login", n)
	}
	if code := register("s3cret", 600); code != 200 {
		t.Fatalf("register: %d, want 200", code)
	}
	st := srv.status()
	if len(st.Apps) != 1 || st.Apps[0].User != "alice" || st.Apps[0].Agent != "testphone" || st.Apps[0].Expires < 590 {
		t.Fatalf("status after register: %+v", st)
	}

	// ---- the app calls a number ----
	to := sip.Uri{Scheme: "sip", User: "+34600112233", Host: "127.0.0.1", Port: port}
	ictx, icancel := context.WithTimeout(ctx, 10*time.Second)
	d, err := dua.Invite(ictx, to, appSDP, sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatal(err)
	}
	inMu.Lock()
	outDlg = d
	inMu.Unlock()
	if err := d.WaitAnswer(ictx, sipgo.AnswerOptions{Username: "alice", Password: "s3cret"}); err != nil {
		t.Fatalf("outgoing call: %v", err)
	}
	if err := d.Ack(ictx); err != nil {
		t.Fatal(err)
	}
	icancel()
	ans, err := parseSDP(d.InviteResponse.Body())
	if err != nil || len(ans.fmts) != 1 || ans.fmts[0].name != "G722" || ans.dtmfPT != 101 {
		t.Fatalf("answer SDP: %+v %v\n%s", ans, err, d.InviteResponse.Body())
	}
	audio := &appAudio{conn: media}
	actx, acancel := context.WithCancel(ctx)
	go audio.run(actx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: ans.remote.Port}, true)
	waitFor(t, "audio both ways", func() bool {
		got, _, _ := audio.stats()
		c := be.theCall()
		c.mu.Lock()
		defer c.mu.Unlock()
		return got >= 25 && c.frames >= 25 && c.keys != ""
	})
	got, pt, loud := audio.stats()
	call := be.theCall()
	call.mu.Lock()
	rmsIMS := math.Sqrt(call.energy / float64(call.frames*frame16k))
	keys := call.keys
	call.mu.Unlock()
	rmsApp := math.Sqrt(loud / float64(got*frame16k))
	t.Logf("outgoing: app got %d packets (PT %d, RMS %.0f), IMS got RMS %.0f, keys %q, codec %q", got, pt, rmsApp, rmsIMS, keys, be.codec)
	if pt != 9 || rmsApp < 2000 || rmsIMS < 2000 {
		t.Errorf("tone did not get through: PT %d, RMS to app %.0f, RMS to IMS %.0f (sent 5657)", pt, rmsApp, rmsIMS)
	}
	if keys != "5" {
		t.Errorf("DTMF: got %q, want \"5\" once", keys)
	}
	if be.dialed != "+34600112233" || be.phone != "alice" || srv.status().Call != 41 {
		t.Errorf("dialed %q phone %q status %+v", be.dialed, be.phone, srv.status())
	}
	bctx, bcancel := context.WithTimeout(ctx, 5*time.Second)
	if err := d.Bye(bctx); err != nil {
		t.Errorf("BYE: %v", err)
	}
	bcancel()
	acancel()
	waitFor(t, "hang-up on the IMS side", func() bool {
		call.mu.Lock()
		defer call.mu.Unlock()
		return call.hung && srv.current() == nil
	})
	inMu.Lock()
	outDlg = nil
	inMu.Unlock()

	// ---- somebody calls: the app rings and answers ----
	be.mu.Lock()
	be.ringID, be.call = 7, nil
	be.mu.Unlock()
	audio2 := &appAudio{conn: media}
	done := make(chan struct{})
	go func() { srv.ring(7, "+34600999888"); close(done) }()
	waitFor(t, "the answered incoming call", func() bool { return be.theCall() != nil && srv.current() != nil })
	<-done
	inMu.Lock()
	body, from := inDlg.InviteRequest.Body(), inFrom
	inMu.Unlock()
	off, err := parseSDP(body)
	inMu.Lock()
	t.Logf("incoming INVITE came from %s (server port %d)", inSrc, port)
	if !strings.HasPrefix(inSrc, fmt.Sprintf("127.0.0.1:%d via 127.0.0.1:%d", port, port)) {
		t.Errorf("INVITE to the app must come from and name the server's port")
	}
	inMu.Unlock()
	if err != nil || from != "+34600999888" {
		t.Fatalf("incoming INVITE: from %q, SDP %+v %v", from, off, err)
	}
	a2ctx, a2cancel := context.WithCancel(ctx)
	go audio2.run(a2ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: off.remote.Port}, false)
	waitFor(t, "audio on the incoming call", func() bool {
		got, _, _ := audio2.stats()
		c := be.theCall()
		c.mu.Lock()
		defer c.mu.Unlock()
		return got >= 25 && c.frames >= 25
	})
	got, pt, loud = audio2.stats()
	t.Logf("incoming: app got %d packets (PT %d, RMS %.0f)", got, pt, math.Sqrt(loud/float64(got*frame16k)))
	// the caller hangs up: the app must get a BYE, and no hang-up goes to IMS
	in := be.theCall()
	srv.callEnded(7)
	select {
	case <-gotBye:
	case <-time.After(5 * time.Second):
		t.Error("the app got no BYE when the call ended")
	}
	a2cancel()
	waitFor(t, "the session to close", func() bool { return srv.current() == nil })
	in.mu.Lock()
	if in.hung {
		t.Error("IMS call hung up although it had ended by itself")
	}
	in.mu.Unlock()

	// ---- the app declines: the IMS call is rejected ----
	inMu.Lock()
	answer = 603
	inMu.Unlock()
	be.mu.Lock()
	be.ringID, be.call, be.rejected = 8, nil, false
	be.mu.Unlock()
	srv.ring(8, "")
	be.mu.Lock()
	rej := be.rejected
	be.mu.Unlock()
	inMu.Lock()
	from = inFrom
	inMu.Unlock()
	if !rej || from != "anonymous" {
		t.Errorf("decline: rejected=%v, hidden caller shown as %q", rej, from)
	}

	// ---- unregister ----
	if code := register("s3cret", 0); code != 200 {
		t.Fatalf("unregister: %d", code)
	}
	if n := len(srv.status().Apps); n != 0 {
		t.Errorf("%d apps left after unregistering", n)
	}
}

func TestSIPAllow(t *testing.T) {
	ip := func(s string) net.IP { return net.ParseIP(s) }

	// default: loopback + bridgeNets, nothing else
	def := []struct {
		ip   string
		want bool
	}{
		{"127.0.0.1", true}, {"::1", true},
		{"100.64.1.2", true}, {"fd7a:115c:a1e0::1", true}, {"192.168.4.10", true}, {"192.168.5.10", true},
		{"192.168.1.50", false}, {"10.0.0.5", false}, {"8.8.8.8", false}, {"192.168.6.10", false},
	}
	for _, c := range def {
		if got := sipPeerOK(ip(c.ip), nil); got != c.want {
			t.Errorf("default: %s allowed=%v, want %v", c.ip, got, c.want)
		}
	}
	if sipPeerOK(nil, nil) {
		t.Error("nil peer allowed")
	}

	// extra CIDRs from -sip-allow
	cli, err := parseCIDRs([]string{"192.168.1.0/24", " 10.0.0.0/24 ", ""})
	if err != nil {
		t.Fatalf("-sip-allow: %v", err)
	}
	for _, c := range []struct {
		ip   string
		want bool
	}{{"192.168.1.50", true}, {"10.0.0.5", true}, {"8.8.8.8", false}, {"127.0.0.1", true}, {"192.168.5.10", true}} {
		if got := sipPeerOK(ip(c.ip), cli); got != c.want {
			t.Errorf("-sip-allow: %s allowed=%v, want %v", c.ip, got, c.want)
		}
	}

	// -sip-allow is fixed at startup: the settings file never adds peers
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "ims-sip.json")
	b, _ := json.Marshal(sipConfig{Port: 5060, Accounts: []sipAccount{{User: "alice", HA1: md5hex("alice:dongie:pw")}}})
	if err := os.WriteFile(cfgPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	srv := newSIPServer(nil, cfgPath, cli, slog.New(slog.NewTextHandler(io.Discard, nil)))
	for _, c := range []struct {
		ip   string
		want bool
	}{{"192.168.1.50", true}, {"10.0.0.5", true}, {"8.8.8.8", false}, {"127.0.0.1", true}, {"100.64.1.2", true}} {
		if got := srv.peerOK(ip(c.ip)); got != c.want {
			t.Errorf("-sip-allow: %s allowed=%v, want %v", c.ip, got, c.want)
		}
	}
	if got := newSIPServer(nil, cfgPath, nil, srv.log).peerOK(ip("192.168.1.50")); got {
		t.Error("peer allowed without -sip-allow")
	}

	// invalid CIDR from the command line is an error
	if _, err := parseCIDRs([]string{"192.168.1.0/24", "192.168.1.0/33"}); err == nil {
		t.Error("bad CIDR accepted")
	}

	// wide networks get a startup warning; narrower ones don't
	for _, c := range []struct {
		cidr string
		want bool
	}{
		{"0.0.0.0/0", true}, {"10.0.0.0/8", true}, {"10.0.0.0/7", true},
		{"192.168.1.0/24", false}, {"10.0.0.0/9", false},
		{"::/0", true}, {"2001:db8::/16", true}, {"2001:db8::/17", false}, {"fd00::/8", true},
	} {
		_, n, err := net.ParseCIDR(c.cidr)
		if err != nil {
			t.Fatal(err)
		}
		if got := wideCIDR(n); got != c.want {
			t.Errorf("wideCIDR(%s)=%v, want %v", c.cidr, got, c.want)
		}
	}
}
