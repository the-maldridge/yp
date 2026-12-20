package agent

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/the-maldridge/yp/internal/api"
	"github.com/the-maldridge/yp/internal/catalog"
	"github.com/the-maldridge/yp/internal/config"
	"github.com/the-maldridge/yp/internal/model"
)

func runOnce(t *testing.T, c Check) (model.Health, string) {
	t.Helper()
	if err := c.validate(&model.Service{Name: "web", ID: "web"}); err != nil {
		t.Fatal(err)
	}
	r := c.resolve(&model.Service{}, "")
	return r.run(t.Context())
}

func TestTCPCheck(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := Check{Type: "tcp", Target: ln.Addr().String()}
	if h, out := runOnce(t, c); h != model.Passing || out != "" {
		t.Fatalf("open port: %v %q", h, out)
	}
	ln.Close()
	if h, out := runOnce(t, c); h != model.Critical || !strings.Contains(out, "refused") {
		t.Fatalf("closed port: %v %q", h, out)
	}
}

func TestHTTPCheck(t *testing.T) {
	stop := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/moved":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/broken":
			w.WriteHeader(http.StatusInternalServerError)
		case "/slow":
			<-stop
		}
	}))
	defer ts.Close()
	defer close(stop)
	for path, want := range map[string]string{"/ok": "", "/moved": "302", "/broken": "500", "/slow": "timed out after 200ms"} {
		h, out := runOnce(t, Check{Type: "http", Target: ts.URL + path, Timeout: config.Duration(200 * time.Millisecond)})
		if (h == model.Passing) != (want == "") || !strings.Contains(out, want) {
			t.Errorf("%s: %v %q", path, h, out)
		}
	}
}

func TestExecCheck(t *testing.T) {
	for _, c := range []struct {
		script string
		health model.Health
		output string
	}{
		{"echo fine", model.Passing, ""},
		{"echo getting full; exit 1", model.Warning, "getting full"},
		{"echo broken >&2; exit 2", model.Critical, "broken"},
		{"exit 3", model.Critical, "exit status 3"},
		{"kill -9 $$", model.Critical, "signal: killed"},
	} {
		if h, out := runOnce(t, Check{Type: "exec", Command: []string{"sh", "-c", c.script}}); h != c.health || out != c.output {
			t.Errorf("%s: %v %q", c.script, h, out)
		}
	}
	if h, out := runOnce(t, Check{Type: "exec", Command: []string{"/no/such/program"}}); h != model.Critical || out == "" {
		t.Errorf("missing program: %v %q", h, out)
	}
	if _, out := runOnce(t, Check{Type: "exec", Command: []string{"sh", "-c", "yes | head -c 100000; exit 2"}}); len(out) > maxOutput {
		t.Errorf("output is %d bytes", len(out))
	}
}

