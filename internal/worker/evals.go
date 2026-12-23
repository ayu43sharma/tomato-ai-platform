package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"tomato/internal/core"
	"tomato/internal/store"
)

// EvalWake is the Redis list the control plane pushes to when a run is queued,
// so an idle runner does not have to poll the database.
const EvalWake = "tomato:evals:wake"

type Item struct {
	Variables map[string]any `json:"variables"`
	// Messages are appended after the rendered prompt.
	Messages []map[string]any `json:"messages,omitempty"`
	Expected string           `json:"expected"`
	Match    string           `json:"match"` // contains (default), exact, any, not_contains, regex, json
}

// Grade compares an answer with what the dataset expects.
func Grade(it Item, out string) bool {
	norm := func(s string) string {
		return strings.TrimRight(strings.Join(strings.Fields(strings.ToLower(s)), " "), " .!")
	}
	got, want := norm(out), norm(it.Expected)
	switch it.Match {
	case "exact":
		return got == want
	case "any":
		return slices.ContainsFunc(strings.Split(want, "|"), func(w string) bool { return strings.Contains(got, strings.TrimSpace(w)) })
	case "not_contains":
		return !slices.ContainsFunc(strings.Split(want, "|"), func(w string) bool { return strings.Contains(got, strings.TrimSpace(w)) })
	case "regex":
		re, err := regexp.Compile("(?is)" + it.Expected)
		return err == nil && re.MatchString(out)
	case "json":
		var g, w map[string]any
		s := strings.Trim(strings.TrimSpace(out), "`")
		if i, j := strings.Index(s, "{"), strings.LastIndex(s, "}"); i >= 0 && j > i {
			s = s[i : j+1]
		}
		if json.Unmarshal([]byte(s), &g) != nil || json.Unmarshal([]byte(it.Expected), &w) != nil {
			return false
		}
		for k, v := range w {
			a, _ := json.Marshal(g[k])
			b, _ := json.Marshal(v)
			if !strings.EqualFold(string(a), string(b)) {
				return false
			}
		}
		return true
	default:
		return want != "" && strings.Contains(got, want)
	}
}

type EvalRunner struct {
	RDB        *redis.Client
	ST         *store.Store
	GatewayURL string
}

func (e *EvalRunner) Run(ctx context.Context) {
	// A run left "running" was interrupted by a restart; do it again.
	if _, err := e.ST.DB.Exec(ctx, `UPDATE eval_runs SET status='queued' WHERE status='running'`); err != nil {
		slog.Warn("eval requeue", "err", err)
	}
	for ctx.Err() == nil {
		id, err := e.claim(ctx)
		if err == nil {
			e.execute(ctx, id)
			continue
		}
		if !errors.Is(err, pgx.ErrNoRows) && ctx.Err() == nil {
			slog.Warn("eval claim", "err", err)
		}
		if _, err := e.RDB.BLPop(ctx, 6*time.Hour, EvalWake).Result(); err != nil && err != redis.Nil {
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
			}
		}
	}
}

func (e *EvalRunner) claim(ctx context.Context) (id string, err error) {
	err = e.ST.DB.QueryRow(ctx, `UPDATE eval_runs SET status='running' WHERE id=(SELECT id FROM eval_runs WHERE status='queued' ORDER BY created_at LIMIT 1 FOR UPDATE SKIP LOCKED) RETURNING id`).Scan(&id)
	return
}

func (e *EvalRunner) finish(ctx context.Context, id, status, msg string) {
	if _, err := e.ST.DB.Exec(ctx, `UPDATE eval_runs SET status=$2, error=$3, finished_at=now() WHERE id=$1`, id, status, msg); err != nil {
		slog.Warn("eval finish", "err", err)
	}
}

