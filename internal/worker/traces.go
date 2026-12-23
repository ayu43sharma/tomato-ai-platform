// Package worker holds the background services: the trace writer and the eval
// runner.
package worker

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"tomato/internal/core"
	"tomato/internal/store"
	"tomato/internal/trace"
)

// TraceWriter moves traces from the Redis stream into Postgres and keeps the
// daily usage ledger. An entry is acknowledged only after it is committed, and
// the insert is idempotent, so a crash neither loses nor double counts it.
type TraceWriter struct {
	RDB           *redis.Client
	ST            *store.Store
	Consumer      string
	RetentionDays int
}

const insert = `WITH t AS (
 INSERT INTO traces(id,at,team_id,key_id,kind,route,policy,requested_model,provider,model,status,error_code,stream,prompt_tokens,completion_tokens,
   usage_estimated,cost_micro,saved_micro,latency_ms,ttft_ms,overhead_ms,cache,cache_score,fallback,session,prompt,prompt_version,variant,detail)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29::text::jsonb)
 ON CONFLICT(id) DO NOTHING RETURNING *)
INSERT INTO usage_daily AS u(day,team_id,provider,model,requests,errors,prompt_tokens,completion_tokens,cost_micro)
SELECT (at AT TIME ZONE 'Asia/Kolkata')::date, team_id, provider, model, 1, (status>=500)::int, prompt_tokens, completion_tokens, cost_micro FROM t
ON CONFLICT(day,team_id,provider,model) DO UPDATE SET requests=u.requests+1, errors=u.errors+excluded.errors,
 prompt_tokens=u.prompt_tokens+excluded.prompt_tokens, completion_tokens=u.completion_tokens+excluded.completion_tokens, cost_micro=u.cost_micro+excluded.cost_micro`

func (w *TraceWriter) Run(ctx context.Context) {
	group := func() {
		err := w.RDB.XGroupCreateMkStream(ctx, trace.Stream, trace.Group, "0").Err()
		if err != nil && !strings.Contains(err.Error(), "BUSYGROUP") && ctx.Err() == nil {
			slog.Warn("trace group", "err", err)
		}
	}
	group()
	// "0" first re-reads what this consumer took but never acknowledged.
	from := "0"
	lastClaim, lastPrune := time.Now(), time.Time{}
	for ctx.Err() == nil {
		if time.Since(lastPrune) > 6*time.Hour {
			w.prune(ctx)
			lastPrune = time.Now()
		}
		if time.Since(lastClaim) > time.Minute {
			msgs, _, err := w.RDB.XAutoClaim(ctx, &redis.XAutoClaimArgs{Stream: trace.Stream, Group: trace.Group, Consumer: w.Consumer, MinIdle: time.Minute, Start: "0", Count: 200}).Result()
			if err == nil {
				w.write(ctx, msgs)
			}
			lastClaim = time.Now()
		}
		res, err := w.RDB.XReadGroup(ctx, &redis.XReadGroupArgs{Group: trace.Group, Consumer: w.Consumer, Streams: []string{trace.Stream, from}, Count: 200, Block: 2 * time.Second}).Result()
		if err == redis.Nil {
			from = ">"
			continue
		}
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("trace read", "err", err)
				time.Sleep(time.Second)
				group()
			}
			continue
		}
		if len(res) == 0 || len(res[0].Messages) == 0 {
			from = ">"
			continue
		}
		if !w.write(ctx, res[0].Messages) {
			from = "0"
			time.Sleep(2 * time.Second)
		}
	}
}

func (w *TraceWriter) write(ctx context.Context, msgs []redis.XMessage) bool {
	if len(msgs) == 0 {
		return true
	}
	ids := make([]string, 0, len(msgs))
	batch := &pgx.Batch{}
	for _, m := range msgs {
		ids = append(ids, m.ID)
		raw, _ := m.Values["t"].(string)
		var t trace.Trace
		if json.Unmarshal([]byte(raw), &t) != nil || t.ID == "" {
			continue // unreadable entries are acknowledged and dropped
		}
		d, _ := json.Marshal(t.Detail)
		batch.Queue(insert, t.ID, t.At, t.TeamID, t.KeyID, t.Kind, t.Route, t.Policy, t.RequestedModel, t.Provider, t.Model, t.Status, t.ErrorCode, t.Stream,
			t.PromptTokens, t.OutputTokens, t.UsageEstimated, t.CostMicro, t.SavedMicro, t.LatencyMS, t.TTFTms, t.OverheadMS, t.Cache, float32(t.CacheScore), t.Fallback,
			t.Session, t.Prompt, t.PromptVersion, t.Variant, strings.ReplaceAll(string(d), `\u0000`, ""))
	}
	err := pgx.BeginFunc(ctx, w.ST.DB, func(tx pgx.Tx) error { return tx.SendBatch(ctx, batch).Close() })
	if err != nil {
		slog.Warn("trace write", "err", err, "n", len(msgs))
		return false
	}
	p := w.RDB.Pipeline()
	p.XAck(ctx, trace.Stream, trace.Group, ids...)
	p.XDel(ctx, trace.Stream, ids...)
	_, err = p.Exec(ctx)
	return err == nil
}

// prune keeps the trace table within a small database. The usage ledger is kept.
func (w *TraceWriter) prune(ctx context.Context) {
	days := w.RetentionDays
	if days == 0 {
		days = core.EnvInt("TRACE_RETENTION_DAYS", 14)
	}
	if _, err := w.ST.DB.Exec(ctx, `DELETE FROM traces WHERE at < now() - make_interval(days => $1)`, days); err != nil && ctx.Err() == nil {
		slog.Warn("trace prune", "err", err)
	}
}
