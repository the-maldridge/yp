// Command ypload measures how fast a failure converges across a fleet.
//
// It runs many simulated agents, each with its own TLS identity, its own
// connections, heartbeats and a watch on one service, against embedded
// servers (all in this process, which skews results) or external ones. It then
// causes a failure and times how long until every watcher has seen it.
//
// A large fleet can be split over several processes and hosts. Give each its
// own -prefix and share of -agents, the same -total, and -inject=false to all
// but one. With -at stdin each prints READY and then waits to be told, as unix
// nanoseconds, the instant at which to act; all of them measure from it, so
// their clocks must agree.
//
// A fleet can also span datacenters. Each process then belongs to one of them,
// given by -dc, -urls and -total, and -watch-dc any makes its agents watch all.
//
// Simulated agents use the real HTTP protocol and the real client, not the
// agent's file loading or health checking.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/the-maldridge/yp/internal/client"
	"github.com/the-maldridge/yp/internal/config"
	"github.com/the-maldridge/yp/internal/model"
	"github.com/the-maldridge/yp/internal/server"
	"github.com/the-maldridge/yp/internal/tlsid"
	"github.com/the-maldridge/yp/internal/tlsid/devca"
)

type options struct {
	agents      int
	servers     int
	urls        string
	caCert      string
	caKey       string
	genCA       string
	serverNames string
	lease       time.Duration
	sweep       time.Duration
	services    int
	scenario    string
	duration    time.Duration
	readyWait   time.Duration
	hold        time.Duration
	rate        float64
	useTLS      bool
	decodeEvery int
	registerPar int
	prefix      string
	total       int
	dc          string
	watchDC     string
	watchTotal  int
	inject      bool
	at          string
	out         string
}

func main() {
	var o options
	flag.IntVar(&o.agents, "agents", 1000, "number of simulated agents (nodes)")
	flag.IntVar(&o.servers, "servers", 3, "embedded servers to start (ignored with -urls)")
	flag.StringVar(&o.urls, "urls", "", "comma-separated URLs of external servers")
	flag.StringVar(&o.caCert, "ca-cert", "", "CA certificate that external servers trust (with -urls and tls)")
	flag.StringVar(&o.caKey, "ca-key", "", "CA private key used to issue agent certificates")
	flag.StringVar(&o.genCA, "gen-ca", "", "write a new test CA (ca.pem, ca.key) into this directory and exit")
	flag.StringVar(&o.serverNames, "server-names", "", "with -gen-ca: also write server.crt and server.key valid for these comma-separated DNS names or IPs")
	flag.DurationVar(&o.lease, "lease", 30*time.Second, "agent lease; renewals run at a third of it")
	flag.DurationVar(&o.sweep, "sweep", time.Second, "embedded server lease sweep interval")
	flag.IntVar(&o.services, "services", 5, "services per node; the first, web, is the watched one")
	flag.StringVar(&o.scenario, "scenario", "health", "health | death | churn | steady")
	flag.DurationVar(&o.duration, "duration", 30*time.Second, "steady and churn scenario length")
	flag.Float64Var(&o.rate, "rate", 1, "churn scenario: health changes per second")
	flag.DurationVar(&o.hold, "hold", 70*time.Second, "keep measuring this long after the scenario, to catch leases that expire because renewals were starved")
	flag.DurationVar(&o.readyWait, "ready-timeout", 3*time.Minute, "fail unless the whole fleet is registered and watching within this")
	flag.BoolVar(&o.useTLS, "tls", true, "use mTLS (embedded servers always can; external needs -ca-cert/-ca-key)")
	flag.IntVar(&o.decodeEvery, "decode-every", 0, "have every Nth agent decompress and parse its results, reported separately and compared with a server's at the end (0: none, 1: all)")
	flag.IntVar(&o.registerPar, "register-par", 256, "parallel registrations during setup")
	flag.StringVar(&o.prefix, "prefix", "h", "node name prefix; must differ between processes sharing a fleet")
	flag.IntVar(&o.total, "total", 0, "agents in the whole fleet, over all processes (0: just this one's)")
	flag.StringVar(&o.dc, "dc", "dc1", "datacenter of the agents and their servers")
	flag.StringVar(&o.watchDC, "watch-dc", "", "datacenter to watch, or any (default: the servers' own)")
	flag.IntVar(&o.watchTotal, "watch-total", 0, "instances that a watcher should see before the failure, if other datacenters add to -total")
	flag.BoolVar(&o.inject, "inject", true, "cause the failure in this process; false only observes")
	flag.StringVar(&o.at, "at", "", "when to act: an RFC 3339 time, or stdin to read unix nanoseconds once ready (default: 2s after ready)")
	flag.StringVar(&o.out, "out", "", "also write the measurements as JSON to this file")
	flag.Parse()
	if o.total == 0 {
		o.total = o.agents
	}
	if o.watchTotal == 0 {
		o.watchTotal = o.total
	}

	if o.genCA != "" {
		if err := writeCA(o.genCA, o.serverNames); err != nil {
			fatal(err)
		}
		return
	}
	if err := run(o); err != nil {
		fatal(err)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "ypload:", err)
	os.Exit(1)
}

