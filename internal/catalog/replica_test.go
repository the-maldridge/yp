package catalog

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/the-maldridge/yp/internal/model"
)

func rnode(dc, name string, gen uint64, port int) model.Node {
	return model.Node{Name: name, DC: dc, Generation: gen, Services: []model.Service{{Name: "web", ID: "web", Port: port}}}
}

func up(t *testing.T, c *Catalog, n model.Node) {
	t.Helper()
	if _, err := c.Upsert(n); err != nil {
		t.Fatal(err)
	}
}

func names(f Feed) (out []string) {
	for _, n := range f.Nodes {
		out = append(out, n.Name)
	}
	return out
}

func TestFeedSendsOwnChangesOnly(t *testing.T) {
	c, ctx := New(), t.Context()
	up(t, c, rnode("dc1", "a", 1, 1))
	up(t, c, rnode("dc1", "b", 1, 1))
	c.Copy("dc2", Feed{Full: true, Nodes: []model.Node{rnode("dc2", "x", 1, 1)}})
	f := c.Feed(ctx, 0)
	if !f.Full || !slices.Equal(names(f), []string{"a", "b"}) {
		t.Fatalf("%+v", f)
	}
	// Neither a renewal nor a copied node ends the wait.
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	up(t, c, rnode("dc1", "a", 2, 1))
	c.Copy("dc2", Feed{Nodes: []model.Node{rnode("dc2", "y", 1, 1)}})
	idle := c.Feed(short, f.Index)
	if idle.Full || len(idle.Nodes)+len(idle.Removed) != 0 || short.Err() == nil {
		t.Fatalf("%+v", idle)
	}
	go func() {
		time.Sleep(20 * time.Millisecond)
		c.Delete("dc1", "b", 9)
	}()
	if f = c.Feed(ctx, idle.Index); f.Full || !slices.Equal(f.Removed, []string{"b"}) || len(f.Nodes) != 0 {
		t.Fatalf("%+v", f)
	}
	// Once the deletion is forgotten, someone who may have missed it gets
	// everything, and someone who has seen it does not.
	c.Sweep(-time.Second)
	if old := c.Feed(ctx, idle.Index); !old.Full {
		t.Fatalf("missed a deletion: %+v", old)
	}
	up(t, c, rnode("dc1", "c", 1, 1))
	if next := c.Feed(ctx, f.Index); next.Full || !slices.Equal(names(next), []string{"c"}) {
		t.Fatalf("%+v", next)
	}
}

func TestCopyIsWhatTheSourceSays(t *testing.T) {
	c := New()
	up(t, c, rnode("dc1", "a", 1, 1))
	full := Feed{Full: true, Nodes: []model.Node{rnode("dc2", "x", 9, 1), rnode("dc2", "y", 9, 1)}}
	if n, _ := c.Copy("dc2", full); n != 2 {
		t.Fatal(n)
	}
	_, v := c.ServicesShared(Query{Service: "web"})
	before := c.Block(t.Context(), Query{Service: "web"}, 0).Version
	// The same from another server, which has seen other heartbeats.
	for i := range full.Nodes {
		full.Nodes[i].Generation = 5
	}
	if n, _ := c.Copy("dc2", full); n != 0 || c.Index() != v {
		t.Fatalf("%d changes", n)
	}
	if c.Block(t.Context(), Query{Service: "web"}, 0).Version != before {
		t.Fatal("watchers were woken")
	}
	// Gone, though that server never saw generation 9.
	c.Copy("dc2", Feed{Removed: []string{"x", "never-known"}})
	if _, ok := c.Node("dc2", "x"); ok {
		t.Fatal("a dead host was kept")
	}
	// And back with a lower generation.
	c.Copy("dc2", Feed{Nodes: []model.Node{rnode("dc2", "x", 1, 2)}})
	if n, ok := c.Node("dc2", "x"); !ok || n.Services[0].Port != 2 {
		t.Fatal(n, ok)
	}
	// Other datacenters are not its business.
	n, refused := c.Copy("dc2", Feed{Full: true, Nodes: []model.Node{rnode("dc1", "a", 99, 7), rnode("dc3", "z", 1, 1), {Name: "", DC: "dc2"}}})
	if n != 2 || len(refused) != 3 {
		t.Fatal(n, refused)
	}
	if a, ok := c.Node("dc1", "a"); !ok || a.Services[0].Port != 1 || len(c.DCs()) != 1 {
		t.Fatal(a, c.DCs())
	}
}

func TestCopiedNodesHaveNoLease(t *testing.T) {
	c := New()
	now := time.Now()
	c.now = func() time.Time { return now }
	up(t, c, rnode("dc1", "a", 1, 1))
	c.Copy("dc2", Feed{Full: true, Nodes: []model.Node{rnode("dc2", "x", 1, 1)}})
	now = now.Add(time.Hour)
	if e := c.ExpireLeases(time.Minute); !slices.Equal(e, []string{"dc1/a"}) {
		t.Fatal(e)
	}
}
