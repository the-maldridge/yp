package catalog

import (
	"context"
	"testing"
	"time"

	"github.com/the-maldridge/yp/internal/model"
)

func node(name, dc string, gen uint64, svcs ...model.Service) model.Node {
	return model.Node{Name: name, DC: dc, Address: "10.0.0." + name, Generation: gen, Services: svcs}
}

func svc(name string, h model.Health) model.Service {
	return model.Service{Name: name, ID: name, Port: 80, Health: h}
}

func TestUpsertGenerationOrdering(t *testing.T) {
	c := New()
	if ch, err := c.Upsert(node("a", "dc1", 5, svc("web", model.Passing))); err != nil || !ch {
		t.Fatalf("first upsert: changed=%v err=%v", ch, err)
	}
	if ch, _ := c.Upsert(node("a", "dc1", 4, svc("db", model.Passing))); ch {
		t.Fatal("stale generation must not change the catalog")
	}
	if ch, _ := c.Upsert(node("a", "dc1", 5, svc("db", model.Passing))); ch {
		t.Fatal("equal generation must be a no-op")
	}
	if ch, _ := c.Upsert(node("a", "dc1", 6, svc("db", model.Passing))); !ch {
		t.Fatal("newer generation must apply")
	}
	got, _ := c.Services(Query{})
	if len(got) != 1 || got[0].Service.Name != "db" {
		t.Fatalf("unexpected result: %+v", got)
	}
}

func TestUpsertValidation(t *testing.T) {
	c := New()
	if _, err := c.Upsert(model.Node{Name: "a"}); err == nil {
		t.Fatal("expected error for node without dc")
	}
	n := node("a", "dc1", 1, svc("web", model.Passing), svc("web", model.Passing))
	if _, err := c.Upsert(n); err == nil {
		t.Fatal("expected error for duplicate service id")
	}
}

func TestHealthFilter(t *testing.T) {
	c := New()
	c.Upsert(node("a", "dc1", 1, svc("web", model.Passing)))
	c.Upsert(node("b", "dc1", 1, svc("web", model.Critical)))
	c.Upsert(node("c", "dc1", 1, svc("web", model.Warning)))

	if got, _ := c.Services(Query{Service: "web"}); len(got) != 1 || got[0].Node != "a" {
		t.Fatalf("default should be passing only: %+v", got)
	}
	if got, _ := c.Services(Query{Service: "web", MaxHealth: model.Warning}); len(got) != 2 {
		t.Fatalf("warning filter: %+v", got)
	}
	if got, _ := c.Services(Query{Service: "web", AnyHealth: true}); len(got) != 3 {
		t.Fatalf("any health: %+v", got)
	}
}

func TestDeleteTombstoneAndSweep(t *testing.T) {
	c := New()
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }

	c.Upsert(node("a", "dc1", 3, svc("web", model.Passing)))
	if c.Delete("dc1", "a", 2) {
		t.Fatal("delete with older generation must be rejected")
	}
	if !c.Delete("dc1", "a", 3) {
		t.Fatal("delete should apply")
	}
	if got, _ := c.Services(Query{AnyHealth: true}); len(got) != 0 {
		t.Fatalf("deleted node still visible: %+v", got)
	}
	// A stale re-push must not resurrect the node.
	if ch, _ := c.Upsert(node("a", "dc1", 3, svc("web", model.Passing))); ch {
		t.Fatal("tombstone must block same-generation resurrection")
	}
	if ch, _ := c.Upsert(node("a", "dc1", 4, svc("web", model.Passing))); !ch {
		t.Fatal("newer generation must resurrect")
	}

	c.Delete("dc1", "a", 4)
	now = now.Add(time.Hour)
	if n := c.Sweep(time.Minute); n != 1 {
		t.Fatalf("swept %d, want 1", n)
	}
}

func TestIsolation(t *testing.T) {
	c := New()
	s := svc("web", model.Passing)
	s.Tags = []string{"a"}
	c.Upsert(node("a", "dc1", 1, s))
	s.Tags[0] = "mutated"
	got, _ := c.Services(Query{})
	if got[0].Service.Tags[0] != "a" {
		t.Fatal("catalog must copy input")
	}
	got[0].Service.Tags[0] = "mutated"
	again, _ := c.Services(Query{})
	if again[0].Service.Tags[0] != "a" {
		t.Fatal("catalog must copy output")
	}
}

