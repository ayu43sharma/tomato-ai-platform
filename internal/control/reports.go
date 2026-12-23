package control

import (
	"context"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5"

	"tomato/internal/core"
)

type contextT = context.Context

// query returns rows as maps, which is all the dashboard needs.
func (c *Control) query(ctx context.Context, sql string, args ...any) ([]map[string]any, error) {
	rows, err := c.ST.DB.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowToMap)
	if out == nil {
		out = []map[string]any{}
	}
	return out, err
}

func (c *Control) rows(w http.ResponseWriter, r *http.Request, key, sql string, args ...any) {
	out, err := c.query(r.Context(), sql, args...)
	if err != nil {
		c.oops(w, err)
		return
	}
	core.WriteJSON(w, 200, map[string]any{key: out})
}

func hours(r *http.Request) int {
	h, _ := strconv.Atoi(r.URL.Query().Get("hours"))
	if h < 1 || h > 24*31 {
		return 24
	}
	return h
}

const stats = `count(*)::int AS requests,
 coalesce(percentile_cont(0.5) WITHIN GROUP (ORDER BY latency_ms),0) AS p50_ms,
 coalesce(percentile_cont(0.95) WITHIN GROUP (ORDER BY latency_ms),0) AS p95_ms,
 coalesce(percentile_cont(0.95) WITHIN GROUP (ORDER BY overhead_ms),0) AS p95_overhead_ms,
 coalesce(avg((status>=500)::int),0)::float8 AS error_rate,
 count(*) FILTER (WHERE status=429)::int AS rate_limited,
 count(*) FILTER (WHERE status=400 AND error_code='blocked_topic')::int AS blocked,
 count(*) FILTER (WHERE fallback)::int AS fallbacks,
 count(*) FILTER (WHERE cache LIKE 'hit%')::int AS cache_hits,
 count(*) FILTER (WHERE cache LIKE 'hit%' OR cache='miss')::int AS cache_lookups,
 (coalesce(sum(cost_micro),0)/1e6)::float8 AS spend_inr,
 (coalesce(sum(saved_micro),0)/1e6)::float8 AS saved_inr,
 coalesce(sum(prompt_tokens+completion_tokens),0)::bigint AS tokens`

func (c *Control) overview(w http.ResponseWriter, r *http.Request) {
	ctx, h := r.Context(), hours(r)
	where := ` FROM traces WHERE at > now() - make_interval(hours => $1)`
	total, err := c.query(ctx, `SELECT `+stats+where, h)
	if err != nil {
		c.oops(w, err)
		return
	}
	byTeam, err := c.query(ctx, `SELECT t.team_id, coalesce(m.name,t.team_id) AS team, `+stats+` FROM traces t LEFT JOIN teams m ON m.id=t.team_id
		WHERE at > now() - make_interval(hours => $1) GROUP BY 1,2 ORDER BY spend_inr DESC, requests DESC LIMIT 25`, h)
	if err != nil {
		c.oops(w, err)
		return
	}
	byModel, err := c.query(ctx, `SELECT provider, model, `+stats+where+` AND provider<>'' GROUP BY 1,2 ORDER BY requests DESC`, h)
	if err != nil {
		c.oops(w, err)
		return
	}
	series, err := c.query(ctx, `SELECT date_bin(make_interval(mins => $2), at, TIMESTAMPTZ '2026-01-01') AS t, `+stats+where+` GROUP BY 1 ORDER BY 1`, h, max(1, h*60/48))
	if err != nil {
		c.oops(w, err)
		return
	}
	core.WriteJSON(w, 200, map[string]any{"hours": h, "total": total[0], "teams": byTeam, "models": byModel, "series": series})
}

func (c *Control) traces(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit < 1 || limit > 200 {
		limit = 50
	}
	c.rows(w, r, "traces", `SELECT t.id, t.at, t.team_id, coalesce(m.name,t.team_id) AS team, t.kind, t.route, t.provider, t.model, t.status, t.error_code, t.stream,
		t.prompt_tokens, t.completion_tokens, t.cost_micro/1e6::float8 AS cost_inr, t.latency_ms, t.overhead_ms, t.cache, t.fallback, t.session
		FROM traces t LEFT JOIN teams m ON m.id=t.team_id
		WHERE ($1='' OR t.team_id=$1) AND ($2='' OR t.session=$2) AND ($3='' OR t.kind=$3) AND ($4::bool IS NOT TRUE OR t.status>=400)
		ORDER BY t.at DESC LIMIT $5`, q.Get("team_id"), q.Get("session"), q.Get("kind"), q.Get("errors") == "1", limit)
}

