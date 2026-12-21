package catalog

import (
	"slices"
	"strings"

	"github.com/the-maldridge/yp/internal/model"
)

// ServiceSummary describes all instances of one service.
type ServiceSummary struct {
	Name string
	// DCs and Tags are those of any instance, sorted.
	DCs, Tags []string
	// Passing, Warning, Critical and Drained count the instances.
	Passing, Warning, Critical, Drained int
}

// Instances is how many there are.
func (s *ServiceSummary) Instances() int { return s.Passing + s.Warning + s.Critical + s.Drained }

// Overview summarizes every service with instances in dc that have tag, counting
// only those, sorted by name. Either may be "" for all.
func (c *Catalog) Overview(dc, tag string) []ServiceSummary {
	type sets struct {
		ServiceSummary
		dcs, tags map[string]bool
	}
	m := map[string]*sets{}
	c.mu.RLock()
	for _, e := range c.entries {
		if e.deleted || (dc != "" && e.node.DC != dc) {
			continue
		}
		for i := range e.node.Services {
			s := &e.node.Services[i]
			if tag != "" && !s.HasTag(tag) {
				continue
			}
			x := m[s.Name]
			if x == nil {
				x = &sets{dcs: map[string]bool{}, tags: map[string]bool{}}
				x.Name = s.Name
				m[s.Name] = x
			}
			switch s.Health {
			case model.Passing:
				x.Passing++
			case model.Warning:
				x.Warning++
			case model.Drained:
				x.Drained++
			default:
				x.Critical++
			}
			x.dcs[e.node.DC] = true
			for _, t := range s.Tags {
				x.tags[t] = true
			}
		}
	}
	c.mu.RUnlock()
	out := make([]ServiceSummary, 0, len(m))
	for _, x := range m {
		x.DCs, x.Tags = sortedKeys(x.dcs), sortedKeys(x.tags)
		out = append(out, x.ServiceSummary)
	}
	slices.SortFunc(out, func(a, b ServiceSummary) int { return strings.Compare(a.Name, b.Name) })
	return out
}
