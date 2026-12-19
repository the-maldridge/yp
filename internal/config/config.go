// Package config loads the agent and server YAML configuration.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"svc/internal/tlsid"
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
	// TLS is the agent's client certificate and the CA that signs servers.
	// Required when servers use https.
	TLS *tlsid.Files `yaml:"tls"`
	// Templates are the files to write from templates.
	Templates []Template `yaml:"templates"`
}

// CheckFile stands for the new file's name in a template's check command.
const CheckFile = "{file}"

// Template is a file that the agent writes from a Jinja2 template and keeps up
// to date with the services it lists.
type Template struct {
	// Source is the template. An edit is noticed within the agent's rescan
	// interval.
	Source string `yaml:"source"`
	// Dest is the file to write. Its directory must exist.
	Dest string `yaml:"dest"`
	// Mode is Dest's permissions, such as "0640". By default they are left as
	// they are, or 0644 for a new file. The owner is always left as it is.
	Mode string `yaml:"mode"`
	// Check is a command run before a new file is put in place, with {file}
	// replaced by its name. If it fails, the old file stays.
	Check []string `yaml:"check"`
	// Reload is a command run after Dest has changed, and again with growing
	// pauses until it works. Commands are not run by a shell.
	Reload []string `yaml:"reload"`
	// MinInterval is the least time between a write and the next one due to
	// services changing. Defaults to 5s; a change after a quiet spell is
	// written at once.
	MinInterval Duration `yaml:"min_interval"`
}

// FileMode returns the configured mode, or false if there is none.
func (t *Template) FileMode() (os.FileMode, bool) {
	m, err := strconv.ParseUint(t.Mode, 8, 32)
	return os.FileMode(m), err == nil && t.Mode != ""
}

func validateTemplates(ts []Template) error {
	dests := map[string]bool{}
	for i := range ts {
		t := &ts[i]
		if !filepath.IsAbs(t.Source) || !filepath.IsAbs(t.Dest) {
			return fmt.Errorf("template %q: source and dest must be absolute paths", t.Source)
		}
		t.Dest = filepath.Clean(t.Dest)
		if dests[t.Dest] {
			return fmt.Errorf("two templates write %s", t.Dest)
		}
		dests[t.Dest] = true
		if m, ok := t.FileMode(); t.Mode != "" && (!ok || m > 0o777) {
			return fmt.Errorf("template %s: mode %q is not like \"0644\"", t.Source, t.Mode)
		}
		if len(t.Check) > 0 && !strings.Contains(strings.Join(t.Check, " "), CheckFile) {
			return fmt.Errorf("template %s: check must contain %s", t.Source, CheckFile)
		}
		if t.MinInterval < 0 {
			return fmt.Errorf("template %s: min_interval must not be negative", t.Source)
		}
		if t.MinInterval == 0 {
			t.MinInterval = Duration(5 * time.Second)
		}
	}
	return nil
}

// Identity configures how a certificate is matched to a node name.
type Identity struct {
	// StripSuffixes are removed from the host-atom (first DNS label) of a
	// certificate name before comparing it to the node name, e.g. ["-mgmt"]
	// lets host1-mgmt.example.net speak for host1. Default: none.
	StripSuffixes []string `yaml:"strip_suffixes"`
	// AllowedDomains optionally restricts certificate names to these domains.
	AllowedDomains []string `yaml:"allowed_domains"`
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
	// Warmup is how long after starting the server refuses reads. It starts
	// with an empty catalog, and until every agent has renewed its answers
	// would say that most of the fleet is gone. Defaults to DefaultLease;
	// raise it if agents use a lease more than three times that. 0s disables
	// it.
	Warmup *Duration `yaml:"warmup"`
	// TombstoneTTL is how long deletions are remembered.
	TombstoneTTL Duration `yaml:"tombstone_ttl"`
	// TLS enables mTLS on Listen. Without it Listen serves plain HTTP and
	// registration is unauthenticated, which is for development only.
	TLS      *tlsid.Files `yaml:"tls"`
	Identity Identity     `yaml:"identity"`
	// PublicListen, if set, serves the read-only API, Prometheus SD, UI and
	// metrics over plain HTTP, with no write endpoints. Put authentication in
	// front of it where a site requires it.
	PublicListen string `yaml:"public_listen"`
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
	if c.TLS != nil {
		if err := c.TLS.Validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	if err := validateTemplates(c.Templates); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for _, s := range c.Servers {
		if strings.HasPrefix(s, "https://") && c.TLS == nil {
			return nil, fmt.Errorf("%s: server %s is https but no tls is configured", path, s)
		}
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
	if c.TLS != nil {
		if err := c.TLS.Validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	if c.DefaultLease == 0 {
		c.DefaultLease = Duration(30 * time.Second)
	}
	if c.Warmup == nil {
		w := c.DefaultLease
		c.Warmup = &w
	}
	if *c.Warmup < 0 {
		return nil, fmt.Errorf("%s: warmup must not be negative", path)
	}
	if c.SweepInterval == 0 {
		c.SweepInterval = Duration(time.Second)
	}
	if c.TombstoneTTL == 0 {
		c.TombstoneTTL = Duration(10 * time.Minute)
	}
	return &c, nil
}
