// Command svcload measures how fast a failure converges across a fleet.
//
// It runs many simulated agents, each with its own TLS identity, its own
// connections, heartbeats and a watch on one service, against embedded
// servers (all in this process, which skews results) or external ones. It then
// causes one failure and times how long until every watcher has seen it.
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
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"svc/internal/client"
	"svc/internal/config"
	"svc/internal/model"
	"svc/internal/server"
	"svc/internal/tlsid"
	"svc/internal/tlsid/devca"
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
	timeout     time.Duration
	useTLS      bool
	decode      bool
	registerPar int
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
	flag.StringVar(&o.scenario, "scenario", "health", "health | death | steady")
	flag.DurationVar(&o.duration, "duration", 30*time.Second, "steady scenario length")
	flag.DurationVar(&o.timeout, "timeout", 2*time.Minute, "give up waiting for convergence after this")
	flag.BoolVar(&o.useTLS, "tls", true, "use mTLS (embedded servers always can; external needs -ca-cert/-ca-key)")
	flag.BoolVar(&o.decode, "decode", false, "have watchers decode each result (costs client CPU)")
	flag.IntVar(&o.registerPar, "register-par", 256, "parallel registrations during setup")
	flag.Parse()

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
	fmt.Fprintln(os.Stderr, "svcload:", err)
	os.Exit(1)
}

func writeCA(dir, serverNames string) error {
	ca, err := devca.New("svcload test ca")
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
		dns = []string{"svcload-server.dc1.example.net"} // a certificate needs one DNS name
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
	node   model.Node
	mu     sync.Mutex
	cancel context.CancelFunc // stops this agent's heartbeats

	seenAt atomic.Int64 // unix nanos when the failure was first observed, 0 if not yet
}

type harness struct {
	o       options
	servers []string
	ca      *devca.CA
	pool    *x509.CertPool
	embed   []*server.Server
	t0      atomic.Int64 // unix nanos of the injected failure, 0 before it
	want    int          // instance count that means "failure observed"

	beatOK, beatErr atomic.Uint64
	latMu           sync.Mutex
	beatLat         []time.Duration
}

func run(o options) error {
	raiseFDLimit()
	h := &harness{o: o}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := h.setupServers(ctx); err != nil {
		return err
	}
	fmt.Printf("agents=%d servers=%d tls=%v lease=%v scenario=%s\n", o.agents, len(h.servers), o.useTLS, o.lease, o.scenario)

	agents, err := h.makeAgents()
	if err != nil {
		return err
	}
	h.want = o.agents - 1

	// Register everyone with every server.
	start := time.Now()
	if err := h.registerAll(ctx, agents); err != nil {
		return err
	}
	fmt.Printf("registered %d agents on %d servers in %v\n", o.agents, len(h.servers), time.Since(start).Round(time.Millisecond))

	// Start watchers and wait until every one has seen the full set.
	var ready sync.WaitGroup
	ready.Add(len(agents))
	for _, a := range agents {
		go h.watch(ctx, a, &ready)
	}
	waitFor(&ready, o.timeout, "watchers ready")
	fmt.Printf("all %d watchers hold the full result\n", o.agents)

	// Heartbeats begin and run through the scenario.
	for _, a := range agents {
		bctx, bcancel := context.WithCancel(ctx)
		a.mu.Lock()
		a.cancel = bcancel
		a.mu.Unlock()
		go h.beat(bctx, a)
	}
	time.Sleep(2 * time.Second)

	switch o.scenario {
	case "health":
		return h.convergence(ctx, agents, "health flip", func() {
			a := agents[0]
			a.mu.Lock()
			a.node.Services[0].Health = model.Critical
			a.mu.Unlock()
			h.pushAll(ctx, a)
		})
	case "death":
		return h.convergence(ctx, agents, "host death (no deregister)", func() {
			agents[0].cancel()
		})
	case "steady":
		fmt.Printf("steady state for %v\n", o.duration)
		time.Sleep(o.duration)
		h.report()
		return nil
	}
	return fmt.Errorf("unknown scenario %q", o.scenario)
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
		ca, err := devca.New("svcload ca")
		if err != nil {
			return err
		}
		h.setCA(ca)
	}
	dir, err := os.MkdirTemp("", "svcload")
	if err != nil {
		return err
	}
	for i := 0; i < o.servers; i++ {
		cfg := &config.Server{
			DC: "dc1", DefaultLease: config.Duration(o.lease), SweepInterval: config.Duration(o.sweep),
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
		name := fmt.Sprintf("h%05d", i)
		a := &agent{i: i, name: name}
		a.gen.Store(base)
		a.node = model.Node{
			Name: name, DC: "dc1", Address: fmt.Sprintf("10.%d.%d.%d", i>>16&255, i>>8&255, i&255),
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
		tr := &http.Transport{ForceAttemptHTTP2: true, MaxIdleConnsPerHost: 2}
		if h.o.useTLS {
			iss, err := h.ca.Issue([]string{name + "-mgmt.dc1.example.net"}, nil)
			if err != nil {
				return nil, err
			}
			tr.TLSClientConfig = &tls.Config{
				MinVersion: tls.VersionTLS13, RootCAs: h.pool, Certificates: []tls.Certificate{iss.TLS},
			}
		}
		a.cl = client.New(&http.Client{Transport: tr}, h.servers...)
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
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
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
			d := time.Since(t)
			h.latMu.Lock()
			h.beatLat = append(h.beatLat, d)
			h.latMu.Unlock()
		}()
	}
	wg.Wait()
}

