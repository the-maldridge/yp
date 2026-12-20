// Package catalog is the in-memory store of nodes and services.
//
// Each node record has exactly one writer (the agent on that host), versioned
// by the node's Generation. Deletions leave tombstones so that replication
// peers can observe them; Sweep removes tombstones after a TTL.
package catalog

import (
	"context"
	"reflect"
	"sort"
	"sync"
	"time"

	"github.com/the-maldridge/yp/internal/model"
)

type key struct{ dc, node string }

type entry struct {
	node    model.Node
	deleted bool
	// copied marks a node of another datacenter; see Copy.
	copied bool
	// seq is the catalog index at which this entry last changed.
	seq uint64
	// deletedAt is when the tombstone was created.
	deletedAt time.Time
	// lastSeen is when the owning agent last pushed, including renewals.
	lastSeen time.Time
}

// spacing is the default for Catalog.Spacing.
const spacing = time.Second

// Catalog is safe for concurrent use.
type Catalog struct {
	// Spacing is the least time between the versions of a service's result
	// that Block gives one caller, so that a burst of changes is sent in a few
	// answers and not one each. A change after a quiet spell is not delayed.
	// With 8000 watchers, 240 changes at once otherwise kept three servers
	// busy for 30s and starved heartbeats. Set it before use.
	Spacing time.Duration

	mu      sync.RWMutex
	entries map[key]*entry
	// index starts from the clock, so that a restarted server does not reuse
	// the numbers its clients still hold, and then counts changes.
	index uint64
	// ownChange is the index of the last change to a node that is not copied,
	// and forgot that of the last such deletion that Sweep removed.
	ownChange, forgot uint64
	// changed is closed and replaced on every mutation.
	changed chan struct{}
	svcs    serviceIndex
	cache   resultCache
	now     func() time.Time
}

// New returns an empty catalog.
func New() *Catalog {
	return &Catalog{
		Spacing: spacing,
		entries: make(map[key]*entry),
		changed: make(chan struct{}),
		index:   clockVersion(time.Now()),
		svcs:    newServiceIndex(),
		now:     time.Now,
	}
}

// Index returns the current catalog index; it increases on every change.
func (c *Catalog) Index() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.index
}

// bump records a change to one of this server's own nodes.
func (c *Catalog) bump() uint64 {
	c.index++
	c.ownChange = c.index
	c.wakeAll()
	return c.index
}

func (c *Catalog) wakeAll() {
	close(c.changed)
	c.changed = make(chan struct{})
}

// Upsert stores n if its generation is newer than what is held. It reports
// whether the catalog changed. A stale or identical-generation push is a no-op.
// A newer generation with identical content is a lease renewal: it refreshes
// the node's last-seen time, generation and lease but does not change the index, so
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
	var old map[string]struct{}
	if e, ok := c.entries[k]; ok {
		if n.Generation <= e.node.Generation {
			return false, nil
		}
		if !e.deleted {
			if sameContent(e.node, n) {
				e.node.Generation, e.node.LeaseMS = n.Generation, n.LeaseMS
				e.lastSeen = now
				return false, nil
			}
			old = serviceNames(e.node)
		}
	}
	c.svcs.replace(k, old, serviceNames(n))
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
	if ok {
		c.svcs.replace(k, serviceNames(e.node), nil)
	}
	c.entries[k] = &entry{
		node:      model.Node{Name: node, DC: dc, Generation: gen},
		deleted:   true,
		seq:       c.bump(),
		deletedAt: c.now(),
	}
	return true
}

// ExpireLeases tombstones every live node, other than copied ones, whose agent
// has not pushed within its lease (the node's own LeaseMS, or defaultTTL when unset) and returns the
// names of the expired nodes. The tombstone keeps the node's generation, so
// the agent's next push, which is newer, brings the node back.
func (c *Catalog) ExpireLeases(defaultTTL time.Duration) []string {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	var expired []string
	for k, e := range c.entries {
		if e.deleted || e.copied {
			continue
		}
		ttl := defaultTTL
		if e.node.LeaseMS > 0 {
			ttl = time.Duration(e.node.LeaseMS) * time.Millisecond
		}
		if now.Sub(e.lastSeen) <= ttl {
			continue
		}
		c.svcs.replace(k, serviceNames(e.node), nil)
		c.entries[k] = &entry{
			node:      model.Node{Name: k.node, DC: k.dc, Generation: e.node.Generation},
			deleted:   true,
			seq:       c.bump(),
			deletedAt: now,
		}
		expired = append(expired, k.dc+"/"+k.node)
	}
	sort.Strings(expired)
	return expired
}

// Stats summarizes the catalog for metrics.
type Stats struct {
	Index    uint64
	Nodes    int
	Services int
	// DCs is the number of live nodes in each datacenter that has any.
	DCs map[string]int
}

