// SPDX-License-Identifier: GPL-3.0-only

package main

// Phone apps: a small SIP registrar and call endpoint, so a softphone
// (Linphone, Zoiper, ... or an Asterisk) can take and make the SIM's calls
// like the browser does. Reachable only from the tailnet, the hotspot and USB
// (bridgeNets) and from the stick itself, plus extra CIDRs from -sip-allow and
// the settings' "allow"; plain SIP over UDP/TCP with digest login, plain RTP
// (G.722, or G.711) on the browser calls' port range.
//
// dongie writes the settings (-sip-file): on/off, port and the accounts as
// HA1 hashes, so no password is stored. Accounts are read on every request;
// only on/off and the port need POST /v1/sip/reload.

import (
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	imsvoice "github.com/damonto/ims-go/ims/voice"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
)

const (
	sipRealm      = "dongie"
	sipMaxBinds   = 8
	sipMinExpires = 60
	sipMaxExpires = 3600
	sipNonceLife  = 10 * time.Minute
)

type sipAccount struct {
	User string `json:"user"`
	HA1  string `json:"ha1"` // hex MD5("user:dongie:password")
}

type sipConfig struct {
	Enabled  bool         `json:"enabled"`
	Port     int          `json:"port"`
	Accounts []sipAccount `json:"accounts"`
	Allow    []string     `json:"allow"` // extra CIDRs allowed to use SIP
}

func readSIPConfig(path string) sipConfig {
	var c sipConfig
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &c)
	}
	if c.Port < 1024 || c.Port > 65535 {
		c.Port = 5060
	}
	return c
}

func (c sipConfig) ha1(user string) string {
	for _, a := range c.Accounts {
		if a.User == user && len(a.HA1) == 32 {
			return strings.ToLower(a.HA1)
		}
	}
	return ""
}

// parseCIDRs parses CIDR strings (empty ones are skipped). The error names the
// first one that isn't a CIDR.
func parseCIDRs(cidrs []string) ([]*net.IPNet, error) {
	nets := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			return nil, fmt.Errorf("%q: %w", c, err)
		}
		nets = append(nets, n)
	}
	return nets, nil
}

// voiceCall is the part of an ims-go call the app leg uses.
type voiceCall interface {
	Media() imsvoice.NegotiatedMedia
	ReadRTP(ctx context.Context) ([]byte, net.Addr, error)
	WriteRTP(ctx context.Context, data []byte) error
	Hangup(ctx context.Context) error
	SendDTMF(ctx context.Context, req imsvoice.DTMFRequest) error
}

// sipBackend is what the SIP side needs from the IMS side.
type sipBackend interface {
	registered() bool       // on IMS: calls can be made
	busy() bool             // a call is ringing, dialing or up
	bridged() bool          // a browser has a call
	ringing(id uint64) bool // incoming call still unanswered
	answer(ctx context.Context, id uint64) (voiceCall, error)
	reject(id uint64)
	outgoing(to string) uint64
	dial(ctx context.Context, id uint64, to string) (voiceCall, error)
	note(id uint64, phone, codec string)
}

var sipNets = func() []*net.IPNet {
	var out []*net.IPNet
	for _, c := range bridgeNets {
		_, n, _ := net.ParseCIDR(c)
		out = append(out, n)
	}
	return out
}()

