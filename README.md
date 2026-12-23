# Tomato AI Platform

One OpenAI-compatible gateway for every team: routing and fallback, budgets, semantic cache,
guardrails, a prompt registry with evals, tracing, and a refund agent that runs on it. Written in Go.

**Live:** https://tomato-ai-platform-jyvd.onrender.com (dashboard is read only; changes need the admin token).

## Architecture

```
 team apps ─┐                      ┌─> Groq
 refund agent ─> GATEWAY (hot path)┼─> Gemini
 eval runner ┘      │    │         └─> Mistral
                    │    └─ Redis: limits, budgets, cache ── Redis stream ──> TRACE WRITER ─> Postgres
                    └─ config (cached 5 s, invalidated on change)                               ▲
 CONTROL PLANE + UI (teams, keys, budgets, policies, prompts, evals, reports, MCP) ─────────────┘
 EVAL RUNNER (background jobs, calls the gateway like any app)
```

Services: `tomato gateway`, `tomato control`, `tomato worker` (`docker-compose.yml`).
`tomato all` runs them in one process for a small single-container deployment.

## Run it

```sh
cp .env.example .env      # add at least two provider keys
docker compose up --build # gateway :8080, control plane and UI :8081
# without any keys, against simulated providers:
CATALOG=config/catalog.mock.json docker compose --profile mock up --build
```

Deploy on Render: New > Blueprint, pick this repository (`render.yaml`), set `DATABASE_URL`
(for example a Neon database) and the provider keys. Then run `scripts/smoke.sh <url>`.

## API

`POST /v1/chat/completions` with `Authorization: Bearer <key>`; `stream`, `tools`, `response_format`.
Any unknown `model` (such as `auto`) is routed by the team's policy. `provider/model` pins one.

| Header | Meaning |
|---|---|
| `X-Tomato-Chaos: fail-provider=<name>` | treat that provider as failing for this request |
| `X-Tomato-Route: <name>` | use a named route |
| `X-Tomato-Cache: off` | skip the cache |
| response `X-Tomato-Provider`, `-Model`, `-Cache`, `-Fallback`, `-Trace-Id` | what happened |

Registry prompts: add `"prompt": {"name": "ticket-triage", "variables": {"ticket": "…"}}`.
Feedback for A/B metrics: `POST /v1/feedback {"trace_id", "score": 0..1}`.

Test hooks (only with `ENABLE_TEST_HOOKS=true`): `POST /api/eval/team`, `GET /api/eval/providers`.
A test team with no `budget_inr` gets ₹100 so a public hook cannot drain provider credit.

MCP: `POST /mcp` (streamable HTTP) with tools `top_spending_teams`, `platform_health`,
`recent_errors`, `live_prompts`.

## Design notes

**Where the hot path ends.** auth → prompt render → rate limit and budget (one Redis script) →
PII redaction → topic policy → cache → provider → schema check → response. Trace shipping is a
non-blocking channel send; cache filling, shadow calls and ledger writes happen after or elsewhere.
If the queue is down, traces are dropped and counted, never waited for.

**Circuit breaker** (`internal/gateway/breaker.go`), per provider/model. Opens after 5 consecutive
failures, or half of at least 10 calls in 30 s. Open for 10 s, then one probe: success closes it,
failure doubles the wait up to 60 s. State is per gateway instance. Chaos requests are not counted,
so a test cannot take a provider away from other teams.

**Fallback.** 429, 5xx, timeouts and network errors move to the next provider at once; once each was
tried, further attempts back off with jitter (4 attempts at most). A stream can fall back until its
first event; after that a broken stream ends with an error event, never a silent truncation.

**Not serving a wrong answer** (`internal/cache`). Same team and identical context (system prompt,
history, settings) is required. A semantic hit also needs the two questions to agree on numbers,
identifiers, negation, question words, days/units/languages, direction and subject words, because
embeddings rate "capital of France" close to "capital of Germany". Tool turns, sampled requests and
anything containing PII are never cached. The checks are conservative and English-first; a paraphrase
they refuse costs one provider call. No check of this kind is proof against every wording.

**Budgets.** Calendar month, IST. A request is admitted while spent plus in-flight reservations is
under budget, so the overshoot is at most the last admitted request. Tokens come from the provider's
usage field; `usage_estimated` marks the rare case where there was none. Money is integer micro-rupees.

**PII.** Email, phone (incl. Devanagari digits and spelled-out Hindi), Aadhaar, PAN, card, UPI, and
names/addresses introduced in Hindi or Hinglish are replaced before the provider and before anything
is stored. Teams may opt in to have their own values restored in the reply.

## Load test

`tomato loadtest`, 1,000 streaming requests at 50 concurrent, simulated provider (100 ms to first
byte), gateway, provider, Redis and Postgres all on one 4-core machine, cache off:

| | direct | via gateway | added |
|---|---|---|---|
| first chunk p50 | 101.1 ms | 102.9 ms | 1.8 ms |
| first chunk p95 | 102.9 ms | 115.9 ms | **13.1 ms** |
| full stream p95 | 287.5 ms | 295.8 ms | 8.3 ms |

No errors. These measure the gateway, not real providers, and not the free hosting tier.

## What breaks first at 10x

1. **Trace storage.** One Postgres row per request plus percentile queries over raw rows. Move traces
   to ClickHouse and pre-aggregate.
2. **Cache lookup CPU.** Each cacheable request runs a local embedding (about 2 ms of one core) and
   compares up to 256 vectors. Add gateway replicas, then a vector index.
3. **Redis**, one round trip for limits and several for the cache: separate the queue from the counters.
4. **Provider rate limits**, long before any of the above on free tiers.

## Tests

`make deps && make test`. End-to-end tests need `TEST_DATABASE_URL` and `TEST_REDIS_URL` (both get wiped).

## Limits

- Prices in `config/catalog.json` were copied from provider pages on 23 Dec 2026; quality scores are
  hand-set starting values. `gemini-3.8-flash` is ranked below `gpt-oss-120b` for now: on the free tier
  it answered 503 "high demand" or timed out during the live checks on 23 Dec.
- Blocked topics use word lists and embeddings, with a model deciding borderline cases.
- The agent sees placeholders instead of phone numbers, including from earlier turns.
