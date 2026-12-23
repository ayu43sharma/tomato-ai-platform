// Package cache is the semantic cache.
//
// Serving a wrong answer is worse than a miss, so an entry is reused only if
// all of these hold:
//  1. same team, and same "partition": a hash of everything that shapes the
//     answer except the last user message (system prompt, history, tools,
//     response format, sampling settings, model pin);
//  2. the last user message is identical after normalisation, or
//  3. its embedding is above the team's threshold AND the two messages agree on
//     numbers, identifiers, negation, question words and names.
//
// Tool-calling turns, sampled (temperature > 0.7) and personal-data requests
// are never cached.
package cache

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"tomato/internal/embed"
)

const maxEntries = 256 // per team and partition

type Cache struct {
	RDB   *redis.Client
	Embed *embed.Embedder
}

type Entry struct {
	Query        string    `json:"q"`
	Vector       []byte    `json:"v"`
	Response     string    `json:"r"`
	Model        string    `json:"m"`
	Provider     string    `json:"p"`
	PromptTokens int       `json:"pt"`
	OutputTokens int       `json:"ct"`
	CostMicro    int64     `json:"c"`
	At           time.Time `json:"at"`
}

type Lookup struct {
	Team, Partition, Query string
	Threshold              float64
	TTL                    time.Duration

	vec []float32
}

type Result struct {
	Entry *Entry
	Kind  string // hit-exact, hit-semantic, miss
	Score float64
	Note  string // why a close entry was refused
}

// Partition hashes the request parts that must match exactly.
func Partition(parts ...any) string {
	h := sha256.New()
	enc := json.NewEncoder(h)
	for _, p := range parts {
		_ = enc.Encode(p)
	}
	return hex.EncodeToString(h.Sum(nil))[:24]
}

func normalise(s string) string {
	return strings.TrimRight(strings.Join(strings.Fields(strings.ToLower(s)), " "), " ?.!।")
}

func keys(l *Lookup) (hash, index string) {
	base := "tomato:cache:" + l.Team + ":" + l.Partition
	return base, base + ":idx"
}

func field(q string) string {
	s := sha256.Sum256([]byte(normalise(q)))
	return hex.EncodeToString(s[:])[:24]
}

// Get tries an exact match first, then the nearest embedding.
func (c *Cache) Get(ctx context.Context, l *Lookup) (Result, error) {
	miss := Result{Kind: "miss"}
	h, idx := keys(l)
	cutoff := float64(time.Now().Add(-l.TTL).UnixMilli())
	raw, err := c.RDB.HGet(ctx, h, field(l.Query)).Bytes()
	if err == nil {
		var e Entry
		if json.Unmarshal(raw, &e) == nil && time.Since(e.At) <= l.TTL {
			return Result{Entry: &e, Kind: "hit-exact", Score: 1}, nil
		}
	} else if err != redis.Nil {
		return miss, err
	}
	if c.Embed == nil {
		return miss, nil
	}
	if l.vec, err = c.Embed.Embed(l.Query); err != nil {
		return miss, err
	}
	ids, err := c.RDB.ZRangeByScore(ctx, idx, &redis.ZRangeBy{Min: ftoa(cutoff), Max: "+inf"}).Result()
	if err != nil || len(ids) == 0 {
		return miss, err
	}
	all, err := c.RDB.HMGet(ctx, h, ids...).Result()
	if err != nil {
		return miss, err
	}
	for _, v := range all {
		s, ok := v.(string)
		if !ok {
			continue
		}
		var e Entry
		if json.Unmarshal([]byte(s), &e) != nil || time.Since(e.At) > l.TTL {
			continue
		}
		score := embed.Cosine(l.vec, decode(e.Vector))
		if score <= miss.Score {
			continue
		}
		if score < l.Threshold {
			if miss.Entry == nil {
				miss.Score = score
			}
			continue
		}
		if why := c.Disagree(l.Query, e.Query); why != "" {
			if miss.Entry == nil {
				miss.Score, miss.Note = score, why
			}
			continue
		}
		miss = Result{Entry: &e, Kind: "hit-semantic", Score: score}
	}
	return miss, nil
}

// Put stores an answer. Call it off the hot path.
func (c *Cache) Put(ctx context.Context, l *Lookup, e Entry) error {
	vec := l.vec
	if vec == nil && c.Embed != nil {
		var err error
		if vec, err = c.Embed.Embed(l.Query); err != nil {
			return err
		}
	}
	e.Query, e.Vector, e.At = l.Query, encode(vec), time.Now()
	raw, _ := json.Marshal(e)
	h, idx := keys(l)
	id := field(l.Query)
	old, err := c.RDB.ZRange(ctx, idx, 0, -maxEntries).Result()
	if err != nil {
		return err
	}
	old = slices.DeleteFunc(old, func(s string) bool { return s == id })
	p := c.RDB.TxPipeline()
	if len(old) > 0 {
		p.HDel(ctx, h, old...)
		p.ZRem(ctx, idx, old)
	}
	p.HSet(ctx, h, id, raw)
	p.ZAdd(ctx, idx, redis.Z{Score: float64(e.At.UnixMilli()), Member: id})
	p.Expire(ctx, h, l.TTL)
	p.Expire(ctx, idx, l.TTL)
	_, err = p.Exec(ctx)
	return err
}

// Flush drops a team's cache, e.g. after its prompts or facts change.
func (c *Cache) Flush(ctx context.Context, team string) (int, error) {
	n := 0
	it := c.RDB.Scan(ctx, 0, "tomato:cache:"+team+":*", 500).Iterator()
	for it.Next(ctx) {
		n++
		if err := c.RDB.Del(ctx, it.Val()).Err(); err != nil {
			return n, err
		}
	}
	return n, it.Err()
}

func encode(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(f))
	}
	return b
}

func decode(b []byte) []float32 {
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return v
}