// sipPeerOK: the tailnet, the hotspot, USB, the stick itself and the extra
// CIDRs; a nil ip (unknown source) is never allowed.
func sipPeerOK(ip net.IP, extra []*net.IPNet) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	for _, n := range sipNets {
		if n.Contains(ip) {
			return true
		}
	}
	for _, n := range extra {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

type sipBinding struct {
	key       string
	user      string
	contact   sip.Uri
	source    string // where the REGISTER came from: requests go back there
	transport string
	agent     string
	expires   time.Time
}

type authFail struct {
	n     int
	since time.Time
}

type sipServer struct {
	log        *slog.Logger
	be         sipBackend
	configPath string
	nets       []*net.IPNet // -sip-allow, fixed at startup
	secret     []byte
	reloadCh   chan struct{}

	mu        sync.Mutex
	ctx       context.Context
	ua        *sipgo.UserAgent
	port      int
	listening bool
	lastErr   string
	bindings  []*sipBinding
	sess      *sipSession
	fails     map[string]*authFail
}

func newSIPServer(be sipBackend, configPath string, allow []*net.IPNet, log *slog.Logger) *sipServer {
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	return &sipServer{log: log, be: be, configPath: configPath, nets: allow, secret: secret, reloadCh: make(chan struct{}, 1), fails: map[string]*authFail{}}
}

// allowNets: the extra CIDRs for SIP peers, -sip-allow plus the settings'
// "allow". Bad entries in the settings are skipped (warned about when read).
func (s *sipServer) allowNets(cfg sipConfig) []*net.IPNet {
	if len(cfg.Allow) == 0 {
		return s.nets
	}
	nets := make([]*net.IPNet, 0, len(s.nets)+len(cfg.Allow))
	nets = append(nets, s.nets...)
	for _, c := range cfg.Allow {
		if _, n, err := net.ParseCIDR(strings.TrimSpace(c)); err == nil {
			nets = append(nets, n)
		}
	}
	return nets
}

// peerOK: the sender may talk to us (see sipPeerOK); the settings are read on
// every call so "allow" changes need no reload.
func (s *sipServer) peerOK(ip net.IP) bool {
	return sipPeerOK(ip, s.allowNets(readSIPConfig(s.configPath)))
}

// warnAllow: bad CIDRs in the settings are skipped; say so when they are read.
func (s *sipServer) warnAllow(cfg sipConfig) {
	for _, c := range cfg.Allow {
		if _, _, err := net.ParseCIDR(strings.TrimSpace(c)); err != nil {
			s.log.Warn("phone apps: ignoring bad allow CIDR", "cidr", c)
		}
	}
}

func (s *sipServer) reload() {
	select {
	case s.reloadCh <- struct{}{}:
	default:
	}
}

// run serves while the settings say "enabled", and follows reloads.
func (s *sipServer) run(ctx context.Context) {
	for ctx.Err() == nil {
		cfg := readSIPConfig(s.configPath)
		s.warnAllow(cfg)
		if !cfg.Enabled {
			select {
			case <-ctx.Done():
			case <-s.reloadCh:
			}
			continue
		}
		err := s.serve(ctx, cfg)
		s.mu.Lock()
		s.listening, s.ua, s.bindings = false, nil, nil
		if err != nil {
			s.lastErr = err.Error()
		}
		s.mu.Unlock()
		if err != nil && ctx.Err() == nil {
			s.log.Warn("phone apps: SIP server stopped", "err", err)
			select {
			case <-ctx.Done():
			case <-s.reloadCh:
			case <-time.After(30 * time.Second):
			}
		}
	}
}

func (s *sipServer) serve(ctx context.Context, cfg sipConfig) error {
	addr := ":" + strconv.Itoa(cfg.Port)
	udp, err := net.ListenPacket("udp", addr)
	if err != nil {
		return err
	}
	defer udp.Close()
	tcp, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer tcp.Close()
	ua, err := sipgo.NewUA(sipgo.WithUserAgent("dongie-ims"))
	if err != nil {
		return err
	}
	defer ua.Close()
	srv, err := sipgo.NewServer(ua)
	if err != nil {
		return err
	}
	srv.OnRegister(s.onRegister)
	srv.OnInvite(s.onInvite)
	srv.OnAck(s.onAck)
	srv.OnBye(s.onBye)
	srv.OnInfo(s.onInfo)
	srv.OnCancel(func(req *sip.Request, tx sip.ServerTransaction) {
		// a CANCEL for a running INVITE never gets here (the library answers
		// it and ends the INVITE); this one is too late or unknown
		_ = tx.Respond(sip.NewResponseFromRequest(req, 481, "Call/Transaction Does Not Exist", nil))
	})
	srv.OnOptions(func(req *sip.Request, tx sip.ServerTransaction) {
		if s.peer(req) != nil {
			_ = tx.Respond(sip.NewResponseFromRequest(req, 200, "OK", nil))
		}
	})
	srv.OnUpdate(func(req *sip.Request, tx sip.ServerTransaction) {
		code, reason := 481, "Call/Transaction Does Not Exist"
		if s.session(req) != nil {
			code, reason = 200, "OK"
		}
		_ = tx.Respond(sip.NewResponseFromRequest(req, code, reason, nil))
	})

	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errc := make(chan error, 2)
	go func() { errc <- srv.ServeUDP(udp) }()
	go func() { errc <- srv.ServeTCP(tcp) }()

	s.mu.Lock()
	s.ctx, s.ua, s.port, s.listening, s.lastErr = sctx, ua, cfg.Port, true, ""
	s.mu.Unlock()
	s.log.Info("phone apps: SIP server listening", "port", cfg.Port, "accounts", len(cfg.Accounts))
	defer func() {
		if x := s.current(); x != nil {
			x.close("phone apps stopped", true)
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-errc:
			return fmt.Errorf("listener: %w", err)
		case <-s.reloadCh:
			now := readSIPConfig(s.configPath)
			s.warnAllow(now)
			if !now.Enabled || now.Port != cfg.Port {
				s.log.Info("phone apps: settings changed, restarting the SIP server")
				return nil
			}
			// accounts changed: forget the registrations of removed ones
			s.mu.Lock()
			kept := s.bindings[:0]
			for _, b := range s.bindings {
				if now.ha1(b.user) != "" {
					kept = append(kept, b)
				}
			}
			s.bindings = kept
			s.mu.Unlock()
		}
	}
}

func (s *sipServer) current() *sipSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sess
}

