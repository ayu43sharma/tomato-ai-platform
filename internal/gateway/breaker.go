package gateway

import (
	"sync"
	"time"
)

// Breaker is a per-target circuit breaker.
//
// closed    → open      when 5 consecutive failures, or ≥50% of at least 10
//
//	calls in the last 30 s fail
//
// open      → half-open after the cooldown (10 s, doubling to 60 s)
// half-open → closed    when the single probe succeeds, or back to open
type Breaker struct {
	mu    sync.Mutex
	state map[string]*circuit
	now   func() time.Time
}

type circuit struct {
	open      bool
	probing   bool
	until     time.Time
	cooldown  time.Duration
	streak    int
	window    [30]struct{ sec, ok, fail int64 }
	lastError string
}

const (
	baseCooldown = 10 * time.Second
	maxCooldown  = time.Minute
)

func NewBreaker() *Breaker { return &Breaker{state: map[string]*circuit{}, now: time.Now} }

func (b *Breaker) get(k string) *circuit {
	c := b.state[k]
	if c == nil {
		c = &circuit{cooldown: baseCooldown}
		b.state[k] = c
	}
	return c
}

// Allow reports whether a request may be sent. In half-open state only one
// probe is let through at a time.
func (b *Breaker) Allow(k string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	c := b.get(k)
	if !c.open {
		return true
	}
	if b.now().Before(c.until) || c.probing {
		return false
	}
	c.probing = true
	return true
}

// Available is Allow without claiming the probe, for ranking candidates.
func (b *Breaker) Available(k string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	c := b.get(k)
	return !c.open || !b.now().Before(c.until) && !c.probing
}

func (b *Breaker) Record(k string, ok bool, errKind string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	c := b.get(k)
	now := b.now()
	sec := now.Unix()
	slot := &c.window[sec%30]
	if slot.sec != sec {
		slot.sec, slot.ok, slot.fail = sec, 0, 0
	}
	if ok {
		slot.ok++
		c.streak = 0
		if c.open {
			c.open, c.probing, c.cooldown = false, false, baseCooldown
			c.window = [30]struct{ sec, ok, fail int64 }{}
		}
		return
	}
	slot.fail++
	c.streak++
	c.lastError = errKind
	if c.open {
		if c.probing { // failed probe: stay open for longer
			c.probing = false
			c.cooldown = min(c.cooldown*2, maxCooldown)
			c.until = now.Add(c.cooldown)
		}
		return
	}
	var good, bad int64
	for _, s := range c.window {
		if sec-s.sec < 30 {
			good, bad = good+s.ok, bad+s.fail
		}
	}
	if c.streak >= 5 || good+bad >= 10 && bad*2 >= good+bad {
		c.open, c.until = true, now.Add(c.cooldown)
	}
}

// Release gives back a probe that was never used, e.g. the caller hung up.
func (b *Breaker) Release(k string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.get(k).probing = false
}

type BreakerState struct {
	Target    string  `json:"target"`
	State     string  `json:"state"`
	RetryInS  float64 `json:"retry_in_s"`
	LastError string  `json:"last_error"`
}

func (b *Breaker) Snapshot(targets []string) []BreakerState {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := []BreakerState{}
	for _, t := range targets {
		c := b.get(t)
		s := BreakerState{Target: t, State: "closed", LastError: c.lastError}
		if c.open {
			s.State = "half-open"
			if d := c.until.Sub(b.now()); d > 0 {
				s.State, s.RetryInS = "open", d.Seconds()
			}
		}
		out = append(out, s)
	}
	return out
}
