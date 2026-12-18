// Package config loads the agent and server YAML configuration.
package config

import (
	"fmt"
	"os"
	"time"

	"go.yaml.in/yaml/v3"
)

// Duration is a YAML-friendly time.Duration ("30s").
type Duration time.Duration

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// Agent is the configuration of `svc agent`.
type Agent struct {
	// Node defaults to the OS hostname.
	Node string `yaml:"node"`
	DC   string `yaml:"dc"`
	// Address is stamped on the node; services may override it.
	Address string `yaml:"address"`
	// ServicesDir holds static service YAML files.
	ServicesDir string `yaml:"services_dir"`
	// Servers are the base URLs of every server in this DC.
	Servers []string `yaml:"servers"`
	// Lease is how long servers keep the node without hearing from it.
	// The agent renews at a third of this interval.
	Lease Duration `yaml:"lease"`
	// Rescan is the periodic service directory rescan interval.
	Rescan Duration `yaml:"rescan"`
}

// Server is the configuration of `svc server`.
type Server struct {
	DC     string `yaml:"dc"`
	Listen string `yaml:"listen"`
	// DefaultLease applies to nodes that do not state their own lease.
	DefaultLease Duration `yaml:"default_lease"`
	// SweepInterval is how often leases are checked; it adds at most this
	// much to the time to detect a dead host.
	SweepInterval Duration `yaml:"sweep_interval"`
	// TombstoneTTL is how long deletions are remembered.
	TombstoneTTL Duration `yaml:"tombstone_ttl"`
}

func load(path string, v any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// LoadAgent reads and validates an agent config, applying defaults.
func LoadAgent(path string) (*Agent, error) {
	var c Agent
	if err := load(path, &c); err != nil {
		return nil, err
	}
	if c.Node == "" {
		h, err := os.Hostname()
		if err != nil {
			return nil, err
		}
		c.Node = h
	}
	if c.Lease == 0 {
		c.Lease = Duration(30 * time.Second)
	}
	if c.Rescan == 0 {
		c.Rescan = Duration(time.Minute)
	}
	switch {
	case c.DC == "":
		return nil, fmt.Errorf("%s: dc is required", path)
	case c.ServicesDir == "":
		return nil, fmt.Errorf("%s: services_dir is required", path)
	case len(c.Servers) == 0:
		return nil, fmt.Errorf("%s: at least one server is required", path)
	}
	return &c, nil
}

// LoadServer reads and validates a server config, applying defaults.
func LoadServer(path string) (*Server, error) {
	var c Server
	if err := load(path, &c); err != nil {
		return nil, err
	}
	if c.Listen == "" {
		c.Listen = ":8500"
	}
	if c.DC == "" {
		return nil, fmt.Errorf("%s: dc is required", path)
	}
	if c.DefaultLease == 0 {
		c.DefaultLease = Duration(30 * time.Second)
	}
	if c.SweepInterval == 0 {
		c.SweepInterval = Duration(time.Second)
	}
	if c.TombstoneTTL == 0 {
		c.TombstoneTTL = Duration(10 * time.Minute)
	}
	return &c, nil
}