func writeCA(dir, serverNames string) error {
	ca, err := devca.New("ypload test ca")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := ca.Write(filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca.key")); err != nil {
		return err
	}
	fmt.Printf("wrote %s/ca.pem and ca.key\n", dir)
	if serverNames == "" {
		return nil
	}
	var dns []string
	var ips []net.IP
	for _, n := range strings.Split(serverNames, ",") {
		n = strings.TrimSpace(n)
		if ip := net.ParseIP(n); ip != nil {
			ips = append(ips, ip)
		} else if n != "" {
			dns = append(dns, n)
		}
	}
	if len(dns) == 0 {
		dns = []string{"ypload-server.dc1.example.net"} // a certificate needs one DNS name
	}
	iss, err := ca.Issue(dns, ips)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "server.crt"), iss.CertPEM, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "server.key"), iss.KeyPEM, 0o600); err != nil {
		return err
	}
	fmt.Printf("wrote %s/server.crt and server.key for DNS=%v IP=%v\n", dir, dns, ips)
	return nil
}

func raiseFDLimit() {
	var l syscall.Rlimit
	if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &l) == nil && l.Cur < l.Max {
		l.Cur = l.Max
		syscall.Setrlimit(syscall.RLIMIT_NOFILE, &l)
	}
	if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &l) == nil {
		fmt.Printf("file descriptor limit: %d\n", l.Cur)
	}
}

// agent is one simulated host.
type agent struct {
	i      int
	name   string
	cl     *client.Client
	gen    atomic.Uint64
	decode bool
	mu     sync.Mutex
	node   model.Node
	events []event
	list   []model.Instance   // latest result, if decoded
	cancel context.CancelFunc // stops this agent's heartbeats
}

type harness struct {
	o       options
	servers []string
	ca      *devca.CA
	pool    *x509.CertPool
	embed   []*server.Server

	beatOK, beatErr, watchErr atomic.Uint64
	latMu                     sync.Mutex
	beats, handshakes         []sample
}

func (o options) validate() error {
	switch o.scenario {
	case "health", "death", "steady":
	case "churn":
		if o.rate <= 0 || o.changes() < 1 {
			return errors.New("churn needs a -rate and -duration that make at least one change")
		}
		if o.inject && o.changes() > o.agents {
			return fmt.Errorf("churn needs %d agents in the injecting process, one per change; it has %d", o.changes(), o.agents)
		}
	default:
		return fmt.Errorf("unknown scenario %q", o.scenario)
	}
	if o.agents < 1 || o.total < o.agents {
		return fmt.Errorf("-total %d is less than -agents %d", o.total, o.agents)
	}
	return nil
}

// changes is how many health changes a churn run makes.
func (o options) changes() int { return int(o.duration.Seconds() * o.rate) }

// step is the time between churn changes.
func (o options) step() time.Duration { return time.Duration(float64(time.Second) / o.rate) }

