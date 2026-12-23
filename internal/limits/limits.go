// Package limits enforces requests-per-minute and monthly token and ₹ budgets
// in one atomic Redis round trip.
package limits

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"tomato/internal/core"
)

// admit checks everything, then takes an RPM slot and a budget reservation.
//
// RPM is a sliding log (a sorted set of request times), so a burst across a
// minute boundary cannot double the limit. Rejected requests take no slot.
//
// A request is admitted while spent + reserved is below the budget. In-flight
// requests hold a reservation, so 50 parallel calls cannot all slip under the
// line; the overshoot is at most the last admitted request. Reservations expire
// by themselves if a gateway dies mid-request.
var admit = redis.NewScript(`
local now, rpm, budget, tokbudget = tonumber(ARGV[1]), tonumber(ARGV[2]), tonumber(ARGV[3]), tonumber(ARGV[4])
local est, esttok, id = ARGV[5], ARGV[6], ARGV[7]
local b = redis.call('HMGET', KEYS[2], 'micro', 'tokens')
if not b[1] then return {'hydrate', 0, 0, 0, 0} end
local used, retry = 0, 0
if rpm >= 0 then
  redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now - 60000)
  used = redis.call('ZCARD', KEYS[1])
  if used >= rpm then
    local o = redis.call('ZRANGE', KEYS[1], 0, 0, 'WITHSCORES')
    retry = o[2] and (tonumber(o[2]) + 60000 - now) or 60000
    return {'rpm', used, retry, b[1], b[2]}
  end
end
redis.call('ZREMRANGEBYSCORE', KEYS[3], '-inf', now)
local rm, rt = 0, 0
for _, m in ipairs(redis.call('ZRANGE', KEYS[3], 0, -1)) do
  local a, t = string.match(m, '^[^:]*:(%d+):(%d+)$')
  rm = rm + tonumber(a); rt = rt + tonumber(t)
end
if budget >= 0 and tonumber(b[1]) + rm >= budget then return {'budget', used, 0, b[1], b[2]} end
if tokbudget >= 0 and tonumber(b[2]) + rt >= tokbudget then return {'tokens', used, 0, b[1], b[2]} end
if rpm >= 0 then
  redis.call('ZADD', KEYS[1], now, id)
  redis.call('PEXPIRE', KEYS[1], 61000)
end
redis.call('ZADD', KEYS[3], now + 180000, id .. ':' .. est .. ':' .. esttok)
redis.call('PEXPIRE', KEYS[3], 200000)
return {'ok', used + 1, 0, b[1], b[2]}
`)

type Limiter struct {
	RDB *redis.Client
	// Hydrate returns month-to-date usage from the durable ledger.
	Hydrate func(ctx context.Context, teamID string) (micro, tokens int64, err error)
}

type Request struct {
	TeamID, KeyID, ID string
	RPM               *int
	BudgetMicro       *int64
	TokenBudget       *int64
	EstMicro          int64
	EstTokens         int
	Now               time.Time
}

type Decision struct {
	Code        string // ok, rpm, budget, tokens
	RPMUsed     int
	RetryAfter  time.Duration
	SpentMicro  int64
	SpentTokens int64
}

func budgetKey(team string, now time.Time) string {
	return "tomato:bud:" + team + ":" + now.In(core.IST).Format("200601")
}
func resvKey(team string) string { return "tomato:resv:" + team }

func opt[T int | int64](p *T) string {
	if p == nil {
		return "-1"
	}
	return fmt.Sprint(*p)
}

func (l *Limiter) Admit(ctx context.Context, r Request) (Decision, error) {
	keys := []string{"tomato:rpm:" + r.KeyID, budgetKey(r.TeamID, r.Now), resvKey(r.TeamID)}
	for try := 0; try < 2; try++ {
		res, err := admit.Run(ctx, l.RDB, keys, r.Now.UnixMilli(), opt(r.RPM), opt(r.BudgetMicro), opt(r.TokenBudget), r.EstMicro, r.EstTokens, r.ID).Slice()
		if err != nil {
			return Decision{}, err
		}
		d := Decision{Code: res[0].(string), RPMUsed: int(num(res[1])), RetryAfter: time.Duration(num(res[2])) * time.Millisecond,
			SpentMicro: num(res[3]), SpentTokens: num(res[4])}
		if d.Code != "hydrate" {
			return d, nil
		}
		if err := l.hydrate(ctx, r.TeamID, keys[1]); err != nil {
			return Decision{}, err
		}
	}
	return Decision{}, errors.New("budget counter could not be initialised")
}

func (l *Limiter) hydrate(ctx context.Context, team, key string) error {
	var m, t int64
	if l.Hydrate != nil {
		var err error
		if m, t, err = l.Hydrate(ctx, team); err != nil {
			return err
		}
	}
	pipe := l.RDB.TxPipeline()
	pipe.HSetNX(ctx, key, "tokens", t)
	pipe.HSetNX(ctx, key, "micro", m)
	pipe.Expire(ctx, key, 40*24*time.Hour)
	_, err := pipe.Exec(ctx)
	return err
}

// Settle swaps the reservation for what the provider actually billed.
func (l *Limiter) Settle(ctx context.Context, r Request, micro int64, tokens int) error {
	pipe := l.RDB.TxPipeline()
	pipe.ZRem(ctx, resvKey(r.TeamID), fmt.Sprintf("%s:%d:%d", r.ID, r.EstMicro, r.EstTokens))
	if micro > 0 || tokens > 0 {
		key := budgetKey(r.TeamID, r.Now)
		pipe.HIncrBy(ctx, key, "micro", micro)
		pipe.HIncrBy(ctx, key, "tokens", int64(tokens))
	}
	_, err := pipe.Exec(ctx)
	return err
}

func (l *Limiter) Usage(ctx context.Context, team string, now time.Time) (micro, tokens int64, err error) {
	key := budgetKey(team, now)
	v, err := l.RDB.HMGet(ctx, key, "micro", "tokens").Result()
	if err != nil {
		return 0, 0, err
	}
	if v[0] == nil {
		if err := l.hydrate(ctx, team, key); err != nil {
			return 0, 0, err
		}
		if v, err = l.RDB.HMGet(ctx, key, "micro", "tokens").Result(); err != nil {
			return 0, 0, err
		}
	}
	return num(v[0]), num(v[1]), nil
}

func num(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case string:
		n, _ := strconv.ParseInt(x, 10, 64)
		return n
	}
	return 0
}
