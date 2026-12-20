package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/the-maldridge/yp/internal/catalog"
	"github.com/the-maldridge/yp/internal/config"
	"github.com/the-maldridge/yp/internal/model"
)

func TestLeaseExpiryEndToEnd(t *testing.T) {
	s := New(&config.Server{
		DC: "dc1", DefaultLease: config.Duration(time.Hour),
		SweepInterval: config.Duration(10 * time.Millisecond), TombstoneTTL: config.Duration(time.Hour),
	}, nil)
	n := model.Node{Name: "a", DC: "dc1", Generation: 1, LeaseMS: 100,
		Services: []model.Service{{Name: "web", ID: "web"}}}
	s.Catalog.Upsert(n)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)

	deadline := time.Now().Add(3 * time.Second)
	for {
		if r, _ := s.Catalog.Services(catalogQuery()); len(r) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("node never expired")
		}
		time.Sleep(10 * time.Millisecond)
	}

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if !strings.Contains(rec.Body.String(), "yp_lease_expirations_total 1") {
		t.Fatalf("metrics:\n%s", rec.Body)
	}
}

func catalogQuery() catalog.Query { return catalog.Query{Service: "web", AnyHealth: true} }

func TestWebPages(t *testing.T) {
	s := New(&config.Server{DC: "dc1"}, nil)
	for name, h := range map[string]http.Handler{"agent": s.Handler(), "public": s.PublicHandler()} {
		for path, want := range map[string]int{"/": 302, "/ui/": 200, "/ui/nodes": 200, "/nothing": 404} {
			if c := status(h, "GET", path, ""); c != want {
				t.Errorf("%s %s: %d", name, path, c)
			}
		}
		if c := status(h, "POST", "/ui/", ""); c != 405 {
			t.Errorf("%s: POST: %d", name, c)
		}
	}
	s.Stop()
	if c := status(s.Handler(), "GET", "/ui/", ""); c != 503 {
		t.Errorf("stopping: %d", c)
	}
}

func TestMetricsCountDatacentersWithoutNodes(t *testing.T) {
	s := New(&config.Server{DC: "dc1", Peers: []config.Peer{{DC: "dc2"}}}, nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	for _, want := range []string{`yp_dc_nodes{dc="dc1"} 0`, `yp_dc_nodes{dc="dc2"} 0`, "yp_catalog_dcs 0"} {
		if !strings.Contains(rec.Body.String(), "\n"+want+"\n") {
			t.Errorf("no %s in\n%s", want, rec.Body)
		}
	}
}
