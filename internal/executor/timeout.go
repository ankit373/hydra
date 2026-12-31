// SPDX-License-Identifier: MIT

package executor

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/provider"
)

// How long a head may say nothing. Hosted heads get the ten minutes the OpenAI and
// Anthropic SDKs allow; a local one may first load weights, then answer slowly in
// one piece. None of them bounds an answer that is still arriving.
const (
	defaultConnect       = 10 * time.Second
	defaultFirstToken    = 10 * time.Minute
	defaultFirstLocal    = 30 * time.Minute
	defaultStreamSilence = 5 * time.Minute
)

// waits is the resolved limits of one request; 0 is no limit.
type waits struct{ connect, first, silence time.Duration }

// waitsFor reads [timeouts] per request, so an edit needs no restart.
func waitsFor(h provider.Head) waits {
	var t config.Timeouts
	if cfg, err := config.Load(); err == nil {
		t = cfg.Timeouts
	}
	first := defaultFirstToken
	if h.LocalOnly {
		first = defaultFirstLocal
	}
	return waits{
		connect: limitOr(t.ConnectSeconds, defaultConnect),
		first:   limitOr(t.FirstTokenSeconds, first),
		silence: limitOr(t.StreamSilenceSeconds, defaultStreamSilence),
	}
}

// limitOr reads one setting: 0 or absent takes def, a negative one lifts the limit.
func limitOr(seconds int, def time.Duration) time.Duration {
	switch {
	case seconds == 0:
		return def
	case seconds < 0:
		return 0
	}
	return time.Duration(seconds) * time.Second
}

var (
	clientsMu sync.Mutex
	clients   = map[waits]*http.Client{}
)

// clientFor returns the shared client for h's limits, so connections are reused.
func clientFor(h provider.Head) *http.Client {
	w := waitsFor(h)
	clientsMu.Lock()
	defer clientsMu.Unlock()
	c, ok := clients[w]
	if !ok {
		c = newClient(w)
		clients[w] = c
	}
	return c
}

func newClient(w waits) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = (&net.Dialer{Timeout: w.connect, KeepAlive: 30 * time.Second}).DialContext
	tr.TLSHandshakeTimeout = w.connect
	return &http.Client{Transport: &quietTransport{base: tr, waits: w}}
}

// silentError is a head that accepted the request and then said nothing.
type silentError struct{ limit time.Duration }

func (e *silentError) Error() string {
	return fmt.Sprintf("nothing arrived for %s, so it was given up on", e.limit)
}

// Timeout marks it as one for net.Error readers.
func (e *silentError) Timeout() bool { return true }

// quietTransport gives up on a request whose server goes quiet.
type quietTransport struct {
	base  http.RoundTripper
	waits waits
}

func (t *quietTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	b := &quietBody{ctx: ctx, cancel: cancel, waits: t.waits}
	stop := b.watch()
	resp, err := t.base.RoundTrip(req.WithContext(ctx))
	stop()
	if err != nil {
		err = b.reason(err)
		cancel(nil)
		return nil, err
	}
	b.body, resp.Body = resp.Body, b
	return resp, nil
}

// quietBody times each read on its own, so a slow consumer is never mistaken for
// a silent server, and any byte, a keep-alive included, starts the wait again.
type quietBody struct {
	body   io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	waits  waits
	// answering reports that a stream's first token arrived. Until then, or when
	// it is nil, the longer first-token wait applies: a model may think in silence.
	answering func() bool
}

func (b *quietBody) Read(p []byte) (int, error) {
	stop := b.watch()
	n, err := b.body.Read(p)
	stop()
	if err != nil && err != io.EOF {
		err = b.reason(err)
	}
	return n, err
}

func (b *quietBody) Close() error {
	b.cancel(nil)
	return b.body.Close()
}

// watch cancels the request if stop is not called within the limit in force.
func (b *quietBody) watch() (stop func()) {
	limit := b.waits.first
	if b.answering != nil && b.answering() {
		limit = b.waits.silence
	}
	if limit <= 0 {
		return func() {}
	}
	t := time.AfterFunc(limit, func() { b.cancel(&silentError{limit}) })
	return func() { t.Stop() }
}

// reason is the silence behind a failed call, or the call's own error.
func (b *quietBody) reason(err error) error {
	if s, ok := context.Cause(b.ctx).(*silentError); ok {
		return s
	}
	return err
}
