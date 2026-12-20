package template

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"sync"
	"time"

	"github.com/the-maldridge/yp/internal/client"
	"github.com/the-maldridge/yp/internal/config"
	"github.com/the-maldridge/yp/internal/model"
)

const (
	maxRetry = 5 * time.Minute
)

// firstRetry is how soon a failed reload is tried again.
var firstRetry = 5 * time.Second

// Manager keeps files up to date with their templates and the services those
// use.
type Manager struct {
	node Node
	cl   *client.Client
	log  *slog.Logger
	// rescan is how often sources are read again in case they were edited.
	rescan time.Duration
	tasks  []*task

	// rendering is held for each render. One at a time, a crash can be put
	// down to the right template.
	rendering sync.Mutex

	mu   sync.Mutex
	subs map[client.Query]*sub
}

// sub follows one query, for every task that uses it.
type sub struct {
	users  map[*task]bool
	cancel context.CancelFunc
	known  bool
	list   []model.Instance
}

// task is one template.
type task struct {
	*file
	log  *slog.Logger
	wake chan struct{}
	said string // the last error logged

	mu     sync.Mutex
	status Status
}

// Status is how one template is doing.
type Status struct {
	Dest string
	// OK means that the file is as the template now gives it. It is false
	// until the servers have answered.
	OK bool
	// ReloadPending means that the file has changed and the reload command
	// has not worked since.
	ReloadPending bool
	Writes        uint64
	// Failures counts failed renders, checks and reloads.
	Failures uint64
}

// Status returns that of each template.
func (m *Manager) Status() []Status {
	out := make([]Status, len(m.tasks))
	for i, t := range m.tasks {
		t.mu.Lock()
		out[i] = t.status
		t.mu.Unlock()
		out[i].Dest = t.Dest
	}
	return out
}

func (t *task) note(wrote bool, updated, reloaded error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.status.OK = updated == nil
	t.status.ReloadPending = t.reloadDue()
	if wrote {
		t.status.Writes++
	}
	for _, err := range []error{updated, reloaded} {
		if err != nil && !errors.Is(err, errWaiting) {
			t.status.Failures++
		}
	}
}

// New returns a manager. cl must have no overall timeout, as for a watch.
func New(node Node, templates []config.Template, cl *client.Client, rescan time.Duration, log *slog.Logger) *Manager {
	m := &Manager{node: node, cl: cl, log: log, rescan: rescan, subs: map[client.Query]*sub{}}
	for _, t := range templates {
		m.tasks = append(m.tasks, &task{file: newFile(t), log: log.With("template", t.Source, "dest", t.Dest), wake: make(chan struct{}, 1)})
	}
	return m
}

// Run renders and writes until ctx is done. A reload that has begun is left to
// finish.
func (m *Manager) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, t := range m.tasks {
		wg.Go(func() { m.keep(ctx, t) })
	}
	wg.Wait()
}

// errWaiting means that a template uses a service not yet heard of.
var errWaiting = errors.New("waiting for the servers")

// keep looks after one template.
func (m *Manager) keep(ctx context.Context, t *task) {
	rescan := time.NewTicker(m.rescan)
	defer rescan.Stop()
	var (
		written time.Time
		retry   <-chan time.Time
		pause   = firstRetry
	)
	for {
		changed, err := m.update(ctx, t)
		if ctx.Err() != nil && !changed {
			return
		}
		if changed {
			t.log.Info("file written")
			written = time.Now()
			retry, pause = nil, firstRetry
		}
		// Reload even if the template has since failed: the file is good.
		var rerr error
		if retry == nil && t.reloadDue() {
			if rerr = t.reload(ctx); rerr != nil {
				retry = time.After(pause)
				pause = min(pause*2, maxRetry)
			} else {
				t.log.Info("reloaded")
				pause = firstRetry
			}
		}
		t.note(changed, err, rerr)
		if rerr != nil {
			err = errors.Join(err, rerr)
		}
		t.complain(err)

		select {
		case <-ctx.Done():
			return
		case <-retry:
			retry = nil
		case <-rescan.C:
		case <-t.wake:
			// The first change is acted on at once, and those that follow it
			// together.
			if d := time.Until(written.Add(time.Duration(t.MinInterval))); d > 0 {
				select {
				case <-time.After(d):
				case <-ctx.Done():
					return
				}
			}
			select {
			case <-t.wake:
			default:
			}
		}
	}
}

