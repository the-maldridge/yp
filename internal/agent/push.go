package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ypclient "github.com/the-maldridge/yp/internal/client"
	"github.com/the-maldridge/yp/internal/config"
	"github.com/the-maldridge/yp/internal/model"
	"github.com/the-maldridge/yp/internal/template"
)

// Agent pushes this host's registrations to every server in its DC.
type Agent struct {
	cfg    *config.Agent
	loader *Loader
	client *http.Client
	log    *slog.Logger
	gen    atomic.Uint64
	checks *checker
	// left is set once the node is to stay out of the catalog.
	left   bool
	leftMu sync.Mutex
	drain  drains
	// templates is nil if there are none.
	templates *template.Manager
	// wake has one channel per server, in the order of cfg.Servers.
	wake []chan struct{}
	// pushed has how that goes for each server, in the same order.
	pushed []*pushed
}

// New returns an agent. client is used for all server requests; it carries
// the TLS identity.
func New(cfg *config.Agent, client *http.Client, log *slog.Logger) *Agent {
	if log == nil {
		log = slog.Default()
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	a := &Agent{
		cfg: cfg, client: client, log: log,
		loader: NewLoader(cfg.ServicesDir, log),
	}
	for range cfg.Servers {
		a.wake = append(a.wake, make(chan struct{}, 1))
		a.pushed = append(a.pushed, &pushed{last: time.Now()})
	}
	a.checks = newChecker(cfg.Address, log, a.Poke)
	if cfg.StateDir != "" {
		a.drain.file = filepath.Join(cfg.StateDir, drainFile)
	}
	if err := a.drain.load(); err != nil {
		log.Error("could not read the drains, so the whole node is drained", "err", err)
	}
	if len(cfg.Templates) > 0 {
		// The same connections, but without the timeout, which would end watches.
		watch := ypclient.New(&http.Client{Transport: client.Transport}, cfg.Servers...)
		a.templates = template.New(template.Node{Name: cfg.Node, DC: cfg.DC, Address: cfg.Address},
			cfg.Templates, watch, time.Duration(cfg.Rescan), log)
	}
	// Seed from the clock so generations keep increasing across restarts.
	a.gen.Store(uint64(time.Now().UnixNano()))
	return a
}

// Loader exposes the service loader (for status reporting).
func (a *Agent) Loader() *Loader { return a.loader }

// nextGen returns a strictly increasing generation.
func (a *Agent) nextGen() uint64 { return a.gen.Add(1) }

// Snapshot builds the node as it should be registered right now.
func (a *Agent) Snapshot() model.Node {
	defs := a.loader.Definitions()
	svcs := make([]model.Service, len(defs))
	for i := range defs {
		svcs[i] = defs[i].Service
		svcs[i].Health, svcs[i].HealthOutput = a.checks.health(&defs[i])
		if e, ok := a.drain.of(&svcs[i]); ok {
			svcs[i].HealthOutput = drainedOutput(e, svcs[i].Health, svcs[i].HealthOutput)
			svcs[i].Health = model.Drained
		}
	}
	return model.Node{
		Name: a.cfg.Node, DC: a.cfg.DC, Address: a.cfg.Address,
		Generation: a.nextGen(), LeaseMS: time.Duration(a.cfg.Lease).Milliseconds(), Services: svcs,
	}
}

// Poke asks for a push soon (after a change in definitions or health).
func (a *Agent) Poke() {
	for _, w := range a.wake {
		select {
		case w <- struct{}{}:
		default:
		}
	}
}

// grace is how long the node may stay after the agent has stopped.
func (a *Agent) grace() time.Duration {
	if a.cfg.RestartGrace == nil {
		return 0
	}
	return time.Duration(*a.cfg.RestartGrace)
}

// Run loads services, checks them and pushes until ctx is done. Then it has
// the servers drop the node, at once or after the grace for a restart. It also keeps the files made from templates.
func (a *Agent) Run(ctx context.Context) error {
	if a.templates != nil {
		// Apart from the rest, so that neither waits for the other.
		var wg sync.WaitGroup
		wg.Go(func() { a.templates.Run(ctx) })
		defer wg.Wait()
	}
	// Servers may still hold this node from before a restart. Pushing services
	// before they are loaded and checked would take them away from watchers
	// for a moment, so wait, though not so long that the lease might run out.
	if _, err := a.loader.Scan(); err != nil {
		a.log.Error("service scan failed", "dir", a.cfg.ServicesDir, "err", err)
	}
	a.checks.set(ctx, a.loader.Definitions())
	wait := time.Duration(a.cfg.Lease) / 3
	if g := a.grace(); g > 0 {
		wait = min(wait, g/2) // the agent before this one left no more time
	}
	a.checks.awaitFirst(ctx, wait)
	early := ctx.Err() != nil

	var wg sync.WaitGroup
	wg.Go(func() {
		err := a.loader.Run(ctx, time.Duration(a.cfg.Rescan), func() {
			a.checks.set(ctx, a.loader.Definitions())
			a.Poke()
		})
		if err != nil {
			a.log.Error("service loader stopped", "err", err)
		}
	})
	a.Poke()
	for i, server := range a.cfg.Servers {
		wg.Go(func() { a.pushLoop(ctx, server, a.wake[i], a.pushed[i]) })
	}
	wg.Wait()
	a.checks.wg.Wait()
	stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	switch {
	case a.hasLeft() || a.grace() == 0:
		a.deregister(stop)
	case early:
		// Health is not known yet, so leave things as the last agent did.
	default:
		a.linger(stop)
	}
	return nil
}

func (a *Agent) hasLeft() bool {
	a.leftMu.Lock()
	defer a.leftMu.Unlock()
	return a.left
}

// Leave has the servers drop the node now, and keeps it out until the agent is
// started again. Files are still written from templates.
func (a *Agent) Leave(ctx context.Context) error {
	a.leftMu.Lock()
	a.left = true
	a.leftMu.Unlock()
	a.log.Info("leaving the catalog until the next start")
	if failed := a.deregister(ctx); len(failed) > 0 {
		return fmt.Errorf("left, but could not tell %s, which will notice within %v",
			strings.Join(failed, ", "), time.Duration(a.cfg.Lease))
	}
	return nil
}

// linger renews the node a last time, for no longer than a restart may take.
func (a *Agent) linger(ctx context.Context) {
	n := a.Snapshot()
	n.LeaseMS = a.grace().Milliseconds()
	body, err := json.Marshal(n)
	if err != nil {
		a.log.Error("marshal node", "err", err)
		return
	}
	var wg sync.WaitGroup
	for _, s := range a.cfg.Servers {
		wg.Go(func() {
			if err := a.do(ctx, http.MethodPut, s+"/v1/agent/node", body); err != nil {
				a.log.Warn("last push failed", "server", s, "err", err)
			}
		})
	}
	wg.Wait()
}

// pushLoop keeps one server up to date until ctx is done. Each server has its
// own, so one that hangs does not delay a change on its way to the others.
func (a *Agent) pushLoop(ctx context.Context, server string, wake <-chan struct{}, p *pushed) {
	renew := time.NewTicker(time.Duration(a.cfg.Lease) / 3)
	defer renew.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
			sleep(ctx, 50*time.Millisecond) // let bursts of changes coalesce
			select {
			case <-wake:
			default:
			}
		case <-renew.C:
		}
		a.push(ctx, server, p)
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-time.After(d):
	case <-ctx.Done():
	}
}

