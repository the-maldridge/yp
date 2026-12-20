package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/the-maldridge/yp/internal/client"
	"github.com/the-maldridge/yp/internal/config"
	"github.com/the-maldridge/yp/internal/model"
)

func warming(d time.Duration) *Server {
	w := config.Duration(d)
	return New(&config.Server{DC: "dc1", DefaultLease: config.Duration(time.Minute), Warmup: &w}, slog.New(slog.DiscardHandler))
}

func status(h http.Handler, method, path, body string) int {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec.Code
}

func TestWarmupRefusesReadsButTakesRegistrations(t *testing.T) {
	s := warming(time.Hour)
	reads := []string{"/ready", "/v1/services?service=web", "/v1/services?service=web&index=1&wait=50ms", "/v1/nodes", "/v1/nodes/dc1/a", "/v1/dcs"}
	if c := status(s.Handler(), "PUT", "/v1/agent/node", `{"name":"a","dc":"dc1","generation":1}`); c != 200 {
		t.Fatalf("registration while warming: %d", c)
	}
	for name, h := range map[string]http.Handler{"agent": s.Handler(), "public": s.PublicHandler()} {
		for _, p := range reads {
			if c := status(h, "GET", p, ""); c != 503 {
				t.Errorf("%s %s while warming: %d", name, p, c)
			}
		}
		if c := status(h, "GET", "/metrics", ""); c != 200 {
			t.Errorf("%s metrics while warming: %d", name, c)
		}
	}
	s.readyAt = time.Now()
	for _, p := range append(reads[:2:2], reads[3:]...) {
		if c := status(s.Handler(), "GET", p, ""); c != 200 {
			t.Errorf("%s when ready: %d", p, c)
		}
	}
}

// A watcher keeps its result while its only server restarts empty and refills.
func TestWatcherNeverSeesARefillingCatalog(t *testing.T) {
	const nodes = 20
	fill := func(s *Server, from, to int) {
		for i := from; i < to; i++ {
			s.Catalog.Upsert(model.Node{Name: fmt.Sprint("n", i), DC: "dc1", Generation: 1,
				Services: []model.Service{{Name: "web", ID: "web"}}})
		}
	}
	var cur atomic.Pointer[http.Handler]
	use := func(s *Server) { h := s.Handler(); cur.Store(&h) }
	first := warming(0)
	fill(first, 0, nodes)
	use(first)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { (*cur.Load()).ServeHTTP(w, r) }))
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := client.New(nil, ts.URL)
	c.Wait = 50 * time.Millisecond
	ch := c.Watch(ctx, client.Query{Service: "web"}, client.WatchOptions{MinBackoff: 10 * time.Millisecond, MaxBackoff: 20 * time.Millisecond})
	if r := <-ch; r.Count != nodes {
		t.Fatalf("first result: %d", r.Count)
	}

	second := warming(400 * time.Millisecond)
	use(second)
	for i := range nodes { // agents renew one by one
		fill(second, i, i+1)
		time.Sleep(10 * time.Millisecond)
	}
	fill(second, nodes, nodes+1) // and one host is new
	select {
	case r := <-ch:
		if r.Count != nodes+1 {
			t.Fatalf("watcher was given %d instances from a refilling catalog", r.Count)
		}
	case <-ctx.Done():
		t.Fatal("watcher never recovered")
	}
}