// A check that times out takes its children with it.
func TestExecTimeoutKillsChildren(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	start := time.Now()
	h, out := runOnce(t, Check{Type: "exec", Timeout: config.Duration(300 * time.Millisecond),
		Command: []string{"sh", "-c", "sleep 60 & echo $! >" + pidFile + "; echo waiting; wait"}})
	if h != model.Critical || out != "timed out after 300ms waiting" || time.Since(start) > 3*time.Second {
		t.Fatalf("%v %q after %v", h, out, time.Since(start))
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	for range 100 {
		// A zombie waiting for init to reap it is as good as gone.
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil || strings.Contains(string(stat), ") Z ") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	syscall.Kill(pid, syscall.SIGKILL)
	t.Fatal("the check's child is still running")
}

func TestCheckRules(t *testing.T) {
	for body, ok := range map[string]bool{
		"port: 80\ncheck: {type: tcp}":                           true,
		"check: {type: tcp, target: 'db:5432', interval: 2s}":    true,
		"check: {type: http, target: 'https://web/health'}":      true,
		"check: {type: exec, command: ['true'], timeout: 1s}":    true,
		"port: 80\ncheck: {type: tcp, failures: 3}":              true,
		"port: 80\ncheck: {type: tcp, failures: -1}":             false,
		"check: {type: tcp}":                                     false, // nothing to connect to
		"check: {type: tcp, target: db}":                         false,
		"check: {type: http, target: 'web:80/health'}":           false,
		"check: {type: exec}":                                    false,
		"check: {type: exec, command: ['true'], target: 'db:1'}": false,
		"port: 80\ncheck: {type: tcp, command: ['true']}":        false,
		"port: 80\ncheck: {type: ping}":                          false,
		"port: 80\ncheck: {type: tcp, interval: -1s}":            false,
		"port: 80\ncheck: {type: tcp, interval: 10}":             false, // no unit
	} {
		defs, err := ParseServiceFile(strings.NewReader("name: web\n" + body + "\n"))
		if err == nil {
			_, err = defs[0].toDefinition("f")
		}
		if (err == nil) != ok {
			t.Errorf("%q: %v", body, err)
		}
	}
}

func TestDefaultTarget(t *testing.T) {
	for _, c := range []struct{ typ, svcAddr, nodeAddr, want string }{
		{"tcp", "10.0.0.1", "10.0.0.2", "10.0.0.1:80"},
		{"tcp", "", "10.0.0.2", "10.0.0.2:80"},
		{"http", "", "fd00::1", "http://[fd00::1]:80/"},
		{"http", "", "", "http://localhost:80/"},
	} {
		if got := (Check{Type: c.typ}).resolve(&model.Service{Address: c.svcAddr, Port: 80}, c.nodeAddr).Target; got != c.want {
			t.Errorf("got %s, want %s", got, c.want)
		}
	}
}

// eventually fails unless ok becomes true.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

func execDef(id, script string) Definition {
	return Definition{Service: model.Service{Name: id, ID: id}, Check: &Check{
		Type: "exec", Command: []string{"sh", "-c", script}, Interval: config.Duration(20 * time.Millisecond)}}
}

func TestCheckerReportsOnlyChangesOfHealth(t *testing.T) {
	dir := t.TempDir()
	runs, fail := filepath.Join(dir, "runs"), filepath.Join(dir, "fail")
	count := func() int { b, _ := os.ReadFile(runs); return strings.Count(string(b), "\n") }
	var changes atomic.Int64
	k := newChecker("", slog.New(slog.DiscardHandler), func() { changes.Add(1) })
	ctx, cancel := context.WithCancel(t.Context())
	defer func() { cancel(); k.wg.Wait() }()

	script := fmt.Sprintf("echo run >>%s; n=$(wc -l <%s); if [ -e %s ]; then echo run $n; exit 2; fi", runs, runs, fail)
	d := execDef("web", script)
	if h, _ := k.health(&d); h != model.Critical {
		t.Fatalf("unchecked: %v", h)
	}
	k.set(ctx, []Definition{d})
	k.awaitFirst(ctx, 5*time.Second)
	if h, _ := k.health(&d); h != model.Passing {
		t.Fatalf("after the first check: %v", h)
	}
	os.WriteFile(fail, nil, 0o600)
	eventually(t, "critical", func() bool { h, _ := k.health(&d); return h == model.Critical })
	_, out := k.health(&d)
	n := count()
	eventually(t, "more checks", func() bool { return count() > n+3 })
	if _, again := k.health(&d); again != out || !strings.HasPrefix(out, "run ") {
		t.Fatalf("output went from %q to %q without a change of health", out, again)
	}
	if changes.Load() != 2 {
		t.Fatalf("%d changes reported, want 2", changes.Load())
	}

	// Setting the same definitions again leaves the check running as it was.
	same := k.m["web"]
	k.set(ctx, []Definition{execDef("web", script)})
	if k.m["web"] != same {
		t.Fatal("an unchanged check was restarted")
	}
	// A changed check keeps the old health until it has a result.
	d = execDef("web", "sleep 0.2")
	k.set(ctx, []Definition{d})
	if h, _ := k.health(&d); h != model.Critical {
		t.Fatalf("health was dropped with the old check: %v", h)
	}
	eventually(t, "passing with the new check", func() bool { h, _ := k.health(&d); return h == model.Passing })

	// A removed check stops, and its service passes without one.
	d = execDef("web", script)
	k.set(ctx, []Definition{d})
	k.set(ctx, nil)
	k.wg.Wait()
	d.Check = nil
	if h, _ := k.health(&d); h != model.Passing || len(k.m) != 0 {
		t.Fatalf("after removal: %v, %d checks", h, len(k.m))
	}
}

func TestFailuresInARow(t *testing.T) {
	const p, w, c = model.Passing, model.Warning, model.Critical
	for _, tc := range []struct {
		failures      int
		results, want []model.Health
	}{
		{0, []model.Health{p, c, p}, []model.Health{p, c, p}},
		{3, []model.Health{p, c, c, p, c, c, c, c, p, c}, []model.Health{p, p, p, p, p, p, c, c, p, p}},
		// Any result that is not passing counts; the latest is the one taken.
		{2, []model.Health{p, w, c, w, p}, []model.Health{p, p, c, w, p}},
		// With no earlier health to keep, the first result stands.
		{3, []model.Health{c, p, c}, []model.Health{c, p, p}},
	} {
		changes, wantChanges := 0, 0
		k := newChecker("", slog.New(slog.DiscardHandler), func() { changes++ })
		d := Definition{Service: model.Service{ID: "web"}, Check: &Check{Type: "exec", Failures: tc.failures}}
		e := &checked{check: d.Check.resolve(&d.Service, "")}
		k.m["web"] = e
		for i, h := range tc.results {
			k.record(t.Context(), "web", e, h, fmt.Sprint("result ", i))
			if got, _ := k.health(&d); got != tc.want[i] {
				t.Errorf("failures=%d %v: %v after result %d, want %v", tc.failures, tc.results, got, i, tc.want[i])
			}
			if i == 0 || tc.want[i] != tc.want[i-1] {
				wantChanges++
			}
		}
		if changes != wantChanges {
			t.Errorf("failures=%d %v: %d changes reported, want %d", tc.failures, tc.results, changes, wantChanges)
		}
	}
}

// The whole way from a failing service to a server's catalog, past another
// server that never answers.
func TestAgentPushesHealth(t *testing.T) {
	release := make(chan struct{})
	hung := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	defer hung.Close()
	defer close(release)
	cat := catalog.New()
	h := (&api.API{Catalog: cat}).Handler()
	var early atomic.Int64 // pushes after which web was not passing
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r)
		if n, ok := cat.Node("dc1", "host1"); r.Method == http.MethodPut && (!ok || len(n.Services) == 0 || n.Services[0].Health != model.Passing) {
			early.Add(1)
		}
	}))
	defer good.Close()
	var status atomic.Int64
	status.Store(200)
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond) // so that a push could get ahead of it
		w.WriteHeader(int(status.Load()))
	}))
	defer web.Close()

	dir := t.TempDir()
	write(t, dir, "web.yaml", "name: web\nport: 80\ncheck: {type: http, target: '"+web.URL+"', interval: 50ms}\n")
	a := New(&config.Agent{Node: "host1", DC: "dc1", ServicesDir: dir, Servers: []string{hung.URL, good.URL},
		Lease: config.Duration(30 * time.Second), Rescan: config.Duration(time.Minute)},
		&http.Client{Timeout: 2 * time.Second}, slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { a.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	passing := func() int { in, _ := cat.Services(catalog.Query{Service: "web"}); return len(in) }
	eventually(t, "web registered", func() bool { return passing() == 1 })
	if early.Load() != 0 {
		t.Fatal("web was pushed before its check had passed")
	}
	for i, s := range []int64{503, 200, 503} {
		status.Store(s)
		start := time.Now()
		eventually(t, fmt.Sprint("answering ", s), func() bool { return (passing() == 1) == (s == 200) })
		if d := time.Since(start); d > time.Second {
			t.Fatalf("change %d took %v; the server that hangs held it up", i, d)
		}
	}
	in, _ := cat.Services(catalog.Query{Service: "web", AnyHealth: true})
	if len(in) != 1 || !strings.Contains(in[0].Service.HealthOutput, "503") {
		t.Fatalf("the failure is not explained: %+v", in)
	}
	cancel()
	<-done
	if _, ok := cat.Node("dc1", "host1"); ok {
		t.Fatal("the agent did not deregister")
	}
}