// session returns the app call a request belongs to (by Call-ID).
func (s *sipServer) session(req *sip.Request) *sipSession {
	id := req.CallID()
	x := s.current()
	if id == nil || x == nil || x.sipCallID() != id.Value() {
		return nil
	}
	return x
}

// peer returns the sender's address, or nil when it isn't allowed to talk to
// us (those get no answer at all).
func (s *sipServer) peer(req *sip.Request) net.IP {
	host, _, err := net.SplitHostPort(req.Source())
	if err != nil {
		return nil
	}
	if ip := net.ParseIP(host); s.peerOK(ip) {
		return ip
	}
	return nil
}

// ---------------- digest login ----------------

func md5hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func (s *sipServer) nonce(at time.Time) string {
	ts := strconv.FormatInt(at.Unix(), 16)
	m := hmac.New(sha256.New, s.secret)
	m.Write([]byte(ts))
	return ts + "." + hex.EncodeToString(m.Sum(nil)[:10])
}

// nonceState: ours and fresh / ours but too old / not ours.
func (s *sipServer) nonceState(n string) (ok, stale bool) {
	ts, _, found := strings.Cut(n, ".")
	unix, err := strconv.ParseInt(ts, 16, 64)
	if !found || err != nil {
		return false, false
	}
	at := time.Unix(unix, 0)
	if subtle.ConstantTimeCompare([]byte(s.nonce(at)), []byte(n)) != 1 {
		return false, false
	}
	if age := time.Since(at); age < -time.Minute || age > sipNonceLife {
		return false, true
	}
	return true, false
}

// parseDigest reads `Digest key="value", key=value, ...`.
func parseDigest(h string) map[string]string {
	h = strings.TrimSpace(h)
	if len(h) < 7 || !strings.EqualFold(h[:7], "Digest ") {
		return nil
	}
	out := map[string]string{}
	rest := h[7:]
	for {
		rest = strings.TrimLeft(rest, " ,\t")
		eq := strings.IndexByte(rest, '=')
		if eq < 0 {
			break
		}
		key := strings.ToLower(strings.TrimSpace(rest[:eq]))
		rest = rest[eq+1:]
		var val string
		if strings.HasPrefix(rest, `"`) {
			end := strings.IndexByte(rest[1:], '"')
			if end < 0 {
				break
			}
			val, rest = rest[1:1+end], rest[end+2:]
		} else {
			end := strings.IndexByte(rest, ',')
			if end < 0 {
				end = len(rest)
			}
			val, rest = strings.TrimSpace(rest[:end]), rest[end:]
		}
		out[key] = val
	}
	return out
}

