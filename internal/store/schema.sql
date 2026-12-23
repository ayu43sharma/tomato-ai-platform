CREATE TABLE IF NOT EXISTS teams (
  id text PRIMARY KEY, name text NOT NULL, kind text NOT NULL DEFAULT 'team',
  policy text NOT NULL DEFAULT 'cheapest', rpm int, budget_micro bigint, token_budget bigint,
  blocked_topics text[] NOT NULL DEFAULT '{}', cache_enabled bool NOT NULL DEFAULT true,
  cache_threshold real NOT NULL DEFAULT 0.86, cache_ttl_s int NOT NULL DEFAULT 3600,
  pii_restore bool NOT NULL DEFAULT false, created_at timestamptz NOT NULL DEFAULT now());
CREATE TABLE IF NOT EXISTS api_keys (
  id text PRIMARY KEY, team_id text NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  hash text NOT NULL UNIQUE, prefix text NOT NULL, name text NOT NULL DEFAULT 'default', rpm int,
  revoked_at timestamptz, created_at timestamptz NOT NULL DEFAULT now());
CREATE INDEX IF NOT EXISTS api_keys_team ON api_keys(team_id);
CREATE TABLE IF NOT EXISTS routes (
  team_id text NOT NULL REFERENCES teams(id) ON DELETE CASCADE, name text NOT NULL,
  policy text NOT NULL DEFAULT 'cheapest', models text[] NOT NULL DEFAULT '{}',
  timeout_ms int NOT NULL DEFAULT 20000,
  shadow_model text NOT NULL DEFAULT '', shadow_pct int NOT NULL DEFAULT 0,
  ab_model text NOT NULL DEFAULT '', ab_prompt_version int NOT NULL DEFAULT 0, ab_pct int NOT NULL DEFAULT 0,
  PRIMARY KEY (team_id, name));
CREATE TABLE IF NOT EXISTS prompts (
  name text PRIMARY KEY, description text NOT NULL DEFAULT '', active_version int NOT NULL DEFAULT 1,
  created_at timestamptz NOT NULL DEFAULT now());
CREATE TABLE IF NOT EXISTS prompt_versions (
  prompt text NOT NULL REFERENCES prompts(name) ON DELETE CASCADE, version int NOT NULL,
  messages jsonb NOT NULL, variables text[] NOT NULL DEFAULT '{}', notes text NOT NULL DEFAULT '',
  created_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY (prompt, version));
CREATE TABLE IF NOT EXISTS promotions (
  id bigserial PRIMARY KEY, prompt text NOT NULL, from_version int NOT NULL, to_version int NOT NULL,
  actor text NOT NULL, eval_run text NOT NULL DEFAULT '', at timestamptz NOT NULL DEFAULT now());
CREATE TABLE IF NOT EXISTS datasets (
  name text PRIMARY KEY, description text NOT NULL DEFAULT '', items jsonb NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now());
CREATE TABLE IF NOT EXISTS eval_runs (
  id text PRIMARY KEY, prompt text NOT NULL, versions int[] NOT NULL, models text[] NOT NULL, dataset text NOT NULL,
  status text NOT NULL DEFAULT 'queued', error text NOT NULL DEFAULT '', total int NOT NULL DEFAULT 0,
  created_at timestamptz NOT NULL DEFAULT now(), finished_at timestamptz);
CREATE TABLE IF NOT EXISTS eval_results (
  run_id text NOT NULL REFERENCES eval_runs(id) ON DELETE CASCADE, version int NOT NULL, model text NOT NULL, item int NOT NULL,
  output text NOT NULL DEFAULT '', correct bool NOT NULL DEFAULT false, latency_ms int NOT NULL DEFAULT 0,
  tokens int NOT NULL DEFAULT 0, cost_micro bigint NOT NULL DEFAULT 0, error text NOT NULL DEFAULT '', trace_id text NOT NULL DEFAULT '',
  PRIMARY KEY (run_id, version, model, item));
