// Package model defines the types shared by the agent, server and API.
package model

import (
	"cmp"
	"fmt"
	"sort"
)

// AnyDC in a query means every datacenter, so none may have it as its name.
const AnyDC = "any"

// Health is the agent-reported health of a service. Higher is worse.
type Health int

const (
	Passing Health = iota
	Warning
	Critical
	// Drained is a service taken out of use on purpose with `yp drain`,
	// whatever its check says. Only readers that accept any health see it.
	Drained
)

func (h Health) String() string {
	switch h {
	case Passing:
		return "passing"
	case Warning:
		return "warning"
	case Critical:
		return "critical"
	case Drained:
		return "drained"
	}
	return fmt.Sprintf("health(%d)", int(h))
}

// ParseHealth converts the string form back to a Health.
func ParseHealth(s string) (Health, error) {
	switch s {
	case "passing":
		return Passing, nil
	case "warning":
		return Warning, nil
	case "critical":
		return Critical, nil
	case "drained":
		return Drained, nil
	}
	return Critical, fmt.Errorf("unknown health %q", s)
}

// MarshalText implements encoding.TextMarshaler so JSON and YAML use names.
func (h Health) MarshalText() ([]byte, error) { return []byte(h.String()), nil }

// UnmarshalText implements encoding.TextUnmarshaler.
func (h *Health) UnmarshalText(b []byte) error {
	v, err := ParseHealth(string(b))
	if err != nil {
		return err
	}
	*h = v
	return nil
}

// Service is one service instance registered by a node's agent.
type Service struct {
	// Name is the logical service name, shared by all instances.
	Name string `json:"name"`
	// ID uniquely identifies the instance on its node. Defaults to Name.
	ID string `json:"id"`
	// Address overrides the node's address when set.
	Address string            `json:"address,omitempty"`
	Port    int               `json:"port,omitempty"`
	Tags    []string          `json:"tags,omitempty"`
	Labels  map[string]string `json:"labels,omitempty"`

	Health       Health `json:"health"`
	HealthOutput string `json:"health_output,omitempty"`
}

// Validate checks that the service is well formed.
func (s *Service) Validate() error {
	if s.Name == "" {
		return fmt.Errorf("service has no name")
	}
	if s.ID == "" {
		return fmt.Errorf("service %q has no id", s.Name)
	}
	if s.Port < 0 || s.Port > 65535 {
		return fmt.Errorf("service %q: port %d out of range", s.ID, s.Port)
	}
	return nil
}

// HasTag reports whether the service carries tag.
func (s *Service) HasTag(tag string) bool {
	for _, t := range s.Tags {
		if t == tag {
			return true
		}
	}
	return false
}

// Node is the full registration state of one host, as pushed by its agent.
// Only the agent running on the host may write its node.
type Node struct {
	Name    string `json:"name"`
	DC      string `json:"dc"`
	Address string `json:"address,omitempty"`
	// Generation increases monotonically across pushes and agent restarts.
	// Servers keep the highest generation seen.
	Generation uint64 `json:"generation"`
	// LeaseMS is how long, in milliseconds, the server keeps this node after
	// the last push. The agent renews at a third of it. Zero means the
	// server's default.
	LeaseMS  int64     `json:"lease_ms,omitempty"`
	Services []Service `json:"services"`
}

// Validate checks the node and all of its services.
func (n *Node) Validate() error {
	if n.Name == "" {
		return fmt.Errorf("node has no name")
	}
	if n.DC == "" {
		return fmt.Errorf("node %q has no dc", n.Name)
	}
	seen := map[string]bool{}
	for i := range n.Services {
		if err := n.Services[i].Validate(); err != nil {
			return fmt.Errorf("node %q: %w", n.Name, err)
		}
		if seen[n.Services[i].ID] {
			return fmt.Errorf("node %q: duplicate service id %q", n.Name, n.Services[i].ID)
		}
		seen[n.Services[i].ID] = true
	}
	return nil
}

// Instance is a service together with the node it runs on. It is the unit
// returned by catalog queries.
type Instance struct {
	Node    string  `json:"node"`
	DC      string  `json:"dc"`
	Address string  `json:"address"`
	Service Service `json:"service"`
}

// InstanceKey identifies an instance within the results of a service query.
type InstanceKey struct {
	DC   string `json:"dc"`
	Node string `json:"node"`
	ID   string `json:"id"`
}

// Compare orders keys by datacenter, node and id.
func (k InstanceKey) Compare(o InstanceKey) int {
	return cmp.Or(cmp.Compare(k.DC, o.DC), cmp.Compare(k.Node, o.Node), cmp.Compare(k.ID, o.ID))
}

// Key returns the instance's identity.
func (in *Instance) Key() InstanceKey { return InstanceKey{in.DC, in.Node, in.Service.ID} }

// CompareInstances orders instances by dc, service name, node and id.
func CompareInstances(a, b *Instance) int {
	if c := cmp.Compare(a.DC, b.DC); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Service.Name, b.Service.Name); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Node, b.Node); c != 0 {
		return c
	}
	return cmp.Compare(a.Service.ID, b.Service.ID)
}

// SortInstances puts instances in the order of CompareInstances.
func SortInstances(in []Instance) {
	sort.Slice(in, func(i, j int) bool { return CompareInstances(&in[i], &in[j]) < 0 })
}