func run(o options) error {
	if err := o.validate(); err != nil {
		return err
	}
	raiseFDLimit()
	h := &harness{o: o}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := h.setupServers(ctx); err != nil {
		return err
	}
	fmt.Printf("agents=%d total=%d servers=%d tls=%v lease=%v scenario=%s\n", o.agents, o.total, len(h.servers), o.useTLS, o.lease, o.scenario)

	agents, err := h.makeAgents()
	if err != nil {
		return err
	}

	// Each agent heartbeats from the moment it registers, as a real one does,
	// so that leases survive however long the rest of the fleet takes.
	start := time.Now()
	h.registerAll(ctx, agents)
	fmt.Printf("registered %d agents on %d servers in %v (%d errors, left to heartbeats)\n",
		o.agents, len(h.servers), time.Since(start).Round(time.Millisecond), h.beatErr.Load())

	// Watch only once every server has the whole fleet. Earlier, each arriving
	// node would be another full result to every watcher.
	deadline := start.Add(o.readyWait)
	if err := h.awaitFleet(ctx, agents[0], deadline); err != nil {
		return err
	}
	fmt.Printf("all %d nodes registered after %v\n", o.total, time.Since(start).Round(time.Millisecond))
	for _, a := range agents {
		go h.watch(ctx, a)
	}
	if err := awaitWatchers(agents, o.watchTotal, deadline); err != nil {
		return err
	}
	fmt.Printf("READY: %d watchers hold the full result after %v\n", o.agents, time.Since(start).Round(time.Millisecond))

	t0, err := o.instant()
	if err != nil {
		return err
	}
	res := &result{Prefix: o.prefix, Scenario: o.scenario, Agents: o.agents, Total: o.total, T0: t0.UnixNano()}
	res.ExpiredFrom = h.expirations(ctx, agents[0])
	time.Sleep(time.Until(t0))
	h.beatOK.Store(0)
	h.beatErr.Store(0)
	h.watchErr.Store(0)
	h.latMu.Lock()
	h.beats, h.handshakes = nil, nil
	h.latMu.Unlock()

	// Every process stops at the same instant, so none withdraws its agents
	// while another is still measuring.
	want, from := o.watchTotal, t0
	switch o.scenario {
	case "health":
		want--
		if o.inject {
			h.setHealth(ctx, agents[0], model.Critical)
		}
	case "death":
		want--
		if o.inject {
			agents[0].cancel()
		}
	case "churn":
		from = t0.Add(o.duration)
		if o.inject {
			h.churn(ctx, agents, t0, from)
		}
		time.Sleep(time.Until(from))
	case "steady":
		time.Sleep(o.duration)
	}
	end := t0.Add(o.hold)
	if o.scenario == "churn" || o.scenario == "steady" {
		end = end.Add(o.duration)
	}
	time.Sleep(time.Until(end))

	res.ExpiredTo = h.expirations(ctx, agents[0])
	if res.WrongLists, err = h.wrongLists(ctx, agents); err != nil {
		return err
	}
	return h.report(res, agents, want, t0, from)
}

// instant returns when to act.
func (o options) instant() (time.Time, error) {
	var t time.Time
	switch o.at {
	case "":
		return time.Now().Add(2 * time.Second), nil
	case "stdin":
		var ns int64
		if _, err := fmt.Fscan(os.Stdin, &ns); err != nil {
			return t, fmt.Errorf("reading the instant from stdin: %w", err)
		}
		t = time.Unix(0, ns)
	default:
		var err error
		if t, err = time.Parse(time.RFC3339Nano, o.at); err != nil {
			return t, err
		}
	}
	if time.Until(t) <= 0 {
		return t, fmt.Errorf("the instant %v passed before this process was ready", t)
	}
	return t, nil
}

func (h *harness) setHealth(ctx context.Context, a *agent, v model.Health) {
	a.mu.Lock()
	// The slice is shared with pushes in flight, so replace it.
	a.node.Services = append([]model.Service(nil), a.node.Services...)
	a.node.Services[0].Health = v
	a.mu.Unlock()
	go h.pushAll(ctx, a)
}

// churn fails one more agent at each step from t0, and restores them all at end.
func (h *harness) churn(ctx context.Context, agents []*agent, t0, end time.Time) {
	failed := agents[:h.o.changes()]
	for k, a := range failed {
		time.Sleep(time.Until(t0.Add(time.Duration(k) * h.o.step())))
		h.setHealth(ctx, a, model.Critical)
	}
	time.Sleep(time.Until(end))
	for _, a := range failed {
		h.setHealth(ctx, a, model.Passing)
	}
}

// scrape reads one metric from a server.
func scrape(ctx context.Context, c *http.Client, server, name string) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server+"/metrics", nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, name+" "); ok {
			return strconv.ParseInt(v, 10, 64)
		}
	}
	return 0, fmt.Errorf("%s: no metric %s", server, name)
}

// expirations returns each server's count of expired leases, -1 if unknown.
func (h *harness) expirations(ctx context.Context, a *agent) []int64 {
	out := make([]int64, len(h.servers))
	for i, s := range h.servers {
		v, err := scrape(ctx, a.cl.HTTP, s, "yp_lease_expirations_total")
		if err != nil {
			fmt.Fprintln(os.Stderr, "ypload:", err)
			v = -1
		}
		out[i] = v
	}
	return out
}

