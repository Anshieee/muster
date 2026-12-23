package opencode

import (
	"context"
	"net/http/httptrace"
	"sync"
)

// sendProbe records whether a request's connection was obtained — the point past
// which the runtime may already have read the request (muster #670, #673).
//
// A failure BEFORE the connection is obtained (a refused connection, a wait for
// a free request slot, the caller giving up on the way out) means nothing was
// written: the answer is the unchanged, retryable `unreachable`. A failure AFTER
// it means the request was on the wire, and the runtime — not the machine — is
// the part that went silent: that is a different answer, and for a send it is
// `unknown` (the message may arrive; do not send it again).
//
// The probe is carried in a request's context and read by sendStatus, which is
// the one seam every request the driver makes passes through. It changes no
// error type: many callers assert *fleet.Error directly.
type sendProbe struct {
	mu   sync.Mutex
	sent bool
	// onWritten runs the first time the connection is obtained, once. It is how
	// the send path releases the session's lifecycle lock the moment the prompt
	// POST is on the wire, rather than holding it across a silent runtime.
	onWritten func()
	once      sync.Once
}

// markWritten records that the connection was obtained.
func (p *sendProbe) markWritten() {
	p.mu.Lock()
	p.sent = true
	p.mu.Unlock()
	if p.onWritten != nil {
		p.once.Do(p.onWritten)
	}
}

// mayHaveSent reports whether the connection was obtained — the request may have
// been read by the runtime.
func (p *sendProbe) mayHaveSent() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sent
}

// probeCtx carries a *sendProbe through a request context.
type probeCtx struct{}

// withProbe attaches p to ctx, so sendStatus traces the request with it.
func withProbe(ctx context.Context, p *sendProbe) context.Context {
	return context.WithValue(ctx, probeCtx{}, p)
}

// probeFrom returns the probe carried in ctx, if any.
func probeFrom(ctx context.Context) (*sendProbe, bool) {
	p, ok := ctx.Value(probeCtx{}).(*sendProbe)
	return p, ok && p != nil
}

// traceProbe installs the GotConn hook that marks the probe, when ctx carries
// one. A context without a probe is returned unchanged, so every other request
// the driver makes pays nothing.
func traceProbe(ctx context.Context) context.Context {
	p, ok := probeFrom(ctx)
	if !ok {
		return ctx
	}
	trace := &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { p.markWritten() },
	}
	return httptrace.WithClientTrace(ctx, trace)
}

// probeFree strips any probe from ctx. It is for the requests a prompt makes
// that are NOT the prompt itself (the 2.x agent/context state writes): only the
// prompt POST may release the session lock or mark the send as possibly on the
// wire (muster #670).
func probeFree(ctx context.Context) context.Context {
	if _, ok := probeFrom(ctx); !ok {
		return ctx
	}
	return context.WithValue(ctx, probeCtx{}, (*sendProbe)(nil))
}
