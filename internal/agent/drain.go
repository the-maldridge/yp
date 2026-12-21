package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/the-maldridge/yp/internal/model"
)

// A drain takes services out of use on purpose: they stay in the catalog, with
// the health Drained, and their checks go on. It lasts until it is undone,
// across restarts of the agent if it has somewhere to keep it.

// drainFile is the name of the file in the agent's state_dir.
const drainFile = "drain.json"

type drainEntry struct {
	Reason string    `json:"reason,omitempty"`
	Since  time.Time `json:"since"`
}

type drainState struct {
	// Node drains every service of the node.
	Node *drainEntry `json:"node,omitempty"`
	// Services drains services by their name or ID, as given.
	Services map[string]drainEntry `json:"services,omitempty"`
}

type drains struct {
	mu    sync.Mutex
	file  string // "" if there is nowhere to keep them
	state drainState
}

// load reads the drains kept by an earlier agent. A file that cannot be read
// drains the whole node, as it may have, which is safer than putting services
// back in use that someone took out.
func (d *drains) load() error {
	if d.file == "" {
		return nil
	}
	b, err := os.ReadFile(d.file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var s drainState
	if err == nil {
		err = json.Unmarshal(b, &s)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err != nil {
		d.state = drainState{Node: &drainEntry{Reason: "could not read " + d.file, Since: time.Now()}}
		return err
	}
	d.state = s
	return nil
}

// save keeps the drains for the next agent. Called with mu held.
func (d *drains) save() error {
	if d.file == "" {
		return errors.New("no state_dir is set")
	}
	if d.state.Node == nil && len(d.state.Services) == 0 {
		if err := os.Remove(d.file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	b, err := json.MarshalIndent(d.state, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(d.file), 0o700); err != nil {
		return err
	}
	tmp := d.file + ".new"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, d.file)
}

// of says whether a service is drained, and why.
func (d *drains) of(s *model.Service) (drainEntry, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state.Node != nil {
		return *d.state.Node, true
	}
	if e, ok := d.state.Services[s.ID]; ok {
		return e, true
	}
	e, ok := d.state.Services[s.Name]
	return e, ok
}

// drainedOutput is a drained service's health output, which keeps what its
// check says.
func drainedOutput(e drainEntry, h model.Health, out string) string {
	s := "drained"
	if e.Reason != "" {
		s += ": " + e.Reason
	}
	check := h.String()
	if out != "" {
		check += ": " + out
	}
	return s + " (check: " + check + ")"
}

// Drain takes services out of use: the whole node with no names, or else the
// services with those names or IDs. args are the reason and the names.
func (a *Agent) Drain(ctx context.Context, args []string) error {
	reason, names := "", []string(nil)
	if len(args) > 0 {
		reason, names = args[0], args[1:]
	}
	if a.hasLeft() {
		return errors.New("the node has left the catalog; start the agent again first")
	}
	if err := a.known(names); err != nil {
		return err
	}
	d := &a.drain
	d.mu.Lock()
	now := time.Now()
	set := func(e *drainEntry) drainEntry {
		if e != nil {
			return drainEntry{Reason: reason, Since: e.Since} // drained for as long as it was
		}
		return drainEntry{Reason: reason, Since: now}
	}
	if len(names) == 0 {
		e := set(d.state.Node)
		d.state.Node = &e
	} else {
		if d.state.Services == nil {
			d.state.Services = map[string]drainEntry{}
		}
		for _, n := range names {
			var old *drainEntry
			if e, ok := d.state.Services[n]; ok {
				old = &e
			}
			d.state.Services[n] = set(old)
		}
	}
	saveErr := d.save()
	d.mu.Unlock()
	a.log.Info("drained", "services", strings.Join(names, ","), "reason", reason)
	return a.tell(ctx, "drained", saveErr)
}

// Undrain puts back in use what Drain took out: everything with no names, or
// else the services drained by those names.
func (a *Agent) Undrain(ctx context.Context, names []string) error {
	d := &a.drain
	d.mu.Lock()
	switch {
	case len(names) == 0:
		d.state = drainState{}
	case d.state.Node != nil:
		d.mu.Unlock()
		return errors.New("the whole node is drained; undo that with no service names")
	default:
		for _, n := range names {
			if _, ok := d.state.Services[n]; !ok {
				d.mu.Unlock()
				return fmt.Errorf("%s is not drained", n)
			}
		}
		for _, n := range names {
			delete(d.state.Services, n)
		}
	}
	saveErr := d.save()
	d.mu.Unlock()
	a.log.Info("undrained", "services", strings.Join(names, ","))
	return a.tell(ctx, "undrained", saveErr)
}

// known checks that every name is that or the ID of a service of this node.
func (a *Agent) known(names []string) error {
	defs := a.loader.Definitions()
	for _, n := range names {
		if n == "" {
			return errors.New("a service name is empty")
		}
		if !slices.ContainsFunc(defs, func(d Definition) bool { return d.Service.Name == n || d.Service.ID == n }) {
			return fmt.Errorf("this node has no service %s", n)
		}
	}
	return nil
}

// tell pushes the node to every server at once, and says what went wrong, if
// anything did.
func (a *Agent) tell(ctx context.Context, done string, saveErr error) error {
	var problems []string
	if saveErr != nil {
		a.log.Warn("drains not kept", "err", saveErr)
		problems = append(problems, "not kept, so a restart of the agent undoes this ("+saveErr.Error()+")")
	}
	if failed := a.pushAll(ctx); len(failed) > 0 {
		problems = append(problems, "could not tell "+strings.Join(failed, ", ")+" yet; the agent keeps trying")
	}
	if len(problems) > 0 {
		return fmt.Errorf("%s, but %s", done, strings.Join(problems, "; and "))
	}
	return nil
}

// pushAll pushes the node to every server at once, and returns those that did
// not take it.
func (a *Agent) pushAll(ctx context.Context) (failed []string) {
	var wg sync.WaitGroup
	var mu sync.Mutex
	for i, s := range a.cfg.Servers {
		wg.Go(func() {
			if err := a.push(ctx, s, a.pushed[i]); err != nil {
				mu.Lock()
				failed = append(failed, s)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	slices.Sort(failed)
	return failed
}

// drainedSince says, for each service drained, since when.
func (a *Agent) drainedSince(defs []Definition) map[string]time.Time {
	m := map[string]time.Time{}
	for i := range defs {
		if e, ok := a.drain.of(&defs[i].Service); ok {
			m[defs[i].Service.ID] = e.Since
		}
	}
	return m
}