// awaitFleet waits until every server holds exactly the whole fleet.
func (h *harness) awaitFleet(ctx context.Context, a *agent, deadline time.Time) error {
	for {
		var got []int64
		full := true
		for _, s := range h.servers {
			n, err := scrape(ctx, a.cl.HTTP, s, fmt.Sprintf("yp_dc_nodes{dc=%q}", h.o.dc))
			if err != nil {
				n = -1
			}
			got = append(got, n)
			full = full && n == int64(h.o.total)
		}
		if full {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("fleet not registered in time: servers hold %v of %d nodes", got, h.o.total)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// awaitWatchers waits until every watcher here holds the full result.
func awaitWatchers(agents []*agent, total int, deadline time.Time) error {
	for {
		ready := 0
		for _, a := range agents {
			a.mu.Lock()
			if n := len(a.events); n > 0 && a.events[n-1].count == total {
				ready++
			}
			a.mu.Unlock()
		}
		if ready == len(agents) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("only %d of %d watchers hold the full result in time", ready, len(agents))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// transport observes one agent's requests. It notes when the agent's watch
// loses its server and when it is next answered, and times TLS handshakes.
// Unless the agent decodes, it also asks for gzip itself, which stops net/http
// decompressing the response: on a host standing in for hundreds, that work
// would swamp what is being measured.
type transport struct {
	http.RoundTripper
	h    *harness
	a    *agent
	lost atomic.Bool
}

func (t *transport) RoundTrip(r *http.Request) (*http.Response, error) {
	var start time.Time
	r = r.WithContext(httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{
		TLSHandshakeStart: func() { start = time.Now() },
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if err == nil {
				t.h.sample(&t.h.handshakes, start)
			}
		},
	}))
	if r.URL.Path != "/v1/services" {
		return t.RoundTripper.RoundTrip(r)
	}
	if !t.a.decode {
		r.Header = r.Header.Clone()
		r.Header.Set("Accept-Encoding", "gzip")
	}
	resp, err := t.RoundTripper.RoundTrip(r)
	switch {
	case err == nil && resp.StatusCode == http.StatusOK:
		// The client reports a result only if it differs from the last, so
		// an unchanged one after an outage has to be noted here.
		if n, cerr := strconv.Atoi(resp.Header.Get("X-YP-Count")); cerr == nil && t.lost.Swap(false) {
			t.a.saw(time.Now(), n)
		}
	case r.Context().Err() == nil:
		t.h.watchErr.Add(1)
		if !t.lost.Swap(true) {
			t.a.saw(time.Now(), lost)
		}
	}
	return resp, err
}

func (a *agent) saw(at time.Time, count int) {
	a.mu.Lock()
	a.events = append(a.events, event{at.UnixNano(), count})
	a.mu.Unlock()
}

// sample records how long something that began at start has taken.
func (h *harness) sample(to *[]sample, start time.Time) {
	s := sample{start.UnixNano(), time.Since(start)}
	h.latMu.Lock()
	*to = append(*to, s)
	h.latMu.Unlock()
}

func (h *harness) setupServers(ctx context.Context) error {
	o := h.o
	if o.urls != "" {
		h.servers = strings.Split(o.urls, ",")
		if o.useTLS {
			if o.caCert == "" || o.caKey == "" {
				return errors.New("external servers with tls need -ca-cert and -ca-key (see -gen-ca)")
			}
			ca, err := devca.Load(o.caCert, o.caKey)
			if err != nil {
				return err
			}
			h.setCA(ca)
		}
		return nil
	}
	if o.useTLS {
		ca, err := devca.New("ypload ca")
		if err != nil {
			return err
		}
		h.setCA(ca)
	}
	dir, err := os.MkdirTemp("", "ypload")
	if err != nil {
		return err
	}
	for i := 0; i < o.servers; i++ {
		cfg := &config.Server{
			DC: o.dc, DefaultLease: config.Duration(o.lease), SweepInterval: config.Duration(o.sweep),
			TombstoneTTL: config.Duration(10 * time.Minute),
			Identity:     config.Identity{StripSuffixes: []string{"-mgmt"}},
		}
		srvHTTP := &http.Server{}
		scheme := "http"
		if o.useTLS {
			iss, err := h.ca.Issue([]string{fmt.Sprintf("server%d.dc1.example.net", i)}, []net.IP{net.IPv4(127, 0, 0, 1)})
			if err != nil {
				return err
			}
			files := tlsid.Files{Cert: filepath.Join(dir, fmt.Sprint("s", i, ".crt")), Key: filepath.Join(dir, fmt.Sprint("s", i, ".key")), CA: filepath.Join(dir, "ca.pem")}
			os.WriteFile(files.Cert, iss.CertPEM, 0o600)
			os.WriteFile(files.Key, iss.KeyPEM, 0o600)
			os.WriteFile(files.CA, h.ca.PEM, 0o600)
			cfg.TLS = &files
			rl, err := tlsid.NewReloader(files, slog.New(slog.DiscardHandler))
			if err != nil {
				return err
			}
			srvHTTP.TLSConfig = rl.ServerConfig()
			scheme = "https"
		}
		s := server.New(cfg, slog.New(slog.DiscardHandler))
		srvHTTP.Handler = s.Handler()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		go s.Run(ctx)
		if o.useTLS {
			go srvHTTP.ServeTLS(ln, "", "")
		} else {
			go srvHTTP.Serve(ln)
		}
		h.embed = append(h.embed, s)
		h.servers = append(h.servers, fmt.Sprintf("%s://%s", scheme, ln.Addr()))
	}
	return nil
}

func (h *harness) setCA(ca *devca.CA) {
	h.ca = ca
	h.pool = x509.NewCertPool()
	h.pool.AddCert(ca.Cert)
}

func (h *harness) makeAgents() ([]*agent, error) {
	agents := make([]*agent, h.o.agents)
	base := uint64(time.Now().UnixNano())
	for i := range agents {
		name := fmt.Sprintf("%s%05d", h.o.prefix, i)
		a := &agent{i: i, name: name, decode: h.o.decodeEvery > 0 && i%h.o.decodeEvery == 0}
		a.gen.Store(base)
		a.node = model.Node{
			Name: name, DC: h.o.dc, Address: fmt.Sprintf("10.%d.%d.%d", i>>16&255, i>>8&255, i&255),
			LeaseMS: h.o.lease.Milliseconds(),
		}
		for s := 0; s < h.o.services; s++ {
			sn := "web"
			if s > 0 {
				sn = fmt.Sprintf("svc%d", s)
			}
			a.node.Services = append(a.node.Services, model.Service{
				Name: sn, ID: sn, Port: 8000 + s, Tags: []string{"prod"}, Health: model.Passing,
			})
		}
		var tc *tls.Config
		if h.o.useTLS {
			iss, err := h.ca.Issue([]string{name + "-mgmt." + h.o.dc + ".example.net"}, nil)
			if err != nil {
				return nil, err
			}
			tc = &tls.Config{
				MinVersion: tls.VersionTLS13, RootCAs: h.pool, Certificates: []tls.Certificate{iss.TLS},
			}
		}
		a.cl = client.New(&http.Client{Transport: &transport{RoundTripper: client.NewTransport(tc), h: h, a: a}}, h.servers...)
		agents[i] = a
	}
	return agents, nil
}

func (h *harness) push(ctx context.Context, a *agent, server string) error {
	a.mu.Lock()
	n := a.node
	n.Services = append([]model.Service(nil), a.node.Services...)
	a.mu.Unlock()
	n.Generation = a.gen.Add(1)
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second) // as the real agent
	defer cancel()
	return a.cl.PutNode(cctx, server, n)
}

// pushAll sends to every server concurrently, as a real agent does.
func (h *harness) pushAll(ctx context.Context, a *agent) {
	var wg sync.WaitGroup
	for _, s := range h.servers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t := time.Now()
			if err := h.push(ctx, a, s); err != nil {
				if ctx.Err() == nil {
					h.beatErr.Add(1)
				}
				return
			}
			h.beatOK.Add(1)
			h.sample(&h.beats, t)
		}()
	}
	wg.Wait()
}

