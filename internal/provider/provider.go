// Package provider talks to OpenAI-compatible upstreams.
package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"tomato/internal/core"
)

var client = &http.Client{Transport: &http.Transport{
	Proxy:               http.ProxyFromEnvironment,
	DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	ForceAttemptHTTP2:   true,
	MaxIdleConns:        512,
	MaxIdleConnsPerHost: 128,
	IdleConnTimeout:     90 * time.Second,
	TLSHandshakeTimeout: 5 * time.Second,
}}

// Error is a failed attempt against one provider.
type Error struct {
	Status     int // 0 for transport errors
	Kind       string
	Message    string
	RetryAfter time.Duration
}

func (e *Error) Error() string { return fmt.Sprintf("%s (status %d): %s", e.Kind, e.Status, e.Message) }

// Retryable means trying again, here or elsewhere, can help. A 400 that
// describes the caller's own mistake is not retryable.
func (e *Error) Retryable() bool { return e.Kind != "bad_request" }

// Body builds the upstream request from the caller's, translating what this
// provider does not accept.
func Body(m *core.Model, req map[string]any) ([]byte, error) {
	out := map[string]any{}
	for k, v := range req {
		out[k] = v
	}
	delete(out, "prompt")
	delete(out, "tomato")
	out["model"] = m.ID
	for k, v := range m.Defaults {
		if _, ok := out[k]; !ok {
			out[k] = v
		}
	}
	for from, to := range m.Provider.RenameParams {
		if v, ok := out[from]; ok {
			delete(out, from)
			out[to] = v
		}
	}
	// Reasoning models spend hidden tokens inside max_tokens; without headroom
	// a caller asking for 20 tokens would get an empty answer.
	if m.Headroom > 0 {
		for _, k := range []string{"max_tokens", "max_completion_tokens"} {
			if n, ok := out[k].(float64); ok {
				out[k] = n + float64(m.Headroom)
			}
		}
	}
	if s, _ := out["stream"].(bool); s {
		// Always ask for usage so billing matches the provider's own count.
		out["stream_options"] = map[string]any{"include_usage": true}
	} else {
		delete(out, "stream_options")
	}
	for _, k := range m.Provider.DropParams {
		delete(out, k)
	}
	if m.Provider.ThoughtSignatures {
		signToolCalls(out)
	}
	return json.Marshal(out)
}

// signToolCalls adds the placeholder signature Gemini 3 accepts for tool calls
// that another model produced. Without it a conversation that fell back to
// Gemini halfway through a tool loop is rejected with a 400.
func signToolCalls(req map[string]any) {
	msgs, _ := req["messages"].([]any)
	copied := make([]any, len(msgs))
	for i, raw := range msgs {
		copied[i] = raw
		msg, _ := raw.(map[string]any)
		calls, _ := msg["tool_calls"].([]any)
		if len(calls) == 0 {
			continue
		}
		first, _ := calls[0].(map[string]any)
		if first == nil || first["extra_content"] != nil {
			continue
		}
		fc := map[string]any{}
		for k, v := range first {
			fc[k] = v
		}
		fc["extra_content"] = map[string]any{"google": map[string]any{"thought_signature": "skip_thought_signature_validator"}}
		m := map[string]any{}
		for k, v := range msg {
			m[k] = v
		}
		m["tool_calls"] = append([]any{fc}, calls[1:]...)
		copied[i] = m
	}
	if msgs != nil {
		req["messages"] = copied
	}
}

func classify(status int, body []byte, h http.Header) *Error {
	e := &Error{Status: status, Message: core.Truncate(string(body), 300)}
	if s, err := strconv.Atoi(h.Get("Retry-After")); err == nil {
		e.RetryAfter = time.Duration(s) * time.Second
	}
	low := strings.ToLower(e.Message)
	switch {
	case status == 429:
		e.Kind = "http_429"
	case status >= 500:
		e.Kind = "http_5xx"
	case status == 401 || status == 402 || status == 403:
		e.Kind = "auth" // our key or quota at this provider: another may work
	case status == 404 || status == 408:
		e.Kind = "unavailable"
	case (status == 400 || status == 422) && !strings.Contains(low, "api key") && !strings.Contains(low, "api_key"):
		e.Kind = "bad_request"
	case status == 400 || status == 422:
		e.Kind = "auth"
	case status == 413:
		e.Kind = "too_large"
	default:
		e.Kind = "bad_request"
	}
	return e
}

func transportError(ctx context.Context, err error) *Error {
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout() || errors.Is(context.Cause(ctx), ErrTimeout) {
		return &Error{Kind: "timeout", Message: "upstream timed out"}
	}
	return &Error{Kind: "network", Message: core.Truncate(err.Error(), 200)}
}

// ErrTimeout is the cancel cause used when an upstream takes too long.
var ErrTimeout = errors.New("upstream timeout")

// Do sends the request. On a 2xx the caller owns the response body.
func Do(ctx context.Context, m *core.Model, body []byte) (*http.Response, *Error) {
	req, err := http.NewRequestWithContext(ctx, "POST", m.Provider.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, &Error{Kind: "network", Message: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+m.Provider.Key)
	res, err := client.Do(req)
	if err != nil {
		return nil, transportError(ctx, err)
	}
	if res.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		res.Body.Close()
		return nil, classify(res.StatusCode, b, res.Header)
	}
	return res, nil
}

// Stream reads server-sent events one "data:" payload at a time.
type Stream struct {
	body io.ReadCloser
	r    *bufio.Reader
}

func NewStream(body io.ReadCloser) *Stream { return &Stream{body, bufio.NewReaderSize(body, 32<<10)} }

// Next returns the next payload, io.EOF after [DONE], or an error if the stream
// broke first.
func (s *Stream) Next() ([]byte, error) {
	for {
		line, err := s.r.ReadBytes('\n')
		if data, ok := bytes.CutPrefix(bytes.TrimRight(line, "\r\n"), []byte("data:")); ok {
			data = bytes.TrimSpace(data)
			if string(data) == "[DONE]" {
				return nil, io.EOF
			}
			if len(data) > 0 {
				return data, nil
			}
		}
		if err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return nil, err
		}
		if len(line) > 4<<20 {
			return nil, errors.New("event too large")
		}
	}
}

func (s *Stream) Close() error { return s.body.Close() }
