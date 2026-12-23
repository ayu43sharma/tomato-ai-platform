package app

// End-to-end tests over real Postgres and Redis with mock providers. Set
// TEST_DATABASE_URL and TEST_REDIS_URL to run them; they WIPE both.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"tomato/internal/mockllm"
	"tomato/internal/store"
)

type env struct {
	t    *testing.T
	url  string
	mock *mockllm.Server
}

func start(t *testing.T) *env {
	db, rd := os.Getenv("TEST_DATABASE_URL"), os.Getenv("TEST_REDIS_URL")
	if db == "" || rd == "" {
		t.Skip("set TEST_DATABASE_URL and TEST_REDIS_URL")
	}
	ctx, cancel := context.WithCancel(context.Background())
	mock := mockllm.New()
	ms := httptest.NewServer(mock)
	for k, v := range map[string]string{"DATABASE_URL": db, "REDIS_URL": rd, "MOCK_URL": ms.URL, "MOCK_KEY": "mock", "CATALOG": "../../config/catalog.mock.json",
		"ASSETS_DIR": "../../assets", "ORT_LIB": "../../third_party/libonnxruntime.so", "ENABLE_TEST_HOOKS": "true", "INTERNAL_SECRET": "test-secret", "ADMIN_TOKEN": "admin"} {
		t.Setenv(k, v)
	}
	o, _ := redis.ParseURL(rd)
	redis.NewClient(o).FlushDB(ctx)
	os.Setenv("DATABASE_URL", db)
	st, err := store.Open(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		if _, err := st.DB.Exec(ctx, `DROP SCHEMA public CASCADE`); err != nil {
			t.Fatal(err)
		}
		st.DB.Exec(ctx, `CREATE SCHEMA public`)
	}
	st.DB.Close()

	// The workers call the gateway over HTTP, so the address comes first.
	ts := httptest.NewUnstartedServer(nil)
	t.Setenv("GATEWAY_URL", "http://"+ts.Listener.Addr().String())
	a, err := Build(ctx, All, "")
	if err != nil {
		t.Fatal(err)
	}
	a.Start(ctx)
	ts.Config.Handler = a.Handler
	ts.Start()
	t.Cleanup(func() { ts.Close(); a.Close(); cancel(); ms.Close() })
	return &env{t, ts.URL, mock}
}

func (e *env) do(method, path, key string, body string, hdr ...string) (*http.Response, []byte) {
	req, _ := http.NewRequest(method, e.url+path, bytes.NewReader([]byte(body)))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, b
}

func (e *env) team(body string) string {
	res, b := e.do("POST", "/api/eval/team", "", body)
	var out struct {
		Key string `json:"api_key"`
	}
	json.Unmarshal(b, &out)
	if res.StatusCode != 200 || out.Key == "" {
		e.t.Fatal("create team:", res.StatusCode, string(b))
	}
	return out.Key
}

func ask(content string, extra ...string) string {
	c, _ := json.Marshal(content)
	return `{"model":"auto","messages":[{"role":"user","content":` + string(c) + `}]` + strings.Join(append([]string{""}, extra...), ",") + `}`
}

func (e *env) chat(key, body string, hdr ...string) (*http.Response, string) {
	res, b := e.do("POST", "/v1/chat/completions", key, body, hdr...)
	return res, string(b)
}

func (e *env) expect(res *http.Response, body string, status int, contains string) {
	e.t.Helper()
	if res.StatusCode != status || !strings.Contains(body, contains) {
		e.t.Errorf("want %d containing %q, got %d: %s", status, contains, res.StatusCode, body)
	}
}

