// Package trace defines the per-request trace and the non-blocking path that
// carries it off the hot path.
package trace

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	Stream = "tomato:traces"
	Group  = "trace-writers"
)

type Attempt struct {
	Target  string  `json:"target"`
	Outcome string  `json:"outcome"` // ok, http_429, http_5xx, timeout, chaos, breaker_open, …
	Status  int     `json:"status,omitempty"`
	MS      float64 `json:"ms"`
	Error   string  `json:"error,omitempty"`
}

type Trace struct {
	ID             string    `json:"id"`
	At             time.Time `json:"at"`
	TeamID         string    `json:"team_id"`
	KeyID          string    `json:"key_id"`
	Kind           string    `json:"kind"`
	Route          string    `json:"route"`
	Policy         string    `json:"policy"`
	RequestedModel string    `json:"requested_model"`
	Provider       string    `json:"provider"`
	Model          string    `json:"model"`
	Status         int       `json:"status"`
	ErrorCode      string    `json:"error_code"`
	Stream         bool      `json:"stream"`
	PromptTokens   int       `json:"prompt_tokens"`
	OutputTokens   int       `json:"completion_tokens"`
	UsageEstimated bool      `json:"usage_estimated"`
	CostMicro      int64     `json:"cost_micro"`
	SavedMicro     int64     `json:"saved_micro"`
	LatencyMS      float64   `json:"latency_ms"`
	TTFTms         float64   `json:"ttft_ms"`
	OverheadMS     float64   `json:"overhead_ms"`
	Cache          string    `json:"cache"`
	CacheScore     float64   `json:"cache_score"`
	Fallback       bool      `json:"fallback"`
	Session        string    `json:"session"`
	Prompt         string    `json:"prompt"`
	PromptVersion  int       `json:"prompt_version"`
	Variant        string    `json:"variant"`
	Detail         Detail    `json:"detail"`
}

// Detail holds what is only read when someone opens a single trace. All text in
// it has been through PII redaction.
type Detail struct {
	Attempts  []Attempt          `json:"attempts,omitempty"`
	StagesMS  map[string]float64 `json:"stages_ms,omitempty"`
	PII       map[string]int     `json:"pii,omitempty"`
	Schema    string             `json:"schema,omitempty"` // valid, repaired, failed
	Chaos     string             `json:"chaos,omitempty"`
	Input     string             `json:"input,omitempty"`
	Output    string             `json:"output,omitempty"`
	ToolCalls []string           `json:"tool_calls,omitempty"`
	CacheNote string             `json:"cache_note,omitempty"`
	Error     string             `json:"error,omitempty"`
}

// Sink buffers traces in memory and ships them to a Redis stream from one
// goroutine. Put never blocks: if the buffer is full the trace is dropped and
// counted, because losing a trace is better than slowing a customer.
type Sink struct {
	rdb     *redis.Client
	ch      chan *Trace
	wg      sync.WaitGroup
	Dropped atomic.Int64
}

func NewSink(rdb *redis.Client) *Sink {
	s := &Sink{rdb: rdb, ch: make(chan *Trace, 10000)}
	s.wg.Add(1)
	go s.loop()
	return s
}

func (s *Sink) Put(t *Trace) {
	select {
	case s.ch <- t:
	default:
		s.Dropped.Add(1)
	}
}

func (s *Sink) loop() {
	defer s.wg.Done()
	for t := range s.ch {
		batch := []*Trace{t}
	fill:
		for len(batch) < 100 {
			select {
			case n, ok := <-s.ch:
				if !ok {
					break fill
				}
				batch = append(batch, n)
			default:
				break fill
			}
		}
		s.ship(batch)
	}
}

func (s *Sink) ship(batch []*Trace) {
	for try := 0; try < 3; try++ {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		pipe := s.rdb.Pipeline()
		for _, t := range batch {
			raw, _ := json.Marshal(t)
			pipe.XAdd(ctx, &redis.XAddArgs{Stream: Stream, MaxLen: 100000, Approx: true, Values: map[string]any{"t": raw}})
		}
		_, err := pipe.Exec(ctx)
		cancel()
		if err == nil {
			return
		}
		slog.Warn("trace queue unavailable", "err", err)
		time.Sleep(time.Duration(200<<try) * time.Millisecond)
	}
	s.Dropped.Add(int64(len(batch)))
}

// Close flushes what is buffered; call it after the HTTP server has drained.
func (s *Sink) Close() {
	close(s.ch)
	s.wg.Wait()
}
