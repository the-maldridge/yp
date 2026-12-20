// Package server assembles the catalog, the HTTP API, lease expiry and
// metrics into a running server.
package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/the-maldridge/yp/internal/api"
	"github.com/the-maldridge/yp/internal/catalog"
	"github.com/the-maldridge/yp/internal/config"
	"github.com/the-maldridge/yp/internal/metrics"
	"github.com/the-maldridge/yp/internal/replica"
	"github.com/the-maldridge/yp/internal/tlsid"
	"github.com/the-maldridge/yp/internal/ui"
)

// Server is one server process for a datacenter.
type Server struct {
	Catalog *catalog.Catalog
	// Expiry, if set, says until when the server's certificate is valid. Set
	// it before serving.
	Expiry func() time.Time
	cfg    *config.Server
	log    *slog.Logger
	// readyAt is when the catalog is taken to be complete.
	readyAt time.Time
	// stopping is closed by Stop.
	stopping chan struct{}
	stopOnce sync.Once
	peers    []*replica.Peer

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

// FollowPeers sets up the copies of the configured peers, which Run then keeps.
// tc is the TLS to use for those that have no CA of their own. Call it before
// Run and before serving.
func (s *Server) FollowPeers(tc *tls.Config) error {
	if len(s.cfg.Peers) == 0 {
		return nil
	}
	if err := os.MkdirAll(s.cfg.StateDir, 0o750); err != nil {
		return err
	}
	for _, p := range s.cfg.Peers {
		tc := tc
		if p.CA != "" {
			if _, err := tlsid.LoadCA(p.CA); err != nil {
				return fmt.Errorf("peer %s: %w", p.DC, err)
			}
			tc = tlsid.CAConfig(p.CA)
		}
		s.peers = append(s.peers, replica.New(p, time.Duration(s.cfg.PeerTTL), s.cfg.StateDir, tc, s.Catalog, s.log))
	}
	return nil
}

func (s *Server) peerStatus() []api.PeerStatus {
	out := make([]api.PeerStatus, len(s.peers))
	for i, p := range s.peers {
		out[i] = p.Status()
	}
	return out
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

// unready says why reads are refused, or "" if they are not.
func (s *Server) unready() string {
	select {
	case <-s.stopping:
		return "stopping"
	default:
	}
	if !s.Ready() {
		return "warming up"
	}
	return ""
}

// ui adds the web pages.
func (s *Server) ui(mux *http.ServeMux) {
	u := &ui.UI{Catalog: s.Catalog, DC: s.cfg.DC, Peers: s.peerStatus, Ready: func() string {
		switch s.unready() {
		case "":
			return ""
		case "stopping":
			return "This server is stopping. Try another one."
		}
		return "This server has just started and its catalog is not complete yet. This page reloads until it is."
	}}
	mux.Handle("/ui/", u.Handler())
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		// Relative, for a proxy that adds a prefix.
		w.Header().Set("Location", "ui/")
		w.WriteHeader(http.StatusFound)
	})
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	if why := s.unready(); why != "" {
		http.Error(w, why, http.StatusServiceUnavailable)
		return
	}
	fmt.Fprintln(w, "ready")
}

// Authorizer returns the registration check.
//
// A write is allowed only when the node's datacenter is this server's, the
// client presented a certificate that verified against the CA, and one of the
// certificate's DNS names speaks for the node (see tlsid.Matcher). Without TLS,
// which is for development only, the certificate is not asked for.
func (s *Server) Authorizer() api.Authorizer {
	m := tlsid.Matcher{
		StripSuffixes:  s.cfg.Identity.StripSuffixes,
		AllowedDomains: s.cfg.Identity.AllowedDomains,
	}
	return func(r *http.Request, dc, node string) error {
		names := tlsid.PeerNames(r.TLS)
		if s.cfg.TLS != nil && len(names) == 0 {
			return errors.New("a verified client certificate is required")
		}
		if dc != s.cfg.DC {
			return fmt.Errorf("%w: node dc %q is not this server's dc %q", api.ErrForbidden, dc, s.cfg.DC)
		}
		if s.cfg.TLS != nil && !m.Match(node, names) {
			return fmt.Errorf("%w: certificate names %v do not match node %q", api.ErrForbidden, names, node)
		}
		return nil
	}
}

