package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"svc/internal/config"
	"svc/internal/model"
)

// Agent pushes this host's registrations to every server in its DC.
type Agent struct {
	cfg    *config.Agent
	loader *Loader
	client *http.Client
	log    *slog.Logger
	gen    atomic.Uint64
	wake   chan struct{}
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
		wake:   make(chan struct{}, 1),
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
	for i, d := range defs {
		svcs[i] = d.Service
	}
	return model.Node{
		Name: a.cfg.Node, DC: a.cfg.DC, Address: a.cfg.Address,
		Generation: a.nextGen(), LeaseMS: time.Duration(a.cfg.Lease).Milliseconds(), Services: svcs,
	}
}

// Poke asks the push loop to push soon (after a change in definitions or health).
func (a *Agent) Poke() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// Run loads services and pushes until ctx is done, then deregisters.
func (a *Agent) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := a.loader.Run(ctx, time.Duration(a.cfg.Rescan), a.Poke); err != nil {
			a.log.Error("service loader stopped", "err", err)
		}
	}()

	renew := time.NewTicker(time.Duration(a.cfg.Lease) / 3)
	defer renew.Stop()
	a.Poke()
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			a.deregister()
			return nil
		case <-a.wake:
			time.Sleep(50 * time.Millisecond) // let bursts of changes coalesce
			select {
			case <-a.wake:
			default:
			}
			a.pushAll(ctx)
		case <-renew.C:
			a.pushAll(ctx)
		}
	}
}

// pushAll sends one snapshot to every server concurrently. A failing server
// never delays the others; it simply receives the next snapshot.
func (a *Agent) pushAll(ctx context.Context) {
	n := a.Snapshot()
	body, err := json.Marshal(n)
	if err != nil {
		a.log.Error("marshal node", "err", err)
		return
	}
	var wg sync.WaitGroup
	for _, s := range a.cfg.Servers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := a.do(ctx, http.MethodPut, s+"/v1/agent/node", body); err != nil {
				a.log.Warn("push failed", "server", s, "err", err)
			}
		}()
	}
	wg.Wait()
}

// deregister removes the node from every server on graceful shutdown.
func (a *Agent) deregister() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	gen := a.nextGen()
	var wg sync.WaitGroup
	for _, s := range a.cfg.Servers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			u := fmt.Sprintf("%s/v1/agent/node?dc=%s&node=%s&generation=%d", s, a.cfg.DC, a.cfg.Node, gen)
			if err := a.do(ctx, http.MethodDelete, u, nil); err != nil {
				a.log.Warn("deregister failed", "server", s, "err", err)
			}
		}()
	}
	wg.Wait()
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
