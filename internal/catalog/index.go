package catalog

import (
	"sync"
	"time"

	"github.com/the-maldridge/yp/internal/model"
)

// serviceIndex maps a service name to the nodes that run it, and tracks a
// version and wake channel per service name. A change to a node bumps only
// the services it touches, so watchers of unrelated services are not woken.
type serviceIndex struct {
	nodes map[string]map[key]struct{}
	// ver only ever increases; entries are kept even when the service has no
	// instances left, so versions never move backwards.
	ver map[string]uint64
	// wakeMu guards wake, which is also touched by readers holding only the
	// catalog's read lock.
	wakeMu sync.Mutex
	wake   map[string]chan struct{}
}

func newServiceIndex() serviceIndex {
	return serviceIndex{
		nodes: map[string]map[key]struct{}{},
		ver:   map[string]uint64{},
		wake:  map[string]chan struct{}{},
	}
}

func serviceNames(n model.Node) map[string]struct{} {
	m := make(map[string]struct{}, len(n.Services))
	for i := range n.Services {
		m[n.Services[i].Name] = struct{}{}
	}
	return m
}

// replace moves node k from the old set of service names to the new one and
// bumps the version of every name in either set.
func (x *serviceIndex) replace(k key, old, next map[string]struct{}) {
	for name := range old {
		if _, still := next[name]; !still {
			delete(x.nodes[name], k)
			if len(x.nodes[name]) == 0 {
				delete(x.nodes, name)
			}
		}
	}
	for name := range next {
		if x.nodes[name] == nil {
			x.nodes[name] = map[key]struct{}{}
		}
		x.nodes[name][k] = struct{}{}
	}
	for name := range old {
		x.touch(name)
	}
	for name := range next {
		if _, dup := old[name]; !dup {
			x.touch(name)
		}
	}
}

func (x *serviceIndex) touch(name string) {
	x.ver[name]++
	x.wakeMu.Lock()
	defer x.wakeMu.Unlock()
	if ch, ok := x.wake[name]; ok {
		close(ch)
		delete(x.wake, name)
	}
}

// waitChan returns a channel closed at the next change of name.
func (x *serviceIndex) waitChan(name string) chan struct{} {
	x.wakeMu.Lock()
	defer x.wakeMu.Unlock()
	ch, ok := x.wake[name]
	if !ok {
		ch = make(chan struct{})
		x.wake[name] = ch
	}
	return ch
}

// maxCached bounds the result cache; it is wiped when exceeded. Agents use a
// handful of distinct queries, so this only protects against arbitrary
// public API queries.
const maxCached = 4096

type cached struct {
	ver uint64
	// rev changes only when the result actually differs from the previous
	// one, so a watcher can detect a change with one integer comparison. See
	// resultCache.nextRev.
	rev uint64
	res []model.Instance
	// steps lead from earlier revisions to this one.
	steps []step
}

// resultCache shares one computed result among all watchers of a query.
type resultCache struct {
	mu sync.Mutex
	m  map[Query]*cached
	// last is the newest revision given to any query.
	last uint64
}

// clockVersion is the version number for now. Microseconds leave room for a
// version per change and still fit exactly in a float64, as JSON readers need.
func clockVersion(now time.Time) uint64 { return uint64(now.UnixMicro()) }

// nextRev returns a revision never used before. Clients keep revisions for
// longer than the cache, or the server, lives; one that came to mean another
// result would leave them waiting on a result they do not have.
func (rc *resultCache) nextRev(now time.Time) uint64 {
	rc.last = max(rc.last+1, clockVersion(now))
	return rc.last
}

// get returns the cached result for q at version ver, computing it with
// compute if stale. Concurrent callers for the same stale query block on the
// mutex and then hit the cache, so the work is done once per change.
func (rc *resultCache) get(q Query, ver uint64, now time.Time, compute func() []model.Instance) *cached {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	cur := rc.m[q]
	if cur != nil && cur.ver == ver {
		return cur
	}
	res := compute()
	next := &cached{ver: ver, res: res}
	if cur == nil {
		next.rev = rc.nextRev(now)
	} else if d := diff(cur.res, res); d.size() == 0 {
		next.rev, next.steps = cur.rev, cur.steps
	} else {
		next.rev = rc.nextRev(now)
		// Past half the result, a delta saves too little to keep.
		next.steps = addStep(cur.steps, step{cur.rev, d}, len(res)/2)
	}
	if rc.m == nil || len(rc.m) >= maxCached {
		rc.m = map[Query]*cached{}
	}
	rc.m[q] = next
	return next
}
