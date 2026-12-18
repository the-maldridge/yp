// Package server assembles the catalog, the HTTP API, lease expiry and
// metrics into a running server.
package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"svc/internal/api"
	"svc/internal/catalog"
	"svc/internal/config"
)

// Server is one server process for a datacenter.
type Server struct {
	Catalog *catalog.Catalog
	cfg     *config.Server
	log     *slog.Logger

	expirations atomic.Uint64
	sweeps      atomic.Uint64
	lastSweepNS atomic.Int64
}

// New returns a server with an empty catalog.
func New(cfg *config.Server, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{Catalog: catalog.New(), cfg: cfg, log: log}
}

// Handler returns the API plus /metrics.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/v1/", (&api.API{Catalog: s.Catalog}).Handler())
	mux.HandleFunc("GET /metrics", s.metrics)
	return mux
}

// Sweep expires leases once and drops old tombstones. It is called by Run and
// is exposed so tests can drive it.
func (s *Server) Sweep() []string {
	expired := s.Catalog.ExpireLeases(time.Duration(s.cfg.DefaultLease))
	s.Catalog.Sweep(time.Duration(s.cfg.TombstoneTTL))
	s.expirations.Add(uint64(len(expired)))
	s.sweeps.Add(1)
	s.lastSweepNS.Store(time.Now().UnixNano())
	for _, n := range expired {
		s.log.Warn("lease expired", "node", n)
	}
	return expired
}

// Run sweeps leases until ctx is done.
func (s *Server) Run(ctx context.Context) {
	t := time.NewTicker(time.Duration(s.cfg.SweepInterval))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Sweep()
		}
	}
}

func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	st := s.Catalog.Stats()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintf(w, "# TYPE svc_catalog_index gauge\nsvc_catalog_index %d\n", st.Index)
	fmt.Fprintf(w, "# TYPE svc_catalog_nodes gauge\nsvc_catalog_nodes %d\n", st.Nodes)
	fmt.Fprintf(w, "# TYPE svc_catalog_services gauge\nsvc_catalog_services %d\n", st.Services)
	fmt.Fprintf(w, "# TYPE svc_catalog_dcs gauge\nsvc_catalog_dcs %d\n", st.DCs)
	fmt.Fprintf(w, "# TYPE svc_lease_expirations_total counter\nsvc_lease_expirations_total %d\n", s.expirations.Load())
	fmt.Fprintf(w, "# TYPE svc_sweeps_total counter\nsvc_sweeps_total %d\n", s.sweeps.Load())
}