// digestOK checks an Authorization value against the account's HA1.
func digestOK(a map[string]string, method, ha1 string) bool {
	if a == nil || ha1 == "" || a["realm"] != sipRealm || a["response"] == "" {
		return false
	}
	if alg := a["algorithm"]; alg != "" && !strings.EqualFold(alg, "MD5") {
		return false
	}
	ha2 := md5hex(method + ":" + a["uri"])
	var want string
	switch a["qop"] {
	case "":
		want = md5hex(ha1 + ":" + a["nonce"] + ":" + ha2)
	case "auth":
		want = md5hex(ha1 + ":" + a["nonce"] + ":" + a["nc"] + ":" + a["cnonce"] + ":auth:" + ha2)
	default:
		return false
	}
	return subtle.ConstantTimeCompare([]byte(want), []byte(strings.ToLower(a["response"]))) == 1
}

// auth answers the request itself (401/403) unless the login is right.
func (s *sipServer) auth(req *sip.Request, tx sip.ServerTransaction, ip net.IP) (string, bool) {
	cfg := readSIPConfig(s.configPath)
	key := ip.String()
	s.mu.Lock()
	f := s.fails[key]
	if f != nil && time.Since(f.since) > time.Minute {
		delete(s.fails, key)
		f = nil
	}
	blocked := f != nil && f.n >= 10
	s.mu.Unlock()
	if blocked {
		_ = tx.Respond(sip.NewResponseFromRequest(req, 403, "Forbidden", nil))
		return "", false
	}
	stale := false
	h := req.GetHeader("Authorization")
	if h == nil {
		h = req.GetHeader("Proxy-Authorization")
	}
	if h != nil {
		a := parseDigest(h.Value())
		ok, old := s.nonceState(a["nonce"])
		if digestOK(a, req.Method.String(), cfg.ha1(a["username"])) {
			if ok {
				return a["username"], true
			}
			stale = old
		} else {
			s.mu.Lock()
			if f == nil {
				f = &authFail{since: time.Now()}
				s.fails[key] = f
			}
			f.n++
			s.mu.Unlock()
			s.log.Warn("phone apps: wrong login", "from", key, "user", a["username"])
		}
	}
	chal := fmt.Sprintf(`Digest realm="%s", nonce="%s", algorithm=MD5, qop="auth"`, sipRealm, s.nonce(time.Now()))
	if stale {
		chal += ", stale=true"
	}
	res := sip.NewResponseFromRequest(req, 401, "Unauthorized", nil)
	res.AppendHeader(sip.NewHeader("WWW-Authenticate", chal))
	_ = tx.Respond(res)
	return "", false
}

// ---------------- registrar ----------------

func (s *sipServer) onRegister(req *sip.Request, tx sip.ServerTransaction) {
	ip := s.peer(req)
	if ip == nil {
		tx.Terminate()
		return
	}
	user, ok := s.auth(req, tx, ip)
	if !ok {
		return
	}
	if to := req.To(); to == nil || to.Address.User != user {
		_ = tx.Respond(sip.NewResponseFromRequest(req, 403, "Forbidden", nil))
		return
	}
	def := sipMaxExpires
	if h := req.GetHeader("Expires"); h != nil {
		if v, err := strconv.Atoi(strings.TrimSpace(h.Value())); err == nil && v >= 0 {
			def = v
		}
	}
	agent := ""
	if h := req.GetHeader("User-Agent"); h != nil {
		agent = strings.TrimSpace(h.Value())
		if len(agent) > 60 {
			agent = agent[:60]
		}
	}
	now := time.Now()
	full := false
	s.mu.Lock()
	for _, h := range req.GetHeaders("Contact") {
		c, ok := h.(*sip.ContactHeader)
		if !ok {
			continue
		}
		exp := def
		if v, ok := c.Params.Get("expires"); ok {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				exp = n
			}
		}
		if c.Address.Wildcard {
			if exp == 0 {
				s.dropLocked(func(b *sipBinding) bool { return b.user == user })
			}
			continue
		}
		key := user + "|" + c.Address.String()
		if inst, ok := c.Params.Get("+sip.instance"); ok && inst != "" {
			key = user + "|" + inst // the same app after a network change
		}
		s.dropLocked(func(b *sipBinding) bool { return b.key == key })
		if exp == 0 {
			continue
		}
		exp = min(max(exp, sipMinExpires), sipMaxExpires)
		if len(s.bindings) >= sipMaxBinds {
			full = true
			continue
		}
		s.bindings = append(s.bindings, &sipBinding{
			key: key, user: user, contact: *c.Address.Clone(), source: req.Source(),
			transport: strings.ToUpper(req.Transport()), agent: agent, expires: now.Add(time.Duration(exp) * time.Second),
		})
	}
	s.dropLocked(func(b *sipBinding) bool { return now.After(b.expires) })
	var mine []*sipBinding
	for _, b := range s.bindings {
		if b.user == user {
			mine = append(mine, b)
		}
	}
	s.mu.Unlock()
	if full {
		_ = tx.Respond(sip.NewResponseFromRequest(req, 503, "Too Many Registrations", nil))
		return
	}
	res := sip.NewResponseFromRequest(req, 200, "OK", nil)
	for _, b := range mine {
		ch := &sip.ContactHeader{Address: b.contact, Params: sip.NewParams()}
		ch.Params.Add("expires", strconv.Itoa(int(time.Until(b.expires).Seconds()+0.5)))
		res.AppendHeader(ch)
	}
	_ = tx.Respond(res)
}