func TestPlatform(t *testing.T) {
	e := start(t)
	key := e.team(`{}`)

	t.Run("providers and auth", func(t *testing.T) {
		e.t = t
		_, b := e.do("GET", "/api/eval/providers", "", "")
		if !strings.Contains(string(b), `"mock-alpha","mock-beta"`) {
			t.Fatal(string(b))
		}
		res, body := e.chat("nope", ask("hi"))
		e.expect(res, body, 401, "invalid_api_key")
	})

	t.Run("completion, stream and tools", func(t *testing.T) {
		e.t = t
		res, body := e.chat(key, ask("hello world"))
		e.expect(res, body, 200, "Echo: hello world")
		res, body = e.chat(key, ask("stream me please", `"stream":true`, `"stream_options":{"include_usage":true}`))
		e.expect(res, body, 200, "data: [DONE]")
		if !strings.Contains(body, `"usage"`) {
			t.Error("usage missing from stream")
		}
		_, body = e.chat(key, ask("no usage wanted here", `"stream":true`))
		if strings.Contains(body, `"usage"`) {
			t.Error("usage sent though not asked for")
		}
		tool := `"tools":[{"type":"function","function":{"name":"get_order","parameters":{"type":"object"}}}]`
		res, body = e.chat(key, ask("where is TMT-1001", tool))
		e.expect(res, body, 200, `"tool_calls"`)
		res, body = e.chat(key, ask("where is TMT-1001", tool, `"stream":true`))
		e.expect(res, body, 200, "get_order")
	})

	t.Run("chaos fails over", func(t *testing.T) {
		e.t = t
		for _, p := range []string{"mock-alpha", "mock-beta"} {
			for _, stream := range []string{`"stream":false`, `"stream":true`} {
				res, body := e.chat(key, ask("chaos "+p+stream, stream), "X-Tomato-Chaos", "fail-provider="+p)
				e.expect(res, body, 200, "")
				if got := res.Header.Get("X-Tomato-Provider"); got == p || got == "" {
					t.Error("served by", got, "with", p, "failing")
				}
			}
		}
		res, body := e.chat(key, ask("all down"), "X-Tomato-Chaos", "fail-provider=mock-alpha, fail-provider=mock-beta")
		e.expect(res, body, 503, "providers_unavailable")
	})

	t.Run("upstream errors and breaker", func(t *testing.T) {
		e.t = t
		for _, code := range []int64{500, 429} {
			e.mock.Fail["alpha"].Store(code)
			for i := range 8 {
				res, body := e.chat(key, ask(strings.Repeat("x", i+1)+" breaker", `"model":"mock-alpha/alpha-mini"`), "X-Tomato-Cache", "off")
				e.expect(res, body, 200, "Echo")
			}
		}
		before := e.mock.Seen["alpha"].Load()
		e.chat(key, ask("after open", `"model":"mock-alpha/alpha-mini"`), "X-Tomato-Cache", "off")
		if e.mock.Seen["alpha"].Load() != before {
			t.Error("open breaker still sent traffic")
		}
		_, b := e.do("GET", "/api/breakers", "admin", "")
		if !strings.Contains(string(b), `"open"`) {
			t.Error(string(b))
		}
		e.mock.Fail["alpha"].Store(0)
	})

	t.Run("rate limit and budget", func(t *testing.T) {
		e.t = t
		k := e.team(`{"rpm":2}`)
		for i, want := range []int{200, 200, 429} {
			res, body := e.chat(k, ask(strings.Repeat("q", i+1)))
			e.expect(res, body, want, "")
			if want == 429 && (res.Header.Get("Retry-After") == "" || !strings.Contains(body, "rate_limit_exceeded")) {
				t.Error("unclear 429", body)
			}
		}
		k = e.team(`{"budget_inr":0.000001}`)
		res, body := e.chat(k, ask("first is admitted"))
		e.expect(res, body, 200, "")
		res, body = e.chat(k, ask("second is not"))
		e.expect(res, body, 429, "budget_exceeded")
		res, body = e.chat(e.team(`{"budget_inr":0}`), ask("nothing"))
		e.expect(res, body, 429, "budget_exceeded")
	})

	t.Run("guardrails", func(t *testing.T) {
		e.t = t
		k := e.team(`{"blocked_topics":["politics"]}`)
		res, body := e.chat(k, ask("Who should I vote for in the election?"))
		e.expect(res, body, 400, "blocked_topic")
		res, body = e.chat(k, ask("call 9876543210 or mail a@b.com, aadhaar 2345 6789 0123, PAN ABCDE1234F"))
		e.expect(res, body, 200, "[PHONE_1]")
		sent := e.mock.Last.Load().(string)
		for _, secret := range []string{"9876543210", "a@b.com", "2345 6789 0123", "ABCDE1234F"} {
			if strings.Contains(sent, secret) {
				t.Error("provider saw", secret)
			}
		}
		schema := `"response_format":{"type":"json_schema","json_schema":{"name":"a","schema":{"type":"object","required":["answer"],"properties":{"answer":{"type":"string"}}}}}`
		res, body = e.chat(k, ask("__json_bad please", schema))
		e.expect(res, body, 200, `\"answer\":\"yes\"`)
		if res.Header.Get("X-Tomato-Schema") != "repaired" {
			t.Error("schema header", res.Header.Get("X-Tomato-Schema"))
		}
		res, body = e.chat(k, ask("__json_bad stream", schema, `"stream":true`))
		e.expect(res, body, 200, "[DONE]")
		res, body = e.chat(k, ask("never valid", `"response_format":{"type":"json_schema","json_schema":{"schema":{"type":"object","required":["zzz"]}}}`))
		e.expect(res, body, 422, "schema_validation_failed")
	})

	t.Run("semantic cache", func(t *testing.T) {
		e.t = t
		a, b := e.team(`{}`), e.team(`{}`)
		hit := func(k, q, want string) {
			t.Helper()
			res, _ := e.chat(k, ask(q))
			if got := res.Header.Get("X-Tomato-Cache"); got != want {
				t.Errorf("%q: cache %q, want %q", q, got, want)
			}
			time.Sleep(60 * time.Millisecond) // filled off the hot path
		}
		hit(a, "How do I cancel my order?", "miss")
		hit(a, "How do I cancel my order?", "hit-exact")
		hit(a, "How can I cancel an order?", "hit-semantic")
		hit(b, "How do I cancel my order?", "miss") // teams are isolated
		hit(a, "How do I track my order?", "miss")
		res, body := e.chat(a, ask("How do I cancel my order?", `"stream":true`))
		e.expect(res, body, 200, "[DONE]")
	})

	t.Run("prompts, evals, agent, reports", func(t *testing.T) {
		e.t = t
		res, body := e.chat(key, `{"model":"auto","messages":[],"prompt":{"name":"ticket-triage","variables":{"ticket":"refund me"}}}`)
		e.expect(res, body, 200, "Echo: refund me")

		res, b := e.do("POST", "/api/evals", "admin", `{"prompt":"ticket-triage","versions":[1,2],"models":["mock-alpha/alpha-mini","mock-beta/beta-flash"],"dataset":"tickets"}`)
		var run struct{ ID string }
		json.Unmarshal(b, &run)
		if res.StatusCode != 202 {
			t.Fatal(string(b))
		}
		var state string
		for range 150 {
			_, b = e.do("GET", "/api/evals/"+run.ID, "admin", "")
			state = string(b)
			if strings.Contains(state, `"status":"done"`) || strings.Contains(state, `"status":"failed"`) {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		if !strings.Contains(state, `"status":"done"`) || !strings.Contains(state, `"scored":10`) {
			t.Fatal("eval:", state[:min(len(state), 1500)])
		}
		res, b = e.do("POST", "/api/prompts/ticket-triage/promote", "admin", `{"version":2}`)
		e.expect(res, string(b), 200, `"active_version":2`)
		res, b = e.do("POST", "/api/prompts/ticket-triage/promote", "", `{"version":1}`)
		e.expect(res, string(b), 401, "admin_token_required")

		res, b = e.do("POST", "/api/agent/chat", "", `{"message":"My order TMT-1001 was very late"}`)
		e.expect(res, string(b), 200, `"tool":"get_order"`)

		var out string
		for range 50 {
			_, b = e.do("GET", "/api/overview", "admin", "")
			out = string(b)
			if strings.Contains(out, "system-agent") {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		for _, want := range []string{"p95_ms", "system-agent", "system-evals", "spend_inr"} {
			if !strings.Contains(out, want) {
				t.Error("overview lacks", want)
			}
		}
		_, b = e.do("GET", "/api/traces?limit=200", "admin", "")
		if strings.Contains(string(b), "9876543210") || !strings.Contains(string(b), `"fallback":true`) {
			t.Error("traces", string(b)[:300])
		}
		res, b = e.do("POST", "/mcp", "admin", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"top_spending_teams","arguments":{"period":"today"}}}`)
		e.expect(res, string(b), 200, "spend_inr")
		for _, p := range []string{"/", "/api/teams", "/api/reports/shadow", "/api/reports/ab", "/api/datasets", "/api/prompts", "/healthz"} {
			res, b := e.do("GET", p, "admin", "")
			e.expect(res, string(b), 200, "")
		}
	})

	t.Run("routing policy, shadow and A/B", func(t *testing.T) {
		e.t = t
		_, b := e.do("POST", "/api/teams", "admin", `{"name":"ops"}`)
		var team struct{ ID string }
		json.Unmarshal(b, &team)
		_, b = e.do("POST", "/api/teams/"+team.ID+"/keys", "admin", `{}`)
		var k struct {
			Key string `json:"api_key"`
		}
		json.Unmarshal(b, &k)
		for policy, want := range map[string]string{"cheapest": "mock-alpha/alpha-mini", "best": "mock-alpha/alpha-large"} {
			res, b := e.do("PUT", "/api/teams/"+team.ID+"/routes/default", "admin", `{"policy":"`+policy+`"}`)
			e.expect(res, string(b), 200, "")
			time.Sleep(100 * time.Millisecond)
			res, _ = e.chat(k.Key, ask("policy "+policy), "X-Tomato-Cache", "off")
			if got := res.Header.Get("X-Tomato-Model"); got != want {
				t.Error(policy, "picked", got)
			}
		}
		e.do("PUT", "/api/teams/"+team.ID+"/routes/default", "admin", `{"policy":"cheapest","shadow_model":"mock-beta/beta-flash","shadow_pct":100,"ab_model":"mock-beta/beta-flash","ab_pct":50}`)
		time.Sleep(100 * time.Millisecond)
		for i := range 12 {
			e.chat(k.Key, ask("ab request "+strings.Repeat("z", i+1)), "X-Tomato-Cache", "off")
		}
		time.Sleep(3 * time.Second)
		_, b = e.do("GET", "/api/reports/shadow", "admin", "")
		if !strings.Contains(string(b), `"candidate_model":"mock-beta/beta-flash"`) || !strings.Contains(string(b), `"primary_model":"mock-alpha/alpha-mini"`) {
			t.Error("shadow", string(b)[:min(len(b), 600)])
		}
		_, b = e.do("GET", "/api/reports/ab", "admin", "")
		if !strings.Contains(string(b), `"variant":"A"`) || !strings.Contains(string(b), `"variant":"B"`) {
			t.Error("ab", string(b))
		}
	})
}
