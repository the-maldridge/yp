package catalog

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"

	"github.com/the-maldridge/yp/internal/model"
)

// follow applies a delta the plain way, as an independent check of it.
func follow(held []model.Instance, d Delta) []model.Instance {
	m := map[model.InstanceKey]model.Instance{}
	for _, in := range held {
		m[in.Key()] = in
	}
	for _, k := range d.Removed {
		delete(m, k)
	}
	for _, in := range d.Changed {
		m[in.Key()] = in
	}
	out := slices.AppendSeq([]model.Instance{}, maps.Values(m))
	model.SortInstances(out)
	return out
}

// Watchers that lag at random must end each poll with exactly the full result.
func TestDeltasFollowRandomHistory(t *testing.T) {
	const hosts, rounds = 40, 1500
	rnd := rand.New(rand.NewPCG(1, 2))
	c := New()
	queries := []Query{
		{Service: "web"}, {Service: "web", AnyHealth: true}, {Service: "db", Tag: "x"},
	}
	type watcher struct {
		q    Query
		held []model.Instance
		ver  uint64
	}
	var ws []*watcher
	for i := range 12 {
		ws = append(ws, &watcher{q: queries[i%len(queries)]})
	}
	deltas, joined, full := 0, 0, 0
	for gen := uint64(1); gen <= rounds; gen++ {
		host := fmt.Sprintf("h%02d", rnd.IntN(hosts))
		if rnd.IntN(5) == 0 {
			c.Delete("dc1", host, gen)
		} else {
			// Ids swap between services, and one service can run twice.
			var ss []model.Service
			for _, id := range []string{"1", "2", "3"} {
				if rnd.IntN(4) == 0 {
					continue
				}
				s := model.Service{Name: []string{"web", "db"}[rnd.IntN(2)], ID: id, Health: model.Health(rnd.IntN(3)), Port: rnd.IntN(3)}
				if rnd.IntN(2) == 0 {
					s.Tags = []string{"x"}
				}
				ss = append(ss, s)
			}
			if _, err := c.Upsert(node(host, "dc1", gen, ss...)); err != nil {
				t.Fatal(err)
			}
		}
		for i, w := range ws {
			if rnd.IntN(1+i) != 0 {
				continue // later watchers lag more
			}
			r := c.lookup(w.q)
			res := Result{Instances: r.res, Version: r.rev, steps: r.steps}
			if d, ok := res.Since(w.ver); ok {
				if !res.Knows(w.ver) {
					t.Fatal("Knows disagrees with Since")
				}
				w.held = follow(w.held, d)
				deltas++
				if at := res.stepFrom(w.ver); at >= 0 && at < len(res.steps)-1 {
					joined++
				}
			} else {
				w.held = res.Instances
				full++
			}
			w.ver = res.Version
			if !reflect.DeepEqual(w.held, res.Instances) {
				t.Fatalf("round %d: query %+v: the list built from deltas is wrong\n got %+v\nwant %+v", gen, w.q, w.held, res.Instances)
			}
		}
	}
	t.Logf("%d deltas, %d of them joined, %d full", deltas, joined, full)
	if joined < 100 || full <= len(ws) {
		t.Fatal("too few joined deltas or fallbacks to test them")
	}
}

func TestHistoryIsBounded(t *testing.T) {
	var steps []step
	for i := range uint64(200) {
		steps = addStep(steps, step{i, Delta{Removed: make([]model.InstanceKey, 1)}}, 1000)
	}
	if len(steps) != maxSteps || steps[0].from != 200-maxSteps || steps[maxSteps-1].from != 199 {
		t.Fatalf("kept %d steps from %d", len(steps), steps[0].from)
	}
	big := step{200, Delta{Removed: make([]model.InstanceKey, 990)}}
	if steps = addStep(steps, big, 1000); len(steps) != 11 {
		t.Fatalf("kept %d steps, want the big one and 10 more", len(steps))
	}
	if steps = addStep(steps, big, 100); len(steps) != 0 {
		t.Fatalf("kept %d steps though the newest is over the limit", len(steps))
	}
}
