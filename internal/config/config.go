// Package config loads the agent and server YAML configuration.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/goccy/go-yaml"

	"github.com/the-maldridge/yp/internal/model"
	"github.com/the-maldridge/yp/internal/strictyaml"
	"github.com/the-maldridge/yp/internal/tlsid"
)

// Duration is a YAML-friendly time.Duration ("30s").
type Duration time.Duration

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(b []byte) error {
	var s string
	if err := yaml.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// Agent is the configuration of `yp agent`.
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
	// RestartGrace is how long servers keep the node after its agent has
	// stopped, so that a restart goes unnoticed. Nil stands for 10s or the
	// lease, whichever is less; LoadAgent fills it in. With 0 the node goes at
	// once.
	RestartGrace *Duration `yaml:"restart_grace"`
	// Rescan is the periodic service directory rescan interval.
	Rescan Duration `yaml:"rescan"`
	// TLS is the agent's client certificate and the CA that signs servers.
	// Required when servers use https.
	TLS *tlsid.Files `yaml:"tls"`
	// MetricsListen, if set, is the address to serve /metrics on, over plain
	// HTTP.
	MetricsListen string `yaml:"metrics_listen"`
	// Templates are the files to write from templates.
	Templates []Template `yaml:"templates"`
	// StateDir is where the agent keeps what `yp drain` did, so that it lasts
	// across restarts. Defaults to /var/lib/yp-agent.
	StateDir string `yaml:"state_dir"`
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

// Server is the configuration of `yp server`.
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
	// PublicListen, if set, serves the read-only API, web pages and
	// metrics over plain HTTP, with no write endpoints. Put authentication in
	// front of it where a site requires it.
	PublicListen string `yaml:"public_listen"`

	// Peers are the other datacenters, whose nodes are copied here.
	Peers []Peer `yaml:"peers"`
	// PeerTTL is how long a datacenter's nodes are kept when none of its
	// servers can be reached. After that it is taken to be dead and all of its
	// nodes are dropped, until a server there answers again. Time during which
	// this server was not running counts. Defaults to 1h.
	PeerTTL Duration `yaml:"peer_ttl"`
	// StateDir holds the copies of the peers across restarts.
	StateDir string `yaml:"state_dir"`
}

// Peer is another datacenter.
type Peer struct {
	DC string `yaml:"dc"`
	// Servers are the base URLs of its servers. One is followed at a time.
	Servers []string `yaml:"servers"`
	// CA is the authority for those servers. Defaults to the CA in TLS.
	CA string `yaml:"ca"`
}

func (c *Server) validatePeers() error {
	if c.PeerTTL < 0 {
		return errors.New("peer_ttl must be positive")
	}
	if c.PeerTTL == 0 {
		c.PeerTTL = Duration(time.Hour)
	}
	if len(c.Peers) > 0 && !filepath.IsAbs(c.StateDir) {
		return errors.New("peers need a state_dir, as an absolute path")
	}
	seen := map[string]bool{c.DC: true, model.AnyDC: true, "": true}
	for _, p := range c.Peers {
		if seen[p.DC] {
			return fmt.Errorf("peer %q: dc must be given, and differ from this server's, the other peers' and %q", p.DC, model.AnyDC)
		}
		seen[p.DC] = true
		if len(p.Servers) == 0 {
			return fmt.Errorf("peer %s: at least one server is required", p.DC)
		}
		for _, s := range p.Servers {
			u, err := url.Parse(s)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || strings.Trim(u.Path, "/") != "" {
				return fmt.Errorf("peer %s: server %q is not like https://host:8500", p.DC, s)
			}
			if u.Scheme == "https" && c.TLS == nil && p.CA == "" {
				return fmt.Errorf("peer %s: server %s is https but there is no ca or tls", p.DC, s)
			}
		}
	}
	return nil
}

func load(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := yaml.UnmarshalWithOptions(data, v, strictyaml.Options()...); err != nil {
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
	if c.StateDir == "" {
		c.StateDir = "/var/lib/yp-agent"
	}
	if c.RestartGrace == nil {
		g := min(Duration(10*time.Second), c.Lease)
		c.RestartGrace = &g
	}
	switch {
	case *c.RestartGrace < 0 || *c.RestartGrace > c.Lease:
		return nil, fmt.Errorf("%s: restart_grace must be between 0 and the lease", path)
	case c.DC == "" || c.DC == model.AnyDC:
		return nil, fmt.Errorf("%s: dc is required and must not be %q", path, model.AnyDC)
	case c.ServicesDir == "":
		return nil, fmt.Errorf("%s: services_dir is required", path)
	case !filepath.IsAbs(c.StateDir):
		return nil, fmt.Errorf("%s: state_dir must be an absolute path", path)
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
	for i, s := range c.Servers {
		if slices.Contains(c.Servers[:i], s) {
			return nil, fmt.Errorf("%s: server %s is listed twice", path, s)
		}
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
	if c.DC == "" || c.DC == model.AnyDC {
		return nil, fmt.Errorf("%s: dc is required and must not be %q", path, model.AnyDC)
	}
	if err := c.validatePeers(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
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
