package catalog

import (
	"reflect"
	"slices"
	"sort"

	"github.com/the-maldridge/yp/internal/model"
)

func cloneService(s model.Service) model.Service {
	s.Tags = slices.Clone(s.Tags)
	if s.Labels != nil {
		m := make(map[string]string, len(s.Labels))
		for k, v := range s.Labels {
			m[k] = v
		}
		s.Labels = m
	}
	return s
}

func clone(n model.Node) model.Node {
	svcs := make([]model.Service, len(n.Services))
	for i, s := range n.Services {
		svcs[i] = cloneService(s)
	}
	n.Services = svcs
	return n
}

func sortNodes(ns []model.Node) {
	sort.Slice(ns, func(i, j int) bool {
		if ns[i].DC != ns[j].DC {
			return ns[i].DC < ns[j].DC
		}
		return ns[i].Name < ns[j].Name
	})
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// sameContent reports whether two nodes differ only in generation.
func sameContent(a, b model.Node) bool {
	a.Generation, b.Generation = 0, 0
	a.LeaseMS, b.LeaseMS = 0, 0 // of no interest to watchers
	return reflect.DeepEqual(a, b)
}
