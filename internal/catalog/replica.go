package catalog

import (
	"context"

	"github.com/the-maldridge/yp/internal/model"
)

// Feed is what another datacenter needs to bring its copy of this server's own
// nodes up to Index.
type Feed struct {
	Index uint64
	// Full means that Nodes is everything, and that nodes not in it are gone.
	Full bool
	// Nodes holds the nodes that are new or altered, whole.
	Nodes []model.Node
	// Removed names nodes that are gone. It may name some never sent.
	Removed []string
}

// Feed returns the changes to this server's own nodes since an index that an
// earlier Feed of this catalog gave, waiting for one until ctx is done. With
// since 0, or one from before the deletions still remembered, it returns
// everything at once. Nodes copied from other datacenters are left out.
func (c *Catalog) Feed(ctx context.Context, since uint64) Feed {
	for {
		c.mu.RLock()
		full := since == 0 || since < c.forgot
		if full || c.ownChange > since {
			defer c.mu.RUnlock()
			f := Feed{Index: c.index, Full: full}
			for k, e := range c.entries {
				switch {
				case e.copied || (!full && e.seq <= since):
				case !e.deleted:
					f.Nodes = append(f.Nodes, clone(e.node))
				case !full:
					f.Removed = append(f.Removed, k.node)
				}
			}
			sortNodes(f.Nodes)
			return f
		}
		index, changed := c.index, c.changed
		c.mu.RUnlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return Feed{Index: index}
		}
	}
}

// Copy applies a Feed from another datacenter's server to the copy of that
// datacenter's nodes, and returns how many of them really changed. The copy
// becomes what the feed says even where that is older, because the feed may be
// from another server than the last one, and a node that it says is gone must
// go. Copied nodes have no lease here: their own datacenter ends it.
//
// Invalid nodes, and those of another datacenter, are left out and returned.
func (c *Catalog) Copy(dc string, f Feed) (changed int, refused []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	set := func(k key, n *model.Node) {
		e := c.entries[k]
		if e != nil && !e.copied {
			return // registered here, so not theirs to say
		}
		var old, next map[string]struct{}
		if e != nil {
			if n != nil && sameContent(e.node, *n) {
				e.node.Generation = n.Generation
				return
			}
			old = serviceNames(e.node)
		} else if n == nil {
			return
		}
		changed++
		c.index++
		if n == nil {
			// Copies are not passed on, so nobody needs a tombstone.
			delete(c.entries, k)
		} else {
			next = serviceNames(*n)
			c.entries[k] = &entry{node: *n, copied: true, seq: c.index, lastSeen: now}
		}
		c.svcs.replace(k, old, next)
	}
	named := make(map[string]bool, len(f.Nodes))
	for i := range f.Nodes {
		n := clone(f.Nodes[i])
		if n.DC != dc || n.Validate() != nil {
			refused = append(refused, n.DC+"/"+n.Name)
			continue
		}
		named[n.Name] = true
		set(key{dc, n.Name}, &n)
	}
	for _, name := range f.Removed {
		set(key{dc, name}, nil)
	}
	if f.Full {
		for k := range c.entries {
			if k.dc == dc && !named[k.node] {
				set(k, nil)
			}
		}
	}
	if changed > 0 {
		c.wakeAll()
	}
	return changed, refused
}