func (s *sipServer) dropLocked(match func(*sipBinding) bool) {
	kept := s.bindings[:0]
	for _, b := range s.bindings {
		if !match(b) {
			kept = append(kept, b)
		}
	}
	s.bindings = kept
}

// ---------------- helpers for calls ----------------

// localIPFor: our address on the way to peer ("ip:port").
func localIPFor(peer string) (net.IP, error) {
	c, err := net.Dial("udp", peer)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP, nil
}

func sipHost(ip net.IP) string {
	if ip.To4() == nil {
		return "[" + ip.String() + "]"
	}
	return ip.String()
}

// dialogUA: client and Contact for one call, with our address towards the app.
func (s *sipServer) dialogUA(local net.IP, transport string) (*sipgo.DialogUA, error) {
	s.mu.Lock()
	ua, port := s.ua, s.port
	s.mu.Unlock()
	if ua == nil {
		return nil, errors.New("SIP server is not running")
	}
	client, err := sipgo.NewClient(ua, sipgo.WithClientHostname(local.String()), sipgo.WithClientPort(port))
	if err != nil {
		return nil, err
	}
	contact := sip.ContactHeader{Address: sip.Uri{Scheme: "sip", User: "dongie", Host: sipHost(local), Port: port}}
	if strings.EqualFold(transport, "TCP") {
		contact.Address.UriParams = sip.NewParams()
		contact.Address.UriParams.Add("transport", "tcp")
	}
	return &sipgo.DialogUA{Client: client, ContactHDR: contact}, nil
}

// reserve makes x the one app call, unless there is one already.
func (s *sipServer) reserve(x *sipSession) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sess != nil {
		return false
	}
	s.sess = x
	return true
}

func cleanDialed(user string) string {
	user = strings.ReplaceAll(user, "%2B", "+")
	user = strings.ReplaceAll(user, "%2b", "+")
	return strings.NewReplacer(" ", "", "-", "", "(", "", ")", "", ".", "").Replace(user)
}

// dialErr maps an ims-go dial error to the answer for the app.
func dialErr(err error) (int, string) {
	t := err.Error()
	switch {
	case strings.Contains(t, "486"), strings.Contains(t, "Busy"), strings.Contains(t, "600"):
		return 486, "Busy Here"
	case strings.Contains(t, "603"), strings.Contains(t, "Decline"):
		return 603, "Decline"
	case strings.Contains(t, "404"), strings.Contains(t, "484"), strings.Contains(t, "604"):
		return 404, "Not Found"
	case errors.Is(err, context.DeadlineExceeded), strings.Contains(t, "408"):
		return 408, "Request Timeout"
	}
	return 480, "Temporarily Unavailable"
}

// ---------------- calls from an app (outgoing) ----------------