func (c *Control) trace(w http.ResponseWriter, r *http.Request) {
	out, err := c.query(r.Context(), `SELECT *, cost_micro/1e6::float8 AS cost_inr, saved_micro/1e6::float8 AS saved_inr FROM traces WHERE id=$1`, r.PathValue("id"))
	if err != nil {
		c.oops(w, err)
		return
	}
	if len(out) == 0 {
		core.WriteError(w, 404, "invalid_request_error", "not_found", "no such trace (it may still be in the queue)")
		return
	}
	core.WriteJSON(w, 200, out[0])
}

func (c *Control) evals(w http.ResponseWriter, r *http.Request) {
	c.rows(w, r, "runs", `SELECT r.*, (SELECT count(*)::int FROM eval_results x WHERE x.run_id=r.id) AS completed FROM eval_runs r ORDER BY created_at DESC LIMIT 30`)
}

func (c *Control) evalRun(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("id")
	run, err := c.query(ctx, `SELECT * FROM eval_runs WHERE id=$1`, id)
	if err != nil {
		c.oops(w, err)
		return
	}
	if len(run) == 0 {
		core.WriteError(w, 404, "invalid_request_error", "not_found", "no such run")
		return
	}
	// Errors are reported separately so an outage does not look like a bad prompt.
	summary, err := c.query(ctx, `SELECT version, model, count(*) FILTER (WHERE error='')::int AS scored, count(*) FILTER (WHERE error<>'')::int AS errors,
		(count(*) FILTER (WHERE correct)::float8 / nullif(count(*) FILTER (WHERE error=''),0)) AS accuracy,
		percentile_cont(0.5) WITHIN GROUP (ORDER BY latency_ms) FILTER (WHERE error='') AS p50_ms,
		(coalesce(sum(cost_micro),0)/1e6)::float8 AS cost_inr
		FROM eval_results WHERE run_id=$1 GROUP BY 1,2 ORDER BY 1,2`, id)
	if err != nil {
		c.oops(w, err)
		return
	}
	results, err := c.query(ctx, `SELECT version, model, item, output, correct, latency_ms, error, trace_id FROM eval_results WHERE run_id=$1 ORDER BY item, version, model`, id)
	if err != nil {
		c.oops(w, err)
		return
	}
	core.WriteJSON(w, 200, map[string]any{"run": run[0], "summary": summary, "results": results})
}

func (c *Control) shadowReport(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	summary, err := c.query(ctx, `SELECT s.team_id, coalesce(t.name,s.team_id) AS team, s.route, s.primary_model, s.candidate_model, count(*)::int AS samples,
		count(*) FILTER (WHERE s.error<>'')::int AS candidate_errors, avg(primary_ms)::float8 AS primary_ms, avg(candidate_ms) FILTER (WHERE error='')::float8 AS candidate_ms,
		(sum(primary_micro)/1e6)::float8 AS primary_inr, (sum(candidate_micro)/1e6)::float8 AS candidate_inr, avg(similarity) FILTER (WHERE error='')::float8 AS similarity
		FROM shadow_results s LEFT JOIN teams t ON t.id=s.team_id GROUP BY 1,2,3,4,5 ORDER BY samples DESC`)
	if err != nil {
		c.oops(w, err)
		return
	}
	samples, err := c.query(ctx, `SELECT trace_id, at, primary_model, candidate_model, similarity, primary_text, candidate_text, error FROM shadow_results ORDER BY at DESC LIMIT 20`)
	if err != nil {
		c.oops(w, err)
		return
	}
	core.WriteJSON(w, 200, map[string]any{"summary": summary, "samples": samples})
}

// abReport compares the two arms of an A/B route on live traffic.
func (c *Control) abReport(w http.ResponseWriter, r *http.Request) {
	c.rows(w, r, "arms", `SELECT coalesce(m.name,t.team_id) AS team, t.route, t.variant, max(t.model) AS model, max(t.prompt_version) AS prompt_version,
		count(*)::int AS requests, avg((t.status>=500)::int)::float8 AS error_rate, percentile_cont(0.5) WITHIN GROUP (ORDER BY t.latency_ms) AS p50_ms,
		avg(t.cost_micro/1e6)::float8 AS avg_cost_inr, avg(f.score)::float8 AS feedback, count(f.score)::int AS rated
		FROM traces t LEFT JOIN teams m ON m.id=t.team_id LEFT JOIN feedback f ON f.trace_id=t.id
		WHERE t.variant<>'' AND t.at > now() - make_interval(hours => $1) GROUP BY 1,2,3 ORDER BY 1,2,3`, hours(r))
}
