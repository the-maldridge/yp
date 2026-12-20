package catalog

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/the-maldridge/yp/internal/model"
)

func TestWatchIgnoresUnrelatedServices(t *testing.T) {
	c := New()
	c.Upsert(node("a", "dc1", 1, svc("web", model.Passing)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := c.Watch(ctx, Query{Service: "web"})
	<-ch

	c.Upsert(node("b", "dc1", 1, svc("other", model.Passing)))
	c.Upsert(node("b", "dc1", 2, svc("other", model.Critical)))
	select {
	case r := <-ch:
		t.Fatalf("unrelated change delivered: %+v", r)
	case <-time.After(100 * time.Millisecond):
	}

	// A change to a service the watcher filters out (critical instance
	// changing detail) re-evaluates the query but must not deliver.
	c.Upsert(node("a", "dc1", 2, svc("web", model.Passing), svc("other", model.Passing)))
	select {
	case r := <-ch:
		t.Fatalf("identical result delivered: %+v", r)
	case <-time.After(100 * time.Millisecond):
	}

	c.Upsert(node("a", "dc1", 3, svc("web", model.Critical), svc("other", model.Passing)))
	select {
	case r := <-ch:
		if len(r) != 0 {
			t.Fatalf("critical web should drop out: %+v", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("related change not delivered")
	}
}

func TestServiceIndexFollowsMoves(t *testing.T) {
	c := New()
	c.Upsert(node("a", "dc1", 1, svc("web", model.Passing)))
	c.Upsert(node("a", "dc1", 2, svc("db", model.Passing)))
	if got, _ := c.Services(Query{Service: "web"}); len(got) != 0 {
		t.Fatalf("web should be gone: %+v", got)
	}
	if got, _ := c.Services(Query{Service: "db"}); len(got) != 1 {
		t.Fatalf("db should be present: %+v", got)
	}
	c.Delete("dc1", "a", 2)
	if got, _ := c.Services(Query{Service: "db"}); len(got) != 0 {
		t.Fatalf("db should be gone after delete: %+v", got)
	}
}

// TestFanout measures the time for every watcher of a service to observe one
// instance going critical. Scale with YP_FANOUT_N (default 2000).
func TestFanout(t *testing.T) {
	n := 2000
	if s := os.Getenv("YP_FANOUT_N"); s != "" {
		n, _ = strconv.Atoi(s)
	}
	c := New()
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("h%05d", i)
		c.Upsert(node(name, "dc1", 1,
			svc("web", model.Passing), svc("a", model.Passing), svc("b", model.Passing),
			svc("c", model.Passing), svc("d", model.Passing)))
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	var ready, got sync.WaitGroup
	ready.Add(n)
	got.Add(n)
	for i := 0; i < n; i++ {
		ch := c.Watch(ctx, Query{Service: "web"})
		go func() {
			<-ch
			ready.Done()
			if r := <-ch; len(r) == n-1 {
				got.Done()
			}
		}()
	}
	ready.Wait()

	start := time.Now()
	c.Upsert(node("h00000", "dc1", 2,
		svc("web", model.Critical), svc("a", model.Passing), svc("b", model.Passing),
		svc("c", model.Passing), svc("d", model.Passing)))
	got.Wait()
	d := time.Since(start)
	t.Logf("%d watchers over %d instances converged in %v", n, n, d)
	if d > 10*time.Second {
		t.Fatalf("fan-out too slow: %v", d)
	}
}
