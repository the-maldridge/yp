package client

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/the-maldridge/yp/internal/api"
	"github.com/the-maldridge/yp/internal/catalog"
	"github.com/the-maldridge/yp/internal/model"
)

func newServer(t *testing.T) (*catalog.Catalog, *httptest.Server) {
	t.Helper()
	cat := catalog.New()
	ts := httptest.NewServer((&api.API{Catalog: cat}).Handler())
	t.Cleanup(ts.Close)
	return cat, ts
}

func node(name string, gen uint64, h model.Health) model.Node {
	return model.Node{Name: name, DC: "dc1", Address: "10.0.0.1", Generation: gen,
		Services: []model.Service{{Name: "web", ID: "web", Port: 80, Health: h}}}
}

func recv(t *testing.T, ch <-chan *Response, within time.Duration) *Response {
	t.Helper()
	select {
	case r, ok := <-ch:
		if !ok {
			t.Fatal("watch closed")
		}
		return r
	case <-time.After(within):
		return nil
	}
}

func TestPushAndQuery(t *testing.T) {
	_, ts := newServer(t)
	c := New(nil, ts.URL)
	ctx := context.Background()
	if err := c.PutNode(ctx, ts.URL, node("a", 1, model.Passing)); err != nil {
		t.Fatal(err)
	}
	r, err := c.Services(ctx, ts.URL, Query{Service: "web"}, 0, true)
	if err != nil || r.Count != 1 || r.Instances[0].Node != "a" {
		t.Fatalf("query: %+v %v", r, err)
	}
	r, _ = c.Services(ctx, ts.URL, Query{Service: "web"}, 0, false)
	if r.Count != 1 || r.Instances != nil {
		t.Fatalf("undecoded query should still report the count: %+v", r)
	}
	if err := c.DeleteNode(ctx, ts.URL, "dc1", "a", 1); err != nil {
		t.Fatal(err)
	}
	if r, _ = c.Services(ctx, ts.URL, Query{Service: "web"}, 0, true); r.Count != 0 {
		t.Fatalf("after delete: %+v", r)
	}
	if err := c.PutNode(ctx, ts.URL, model.Node{Name: "bad"}); err == nil {
		t.Fatal("invalid node must be an error")
	}
}

func TestWatchDeliversChangesOnly(t *testing.T) {
	cat, ts := newServer(t)
	cat.Upsert(node("a", 1, model.Passing))
	c := New(nil, ts.URL)
	c.Wait = 150 * time.Millisecond // short, so we also exercise timeouts
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ch := c.Watch(ctx, Query{Service: "web"}, WatchOptions{Decode: true})

	if r := recv(t, ch, 3*time.Second); r == nil || r.Count != 1 {
		t.Fatalf("initial: %+v", r)
	}
	// Several long-poll timeouts pass with nothing delivered.
	if r := recv(t, ch, 600*time.Millisecond); r != nil {
		t.Fatalf("timeout must not deliver: %+v", r)
	}
	// An identical renewal is not a change.
	cat.Upsert(node("a", 2, model.Passing))
	if r := recv(t, ch, 300*time.Millisecond); r != nil {
		t.Fatalf("renewal must not deliver: %+v", r)
	}
	cat.Upsert(node("a", 3, model.Critical))
	if r := recv(t, ch, 3*time.Second); r == nil || r.Count != 0 {
		t.Fatalf("health change must deliver: %+v", r)
	}
	cancel()
	for range ch {
	}
}

func TestWatchFailsOverAndDiffsInsteadOfResuming(t *testing.T) {
	catA, tsA := newServer(t)
	catB, tsB := newServer(t)
	// Both servers know the node, but they number their results differently.
	catA.Upsert(node("a", 1, model.Passing))
	catA.Upsert(node("a", 2, model.Warning))
	catA.Upsert(node("a", 3, model.Passing))
	catB.Upsert(node("a", 1, model.Passing))

	c := New(nil, tsA.URL, tsB.URL)
	c.Wait = 5 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ch := c.Watch(ctx, Query{Service: "web"}, WatchOptions{Decode: true, MinBackoff: 10 * time.Millisecond})
	first := recv(t, ch, 3*time.Second)
	if first == nil || first.Server != tsA.URL {
		t.Fatalf("first: %+v", first)
	}

	tsA.Close()
	// The failover fetch has identical content, so nothing is delivered even
	// though server B's index differs from A's.
	if r := recv(t, ch, 800*time.Millisecond); r != nil {
		t.Fatalf("identical content after failover must not deliver: %+v", r)
	}
	// Changes on B now arrive.
	catB.Upsert(node("a", 2, model.Critical))
	r := recv(t, ch, 3*time.Second)
	if r == nil || r.Server != tsB.URL || r.Count != 0 {
		t.Fatalf("change after failover: %+v", r)
	}
	cancel()
	for range ch {
	}
}

func TestWatchSurvivesAllServersDown(t *testing.T) {
	cat, ts := newServer(t)
	cat.Upsert(node("a", 1, model.Passing))
	url := ts.URL
	ts.Close()
	c := New(nil, url)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ch := c.Watch(ctx, Query{Service: "web"}, WatchOptions{MinBackoff: 10 * time.Millisecond, MaxBackoff: 50 * time.Millisecond})
	if r := recv(t, ch, 300*time.Millisecond); r != nil {
		t.Fatalf("nothing to deliver while down: %+v", r)
	}
	cancel()
	for range ch {
	}
}
