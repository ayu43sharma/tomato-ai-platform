package limits

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func setup(t *testing.T) *Limiter {
	m := miniredis.RunT(t)
	return &Limiter{RDB: redis.NewClient(&redis.Options{Addr: m.Addr()})}
}
func p[T any](v T) *T { return &v }

func TestRPMSlidingWindow(t *testing.T) {
	l, ctx, now := setup(t), context.Background(), time.Now()
	r := Request{TeamID: "t", KeyID: "k", RPM: p(3), Now: now}
	for i := range 5 {
		r.ID = string(rune('a' + i))
		d, err := l.Admit(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		if want := map[bool]string{true: "ok", false: "rpm"}[i < 3]; d.Code != want {
			t.Fatalf("request %d: %s", i, d.Code)
		}
		if d.Code == "rpm" && (d.RetryAfter <= 0 || d.RetryAfter > time.Minute) {
			t.Fatalf("retry after %v", d.RetryAfter)
		}
	}
	r.ID, r.Now = "z", now.Add(61*time.Second)
	if d, _ := l.Admit(ctx, r); d.Code != "ok" {
		t.Fatalf("window should have moved: %s", d.Code)
	}
}

func TestBudget(t *testing.T) {
	l, ctx := setup(t), context.Background()
	r := Request{TeamID: "t", KeyID: "k", ID: "a", BudgetMicro: p(int64(100)), EstMicro: 40, EstTokens: 5, Now: time.Now()}
	if d, _ := l.Admit(ctx, r); d.Code != "ok" {
		t.Fatal(d.Code)
	}
	if err := l.Settle(ctx, r, 100, 7); err != nil {
		t.Fatal(err)
	}
	r.ID = "b"
	if d, _ := l.Admit(ctx, r); d.Code != "budget" || d.SpentMicro != 100 || d.SpentTokens != 7 {
		t.Fatalf("%+v", d)
	}
	r = Request{TeamID: "zero", KeyID: "k2", ID: "a", BudgetMicro: p(int64(0)), Now: time.Now()}
	if d, _ := l.Admit(ctx, r); d.Code != "budget" {
		t.Fatal("a zero budget must reject:", d.Code)
	}
	r = Request{TeamID: "tok", KeyID: "k3", ID: "a", TokenBudget: p(int64(10)), EstTokens: 10, Now: time.Now()}
	l.Admit(ctx, r)
	r.ID = "b"
	if d, _ := l.Admit(ctx, r); d.Code != "tokens" {
		t.Fatal(d.Code)
	}
}

// Parallel requests must see each other's reservations.
func TestConcurrentReservations(t *testing.T) {
	l, ctx := setup(t), context.Background()
	var mu sync.Mutex
	ok := 0
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d, err := l.Admit(ctx, Request{TeamID: "t", KeyID: "k", ID: time.Now().String()[:0] + string(rune(0x4e00+i)), BudgetMicro: p(int64(100)), EstMicro: 25, Now: time.Now()})
			if err == nil && d.Code == "ok" {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ok != 4 {
		t.Fatalf("admitted %d, want 4", ok)
	}
}

func TestHydrateFromLedger(t *testing.T) {
	l := setup(t)
	l.Hydrate = func(context.Context, string) (int64, int64, error) { return 500, 9, nil }
	d, err := l.Admit(context.Background(), Request{TeamID: "t", KeyID: "k", ID: "a", BudgetMicro: p(int64(400)), Now: time.Now()})
	if err != nil || d.Code != "budget" {
		t.Fatal(d, err)
	}
}
