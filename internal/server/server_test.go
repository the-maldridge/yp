package server

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"svc/internal/catalog"
	"svc/internal/config"
	"svc/internal/model"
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
	if !strings.Contains(rec.Body.String(), "svc_lease_expirations_total 1") {
		t.Fatalf("metrics:\n%s", rec.Body)
	}
}

func catalogQuery() catalog.Query { return catalog.Query{Service: "web", AnyHealth: true} }