// Handler returns the full API (reads and agent writes) plus the web pages,
// /metrics and /ready.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/v1/", (&api.API{Catalog: s.Catalog, DC: s.cfg.DC, Peers: s.peerStatus, Authorize: s.Authorizer(), Ready: s.Ready, Stopping: s.stopping, Answers: &s.answers}).Handler())
	mux.HandleFunc("GET /metrics", s.metrics)
	mux.HandleFunc("GET /ready", s.ready)
	s.ui(mux)
	return mux
}

// PublicHandler returns the read-only API plus the web pages, /metrics and
// /ready, for the plain HTTP listener. It has no write endpoints.
func (s *Server) PublicHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/v1/", (&api.API{Catalog: s.Catalog, DC: s.cfg.DC, Peers: s.peerStatus, Ready: s.Ready, Stopping: s.stopping, Answers: &s.answers}).ReadHandler())
	mux.HandleFunc("GET /metrics", s.metrics)
	mux.HandleFunc("GET /ready", s.ready)
	s.ui(mux)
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

// Run sweeps leases and follows the peers until ctx is done.
func (s *Server) Run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	for _, p := range s.peers {
		wg.Go(func() { p.Run(ctx) })
	}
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
	fmt.Fprintf(w, "# TYPE yp_ready gauge\nyp_ready %d\n", ready)
	fmt.Fprintf(w, "# TYPE yp_catalog_index gauge\nyp_catalog_index %d\n", st.Index)
	fmt.Fprintf(w, "# TYPE yp_catalog_nodes gauge\nyp_catalog_nodes %d\n", st.Nodes)
	fmt.Fprintf(w, "# TYPE yp_catalog_services gauge\nyp_catalog_services %d\n", st.Services)
	fmt.Fprintf(w, "# TYPE yp_catalog_dcs gauge\nyp_catalog_dcs %d\n", len(st.DCs))
	// A datacenter that has lost every node is still there, with none.
	st.DCs[s.cfg.DC] += 0
	for _, p := range s.cfg.Peers {
		st.DCs[p.DC] += 0
	}
	fmt.Fprintf(w, "# TYPE yp_dc_nodes gauge\n")
	for _, dc := range slices.Sorted(maps.Keys(st.DCs)) {
		fmt.Fprintf(w, "yp_dc_nodes{dc=%q} %d\n", dc, st.DCs[dc])
	}
	if peers := s.peerStatus(); len(peers) > 0 {
		for _, m := range []struct {
			name  string
			value func(api.PeerStatus) float64
		}{
			{"yp_peer_up", func(p api.PeerStatus) float64 { return metrics.Bool(p.Up) }},
			{"yp_peer_dead", func(p api.PeerStatus) float64 { return metrics.Bool(p.Dead) }},
			{"yp_peer_age_seconds", func(p api.PeerStatus) float64 { return p.AgeSeconds }},
		} {
			fmt.Fprintf(w, "# TYPE %s gauge\n", m.name)
			for _, p := range peers {
				fmt.Fprintf(w, "%s{dc=%q} %g\n", m.name, p.DC, m.value(p))
			}
		}
	}
	fmt.Fprintf(w, "# TYPE yp_lease_expirations_total counter\nyp_lease_expirations_total %d\n", s.expirations.Load())
	fmt.Fprintf(w, "# TYPE yp_sweeps_total counter\nyp_sweeps_total %d\n", s.sweeps.Load())
	s.answers.WriteMetrics(w)
	metrics.Process(w, s.Expiry)
}
