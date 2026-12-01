package modelprovider

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"kagari/internal/config"
)

type foregroundContextKey struct{}

// WithForeground marks model requests made for an active user turn. Waiting
// foreground requests are admitted ahead of queued background requests.
func WithForeground(ctx context.Context) context.Context {
	return context.WithValue(ctx, foregroundContextKey{}, true)
}

func isForeground(ctx context.Context) bool {
	foreground, _ := ctx.Value(foregroundContextKey{}).(bool)
	return foreground
}

type endpointHTTPTransport struct {
	base http.RoundTripper
	gate *endpointGate
}

func endpointHTTPClient(cfg config.Model) (*http.Client, error) {
	key, err := normalizeEndpoint(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	gate := sharedEndpointGate(key, cfg.EffectiveMaxConcurrentRequests())
	return &http.Client{
		Transport: endpointHTTPTransport{base: http.DefaultTransport, gate: gate},
		Timeout:   cfg.Timeout,
	}, nil
}

func normalizeEndpoint(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", errors.New("modelprovider: base_url must be an HTTP(S) URL")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

func (t endpointHTTPTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	release, err := t.gate.acquire(request.Context(), isForeground(request.Context()))
	if err != nil {
		return nil, err
	}
	response, err := t.base.RoundTrip(request)
	if err != nil {
		release()
		return nil, err
	}
	if response == nil {
		release()
		return nil, errors.New("modelprovider: endpoint returned no HTTP response")
	}
	if response.Body == nil {
		release()
		return response, nil
	}
	response.Body = &releaseBody{ReadCloser: response.Body, release: release}
	return response, nil
}

type releaseBody struct {
	io.ReadCloser
	once    sync.Once
	release func()
}

func (b *releaseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.once.Do(b.release)
	}
	return n, err
}

func (b *releaseBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.release)
	return err
}

var endpointGates = struct {
	sync.Mutex
	byURL map[string]*endpointGate
}{byURL: make(map[string]*endpointGate)}

func sharedEndpointGate(key string, limit int) *endpointGate {
	if limit <= 0 {
		limit = config.DefaultModelMaxConcurrentRequests
	}
	endpointGates.Lock()
	defer endpointGates.Unlock()
	gate := endpointGates.byURL[key]
	if gate == nil {
		gate = &endpointGate{limit: limit}
		endpointGates.byURL[key] = gate
		return gate
	}
	gate.setLimit(limit)
	return gate
}

type endpointWaiter struct {
	foreground bool
	ready      chan struct{}
	granted    bool
}

type endpointGate struct {
	mu      sync.Mutex
	limit   int
	active  int
	waiting []*endpointWaiter
}

func (g *endpointGate) setLimit(limit int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if limit < g.limit {
		g.limit = limit
	}
	g.dispatchLocked()
}

func (g *endpointGate) acquire(ctx context.Context, foreground bool) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	waiter := &endpointWaiter{foreground: foreground, ready: make(chan struct{})}
	g.mu.Lock()
	g.insertLocked(waiter)
	g.dispatchLocked()
	g.mu.Unlock()

	select {
	case <-waiter.ready:
		if err := ctx.Err(); err != nil {
			g.release()
			return nil, err
		}
		return g.release, nil
	case <-ctx.Done():
		g.mu.Lock()
		if waiter.granted {
			g.active--
		} else {
			g.removeLocked(waiter)
		}
		g.dispatchLocked()
		g.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (g *endpointGate) insertLocked(waiter *endpointWaiter) {
	if !waiter.foreground {
		g.waiting = append(g.waiting, waiter)
		return
	}
	for i, queued := range g.waiting {
		if !queued.foreground {
			g.waiting = append(g.waiting, nil)
			copy(g.waiting[i+1:], g.waiting[i:])
			g.waiting[i] = waiter
			return
		}
	}
	g.waiting = append(g.waiting, waiter)
}

func (g *endpointGate) removeLocked(want *endpointWaiter) {
	for i, queued := range g.waiting {
		if queued == want {
			copy(g.waiting[i:], g.waiting[i+1:])
			g.waiting[len(g.waiting)-1] = nil
			g.waiting = g.waiting[:len(g.waiting)-1]
			return
		}
	}
}

func (g *endpointGate) dispatchLocked() {
	for g.active < g.limit && len(g.waiting) > 0 {
		waiter := g.waiting[0]
		copy(g.waiting, g.waiting[1:])
		g.waiting[len(g.waiting)-1] = nil
		g.waiting = g.waiting[:len(g.waiting)-1]
		waiter.granted = true
		g.active++
		close(waiter.ready)
	}
}

func (g *endpointGate) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.active--
	g.dispatchLocked()
}
