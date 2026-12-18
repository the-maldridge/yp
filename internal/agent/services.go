// Package agent implements the per-host agent: it loads service definitions,
// runs health checks and pushes state to servers.
package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"go.yaml.in/yaml/v3"

	"svc/internal/model"
)

// Check describes how the agent determines a service's health.
type Check struct {
	// Type is "tcp", "http" or "exec".
	Type string `yaml:"type"`
	// Target is host:port for tcp, a URL for http. For tcp and http an empty
	// target defaults to the service's own address and port.
	Target string `yaml:"target,omitempty"`
	// Command is the argv for exec checks; exit 0 is passing, 1 warning,
	// anything else critical.
	Command  []string `yaml:"command,omitempty"`
	Interval string   `yaml:"interval,omitempty"`
	Timeout  string   `yaml:"timeout,omitempty"`
}

// ServiceDef is one entry in a service file. The datacenter and host are never
// part of a definition; the agent stamps them from its own config.
type ServiceDef struct {
	Name    string            `yaml:"name"`
	ID      string            `yaml:"id,omitempty"`
	Address string            `yaml:"address,omitempty"`
	Port    int               `yaml:"port,omitempty"`
	Tags    []string          `yaml:"tags,omitempty"`
	Labels  map[string]string `yaml:"labels,omitempty"`
	Check   *Check            `yaml:"check,omitempty"`
}

// serviceFile accepts either a single service at the top level or a list
// under "services".
type serviceFile struct {
	Services   []ServiceDef `yaml:"services"`
	ServiceDef `yaml:",inline"`
}

// Definition is a validated service definition plus its source file.
type Definition struct {
	Service model.Service
	Check   *Check
	File    string
}

// ParseServiceFile parses one service file strictly: unknown keys are errors.
func ParseServiceFile(r io.Reader) ([]ServiceDef, error) {
	dec := yaml.NewDecoder(r)
	dec.KnownFields(true)
	var f serviceFile
	if err := dec.Decode(&f); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return nil, err
	}
	single := f.ServiceDef.Name != ""
	if single && len(f.Services) > 0 {
		return nil, errors.New(`file has both a top-level service and a "services" list`)
	}
	if single {
		return []ServiceDef{f.ServiceDef}, nil
	}
	return f.Services, nil
}

func (d ServiceDef) toDefinition(file string) (Definition, error) {
	s := model.Service{
		Name: d.Name, ID: d.ID, Address: d.Address, Port: d.Port,
		Tags: d.Tags, Labels: d.Labels,
	}
	if s.ID == "" {
		s.ID = s.Name
	}
	if err := s.Validate(); err != nil {
		return Definition{}, err
	}
	if c := d.Check; c != nil {
		switch c.Type {
		case "tcp", "http":
		case "exec":
			if len(c.Command) == 0 {
				return Definition{}, fmt.Errorf("service %q: exec check needs a command", s.ID)
			}
		default:
			return Definition{}, fmt.Errorf("service %q: unknown check type %q", s.ID, c.Type)
		}
		for _, v := range []string{c.Interval, c.Timeout} {
			if v == "" {
				continue
			}
			if _, err := time.ParseDuration(v); err != nil {
				return Definition{}, fmt.Errorf("service %q: %w", s.ID, err)
			}
		}
	}
	return Definition{Service: s, Check: d.Check, File: file}, nil
}

// Loader keeps the set of definitions found in a directory. A file that
// fails to parse keeps its last good contents and the error is recorded.
type Loader struct {
	dir string
	log *slog.Logger

	mu     sync.Mutex
	byFile map[string][]Definition
	errs   map[string]error
}

// NewLoader returns a loader for dir.
func NewLoader(dir string, log *slog.Logger) *Loader {
	if log == nil {
		log = slog.Default()
	}
	return &Loader{dir: dir, log: log, byFile: map[string][]Definition{}, errs: map[string]error{}}
}

func isServiceFile(name string) bool {
	if strings.HasPrefix(name, ".") {
		return false
	}
	ext := filepath.Ext(name)
	return ext == ".yaml" || ext == ".yml"
}

// Scan reads the directory and updates the loaded set. It reports whether the
// set of definitions changed. A missing directory is an error; nothing changes.
func (l *Loader) Scan() (bool, error) {
	ents, err := os.ReadDir(l.dir)
	if err != nil {
		return false, err
	}
	next := map[string][]Definition{}
	errs := map[string]error{}

	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range ents {
		if e.IsDir() || !isServiceFile(e.Name()) {
			continue
		}
		path := filepath.Join(l.dir, e.Name())
		defs, err := l.loadFile(path)
		if err != nil {
			errs[path] = err
			if old, ok := l.byFile[path]; ok {
				next[path] = old // keep last good
			}
			continue
		}
		next[path] = defs
	}
	if err := checkDuplicates(next); err != nil {
		// Reject the whole scan rather than guess which file wins.
		errs[l.dir] = err
		l.errs = errs
		return false, err
	}
	changed := !sameDefs(l.byFile, next)
	l.byFile, l.errs = next, errs
	return changed, nil
}

func (l *Loader) loadFile(path string) ([]Definition, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	raw, err := ParseServiceFile(bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	defs := make([]Definition, 0, len(raw))
	for _, r := range raw {
		d, err := r.toDefinition(path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		defs = append(defs, d)
	}
	return defs, nil
}

func checkDuplicates(m map[string][]Definition) error {
	seen := map[string]string{}
	for file, defs := range m {
		for _, d := range defs {
			if prev, ok := seen[d.Service.ID]; ok {
				return fmt.Errorf("service id %q defined in both %s and %s", d.Service.ID, prev, file)
			}
			seen[d.Service.ID] = file
		}
	}
	return nil
}

func sameDefs(a, b map[string][]Definition) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok || fmt.Sprintf("%+v", av) != fmt.Sprintf("%+v", bv) {
			return false
		}
	}
	return true
}

// Definitions returns all loaded definitions, sorted by service ID.
func (l *Loader) Definitions() []Definition {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []Definition
	for _, defs := range l.byFile {
		out = append(out, defs...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Service.ID < out[j].Service.ID })
	return out
}

// Errors returns the current per-file load errors, keyed by path.
func (l *Loader) Errors() map[string]error {
	l.mu.Lock()
	defer l.mu.Unlock()
	m := make(map[string]error, len(l.errs))
	for k, v := range l.errs {
		m[k] = v
	}
	return m
}

// Run scans immediately, then rescans on filesystem events and every rescan
// interval, calling onChange whenever the loaded set changes. It returns when
// ctx is done.
func (l *Loader) Run(ctx context.Context, rescan time.Duration, onChange func()) error {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	defer w.Close()
	if err := w.Add(l.dir); err != nil {
		return err
	}
	scan := func() {
		changed, err := l.Scan()
		if err != nil {
			l.log.Error("service scan failed", "dir", l.dir, "err", err)
		}
		if changed {
			onChange()
		}
	}
	scan()

	tick := time.NewTicker(rescan)
	defer tick.Stop()
	var debounce <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-w.Events:
			if debounce == nil {
				debounce = time.After(100 * time.Millisecond)
			}
		case err := <-w.Errors:
			l.log.Error("watch error", "err", err)
		case <-debounce:
			debounce = nil
			scan()
		case <-tick.C:
			scan()
		}
	}
}