// Stats returns current counts of live records.
func (c *Catalog) Stats() Stats {
	c.mu.RLock()
	defer c.mu.RUnlock()
	st := Stats{Index: c.index, DCs: map[string]int{}}
	for k, e := range c.entries {
		if e.deleted {
			continue
		}
		st.Nodes++
		st.Services += len(e.node.Services)
		st.DCs[k.dc]++
	}
	return st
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
			c.forgot = max(c.forgot, e.seq)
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

// Services returns copies of the instances matching q, sorted, and the index
// the result reflects. The copies may be modified by the caller; use
// ServicesShared on hot paths.
func (c *Catalog) Services(q Query) ([]model.Instance, uint64) {
	res, idx := c.ServicesShared(q)
	out := make([]model.Instance, len(res))
	for i := range res {
		out[i] = res[i]
		out[i].Service = cloneService(res[i].Service)
	}
	return out, idx
}

// ServicesShared is Services without the copy. The slice is shared with other
// callers and with the catalog's cache, and must be treated as read-only.
func (c *Catalog) ServicesShared(q Query) ([]model.Instance, uint64) {
	r := c.lookup(q)
	return r.res, r.idx
}

type lookupResult struct {
	res []model.Instance
	idx uint64
	// rev identifies the result for cached queries; 0 means uncached.
	rev   uint64
	steps []step
	wake  <-chan struct{}
}

func (c *Catalog) lookup(q Query) lookupResult {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if q.Service == "" {
		return lookupResult{res: c.scan(q, nil), idx: c.index, wake: c.changed}
	}
	ver := c.svcs.ver[q.Service]
	ch := c.svcs.waitChan(q.Service)
	cr := c.cache.get(q, ver, c.now(), func() []model.Instance {
		return c.scan(q, c.svcs.nodes[q.Service])
	})
	return lookupResult{res: cr.res, idx: c.index, rev: cr.rev, steps: cr.steps, wake: ch}
}

// scan collects matching instances, from the given nodes or from everything.
// The returned instances share tag and label storage with the catalog, whose
// stored nodes are never modified in place.
func (c *Catalog) scan(q Query, only map[key]struct{}) []model.Instance {
	out := []model.Instance{}
	visit := func(e *entry) {
		if e == nil || e.deleted {
			return
		}
		n := &e.node
		if (q.DC != "" && n.DC != q.DC) || (q.Node != "" && n.Name != q.Node) {
			return
		}
		for i := range n.Services {
			s := &n.Services[i]
			if q.match(n, s) {
				out = append(out, model.Instance{Node: n.Name, DC: n.DC, Address: addr(n, s), Service: *s})
			}
		}
	}
	if only != nil {
		for k := range only {
			visit(c.entries[k])
		}
	} else {
		for _, e := range c.entries {
			visit(e)
		}
	}
	model.SortInstances(out)
	return out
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

// Block implements a blocking query. It returns the current result of q as
// soon as its version differs from after, or when ctx is done
// (returning the current result unchanged). A caller with no prior version
// passes after=0 and returns immediately, since no version is 0.
//
// The version is the result revision for service queries, which moves only
// when that service's result really changes, and the catalog index
// otherwise. A version is not used again for a different result, even after a
// restart (unless the clock was set back). Versions are per server, so callers
// must compare for inequality and never for order.
func (c *Catalog) Block(ctx context.Context, q Query, after uint64) Result {
	if q.Service != "" {
		c.space(ctx, after)
	}
	for {
		r := c.lookup(q)
		out := Result{Instances: r.res, Version: r.rev, steps: r.steps}
		if r.rev == 0 {
			out.Version = r.idx
		}
		if out.Version != after {
			return out
		}
		select {
		case <-r.wake:
		case <-ctx.Done():
			return out
		}
	}
}

// space waits until Spacing after the given version was made, which is what a
// result's version says.
func (c *Catalog) space(ctx context.Context, version uint64) {
	d := time.UnixMicro(int64(version)).Add(c.Spacing).Sub(c.now())
	if d <= 0 {
		return
	}
	// The version is the caller's word, so do not let it ask for longer.
	t := time.NewTimer(min(d, c.Spacing))
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

// Watch delivers the current result of q, then a new result whenever it
// changes. Intermediate states may be skipped; the latest is always delivered.
// Results are shared between watchers and must not be modified. The channel is
// closed when ctx is done.
//
// Watchers of a service are woken only by changes to that service, and the
// result is computed once per change for all of them.
func (c *Catalog) Watch(ctx context.Context, q Query) <-chan []model.Instance {
	out := make(chan []model.Instance, 1)
	go func() {
		defer close(out)
		var last []model.Instance
		var lastRev uint64
		first := true
		for {
			r := c.lookup(q)
			if first || (r.rev != 0 && r.rev != lastRev) || (r.rev == 0 && !reflect.DeepEqual(r.res, last)) {
				select {
				case out <- r.res:
				case <-ctx.Done():
					return
				}
				last, lastRev, first = r.res, r.rev, false
			}
			select {
			case <-r.wake:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}
