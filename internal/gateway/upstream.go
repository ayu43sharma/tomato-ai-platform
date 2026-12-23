package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"time"

	"tomato/internal/core"
	"tomato/internal/provider"
	"tomato/internal/trace"
)

const (
	maxAttempts   = 4
	overallLimit  = 90 * time.Second
	streamIdleMax = 30 * time.Second
)

// upstream is a successful attempt. For a stream, first already holds the first
// event: nothing has been written to the client yet, so failing before this
// point can still fall back.
type upstream struct {
	model  *core.Model
	body   map[string]any // non-streaming response
	stream *provider.Stream
	first  []byte
	idle   *time.Timer
	cancel context.CancelCauseFunc
}

func (u *upstream) close() {
	if u.idle != nil {
		u.idle.Stop()
	}
	if u.stream != nil {
		u.stream.Close()
	}
	u.cancel(nil)
}

type call struct {
	plan    []*core.Model
	chaos   map[string]bool
	timeout time.Duration
	req     map[string]any
	stream  bool
}

var errNoProvider = &provider.Error{Kind: "no_provider", Message: "every provider is unavailable"}

// execute walks the plan until a target answers. Failures move to the next
// target at once; once every provider has been tried, further attempts back off
// exponentially with jitter.
func (g *Gateway) execute(ctx context.Context, c call, attempts *[]trace.Attempt) (*upstream, *provider.Error) {
	last := errNoProvider
	deadline := time.Now().Add(overallLimit)
	tried, badRequests, sent := map[*core.Provider]bool{}, 0, 0
	queue := append([]*core.Model{}, c.plan...)
	for i := 0; i < len(queue) && sent < maxAttempts && time.Now().Before(deadline); i++ {
		m := queue[i]
		target := m.Target()
		if c.chaos[m.Provider.Name] {
			if !tried[m.Provider] {
				*attempts = append(*attempts, trace.Attempt{Target: target, Outcome: "chaos", Error: "forced failure by X-Tomato-Chaos"})
			}
			tried[m.Provider] = true
			continue
		}
		if !g.breaker.Allow(target) {
			*attempts = append(*attempts, trace.Attempt{Target: target, Outcome: "breaker_open"})
			continue
		}
		if tried[m.Provider] && sent > 0 {
			backoff := time.Duration(100<<min(sent-1, 4)) * time.Millisecond
			select {
			case <-time.After(backoff/2 + rand.N(backoff/2+1)):
			case <-ctx.Done():
				g.breaker.Release(target)
				return nil, &provider.Error{Kind: "client_closed", Message: "caller went away"}
			}
		}
		tried[m.Provider] = true
		sent++
		start := time.Now()
		u, perr := g.attempt(ctx, m, c)
		ms := float64(time.Since(start).Microseconds()) / 1000
		if perr == nil {
			g.breaker.Record(target, true, "")
			g.lat.observe(target, ms)
			*attempts = append(*attempts, trace.Attempt{Target: target, Outcome: "ok", Status: 200, MS: ms})
			return u, nil
		}
		if ctx.Err() != nil {
			g.breaker.Release(target)
			return nil, &provider.Error{Kind: "client_closed", Message: "caller went away"}
		}
		*attempts = append(*attempts, trace.Attempt{Target: target, Outcome: perr.Kind, Status: perr.Status, MS: ms, Error: scrub(perr.Message)})
		last = perr
		if !perr.Retryable() {
			// Often the caller's mistake, but sometimes one provider being
			// stricter than another: allow exactly one more opinion.
			g.breaker.Release(target)
			if badRequests++; badRequests > 1 {
				break
			}
			continue
		}
		g.breaker.Record(target, false, perr.Kind)
		// A single provider still deserves a retry.
		if i == len(queue)-1 && len(queue) < maxAttempts {
			queue = append(queue, m)
		}
	}
	return nil, last
}

func (g *Gateway) attempt(ctx context.Context, m *core.Model, c call) (*upstream, *provider.Error) {
	body, err := provider.Body(m, c.req)
	if err != nil {
		return nil, &provider.Error{Kind: "bad_request", Message: err.Error()}
	}
	actx, cancel := context.WithCancelCause(ctx)
	timer := time.AfterFunc(c.timeout, func() { cancel(provider.ErrTimeout) })
	fail := func(e *provider.Error) (*upstream, *provider.Error) {
		timer.Stop()
		if errors.Is(context.Cause(actx), provider.ErrTimeout) {
			e = &provider.Error{Kind: "timeout", Message: "upstream timed out"}
		}
		cancel(nil)
		return nil, e
	}
	res, perr := provider.Do(actx, m, body)
	if perr != nil {
		return fail(perr)
	}
	u := &upstream{model: m, cancel: cancel}
	if c.stream {
		u.stream = provider.NewStream(res.Body)
		u.first, err = u.stream.Next()
		if err != nil {
			u.stream.Close()
			return fail(&provider.Error{Kind: "http_5xx", Status: 502, Message: "stream ended before the first event: " + err.Error()})
		}
		var probe map[string]any
		if json.Unmarshal(u.first, &probe) != nil || probe["error"] != nil {
			u.stream.Close()
			return fail(&provider.Error{Kind: "http_5xx", Status: 502, Message: core.Truncate(string(u.first), 200)})
		}
		timer.Stop()
		u.idle = time.AfterFunc(streamIdleMax, func() { cancel(provider.ErrTimeout) })
		return u, nil
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return fail(&provider.Error{Kind: "network", Message: err.Error()})
	}
	if err := json.Unmarshal(raw, &u.body); err != nil || u.body["choices"] == nil {
		return fail(&provider.Error{Kind: "http_5xx", Status: 502, Message: "upstream returned an unusable body"})
	}
	timer.Stop()
	return u, nil
}
