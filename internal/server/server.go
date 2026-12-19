// Package server assembles the catalog, the HTTP API, lease expiry and
// metrics into a running server.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"svc/internal/api"
	"svc/internal/catalog"
	"svc/internal/config"
	"svc/internal/tlsid"
)

// Server is one server process for a datacenter.
type Server struct {
	Catalog *catalog.Catalog
	cfg     *config.Server
	log     *slog.Logger
	// readyAt is when the catalog is taken to be complete.
	readyAt time.Time
	// stopping is closed by Stop.
	stopping chan struct{}
	stopOnce sync.Once

	answers     api.Answers
	expirations atomic.Uint64
	sweeps      atomic.Uint64
	lastSweepNS atomic.Int64
}

// New returns a server with an empty catalog.
func New(cfg *config.Server, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	s := &Server{Catalog: catalog.New(), cfg: cfg, log: log, readyAt: time.Now(), stopping: make(chan struct{})}
	if cfg.Warmup != nil {
		s.readyAt = s.readyAt.Add(time.Duration(*cfg.Warmup))
	}
	return s
}

// Stop refuses reads from now on and ends those that are waiting, so that
// watchers move to another server. Call it before shutting down the listeners,
// which otherwise wait for every watch while its client hears of no changes.
// Writes are still accepted.
func (s *Server) Stop() { s.stopOnce.Do(func() { close(s.stopping) }) }

// Ready reports whether the server has been up long enough for every live
// agent to have registered. Until then it accepts registrations but refuses
// reads.
func (s *Server) Ready() bool { return !time.Now().Before(s.readyAt) }

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	select {
	case <-s.stopping:
		http.Error(w, "stopping", http.StatusServiceUnavailable)
		return
	default:
	}
	if !s.Ready() {
		http.Error(w, "warming up", http.StatusServiceUnavailable)
		return
	}
	fmt.Fprintln(w, "ready")
}

// Authorizer returns the registration check, or nil if TLS is not configured
// (development only: registration is then unauthenticated).
//
// A write is allowed only when the client presented a certificate that
// verified against the CA, the node's datacenter is this server's, and one of
// the certificate's DNS names speaks for the node (see tlsid.Matcher).
func (s *Server) Authorizer() api.Authorizer {
	if s.cfg.TLS == nil {
		return nil
	}
	m := tlsid.Matcher{
		StripSuffixes:  s.cfg.Identity.StripSuffixes,
		AllowedDomains: s.cfg.Identity.AllowedDomains,
	}
	return func(r *http.Request, dc, node string) error {
		names := tlsid.PeerNames(r.TLS)
		if len(names) == 0 {
			return errors.New("a verified client certificate is required")
		}
		if dc != s.cfg.DC {
			return fmt.Errorf("%w: node dc %q is not this server's dc %q", api.ErrForbidden, dc, s.cfg.DC)
		}
		if !m.Match(node, names) {
			return fmt.Errorf("%w: certificate names %v do not match node %q", api.ErrForbidden, names, node)
		}
		return nil
	}
}

// Handler returns the full API (reads and agent writes) plus /metrics and /ready.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/v1/", (&api.API{Catalog: s.Catalog, Authorize: s.Authorizer(), Ready: s.Ready, Stopping: s.stopping, Answers: &s.answers}).Handler())
	mux.HandleFunc("GET /metrics", s.metrics)
	mux.HandleFunc("GET /ready", s.ready)
	return mux
}

// PublicHandler returns the read-only API plus /metrics and /ready, for the
// plain HTTP listener. It has no write endpoints.
func (s *Server) PublicHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/v1/", (&api.API{Catalog: s.Catalog, Ready: s.Ready, Stopping: s.stopping, Answers: &s.answers}).ReadHandler())
	mux.HandleFunc("GET /metrics", s.metrics)
	mux.HandleFunc("GET /ready", s.ready)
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
	ready := 0
	if s.Ready() {
		ready = 1
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintf(w, "# TYPE svc_ready gauge\nsvc_ready %d\n", ready)
	fmt.Fprintf(w, "# TYPE svc_catalog_index gauge\nsvc_catalog_index %d\n", st.Index)
	fmt.Fprintf(w, "# TYPE svc_catalog_nodes gauge\nsvc_catalog_nodes %d\n", st.Nodes)
	fmt.Fprintf(w, "# TYPE svc_catalog_services gauge\nsvc_catalog_services %d\n", st.Services)
	fmt.Fprintf(w, "# TYPE svc_catalog_dcs gauge\nsvc_catalog_dcs %d\n", st.DCs)
	fmt.Fprintf(w, "# TYPE svc_lease_expirations_total counter\nsvc_lease_expirations_total %d\n", s.expirations.Load())
	fmt.Fprintf(w, "# TYPE svc_sweeps_total counter\nsvc_sweeps_total %d\n", s.sweeps.Load())
	s.answers.WriteMetrics(w)
}