func TestWatch(t *testing.T) {
	c := New()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ch := c.Watch(ctx, Query{Service: "web"})

	recv := func() []model.Instance {
		select {
		case r, ok := <-ch:
			if !ok {
				t.Fatal("watch closed")
			}
			return r
		case <-ctx.Done():
			t.Fatal("timed out waiting for watch event")
		}
		return nil
	}

	if r := recv(); len(r) != 0 {
		t.Fatalf("initial result should be empty: %+v", r)
	}
	c.Upsert(node("a", "dc1", 1, svc("web", model.Passing)))
	if r := recv(); len(r) != 1 {
		t.Fatalf("expected one instance: %+v", r)
	}
	// An unrelated change must not produce an event; a health change must.
	c.Upsert(node("z", "dc1", 1, svc("other", model.Passing)))
	c.Upsert(node("a", "dc1", 2, svc("web", model.Critical)))
	if r := recv(); len(r) != 0 {
		t.Fatalf("critical instance should drop out: %+v", r)
	}
	cancel()
	for range ch {
	}
}

func TestWait(t *testing.T) {
	c := New()
	done := make(chan uint64, 1)
	before := c.Index()
	go func() { done <- c.Wait(context.Background(), before) }()
	time.Sleep(20 * time.Millisecond)
	c.Upsert(node("a", "dc1", 1))
	select {
	case idx := <-done:
		if idx != before+1 {
			t.Fatalf("index went from %d to %d", before, idx)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Wait did not return")
	}
}

func TestRenewalDoesNotBumpIndex(t *testing.T) {
	c := New()
	c.Upsert(node("a", "dc1", 1, svc("web", model.Passing)))
	idx := c.Index()
	if ch, _ := c.Upsert(node("a", "dc1", 2, svc("web", model.Passing))); ch {
		t.Fatal("identical content must not report a change")
	}
	if c.Index() != idx {
		t.Fatal("renewal bumped the index")
	}
	// The renewal must still advance the generation, so older pushes lose.
	if ch, _ := c.Upsert(node("a", "dc1", 2, svc("web", model.Critical))); ch {
		t.Fatal("generation 2 was already seen")
	}
	if ch, _ := c.Upsert(node("a", "dc1", 3, svc("web", model.Critical))); !ch {
		t.Fatal("changed content must apply")
	}
}

func TestExpireLeases(t *testing.T) {
	c := New()
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }

	short := node("short", "dc1", 1, svc("web", model.Passing))
	short.LeaseMS = 1000
	c.Upsert(short)
	c.Upsert(node("dflt", "dc1", 1, svc("web", model.Passing)))

	now = now.Add(900 * time.Millisecond)
	if got := c.ExpireLeases(10 * time.Second); len(got) != 0 {
		t.Fatalf("nothing should expire yet: %v", got)
	}
	now = now.Add(200 * time.Millisecond)
	got := c.ExpireLeases(10 * time.Second)
	if len(got) != 1 || got[0] != "dc1/short" {
		t.Fatalf("expired: %v", got)
	}
	if r, _ := c.Services(Query{Service: "web"}); len(r) != 1 || r[0].Node != "dflt" {
		t.Fatalf("remaining: %+v", r)
	}

	// A renewal keeps a node alive past its original deadline.
	now = now.Add(9 * time.Second)
	c.Upsert(node("dflt", "dc1", 2, svc("web", model.Passing)))
	now = now.Add(9 * time.Second)
	if got := c.ExpireLeases(10 * time.Second); len(got) != 0 {
		t.Fatalf("renewed node expired: %v", got)
	}

	// An expired node returns with its next push.
	if ch, _ := c.Upsert(node("short", "dc1", 2, svc("web", model.Passing))); !ch {
		t.Fatal("expired node must come back on a newer generation")
	}
}

func TestShorterLeaseAppliesButWakesNobody(t *testing.T) {
	c := New()
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }
	n := node("a", "dc1", 1, svc("web", model.Passing))
	n.LeaseMS = 60000
	c.Upsert(n)
	index := c.Index()
	n.Generation, n.LeaseMS = 2, 5000
	if ch, _ := c.Upsert(n); ch || c.Index() != index {
		t.Fatal("a new lease counts as a change")
	}
	now = now.Add(6 * time.Second)
	if got := c.ExpireLeases(time.Hour); len(got) != 1 {
		t.Fatalf("the new lease was not used: %v", got)
	}
}
