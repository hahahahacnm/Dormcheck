package schoollogin

import (
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// All school requests, including retries and interactive queries, share this
// guard. Business-level worker limits alone do not cover these other callers.
type schoolTrafficGuard struct {
	base     http.RoundTripper
	slots    chan struct{}
	mu       sync.Mutex
	next     time.Time
	until    time.Time
	failures int
}

var platformTraffic = &schoolTrafficGuard{base: http.DefaultTransport, slots: make(chan struct{}, 12)}

func (g *schoolTrafficGuard) RoundTrip(req *http.Request) (*http.Response, error) {
	select {
	case g.slots <- struct{}{}:
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
	release := func() { <-g.slots }
	g.mu.Lock()
	now := time.Now()
	if now.Before(g.until) {
		g.mu.Unlock()
		release()
		return nil, fmt.Errorf("%w：上游保护冷却中", ErrPlatformTemporary)
	}
	at := g.next
	if at.Before(now) {
		at = now
	}
	g.next = at.Add(200 * time.Millisecond)
	g.mu.Unlock()
	timer := time.NewTimer(time.Until(at))
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-req.Context().Done():
		release()
		return nil, req.Context().Err()
	}
	g.mu.Lock()
	cooling := time.Now().Before(g.until)
	g.mu.Unlock()
	if cooling {
		release()
		return nil, fmt.Errorf("%w：上游保护冷却中", ErrPlatformTemporary)
	}
	resp, err := g.base.RoundTrip(req)
	g.mu.Lock()
	if err != nil || resp.StatusCode >= 500 || resp.StatusCode == 429 {
		g.failures++
		if g.failures >= 3 {
			g.until = time.Now().Add(30 * time.Second)
		}
	} else {
		g.failures = 0
	}
	g.mu.Unlock()
	if err != nil {
		release()
		return nil, err
	}
	resp.Body = &schoolResponseBody{ReadCloser: resp.Body, release: release}
	return resp, nil
}

type schoolResponseBody struct {
	io.ReadCloser
	once    sync.Once
	release func()
}

func (b *schoolResponseBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.release)
	return err
}