func (s *sipServer) onInvite(req *sip.Request, tx sip.ServerTransaction) {
	ip := s.peer(req)
	if ip == nil {
		tx.Terminate()
		return
	}
	respond := func(code int, reason string) {
		_ = tx.Respond(sip.NewResponseFromRequest(req, code, reason, nil))
	}
	if to := req.To(); to != nil && to.Params.Has("tag") {
		s.onReinvite(req, tx)
		return
	}
	user, ok := s.auth(req, tx, ip)
	if !ok {
		return
	}
	number := cleanDialed(req.Recipient.User)
	if !validNumber(number) {
		respond(484, "Address Incomplete")
		return
	}
	if !s.be.registered() {
		respond(503, "Not Registered On The Mobile Network")
		return
	}
	info, err := parseSDP(req.Body())
	if err != nil {
		s.log.Info("phone apps: call refused", "user", user, "err", err)
		respond(488, "Not Acceptable Here")
		return
	}
	local, err := localIPFor(req.Source())
	if err != nil {
		respond(500, "Server Error")
		return
	}
	dua, err := s.dialogUA(local, req.Transport())
	if err != nil {
		respond(500, "Server Error")
		return
	}
	leg, err := newRTPLeg()
	if err != nil {
		respond(500, "Server Error")
		return
	}
	codec := newAppCodec(info.fmts[0])
	leg.set(info.remote, codec, info.dtmfPT)
	x := newSIPSession(s, user, leg, local, dua.ContactHDR)
	if s.be.busy() || !s.reserve(x) {
		leg.conn.Close()
		respond(486, "Busy Here")
		return
	}
	dlg, err := dua.ReadInvite(req, tx)
	if err != nil {
		x.close("bad INVITE", false)
		respond(400, "Bad Request")
		return
	}
	x.uas = dlg
	if cid := req.CallID(); cid != nil {
		x.callID = cid.Value()
	}
	_ = dlg.Respond(180, "Ringing", nil)
	id := s.be.outgoing(number)
	x.setID(id)
	s.be.note(id, user, "")
	s.log.Info("phone apps: dialing", "id", id, "user", user, "to", maskNumber(number), "codec", codec.name)

	// the library ends the INVITE transaction when this handler returns, so
	// the dialing happens here (every request has its own goroutine)
	dctx, cancel := context.WithTimeout(x.ctx, 90*time.Second)
	defer cancel()
	go func() { // the app gave up (CANCEL): stop dialing
		select {
		case <-dlg.Context().Done():
			cancel()
		case <-dctx.Done():
		}
	}()
	call, err := s.be.dial(dctx, id, number)
	if err != nil {
		code, reason := dialErr(err)
		s.log.Info("phone apps: call not connected", "id", id, "err", shortErr(err))
		_ = dlg.Respond(code, reason, nil)
		x.close("dial ended", false)
		return
	}
	if err := x.attach(call); err != nil {
		_ = dlg.Respond(488, "Not Acceptable Here", nil)
		x.close(err.Error(), false)
		return
	}
	x.start()
	if err := dlg.RespondSDP(x.sdp(false)); err != nil {
		s.log.Info("phone apps: answering the app failed", "err", err)
		x.close("the app did not confirm the call", true)
	}
}

// onReinvite: the app changes the media of its call (hold, new address).
func (s *sipServer) onReinvite(req *sip.Request, tx sip.ServerTransaction) {
	x := s.session(req)
	if x == nil {
		_ = tx.Respond(sip.NewResponseFromRequest(req, 481, "Call/Transaction Does Not Exist", nil))
		return
	}
	hold := false
	if len(req.Body()) > 0 {
		info, err := parseSDP(req.Body())
		if err != nil {
			_ = tx.Respond(sip.NewResponseFromRequest(req, 488, "Not Acceptable Here", nil))
			return
		}
		hold = info.hold
		if _, cur, _ := x.leg.get(); cur != nil && s.peerOK(info.remote.IP) {
			// keep the codec when the app still lists it, else take its first
			f := info.fmts[0]
			for _, o := range info.fmts {
				if o == cur.appFmt {
					f = o
				}
			}
			if f != cur.appFmt {
				cur = newAppCodec(f)
			}
			x.leg.set(info.remote, cur, info.dtmfPT)
		}
	}
	res := sip.NewSDPResponseFromRequest(req, x.sdp(hold))
	if res.Contact() == nil {
		res.AppendHeader(&x.contact)
	}
	_ = tx.Respond(res)
}

