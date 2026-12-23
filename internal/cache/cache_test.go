package cache

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"tomato/internal/embed"
)

func setup(t *testing.T) *Cache {
	t.Setenv("ASSETS_DIR", "../../assets")
	t.Setenv("ORT_LIB", "../../third_party/libonnxruntime.so")
	e, err := embed.New()
	if err != nil {
		t.Skip(err)
	}
	m := miniredis.RunT(t)
	return &Cache{RDB: redis.NewClient(&redis.Options{Addr: m.Addr()}), Embed: e}
}

// Pairs that must never share an answer, and paraphrases that should.
func TestNoWrongAnswers(t *testing.T) {
	c, ctx := setup(t), context.Background()
	unsafe := [][2]string{
		{"What is the capital of France?", "What is the capital of Germany?"},
		{"How do I cancel my order?", "How do I track my order?"},
		{"Is this dish vegetarian?", "Is this dish not vegetarian?"},
		{"Is the paneer tikka vegetarian?", "Is the chicken tikka vegetarian?"},
		{"Where is order 10234?", "Where is order 10235?"},
		{"What is 17 multiplied by 3?", "What is 17 multiplied by 4?"},
		{"Can I get a refund before delivery?", "Can I get a refund after delivery?"},
		{"What is the minimum order value?", "What is the maximum order value?"},
		{"Do you deliver in Mumbai?", "Do you deliver in Pune?"},
		{"When will my food arrive?", "Where will my food arrive?"},
		{"How do I enable notifications?", "How do I disable notifications?"},
		{"Translate good morning to Hindi", "Translate good morning to Tamil"},
		{"Translate good morning to Hindi", "Translate good night to Hindi"},
		{"What are your opening hours on Sunday?", "What are your opening hours on Monday?"},
		{"How do I add a payment method?", "How do I remove a payment method?"},
		{"Convert 5 km to miles", "Convert 5 miles to km"},
	}
	safe := [][2]string{
		{"What is the capital of France?", "what is the capital of france"},
		{"What is the capital of France?", "Tell me the capital city of France"},
		{"How do I cancel my order?", "How can I cancel an order?"},
		{"Explain photosynthesis in one sentence", "In one sentence, explain photosynthesis"},
		{"How do I cancel my order?", "Please tell me how to cancel my order"},
	}
	run := func(a, b string) Result {
		l := &Lookup{Team: "t", Partition: Partition(a), Query: a, Threshold: 0.86, TTL: time.Minute}
		if err := c.Put(ctx, l, Entry{Response: a}); err != nil {
			t.Fatal(err)
		}
		r, err := c.Get(ctx, &Lookup{Team: "t", Partition: l.Partition, Query: b, Threshold: 0.86, TTL: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	for _, p := range unsafe {
		if r := run(p[0], p[1]); r.Entry != nil {
			t.Errorf("WRONG ANSWER %.3f: %q served for %q", r.Score, p[0], p[1])
		}
	}
	for _, p := range safe {
		r := run(p[0], p[1])
		t.Logf("%s %.3f %s | %s | %s", r.Kind, r.Score, p[0], p[1], r.Note)
		if r.Entry == nil {
			t.Errorf("missed paraphrase: %q / %q (%.3f %s)", p[0], p[1], r.Score, r.Note)
		}
	}
}

func TestIsolationAndTTL(t *testing.T) {
	c, ctx := setup(t), context.Background()
	l := &Lookup{Team: "a", Partition: "p", Query: "hello there", Threshold: 0.9, TTL: time.Minute}
	c.Put(ctx, l, Entry{Response: "secret"})
	for _, other := range []Lookup{{Team: "b", Partition: "p"}, {Team: "a", Partition: "q"}} {
		other.Query, other.Threshold, other.TTL = l.Query, 0.9, time.Minute
		if r, _ := c.Get(ctx, &other); r.Entry != nil {
			t.Fatal("leaked across", other.Team, other.Partition)
		}
	}
	time.Sleep(5 * time.Millisecond)
	short := *l
	short.TTL = time.Millisecond
	if r, _ := c.Get(ctx, &short); r.Entry != nil {
		t.Fatal("expired entry served")
	}
	if n, _ := c.Flush(ctx, "a"); n == 0 {
		t.Fatal("flush")
	}
}
