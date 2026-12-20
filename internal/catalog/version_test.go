package catalog

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/the-maldridge/yp/internal/model"
)

// mustChange fails unless a watcher holding version after is answered at once.
func mustChange(t *testing.T, c *Catalog, q Query, after uint64, want int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	r := c.Block(ctx, q, after)
	if r.Version == after {
		t.Fatalf("version %d was used again for a different result", after)
	}
	if len(r.Instances) != want {
		t.Fatalf("got %d instances, want %d", len(r.Instances), want)
	}
}

// A watcher that keeps its version across a wipe of the result cache must
// still be told of a change.
func TestVersionsSurviveACacheWipe(t *testing.T) {
	c := New()
	// A clock that stands still must not make versions repeat.
	now := time.Now()
	c.now = func() time.Time { return now }
	q := Query{Service: "web"}
	c.Upsert(node("a", "dc1", 1, svc("web", model.Passing)))
	held := c.Block(context.Background(), q, 0).Version

	for i := range maxCached {
		c.ServicesShared(Query{Service: fmt.Sprint("other", i)})
	}
	if c.cache.m[q] != nil {
		t.Fatal("the cache was not wiped, so this tests nothing")
	}
	c.Upsert(node("b", "dc1", 1, svc("web", model.Passing)))
	mustChange(t, c, q, held, 2)
}

// A version from before a restart must not match a different result after it,
// whether or not the query names a service.
func TestVersionsDifferAcrossARestart(t *testing.T) {
	for _, q := range []Query{{Service: "web"}, {}} {
		c := New()
		c.Upsert(node("a", "dc1", 1, svc("web", model.Passing)))
		held := c.Block(context.Background(), q, 0).Version

		time.Sleep(time.Millisecond)
		c = New()
		c.Upsert(node("b", "dc1", 1, svc("web", model.Passing), svc("db", model.Passing)))
		want := 1
		if q.Service == "" {
			want = 2
		}
		mustChange(t, c, q, held, want)
	}
}

// Version 0 means "holding nothing", so even an empty catalog must answer it.
func TestEmptyCatalogAnswersAtOnce(t *testing.T) {
	for _, q := range []Query{{Service: "web"}, {}} {
		mustChange(t, New(), q, 0, 0)
	}
}

// A lone change is answered at once, and a burst in a few answers.
func TestBurstsAreCombined(t *testing.T) {
	c := New()
	c.Spacing = 200 * time.Millisecond
	q := Query{Service: "web"}
	c.Upsert(node("first", "dc1", 1, svc("web", model.Passing)))
	ver := c.Block(t.Context(), q, 0).Version
	time.Sleep(c.Spacing)

	start := time.Now()
	go func() {
		for i := range 100 {
			c.Upsert(node(fmt.Sprint("h", i), "dc1", 1, svc("web", model.Passing)))
			time.Sleep(time.Millisecond)
		}
	}()
	answers := 0
	for n := 0; n < 101; answers++ {
		r := c.Block(t.Context(), q, ver)
		if answers == 0 && time.Since(start) > c.Spacing/2 {
			t.Fatalf("the first change took %v", time.Since(start))
		}
		n, ver = len(r.Instances), r.Version
	}
	if answers > 4 {
		t.Fatalf("100 changes in %v took %d answers", time.Since(start), answers)
	}
}

// JSON readers such as browsers hold numbers as float64.
func TestVersionsFitInAFloat64(t *testing.T) {
	c := New()
	c.Upsert(node("a", "dc1", 1, svc("web", model.Passing)))
	for _, q := range []Query{{Service: "web"}, {}} {
		if v := c.Block(context.Background(), q, 0).Version; v >= 1<<53 {
			t.Fatalf("version %d does not fit", v)
		}
	}
}
