package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/the-maldridge/yp/internal/catalog"
	"github.com/the-maldridge/yp/internal/client"
	"github.com/the-maldridge/yp/internal/config"
	"github.com/the-maldridge/yp/internal/model"
	"github.com/the-maldridge/yp/internal/tlsid"
	"github.com/the-maldridge/yp/internal/tlsid/tlstest"
)

// remote is a server of dc2 that can be cut off.
type remote struct {
	*Server
	ts   *httptest.Server
	down atomic.Bool
	hits atomic.Int64
}

func newRemote(t *testing.T) *remote {
	r := &remote{Server: New(&config.Server{DC: "dc2"}, slog.New(slog.DiscardHandler))}
	h := r.Handler()
	r.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if r.down.Load() {
			panic(http.ErrAbortHandler)
		}
		r.hits.Add(1)
		h.ServeHTTP(w, req)
	}))
	t.Cleanup(r.ts.Close)
	return r
}

func (r *remote) cut() { r.down.Store(true); r.ts.CloseClientConnections() }

func (r *remote) put(t *testing.T, name string, gen uint64) {
	t.Helper()
	if _, err := r.Catalog.Upsert(model.Node{Name: name, DC: "dc2", Generation: gen, Services: []model.Service{{Name: "web", ID: "web"}}}); err != nil {
		t.Fatal(err)
	}
}

// local starts a server of dc1 that follows the given ones. stop ends it as
// main does.
func local(t *testing.T, dir string, ttl time.Duration, peers ...*remote) (s *Server, stop func()) {
	t.Helper()
	cfg := &config.Server{DC: "dc1", StateDir: dir, PeerTTL: config.Duration(ttl),
		SweepInterval: config.Duration(10 * time.Millisecond), DefaultLease: config.Duration(50 * time.Millisecond)}
	p := config.Peer{DC: "dc2"}
	for _, r := range peers {
		p.Servers = append(p.Servers, r.ts.URL+"/")
	}
	cfg.Peers = []config.Peer{p}
	return startLocal(t, cfg)
}

func startLocal(t *testing.T, cfg *config.Server) (*Server, func()) {
	t.Helper()
	s := New(cfg, slog.New(slog.DiscardHandler))
	s.Catalog.Spacing = 0
	if err := s.FollowPeers(nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	stop := func() { cancel(); <-done }
	t.Cleanup(stop)
	return s, stop
}

func list(s *Server, dc string) string {
	in, _ := s.Catalog.Services(catalog.Query{Service: "web", DC: dc, AnyHealth: true})
	var out []string
	for _, i := range in {
		out = append(out, i.Node)
	}
	return strings.Join(out, " ")
}

func within(t *testing.T, d time.Duration, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(d); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("never happened: %s", what)
		}
	}
}

func TestPeerIsFollowed(t *testing.T) {
	t.Parallel()
	r := newRemote(t)
	r.put(t, "a", 1)
	s, _ := local(t, t.TempDir(), time.Minute, r)
	has := func(want string) func() bool { return func() bool { return list(s, "dc2") == want } }
	within(t, 3*time.Second, "a", has("a"))
	time.Sleep(200 * time.Millisecond) // four leases, which are not ours to end
	if !has("a")() {
		t.Fatal("a copied node expired")
	}
	r.put(t, "b", 1)
	within(t, 3*time.Second, "a b", has("a b"))
	r.Catalog.Delete("dc2", "a", 5)
	within(t, 3*time.Second, "b", has("b"))

	// What the API makes of it.
	s.Catalog.Upsert(model.Node{Name: "l", DC: "dc1", Generation: 1, LeaseMS: 60000, Services: []model.Service{{Name: "web", ID: "web"}}})
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	for dc, want := range map[string]int{"": 1, "dc1": 1, "dc2": 1, "any": 2, "dc3": 0} {
		got, err := client.New(nil, ts.URL).Get(t.Context(), client.Query{Service: "web", DC: dc}, time.Second)
		if err != nil || got.Count != want {
			t.Errorf("dc=%s: %+v %v", dc, got, err)
		}
		var ns struct{ Nodes []model.Node }
		resp, err := http.Get(ts.URL + "/v1/nodes?dc=" + dc)
		if err == nil {
			json.NewDecoder(resp.Body).Decode(&ns)
			resp.Body.Close()
		}
		if len(ns.Nodes) != want {
			t.Errorf("nodes, dc=%s: %+v %v", dc, ns, err)
		}
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	for _, want := range []string{`yp_peer_up{dc="dc2"} 1`, `yp_peer_dead{dc="dc2"} 0`, `yp_dc_nodes{dc="dc2"} 1`, `yp_peer_age_seconds{dc="dc2"} `} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("no %s in\n%s", want, rec.Body)
		}
	}
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/v1/dcs", nil))
	if b := rec.Body.String(); !strings.Contains(b, `"dcs":["dc1","dc2"]`) || !strings.Contains(b, `"up":true`) {
		t.Error(b)
	}
	// Copies are not passed on.
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/v1/replica", nil))
	if b := rec.Body.String(); strings.Contains(b, `"dc2"`) || !strings.Contains(b, `"l"`) {
		t.Error(b)
	}
}

