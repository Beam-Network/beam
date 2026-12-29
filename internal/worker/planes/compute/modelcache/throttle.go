package modelcache

import (
	"context"
	"io"
	"net/http"
	"sync"
	"time"
)

type rateLimiter struct {
	mu   sync.Mutex
	rate int64
	next time.Time
}

func newRateLimiter(rate int64) *rateLimiter { return &rateLimiter{rate: rate} }

func (l *rateLimiter) wait(ctx context.Context, n int) error {
	l.mu.Lock()
	now := time.Now()
	if l.next.Before(now) {
		l.next = now
	}
	l.next = l.next.Add(time.Duration(float64(n) / float64(l.rate) * float64(time.Second)))
	delay := l.next.Sub(now)
	l.mu.Unlock()
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (l *rateLimiter) chunk() int { return int(max(l.rate/10, 4096)) }

type throttledTransport struct {
	base    http.RoundTripper
	limiter *rateLimiter
}

func (t *throttledTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := t.base.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	response.Body = &throttledBody{ReadCloser: response.Body, limiter: t.limiter, ctx: request.Context()}
	return response, nil
}

type throttledBody struct {
	io.ReadCloser
	limiter *rateLimiter
	ctx     context.Context
}

func (b *throttledBody) Read(buffer []byte) (int, error) {
	if limit := b.limiter.chunk(); len(buffer) > limit {
		buffer = buffer[:limit]
	}
	n, err := b.ReadCloser.Read(buffer)
	if n > 0 {
		if waitErr := b.limiter.wait(b.ctx, n); waitErr != nil && err == nil {
			err = waitErr
		}
	}
	return n, err
}
