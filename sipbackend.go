// SPDX-License-Identifier: GPL-3.0-only

package main

// The IMS side as the phone-app (SIP) side sees it.

import (
	"context"
	"errors"

	imsvoice "github.com/damonto/ims-go/ims/voice"
)

type imsBackend struct {
	st *state
	br *bridge
}

var imsOffer = imsvoice.MediaOffer{Codecs: []imsvoice.AudioCodec{imsvoice.CodecAMRWB, imsvoice.CodecAMR}}

func (b imsBackend) registered() bool {
	return b.st.currentClient() != nil && b.st.snapshot().Registered
}

func (b imsBackend) busy() bool { return b.st.activeCalls() > 0 || b.br.current() != nil }

func (b imsBackend) bridged() bool { return b.br.current() != nil }

func (b imsBackend) ringing(id uint64) bool {
	_, ok := b.st.ringingCall(id)
	return ok
}

func (b imsBackend) answer(ctx context.Context, id uint64) (voiceCall, error) {
	call, ok := b.st.claimRinging(id) // not also taken by the browser or the voicemail
	if !ok {
		return nil, errors.New("no such ringing call")
	}
	if err := call.Answer(ctx, imsOffer); err != nil {
		return nil, err
	}
	return call, nil
}

func (b imsBackend) reject(id uint64) {
	if _, ok := b.st.ringingCall(id); !ok {
		return
	}
	if call, ok := b.st.liveCall(id); ok { // marks it rejected
		ctx, cancel := context.WithTimeout(context.Background(), 10e9)
		defer cancel()
		_ = call.Reject(ctx, 486, "Busy Here")
	}
}

func (b imsBackend) outgoing(to string) uint64 { return b.st.callOutgoing(to) }

func (b imsBackend) dial(ctx context.Context, id uint64, to string) (voiceCall, error) {
	client := b.st.currentClient()
	if client == nil {
		err := errors.New("not registered on IMS")
		b.st.callFailed(id, err.Error())
		return nil, err
	}
	call, err := client.Voice().Dial(ctx, imsvoice.DialRequest{To: to, Media: imsOffer})
	if err != nil {
		b.st.callFailed(id, shortErr(err))
		return nil, err
	}
	b.st.callConnected(id, call)
	return call, nil
}

func (b imsBackend) note(id uint64, phone, codec string) {
	b.st.setPhone(id, phone)
	if codec != "" {
		b.st.setCodec(id, codec)
	}
}