func (e *EvalRunner) execute(ctx context.Context, id string) {
	var prompt, dataset string
	var versions []int32
	var models []string
	err := e.ST.DB.QueryRow(ctx, `SELECT prompt,versions,models,dataset FROM eval_runs WHERE id=$1`, id).Scan(&prompt, &versions, &models, &dataset)
	if err != nil {
		e.finish(ctx, id, "failed", err.Error())
		return
	}
	var raw []byte
	var items []Item
	if err := e.ST.DB.QueryRow(ctx, `SELECT items FROM datasets WHERE name=$1`, dataset).Scan(&raw); err != nil || json.Unmarshal(raw, &items) != nil {
		e.finish(ctx, id, "failed", "dataset "+dataset+" could not be read")
		return
	}
	for i, it := range items {
		for _, v := range versions {
			for _, m := range models {
				if ctx.Err() != nil {
					return
				}
				var done bool
				_ = e.ST.DB.QueryRow(ctx, `SELECT true FROM eval_results WHERE run_id=$1 AND version=$2 AND model=$3 AND item=$4 AND error=''`, id, v, m, i).Scan(&done)
				if done {
					continue
				}
				r := e.one(ctx, prompt, int(v), m, it)
				_, err := e.ST.DB.Exec(ctx, `INSERT INTO eval_results(run_id,version,model,item,output,correct,latency_ms,tokens,cost_micro,error,trace_id)
					VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) ON CONFLICT(run_id,version,model,item) DO UPDATE SET output=$5,correct=$6,latency_ms=$7,tokens=$8,cost_micro=$9,error=$10,trace_id=$11`,
					id, v, m, i, r.output, r.correct, r.ms, r.tokens, r.cost, r.err, r.trace)
				if err != nil {
					e.finish(ctx, id, "failed", err.Error())
					return
				}
			}
		}
	}
	e.finish(ctx, id, "done", "")
}

type outcome struct {
	output, err, trace string
	correct            bool
	ms, tokens         int
	cost               int64
}

var client = &http.Client{Timeout: 100 * time.Second}

// one sends a single dataset item through the gateway like any other caller,
// waiting out rate limits, which free provider tiers hit quickly.
func (e *EvalRunner) one(ctx context.Context, prompt string, version int, model string, it Item) outcome {
	msgs := it.Messages
	if msgs == nil {
		msgs = []map[string]any{}
	}
	body, _ := json.Marshal(map[string]any{"model": model, "temperature": 0, "messages": msgs,
		"prompt": map[string]any{"name": prompt, "version": version, "variables": it.Variables}})
	var last outcome
	for try := range 5 {
		req, _ := http.NewRequestWithContext(ctx, "POST", e.GatewayURL+"/v1/chat/completions", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+core.SystemKey("evals"))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Tomato-Kind", "eval")
		req.Header.Set("X-Tomato-Cache", "off")
		start := time.Now()
		res, err := client.Do(req)
		if err != nil {
			return outcome{err: err.Error()}
		}
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
		res.Body.Close()
		last = outcome{ms: int(time.Since(start).Milliseconds()), trace: res.Header.Get("X-Tomato-Trace-Id")}
		var r struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
			Usage struct {
				In  int `json:"prompt_tokens"`
				Out int `json:"completion_tokens"`
			} `json:"usage"`
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &r)
		served := res.Header.Get("X-Tomato-Model")
		switch {
		case res.StatusCode != 200:
			last.err = r.Error.Message
		case served != model:
			// A fallback answer says nothing about the model under test.
			last.err = "model unavailable (gateway fell back to " + served + ")"
		case len(r.Choices) == 0:
			last.err = "empty response"
		default:
			last.output, last.tokens = core.Truncate(r.Choices[0].Message.Content, 2000), r.Usage.In+r.Usage.Out
			last.correct = Grade(it, r.Choices[0].Message.Content)
			if m := e.price(served); m != nil {
				last.cost = m.Cost(r.Usage.In, r.Usage.Out)
			}
			return last
		}
		if res.StatusCode != 429 && res.StatusCode < 500 && res.StatusCode != 200 {
			return last
		}
		wait, err := strconv.Atoi(res.Header.Get("Retry-After"))
		if err != nil {
			wait = 5 << try
		}
		select {
		case <-ctx.Done():
			return last
		case <-time.After(time.Duration(min(wait, 60)) * time.Second):
		}
	}
	return last
}

func (e *EvalRunner) price(target string) *core.Model {
	c, err := core.LoadCatalog()
	if err != nil {
		return nil
	}
	return c.Find(target)
}