// complain logs an error, once.
func (t *task) complain(err error) {
	if err == nil || errors.Is(err, errWaiting) {
		if err == nil {
			t.said = ""
		}
		return
	}
	if err.Error() != t.said {
		t.said = err.Error()
		t.log.Error("template failed", "err", err)
	}
}

// update renders a template and writes the result if it differs.
func (m *Manager) update(ctx context.Context, t *task) (changed bool, err error) {
	src, err := os.ReadFile(t.Source)
	if err != nil {
		return false, err
	}
	used := map[client.Query]bool{}
	text, err := m.render(t, string(src), func(q client.Query) ([]model.Instance, error) {
		used[q] = true
		return m.get(ctx, t, q)
	})
	if err != nil {
		return false, err
	}
	m.drop(t, used)
	return t.write(ctx, text)
}

func (m *Manager) render(t *task, src string, lookup Lookup) (string, error) {
	m.rendering.Lock()
	defer m.rendering.Unlock()
	if err := t.begin(src); err != nil {
		return "", err
	}
	defer t.end()
	return Render(src, m.node, lookup)
}

// get returns what is known of q. If that is nothing yet, it starts to follow
// q, and t is woken when there is an answer.
func (m *Manager) get(ctx context.Context, t *task, q client.Query) ([]model.Instance, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.subs[q]
	if s == nil {
		s = &sub{users: map[*task]bool{}}
		ctx, s.cancel = context.WithCancel(ctx)
		m.subs[q] = s
		go m.follow(ctx, q, s)
	}
	s.users[t] = true
	if !s.known {
		return nil, errWaiting
	}
	return s.list, nil
}

func (m *Manager) follow(ctx context.Context, q client.Query, s *sub) {
	var mu sync.Mutex
	said := map[string]string{}
	opt := client.WatchOptions{Decode: true, First: rand.IntN(len(m.cl.Servers)), OnError: func(server string, err error) {
		mu.Lock()
		defer mu.Unlock()
		if said[server] != err.Error() {
			said[server] = err.Error()
			m.log.Warn("cannot follow a service for templates; trying other servers", "service", q.Service, "server", server, "err", err)
		}
	}}
	for r := range m.cl.Watch(ctx, q, opt) {
		mu.Lock()
		clear(said)
		mu.Unlock()
		m.mu.Lock()
		s.known, s.list = true, r.Instances
		for t := range s.users {
			select {
			case t.wake <- struct{}{}:
			default:
			}
		}
		m.mu.Unlock()
	}
}

// drop stops following the queries that t used before but no longer does.
func (m *Manager) drop(t *task, used map[client.Query]bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for q, s := range m.subs {
		if s.users[t] && !used[q] {
			delete(s.users, t)
			if len(s.users) == 0 {
				s.cancel()
				delete(m.subs, q)
			}
		}
	}
}

// Once renders a template as Run would, asking the servers directly, and
// returns the text.
func Once(ctx context.Context, source string, node Node, cl *client.Client, perServer time.Duration) (string, error) {
	src, err := os.ReadFile(source)
	if err != nil {
		return "", err
	}
	got := map[client.Query][]model.Instance{}
	return Render(string(src), node, func(q client.Query) ([]model.Instance, error) {
		if in, ok := got[q]; ok {
			return in, nil
		}
		r, err := cl.Get(ctx, q, perServer)
		if err != nil {
			return nil, fmt.Errorf("service %s: %w", q.Service, err)
		}
		got[q] = r.Instances
		return r.Instances, nil
	})
}