func (s *sipServer) onAck(req *sip.Request, tx sip.ServerTransaction) {
	if x := s.session(req); x != nil && x.uas != nil {
		_ = x.uas.ReadAck(req, tx)
	}
}

func (s *sipServer) onBye(req *sip.Request, tx sip.ServerTransaction) {
	x := s.session(req)
	if x == nil {
		_ = tx.Respond(sip.NewResponseFromRequest(req, 481, "Call/Transaction Does Not Exist", nil))
		return
	}
	var err error
	if x.uas != nil {
		err = x.uas.ReadBye(req, tx)
	} else if x.uac != nil {
		err = x.uac.ReadBye(req, tx)
	}
	if err != nil {
		_ = tx.Respond(sip.NewResponseFromRequest(req, 200, "OK", nil))
	}
	x.close("hung up in the app", false)
}

// onInfo: keys sent as SIP INFO (application/dtmf-relay or application/dtmf).
func (s *sipServer) onInfo(req *sip.Request, tx sip.ServerTransaction) {
	x := s.session(req)
	if x == nil {
		_ = tx.Respond(sip.NewResponseFromRequest(req, 481, "Call/Transaction Does Not Exist", nil))
		return
	}
	body := strings.TrimSpace(string(req.Body()))
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(strings.ToLower(line), "signal="); ok {
			body = strings.TrimSpace(v)
		}
	}
	if len(body) == 1 && validDTMF(body) {
		x.key(strings.ToUpper(body)[0])
	}
	_ = tx.Respond(sip.NewResponseFromRequest(req, 200, "OK", nil))
}

// ---------------- calls to the apps (incoming) ----------------

// ring offers an incoming IMS call to every registered app; the first to
// answer gets it. It returns when the ringing is over.
func (s *sipServer) ring(id uint64, from string) {
	now := time.Now()
	s.mu.Lock()
	ctx := s.ctx
	var binds []sipBinding
	if s.listening && s.sess == nil {
		s.dropLocked(func(b *sipBinding) bool { return now.After(b.expires) })
		for _, b := range s.bindings {
			binds = append(binds, *b)
		}
	}
	s.mu.Unlock()
	if len(binds) == 0 || s.be.bridged() {
		return
	}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		pick sync.Mutex
		won  bool
		wg   sync.WaitGroup
	)
	go func() { // stop when the call is gone or somebody else answered
		t := time.NewTicker(250 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-rctx.Done():
				return
			case <-t.C:
				if !s.be.ringing(id) {
					pick.Lock()
					w := won
					pick.Unlock()
					if !w {
						cancel()
					}
					return
				}
			}
		}
	}()
	s.log.Info("phone apps: ringing", "id", id, "apps", len(binds))
	for _, b := range binds {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if s.ringOne(rctx, id, from, b, &pick, &won) {
				cancel() // answered here: stop the others
			}
		}()
	}
	wg.Wait()
}

