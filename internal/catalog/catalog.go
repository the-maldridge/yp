// Package catalog is the in-memory store of nodes and services.
//
// Each node record has exactly one writer (the agent on that host), versioned
// by the node's Generation. Deletions leave tombstones so that replication
// peers can observe them; Sweep removes tombstones after a TTL.
package catalog

import (
	"context"
	"reflect"
	"sync"
	"time"

	"svc/internal/model"
)

type key struct{ dc, node string }

type entry struct {
	node    model.Node
	deleted bool
	// seq is the catalog index at which this entry last changed.
	seq uint64
	// deletedAt is when the tombstone was created.
	deletedAt time.Time
	// lastSeen is when the owning agent last pushed, including renewals.
	lastSeen time.Time
}

// Catalog is safe for concurrent use.
type Catalog struct {
	mu      sync.RWMutex
	entries map[key]*entry
	index   uint64
	// changed is closed and replaced on every mutation.
	changed chan struct{}
	now     func() time.Time
}

// New returns an empty catalog.
func New() *Catalog {
	return &Catalog{
		entries: make(map[key]*entry),
		changed: make(chan struct{}),
		now:     time.Now,
	}
}

// Index returns the current catalog index; it increases on every change.
func (c *Catalog) Index() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.index
}

func (c *Catalog) bump() uint64 {
	c.index++
	close(c.changed)
	c.changed = make(chan struct{})
	return c.index
}

// Upsert stores n if its generation is newer than what is held. It reports
// whether the catalog changed. A stale or identical-generation push is a no-op.
// A newer generation with identical content is a lease renewal: it refreshes
// the node's last-seen time and generation but does not change the index, so
// heartbeats do not wake watchers.
func (c *Catalog) Upsert(n model.Node) (bool, error) {
	if err := n.Validate(); err != nil {
		return false, err
	}
	n = clone(n)
	k := key{n.DC, n.Name}

	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if e, ok := c.entries[k]; ok {
		if n.Generation <= e.node.Generation {
			return false, nil
		}
		if !e.deleted && sameContent(e.node, n) {
			e.node.Generation = n.Generation
			e.lastSeen = now
			return false, nil
		}
	}
	c.entries[k] = &entry{node: n, seq: c.bump(), lastSeen: now}
	return true, nil
}

// Delete tombstones a node if gen is at least the held generation. It reports
// whether the catalog changed.
func (c *Catalog) Delete(dc, node string, gen uint64) bool {
	k := key{dc, node}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[k]
	if ok && (e.deleted || gen < e.node.Generation) {
		return false
	}
	c.entries[k] = &entry{
		node:      model.Node{Name: node, DC: dc, Generation: gen},
		deleted:   true,
		seq:       c.bump(),
		deletedAt: c.now(),
	}
	return true
}

// Sweep removes tombstones older than ttl and returns how many were removed.
// Removal does not change the index.
func (c *Catalog) Sweep(ttl time.Duration) int {
	cutoff := c.now().Add(-ttl)
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for k, e := range c.entries {
		if e.deleted && e.deletedAt.Before(cutoff) {
			delete(c.entries, k)
			n++
		}
	}
	return n
}

// Query selects service instances. Zero values match everything.
type Query struct {
	DC      string
	Node    string
	Service string
	Tag     string
	// MaxHealth is the worst health accepted. The zero value (Passing)
	// therefore selects only passing instances; use AnyHealth to disable.
	MaxHealth model.Health
	AnyHealth bool
}

func (q Query) match(n *model.Node, s *model.Service) bool {
	if q.DC != "" && n.DC != q.DC {
		return false
	}
	if q.Node != "" && n.Name != q.Node {
		return false
	}
	if q.Service != "" && s.Name != q.Service {
		return false
	}
	if q.Tag != "" && !s.HasTag(q.Tag) {
		return false
	}
	if !q.AnyHealth && s.Health > q.MaxHealth {
		return false
	}
	return true
}

// Services returns the instances matching q, sorted, and the index the result
// reflects.
func (c *Catalog) Services(q Query) ([]model.Instance, uint64) {
	out, idx, _ := c.query(q)
	return out, idx
}

func (c *Catalog) query(q Query) ([]model.Instance, uint64, <-chan struct{}) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var out []model.Instance
	for _, e := range c.entries {
		if e.deleted {
			continue
		}
		n := &e.node
		if (q.DC != "" && n.DC != q.DC) || (q.Node != "" && n.Name != q.Node) {
			continue
		}
		for i := range n.Services {
			s := &n.Services[i]
			if q.match(n, s) {
				out = append(out, model.Instance{
					Node: n.Name, DC: n.DC, Address: addr(n, s), Service: cloneService(*s),
				})
			}
		}
	}
	model.SortInstances(out)
	return out, c.index, c.changed
}

func addr(n *model.Node, s *model.Service) string {
	if s.Address != "" {
		return s.Address
	}
	return n.Address
}

// Nodes returns copies of all live nodes in dc ("" for all), sorted by DC then name.
func (c *Catalog) Nodes(dc string) []model.Node {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var out []model.Node
	for _, e := range c.entries {
		if e.deleted || (dc != "" && e.node.DC != dc) {
			continue
		}
		out = append(out, clone(e.node))
	}
	sortNodes(out)
	return out
}

// Node returns a copy of one live node.
func (c *Catalog) Node(dc, name string) (model.Node, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	e, ok := c.entries[key{dc, name}]
	if !ok || e.deleted {
		return model.Node{}, false
	}
	return clone(e.node), true
}

// DCs returns the sorted names of all datacenters holding live nodes.
func (c *Catalog) DCs() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	set := map[string]bool{}
	for k, e := range c.entries {
		if !e.deleted {
			set[k.dc] = true
		}
	}
	return sortedKeys(set)
}

// Wait blocks until the catalog index exceeds after, or ctx is done, and
// returns the current index. It supports blocking queries.
func (c *Catalog) Wait(ctx context.Context, after uint64) uint64 {
	for {
		c.mu.RLock()
		idx, ch := c.index, c.changed
		c.mu.RUnlock()
		if idx > after {
			return idx
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return idx
		}
	}
}

// Watch delivers the current result of q, then a new result whenever it
// changes. Intermediate states may be skipped; the latest is always delivered.
// The channel is closed when ctx is done.
func (c *Catalog) Watch(ctx context.Context, q Query) <-chan []model.Instance {
	out := make(chan []model.Instance, 1)
	go func() {
		defer close(out)
		var last []model.Instance
		first := true
		for {
			res, _, ch := c.query(q)
			if first || !reflect.DeepEqual(res, last) {
				select {
				case out <- res:
				case <-ctx.Done():
					return
				}
				last, first = res, false
			}
			select {
			case <-ch:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}
