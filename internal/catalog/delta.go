package catalog

import (
	"reflect"
	"slices"

	"github.com/the-maldridge/yp/internal/model"
)

// maxSteps bounds how many changes back a result can be compared. A watcher is
// woken by every change, so only one on a stalled connection falls this far
// behind, and it is sent the full result.
const maxSteps = 64

// Delta is the difference between two versions of a result.
type Delta struct {
	// Changed holds the instances that are new or altered, whole, in the
	// order of model.CompareInstances.
	Changed []model.Instance
	// Removed names instances that are not in the newer result. It may name
	// some that were not in the older one either, having come and gone.
	Removed []model.InstanceKey
}

func (d *Delta) size() int { return len(d.Changed) + len(d.Removed) }

// step is the delta between consecutive revisions of one result.
type step struct {
	from uint64
	Delta
}

// Result is one version of a query's answer. It is shared and must not be
// modified.
type Result struct {
	Instances []model.Instance
	// Version identifies the result; see Catalog.Block.
	Version uint64
	// steps lead from older versions to this one, oldest first.
	steps []step
}

// Knows reports whether Since(version) would succeed.
func (r *Result) Knows(version uint64) bool {
	return version == r.Version || r.stepFrom(version) >= 0
}

func (r *Result) stepFrom(version uint64) int {
	return slices.IndexFunc(r.steps, func(s step) bool { return s.from == version })
}

// Since returns what changed between an older version and this one. It reports
// false if that version is unknown or too old, when only the full result will do.
func (r *Result) Since(version uint64) (Delta, bool) {
	if version == r.Version {
		return Delta{}, true
	}
	i := r.stepFrom(version)
	if i < 0 {
		return Delta{}, false
	}
	if i == len(r.steps)-1 {
		return r.steps[i].Delta, true
	}
	// The last word on each instance wins; nil means it was removed.
	last := map[model.InstanceKey]*model.Instance{}
	for _, s := range r.steps[i:] {
		for _, k := range s.Removed {
			last[k] = nil
		}
		for j := range s.Changed {
			last[s.Changed[j].Key()] = &s.Changed[j]
		}
	}
	var d Delta
	for k, in := range last {
		if in == nil {
			d.Removed = append(d.Removed, k)
		} else {
			d.Changed = append(d.Changed, *in)
		}
	}
	model.SortInstances(d.Changed)
	slices.SortFunc(d.Removed, model.InstanceKey.Compare)
	return d, true
}

// diff compares two sorted results of the same query.
func diff(old, next []model.Instance) Delta {
	var d Delta
	for len(old) > 0 || len(next) > 0 {
		var c int
		switch {
		case len(old) == 0:
			c = 1
		case len(next) == 0:
			c = -1
		default:
			c = model.CompareInstances(&old[0], &next[0])
		}
		if c < 0 {
			d.Removed = append(d.Removed, old[0].Key())
		} else if c > 0 || !reflect.DeepEqual(&old[0], &next[0]) {
			d.Changed = append(d.Changed, next[0])
		}
		if c <= 0 {
			old = old[1:]
		}
		if c >= 0 {
			next = next[1:]
		}
	}
	return d
}

// addStep returns steps with one more, dropping the oldest beyond maxSteps or
// once they hold more entries than limit. The argument is shared with earlier
// results, so it is copied.
func addStep(steps []step, s step, limit int) []step {
	total, keep := s.size(), 0
	if total > limit {
		return nil
	}
	for keep < len(steps) && keep < maxSteps-1 {
		n := steps[len(steps)-1-keep].size()
		if total+n > limit {
			break
		}
		total += n
		keep++
	}
	out := make([]step, 0, keep+1)
	return append(append(out, steps[len(steps)-keep:]...), s)
}