func (h *harness) registerAll(ctx context.Context, agents []*agent) error {
	sem := make(chan struct{}, h.o.registerPar)
	var wg sync.WaitGroup
	var failed atomic.Uint64
	for _, a := range agents {
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			for _, s := range h.servers {
				if err := h.push(ctx, a, s); err != nil {
					if failed.Add(1) == 1 {
						fmt.Fprintln(os.Stderr, "first registration error:", err)
					}
				}
			}
		}()
	}
	wg.Wait()
	h.beatOK.Store(0)
	h.beatErr.Store(0)
	if f := failed.Load(); f > 0 {
		return fmt.Errorf("%d registrations failed", f)
	}
	return nil
}

func (h *harness) watch(ctx context.Context, a *agent, ready *sync.WaitGroup) {
	ch := a.cl.Watch(ctx, client.Query{Service: "web"}, client.WatchOptions{Decode: h.o.decode, First: a.i})
	isReady := false
	for r := range ch {
		if !isReady && r.Count == h.o.agents {
			isReady = true
			ready.Done()
		}
		if t0 := h.t0.Load(); t0 != 0 && r.Count == h.want && a.seenAt.Load() == 0 {
			a.seenAt.Store(r.At.UnixNano())
		}
	}
	if !isReady {
		ready.Done()
	}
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

func (h *harness) convergence(ctx context.Context, agents []*agent, what string, inject func()) error {
	h.beatLat = h.beatLat[:0]
	t0 := time.Now()
	h.t0.Store(t0.UnixNano())
	fmt.Printf("injecting: %s\n", what)
	inject()

	deadline := time.After(h.o.timeout)
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		seen := 0
		for _, a := range agents {
			if a.seenAt.Load() != 0 {
				seen++
			}
		}
		if seen == len(agents) {
			break
		}
		select {
		case <-tick.C:
		case <-deadline:
			fmt.Printf("TIMEOUT: %d of %d watchers saw the failure within %v\n", seen, len(agents), h.o.timeout)
			goto report
		}
	}
report:
	var lat []time.Duration
	for _, a := range agents {
		if s := a.seenAt.Load(); s != 0 {
			lat = append(lat, time.Duration(s-t0.UnixNano()))
		}
	}
	fmt.Printf("convergence over %d of %d watchers:\n", len(lat), len(agents))
	printDist("  failure to observed", lat)
	h.report()
	return nil
}

func (h *harness) report() {
	h.latMu.Lock()
	lat := append([]time.Duration(nil), h.beatLat...)
	h.latMu.Unlock()
	fmt.Printf("heartbeats during measurement: ok=%d errors=%d\n", h.beatOK.Load(), h.beatErr.Load())
	printDist("  heartbeat PUT latency", lat)
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("process: goroutines=%d heap=%dMB\n", runtime.NumGoroutine(), m.HeapAlloc>>20)
	for i, s := range h.embed {
		st := s.Catalog.Stats()
		fmt.Printf("server %d: nodes=%d services=%d index=%d\n", i, st.Nodes, st.Services, st.Index)
	}
}

func printDist(label string, d []time.Duration) {
	if len(d) == 0 {
		fmt.Printf("%s: no samples\n", label)
		return
	}
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	p := func(q float64) time.Duration { return d[min(len(d)-1, int(q*float64(len(d))))].Round(time.Millisecond) }
	fmt.Printf("%s: n=%d p50=%v p90=%v p99=%v max=%v\n", label, len(d), p(0.5), p(0.9), p(0.99), d[len(d)-1].Round(time.Millisecond))
}

func waitFor(wg *sync.WaitGroup, timeout time.Duration, what string) {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(timeout):
		fmt.Fprintf(os.Stderr, "timed out waiting for %s\n", what)
	}
}