// push sends the node to a server, unless it has left.
func (a *Agent) push(ctx context.Context, server string, p *pushed) error {
	// The generation is taken under the lock, so that it is lower than that of
	// a deregistration by Leave, which then wins wherever they meet.
	a.leftMu.Lock()
	if a.left {
		a.leftMu.Unlock()
		return nil
	}
	n := a.Snapshot()
	a.leftMu.Unlock()
	body, err := json.Marshal(n)
	if err != nil {
		a.log.Error("marshal node", "err", err)
		return err
	}
	err = a.do(ctx, http.MethodPut, server+"/v1/agent/node", body)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	p.record(err)
	if err != nil {
		a.log.Warn("push failed", "server", server, "err", err)
	}
	return err
}

// deregister removes the node from every server, and returns those that could
// not be told.
func (a *Agent) deregister(ctx context.Context) (failed []string) {
	gen := a.nextGen()
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, s := range a.cfg.Servers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			u := fmt.Sprintf("%s/v1/agent/node?dc=%s&node=%s&generation=%d", s, a.cfg.DC, a.cfg.Node, gen)
			if err := a.do(ctx, http.MethodDelete, u, nil); err != nil {
				a.log.Warn("deregister failed", "server", s, "err", err)
				mu.Lock()
				failed = append(failed, s)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	slices.Sort(failed)
	return failed
}

func (a *Agent) do(ctx context.Context, method, url string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s: %s", resp.Status, bytes.TrimSpace(b))
	}
	return nil
}