func TestPeerFailover(t *testing.T) {
	t.Parallel()
	a, b := newRemote(t), newRemote(t)
	a.put(t, "x", 7)
	a.put(t, "y", 7)
	b.put(t, "x", 3) // has seen older heartbeats
	b.put(t, "y", 3)
	s, _ := local(t, t.TempDir(), time.Minute, a, b)
	within(t, 3*time.Second, "x y", func() bool { return list(s, "dc2") == "x y" })
	first, second := a, b
	if b.hits.Load() > 0 {
		first, second = b, a
	}
	index := s.Catalog.Index()
	first.cut()
	within(t, 3*time.Second, "a move", func() bool { return second.hits.Load() > 1 })
	if s.Catalog.Index() != index {
		t.Fatal("a move changed something")
	}
	second.Catalog.ExpireLeases(-time.Second)
	within(t, 3*time.Second, "both gone", func() bool { return list(s, "dc2") == "" })
	if !s.peerStatus()[0].Up {
		t.Fatal("not up")
	}
}

func TestDeadDatacenterIsDroppedAfterTTL(t *testing.T) {
	t.Parallel()
	a, b := newRemote(t), newRemote(t)
	a.put(t, "x", 1)
	b.put(t, "x", 1)
	dir := t.TempDir()
	const ttl = 1500 * time.Millisecond
	s, _ := local(t, dir, ttl, a, b)
	has := func(want string) func() bool { return func() bool { return list(s, "dc2") == want } }
	within(t, 3*time.Second, "x", has("x"))
	time.Sleep(ttl + 500*time.Millisecond) // idle, but reachable
	if !has("x")() {
		t.Fatal("an idle datacenter was dropped")
	}
	// One server is enough to keep it.
	a.cut()
	time.Sleep(ttl + 500*time.Millisecond)
	if !has("x")() {
		t.Fatal("dropped though a server was left")
	}
	start := time.Now()
	b.cut()
	within(t, time.Second, "down", func() bool { return !s.peerStatus()[0].Up })
	if !has("x")() {
		t.Fatal("dropped at once")
	}
	within(t, 2*ttl, "dropped", has(""))
	if d := time.Since(start); d < ttl/2 {
		t.Fatalf("dropped after %v", d)
	}
	if st := s.peerStatus()[0]; !st.Dead || st.Up {
		t.Fatalf("%+v", st)
	}
	if left, _ := filepath.Glob(dir + "/*"); len(left) != 0 {
		t.Fatalf("a dead datacenter is still saved: %v", left)
	}
	// The same server process, whose feed we knew, has changed nothing since.
	b.down.Store(false)
	within(t, 8*time.Second, "back", has("x"))
	if st := s.peerStatus()[0]; st.Dead || !st.Up {
		t.Fatalf("%+v", st)
	}
}

// The pause after a change and the wait for the next one must together be
// shorter than the ttl.
func TestShortTTLKeepsADatacenterAfterAChange(t *testing.T) {
	t.Parallel()
	r := newRemote(t)
	r.put(t, "x", 1)
	const ttl = 900 * time.Millisecond
	s, _ := local(t, t.TempDir(), ttl, r)
	within(t, 3*time.Second, "x", func() bool { return list(s, "dc2") == "x" })
	for end := time.Now().Add(2 * ttl); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if list(s, "dc2") != "x" || s.peerStatus()[0].Dead {
			t.Fatal("a reachable datacenter was dropped")
		}
	}
}