func (s *sipServer) ringOne(rctx context.Context, id uint64, from string, b sipBinding, pick *sync.Mutex, won *bool) bool {
	local, err := localIPFor(b.source)
	if err != nil {
		return false
	}
	dua, err := s.dialogUA(local, b.transport)
	if err != nil {
		return false
	}
	leg, err := newRTPLeg()
	if err != nil {
		s.log.Warn("phone apps: ring", "err", err)
		return false
	}
	x := newSIPSession(s, b.user, leg, local, dua.ContactHDR)
	x.setID(id)
	keep := false
	defer func() {
		if !keep {
			x.release()
		}
	}()

	name, num := from, from
	if !validNumber(num) {
		name, num = "Anonymous", "anonymous"
	}
	req := sip.NewRequest(sip.INVITE, b.contact)
	req.SetTransport(b.transport)
	req.SetDestination(b.source)
	fromH := &sip.FromHeader{DisplayName: name, Address: sip.Uri{Scheme: "sip", User: num, Host: sipHost(local)}, Params: sip.NewParams()}
	fromH.Params.Add("tag", sip.GenerateTagN(16))
	req.AppendHeader(fromH)
	req.AppendHeader(&sip.ToHeader{Address: sip.Uri{Scheme: "sip", User: b.user, Host: sipHost(local)}})
	req.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	req.SetBody(buildSDP(local, leg.port, id, sipOffer, sipDTMFPT, false))

	dlg, err := dua.WriteInvite(rctx, req)
	if err != nil {
		return false
	}
	x.uac = dlg
	if cid := req.CallID(); cid != nil {
		x.callID = cid.Value()
	}
	if err := dlg.WaitAnswer(rctx, sipgo.AnswerOptions{}); err != nil {
		var re *sipgo.ErrDialogResponse
		if errors.As(err, &re) && re.Res.StatusCode == 603 {
			s.log.Info("phone apps: call declined in the app", "id", id, "user", b.user)
			s.be.reject(id)
		}
		return false
	}
	actx, acancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer acancel()
	_ = dlg.Ack(actx)
	bye := func() { _ = dlg.Bye(actx) }

	info, err := parseSDP(dlg.InviteResponse.Body())
	if err != nil {
		s.log.Info("phone apps: answer not usable", "user", b.user, "err", err)
		bye()
		return false
	}
	pick.Lock()
	defer pick.Unlock()
	if *won || !s.reserve(x) {
		bye()
		return false
	}
	keep = true
	call, err := s.be.answer(actx, id)
	if err != nil { // the browser or the voicemail was faster, or the caller gave up
		bye()
		x.close("call already taken", false)
		return false
	}
	*won = true
	codec := newAppCodec(info.fmts[0])
	leg.set(info.remote, codec, info.dtmfPT)
	if err := x.attach(call); err != nil {
		x.close(err.Error(), true)
		return true
	}
	s.be.note(id, b.user, "")
	s.log.Info("phone apps: call answered in the app", "id", id, "user", b.user, "codec", codec.name)
	x.start()
	return true
}

// callEnded: the IMS call is over.
func (s *sipServer) callEnded(id uint64) {
	if x := s.current(); x != nil && x.getID() == id {
		x.imsGone()
		x.close("call ended", true)
	}
}

// hangup ends the app call with this id (dongie's hang-up button).
func (s *sipServer) hangup(id uint64) bool {
	if x := s.current(); x != nil && x.getID() == id {
		x.close("hung up in dongie", true)
		return true
	}
	return false
}

// closeAll: the IMS session is gone.
func (s *sipServer) closeAll(reason string) {
	if x := s.current(); x != nil {
		x.imsGone()
		x.close(reason, true)
	}
}

// ---------------- status ----------------

type sipApp struct {
	User      string `json:"user"`
	Agent     string `json:"agent,omitempty"`
	Addr      string `json:"addr"`
	Transport string `json:"transport"`
	Expires   int    `json:"expires"` // seconds left
}

type sipStatus struct {
	Enabled   bool     `json:"enabled"`
	Listening bool     `json:"listening"`
	Port      int      `json:"port"`
	Error     string   `json:"error,omitempty"`
	Apps      []sipApp `json:"apps"`
	Call      uint64   `json:"call,omitempty"` // call id an app has
	CallUser  string   `json:"call_user,omitempty"`
}

func (s *sipServer) status() sipStatus {
	cfg := readSIPConfig(s.configPath)
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := sipStatus{Enabled: cfg.Enabled, Listening: s.listening, Port: cfg.Port, Error: s.lastErr, Apps: []sipApp{}}
	for _, b := range s.bindings {
		if now.After(b.expires) {
			continue
		}
		host, _, _ := net.SplitHostPort(b.source)
		out.Apps = append(out.Apps, sipApp{User: b.user, Agent: b.agent, Addr: host, Transport: b.transport, Expires: int(b.expires.Sub(now).Seconds())})
	}
	if s.sess != nil {
		out.Call, out.CallUser = s.sess.getID(), s.sess.user
	}
	return out
}
