package agent

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/the-maldridge/yp/internal/api"
	"github.com/the-maldridge/yp/internal/catalog"
	"github.com/the-maldridge/yp/internal/config"
)

// host is a catalog and the means to run agents for one node of it.
type host struct {
	t   *testing.T
	cat *catalog.Catalog
	cfg config.Agent
}

func newHost(t *testing.T, grace time.Duration, service string) *host {
	h := &host{t: t, cat: catalog.New()}
	ts := httptest.NewServer((&api.API{Catalog: h.cat}).Handler())
	t.Cleanup(ts.Close)
	dir := t.TempDir()
	write(t, dir, "web.yaml", service)
	g := config.Duration(grace)
	h.cfg = config.Agent{Node: "host1", DC: "dc1", ServicesDir: dir, Servers: []string{ts.URL}, RestartGrace: &g,
		Lease: config.Duration(time.Hour), Rescan: config.Duration(time.Minute)}
	return h
}

func (h *host) start() (a *Agent, stop func()) {
	a = New(&h.cfg, nil, slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.Run(ctx); close(done) }()
	stop = func() { cancel(); <-done }
	h.t.Cleanup(stop)
	return a, stop
}

func (h *host) passing() bool {
	in, _ := h.cat.Services(catalog.Query{Service: "web"})
	return len(in) == 1
}

func TestRestartGoesUnnoticed(t *testing.T) {
	h := newHost(t, 600*time.Millisecond, "name: web\ncheck: {type: exec, command: [sleep, '0.05'], interval: 1h}\n")
	_, stop := h.start()
	eventually(t, "registered", h.passing)
	index := h.cat.Index()
	stop()
	h.cat.ExpireLeases(time.Hour)
	_, stop = h.start()
	time.Sleep(900 * time.Millisecond) // longer than the grace
	h.cat.ExpireLeases(time.Hour)
	if !h.passing() || h.cat.Index() != index {
		t.Fatalf("the restart was noticed: passing %v, index %d and then %d", h.passing(), index, h.cat.Index())
	}

	stop() // for good
	h.cat.ExpireLeases(time.Hour)
	if !h.passing() {
		t.Fatal("dropped before the grace was over")
	}
	time.Sleep(700 * time.Millisecond)
	if gone := h.cat.ExpireLeases(time.Hour); len(gone) != 1 {
		t.Fatalf("still there after the grace: %v", gone)
	}
}

func TestWithoutGraceTheNodeGoesAtOnce(t *testing.T) {
	h := newHost(t, 0, "name: web\n")
	_, stop := h.start()
	eventually(t, "registered", h.passing)
	stop()
	if h.passing() {
		t.Fatal("still there")
	}
}

// An agent stopped before it knows how its services are must not say that they
// are unwell, as the one before it knew better.
func TestStoppedWhileStarting(t *testing.T) {
	h := newHost(t, time.Minute, "name: web\n")
	_, stop := h.start()
	eventually(t, "registered", h.passing)
	stop()
	write(t, h.cfg.ServicesDir, "web.yaml", "name: web\ncheck: {type: exec, command: [sleep, '5'], interval: 1h, timeout: 10s}\n")
	_, stop = h.start()
	time.Sleep(100 * time.Millisecond)
	stop()
	if !h.passing() {
		t.Fatal("the node was changed")
	}
}

func TestLeave(t *testing.T) {
	h := newHost(t, time.Minute, "name: web\n")
	h.cfg.Lease = config.Duration(150 * time.Millisecond) // so that it pushes often
	a, stop := h.start()
	eventually(t, "registered", h.passing)
	if err := a.Leave(t.Context()); err != nil || h.passing() {
		t.Fatalf("leave: %v, still there: %v", err, h.passing())
	}
	for range 20 {
		a.Poke()
		time.Sleep(15 * time.Millisecond)
		if h.passing() {
			t.Fatal("the node came back by itself")
		}
	}
	rec := httptest.NewRecorder()
	a.MetricsHandler(nil).ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if !strings.Contains(rec.Body.String(), "\nyp_agent_left 1\n") {
		t.Error("the metrics do not say so")
	}
	stop()
	if h.passing() {
		t.Fatal("stopping the agent brought the node back")
	}
	h.start()
	eventually(t, "back after a restart", h.passing)

	h.cfg.Servers = append(h.cfg.Servers, "http://127.0.0.1:1")
	a, _ = h.start()
	if err := a.Leave(t.Context()); err == nil || !strings.Contains(err.Error(), "127.0.0.1:1") {
		t.Fatalf("a server that was not told: %v", err)
	}
}