// registerAll registers every agent and starts its heartbeats. A failed
// registration is left for the heartbeats to repair.
func (h *harness) registerAll(ctx context.Context, agents []*agent) {
	sem := make(chan struct{}, h.o.registerPar)
	var wg sync.WaitGroup
	for _, a := range agents {
		bctx, cancel := context.WithCancel(ctx)
		a.cancel = cancel
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			h.pushAll(bctx, a)
			go h.beat(bctx, a)
		}()
	}
	wg.Wait()
}

func (h *harness) watch(ctx context.Context, a *agent) {
	for r := range a.cl.Watch(ctx, client.Query{Service: "web", DC: h.o.watchDC}, client.WatchOptions{Decode: a.decode, First: a.i}) {
		a.saw(r.At, r.Count)
		if a.decode {
			a.mu.Lock()
			a.list = r.Instances
			a.mu.Unlock()
		}
	}
}

// wrongLists counts the decoding watchers whose list, which they built from
// deltas, is not what a server gives to a caller that holds nothing.
func (h *harness) wrongLists(ctx context.Context, agents []*agent) (int, error) {
	if h.o.decodeEvery == 0 {
		return 0, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	want, err := agents[0].cl.Services(ctx, h.servers[0], client.Query{Service: "web", DC: h.o.watchDC}, 0, true)
	if err != nil {
		return 0, fmt.Errorf("fetching the list to compare with: %w", err)
	}
	wrong := 0
	for _, a := range agents {
		a.mu.Lock()
		if a.decode && !reflect.DeepEqual(a.list, want.Instances) {
			wrong++
		}
		a.mu.Unlock()
	}
	return wrong, nil
}

func (h *harness) beat(ctx context.Context, a *agent) {
	period := h.o.lease / 3
	// Spread agents across the period so renewals do not arrive in lockstep.
	select {
	case <-time.After(time.Duration(rand.Int64N(int64(period)))):
	case <-ctx.Done():
		return
	}
	t := time.NewTicker(period)
	defer t.Stop()
	for {
		h.pushAll(ctx, a)
		select {
		case <-t.C:
		case <-ctx.Done():
			return
		}
	}
}

// report prints and saves what was measured. Settling is timed from `from`:
// the failure itself, or for churn the moment it was undone. It fails if any
// watcher did not end with the right result.
func (h *harness) report(res *result, agents []*agent, want int, t0, from time.Time) error {
	var all, plain, decoded [][]event
	for _, a := range agents {
		a.mu.Lock()
		ev := append([]event(nil), a.events...)
		a.mu.Unlock()
		all = append(all, ev)
		if a.decode {
			decoded = append(decoded, ev)
		} else {
			plain = append(plain, ev)
		}
	}
	lat, missing := settleTimes(plain, want, from.UnixNano())
	dec, decMissing := settleTimes(decoded, want, from.UnixNano())
	res.Settle, res.SettleMissing = millis(lat), missing
	res.Decode, res.DecodeMissing = millis(dec), decMissing
	res.Smallest = smallest(all, t0.UnixNano())
	res.Stragglers = stragglers(all, want, from.UnixNano(), 3*time.Second)
	res.BeatOK, res.BeatErr, res.WatchErr = h.beatOK.Load(), h.beatErr.Load(), h.watchErr.Load()
	h.latMu.Lock()
	beats, shakes := slices.Clone(h.beats), slices.Clone(h.handshakes)
	h.latMu.Unlock()
	beat, beatAt := split(beats, t0.UnixNano())
	shake, shakeAt := split(shakes, t0.UnixNano())
	res.Beat, res.BeatAt = millis(beat), millis(beatAt)
	res.Handshake, res.HandshakeAt = millis(shake), millis(shakeAt)

	if h.o.scenario == "churn" {
		ch, chMissing := churnTimes(all, h.o.watchTotal, h.o.changes(), t0.UnixNano(), h.o.step(), from.UnixNano())
		res.Churn, res.ChurnMissing = millis(ch), chMissing
		printDist("change to observed, during churn", ch)
		fmt.Printf("  not observed before the churn ended: %d\n", chMissing)
	}
	fmt.Printf("settled on %d instances: %d of %d watchers\n", want, len(lat)+len(dec), len(agents))
	printDist("  time to settle", lat)
	if len(decoded) > 0 {
		printDist("  time to settle, decoding", dec)
	}
	if len(decoded) > 0 {
		fmt.Printf("lists compared with a server's: %d, wrong: %d\n", len(decoded), res.WrongLists)
	}
	fmt.Printf("smallest result seen: %d\n", res.Smallest)
	fmt.Printf("heartbeats: ok=%d errors=%d; failed watch requests=%d\n", res.BeatOK, res.BeatErr, res.WatchErr)
	printDist("  heartbeat PUT latency", beat)
	printDist("TLS handshakes since the failure", shake)
	fmt.Printf("lease expirations per server: before=%v after=%v\n", res.ExpiredFrom, res.ExpiredTo)
	if h.o.out != "" {
		if err := res.write(h.o.out); err != nil {
			return err
		}
	}
	if n := missing + decMissing; n > 0 {
		return fmt.Errorf("%d watchers did not settle", n)
	}
	if res.WrongLists > 0 {
		return fmt.Errorf("%d watchers hold a wrong list", res.WrongLists)
	}
	return nil
}
