package catalog

import (
	"reflect"
	"sync"

	"svc/internal/model"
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
	// rev increases only when the result actually differs from the previous
	// one, so a watcher can detect a change with one integer comparison.
	rev uint64
	res []model.Instance
}

// resultCache shares one computed result among all watchers of a query.
type resultCache struct {
	mu sync.Mutex
	m  map[Query]*cached
}

// get returns the cached result for q at version ver, computing it with
// compute if stale. Concurrent callers for the same stale query block on the
// mutex and then hit the cache, so the work is done once per change.
func (rc *resultCache) get(q Query, ver uint64, compute func() []model.Instance) *cached {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	cur := rc.m[q]
	if cur != nil && cur.ver == ver {
		return cur
	}
	res := compute()
	next := &cached{ver: ver, res: res, rev: 1}
	if cur != nil {
		next.rev = cur.rev
		if !reflect.DeepEqual(cur.res, res) {
			next.rev++
		}
	}
	if rc.m == nil || len(rc.m) >= maxCached {
		rc.m = map[Query]*cached{}
	}
	rc.m[q] = next
	return next
}