func TestSavedCopySurvivesARestart(t *testing.T) {
	t.Parallel()
	r := newRemote(t)
	r.put(t, "x", 1)
	dir := t.TempDir()
	s, stop := local(t, dir, time.Minute, r)
	within(t, 3*time.Second, "x", func() bool { return list(s, "dc2") == "x" })
	stop()
	r.cut()
	s, stop = local(t, dir, time.Minute, r)
	if list(s, "dc2") != "x" || s.peerStatus()[0].Up {
		t.Fatalf("%q %+v", list(s, "dc2"), s.peerStatus())
	}
	stop()
	// Time spent not running counts.
	files, _ := filepath.Glob(dir + "/*")
	if len(files) != 1 {
		t.Fatal(files)
	}
	then := time.Now().Add(-59 * time.Second)
	os.Chtimes(files[0], then, then)
	s, stop = local(t, dir, time.Minute, r)
	if list(s, "dc2") != "x" {
		t.Fatal("not loaded")
	}
	within(t, 4*time.Second, "dropped when the minute is over", func() bool { return list(s, "dc2") == "" })
	stop()
	// Too old from the start, or damaged.
	os.WriteFile(files[0], []byte(`{"dc":"dc2","nodes":[{"name":"x","dc":"dc2"}]}`), 0o600)
	os.Chtimes(files[0], then.Add(-time.Minute), then.Add(-time.Minute))
	s, stop = local(t, dir, time.Minute, r)
	if len(s.Catalog.DCs()) != 0 {
		t.Fatal("an old copy was used")
	}
	stop()
	os.WriteFile(files[0], []byte(`{"dc":`), 0o600)
	r.down.Store(false)
	s, _ = local(t, dir, time.Minute, r)
	within(t, 3*time.Second, "recovery from a damaged file", func() bool { return list(s, "dc2") == "x" })
}

func TestWrongPeerIsRefused(t *testing.T) {
	t.Parallel()
	r := newRemote(t)
	r.put(t, "x", 1)
	r.hits.Store(0)
	s, _ := startLocal(t, &config.Server{DC: "dc1", StateDir: t.TempDir(), PeerTTL: config.Duration(time.Minute), SweepInterval: config.Duration(time.Second),
		Peers: []config.Peer{{DC: "dc3", Servers: []string{r.ts.URL}}}})
	within(t, 3*time.Second, "two tries", func() bool { return r.hits.Load() >= 2 })
	if len(s.Catalog.DCs()) != 0 || s.peerStatus()[0].Up {
		t.Fatalf("%v %+v", s.Catalog.DCs(), s.peerStatus())
	}
}

// A warming server must not empty the copies that others hold.
func TestWarmingPeerIsNotCopied(t *testing.T) {
	w := warming(time.Hour)
	if c := status(w.Handler(), "GET", "/v1/replica", ""); c != 503 {
		t.Fatal(c)
	}
}

func TestOnlyOwnNodesRegister(t *testing.T) {
	s := New(&config.Server{DC: "dc1"}, nil)
	for dc, want := range map[string]int{"dc1": 200, "dc2": 403} {
		if c := status(s.Handler(), "PUT", "/v1/agent/node", fmt.Sprintf(`{"name":"a","dc":%q,"generation":1}`, dc)); c != want {
			t.Errorf("%s: %d", dc, c)
		}
	}
}

func TestPeerWithItsOwnCA(t *testing.T) {
	t.Parallel()
	ca, other := tlstest.NewCA(t, "dc2 ca"), tlstest.NewCA(t, "other ca")
	files := ca.Issue(t, t.TempDir(), "localhost")
	wrong := other.Issue(t, t.TempDir(), "localhost")
	rl, err := tlsid.NewReloader(files, nil)
	if err != nil {
		t.Fatal(err)
	}
	remote := New(&config.Server{DC: "dc2"}, nil)
	remote.Catalog.Upsert(model.Node{Name: "x", DC: "dc2", Generation: 1, Services: []model.Service{{Name: "web", ID: "web"}}})
	ts := httptest.NewUnstartedServer(remote.Handler())
	ts.TLS = rl.ServerConfig()
	ts.StartTLS()
	defer ts.Close()
	start := func(ca string) *Server {
		s, _ := startLocal(t, &config.Server{DC: "dc1", StateDir: t.TempDir(), PeerTTL: config.Duration(time.Minute), SweepInterval: config.Duration(time.Second),
			Peers: []config.Peer{{DC: "dc2", CA: ca, Servers: []string{strings.Replace(ts.URL, "127.0.0.1", "localhost", 1)}}}})
		return s
	}
	good, bad := start(files.CA), start(wrong.CA)
	within(t, 3*time.Second, "x", func() bool { return list(good, "dc2") == "x" })
	time.Sleep(300 * time.Millisecond)
	if list(bad, "dc2") != "" {
		t.Fatal("a server of another CA was believed")
	}
}