CREATE TABLE IF NOT EXISTS traces (
  id text PRIMARY KEY, at timestamptz NOT NULL, team_id text NOT NULL, key_id text NOT NULL DEFAULT '', kind text NOT NULL DEFAULT 'live',
  route text NOT NULL DEFAULT '', policy text NOT NULL DEFAULT '', requested_model text NOT NULL DEFAULT '',
  provider text NOT NULL DEFAULT '', model text NOT NULL DEFAULT '', status int NOT NULL, error_code text NOT NULL DEFAULT '',
  stream bool NOT NULL DEFAULT false, prompt_tokens int NOT NULL DEFAULT 0, completion_tokens int NOT NULL DEFAULT 0,
  usage_estimated bool NOT NULL DEFAULT false, cost_micro bigint NOT NULL DEFAULT 0, saved_micro bigint NOT NULL DEFAULT 0,
  latency_ms double precision NOT NULL DEFAULT 0, ttft_ms double precision NOT NULL DEFAULT 0, overhead_ms double precision NOT NULL DEFAULT 0,
  cache text NOT NULL DEFAULT '', cache_score real NOT NULL DEFAULT 0, fallback bool NOT NULL DEFAULT false,
  session text NOT NULL DEFAULT '', prompt text NOT NULL DEFAULT '', prompt_version int NOT NULL DEFAULT 0, variant text NOT NULL DEFAULT '',
  detail jsonb NOT NULL DEFAULT '{}');
CREATE INDEX IF NOT EXISTS traces_at ON traces(at DESC);
CREATE INDEX IF NOT EXISTS traces_team_at ON traces(team_id, at DESC);
CREATE INDEX IF NOT EXISTS traces_session ON traces(session) WHERE session <> '';
CREATE TABLE IF NOT EXISTS usage_daily (
  day date NOT NULL, team_id text NOT NULL, provider text NOT NULL, model text NOT NULL,
  requests int NOT NULL DEFAULT 0, errors int NOT NULL DEFAULT 0, prompt_tokens bigint NOT NULL DEFAULT 0,
  completion_tokens bigint NOT NULL DEFAULT 0, cost_micro bigint NOT NULL DEFAULT 0, PRIMARY KEY (day, team_id, provider, model));
CREATE TABLE IF NOT EXISTS shadow_results (
  trace_id text PRIMARY KEY, at timestamptz NOT NULL DEFAULT now(), team_id text NOT NULL, route text NOT NULL,
  primary_model text NOT NULL, candidate_model text NOT NULL, primary_ms int NOT NULL, candidate_ms int NOT NULL,
  primary_micro bigint NOT NULL, candidate_micro bigint NOT NULL, similarity real NOT NULL DEFAULT 0,
  primary_text text NOT NULL DEFAULT '', candidate_text text NOT NULL DEFAULT '', error text NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS feedback (
  trace_id text PRIMARY KEY, team_id text NOT NULL, score real NOT NULL, comment text NOT NULL DEFAULT '', at timestamptz NOT NULL DEFAULT now());
CREATE TABLE IF NOT EXISTS orders (
  id text PRIMARY KEY, customer text NOT NULL, phone text NOT NULL, restaurant text NOT NULL, items jsonb NOT NULL,
  amount_inr int NOT NULL, status text NOT NULL, placed_at timestamptz NOT NULL, delivered_at timestamptz, promised_min int NOT NULL DEFAULT 40);
CREATE TABLE IF NOT EXISTS refunds (
  id text PRIMARY KEY, order_id text NOT NULL UNIQUE REFERENCES orders(id) ON DELETE CASCADE, amount_inr int NOT NULL,
  reason text NOT NULL, status text NOT NULL, session text NOT NULL DEFAULT '', at timestamptz NOT NULL DEFAULT now());
CREATE TABLE IF NOT EXISTS agent_sessions (
  id text PRIMARY KEY, messages jsonb NOT NULL, updated_at timestamptz NOT NULL DEFAULT now());
