package template

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/the-maldridge/yp/internal/api"
	"github.com/the-maldridge/yp/internal/catalog"
	"github.com/the-maldridge/yp/internal/client"
	"github.com/the-maldridge/yp/internal/config"
	"github.com/the-maldridge/yp/internal/model"
)

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *logBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// bench is a server and a manager with one template.
type bench struct {
	t    *testing.T
	dir  string
	cat  *catalog.Catalog
	cl   *client.Client
	tmpl config.Template
	log  logBuffer
	gen  uint64
	m    *Manager
	stop func()
}

func newBench(t *testing.T, source string) *bench {
	b := &bench{t: t, dir: t.TempDir(), cat: catalog.New()}
	b.cat.Spacing = 0
	ts := httptest.NewServer((&api.API{Catalog: b.cat}).Handler())
	t.Cleanup(ts.Close)
	b.cl = client.New(&http.Client{Transport: client.NewTransport(nil)}, ts.URL)
	b.tmpl = config.Template{Source: b.path("in.j2"), Dest: b.path("out"), MinInterval: config.Duration(time.Millisecond)}
	b.file("in.j2", source)
	return b
}

func (b *bench) path(name string) string { return filepath.Join(b.dir, name) }

func (b *bench) file(name, text string) {
	b.t.Helper()
	if err := os.WriteFile(b.path(name), []byte(text), 0o600); err != nil {
		b.t.Fatal(err)
	}
}

func (b *bench) read(name string) string { s, _ := os.ReadFile(b.path(name)); return string(s) }

func (b *bench) put(node string, services ...string) {
	b.gen++
	n := model.Node{Name: node, DC: "dc1", Address: "10.0.0.1", Generation: b.gen}
	for _, s := range services {
		n.Services = append(n.Services, model.Service{Name: s, ID: s, Port: 80})
	}
	if _, err := b.cat.Upsert(n); err != nil {
		b.t.Fatal(err)
	}
}

func (b *bench) start() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	b.m = New(Node{Name: "me"}, []config.Template{b.tmpl}, b.cl, 100*time.Millisecond, slog.New(slog.NewTextHandler(&b.log, nil)))
	go func() { b.m.Run(ctx); close(done) }()
	b.stop = sync.OnceFunc(func() { cancel(); <-done })
	b.t.Cleanup(b.stop)
}

func (b *bench) eventually(what string, ok func() bool) {
	b.t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(3 * time.Millisecond) {
		if ok() {
			return
		}
	}
	b.t.Fatalf("never happened: %s\nout: %q\nlog:\n%s", what, b.read("out"), &b.log)
}

func (b *bench) becomes(want string) {
	b.t.Helper()
	b.eventually(fmt.Sprintf("out is %q", want), func() bool { return b.read("out") == want })
}

const hosts = `{% for s in service("web") %}{{ s.node }} {% endfor %}`

func TestFollowsServicesAndReloads(t *testing.T) {
	b := newBench(t, hosts)
	b.tmpl.Reload = []string{"sh", "-c", "cat " + b.path("out") + " >>" + b.path("reloads") + "; echo >>" + b.path("reloads")}
	b.put("a", "web")
	b.start()
	b.becomes("a ")
	b.put("b", "web")
	b.becomes("a b ")
	b.put("a")
	b.becomes("b ")
	b.eventually("three reloads", func() bool { return b.read("reloads") == "a \na b \nb \n" })
	// Nothing more without a change, though sources are read again meanwhile.
	b.put("b", "web", "other")
	time.Sleep(300 * time.Millisecond)
	if r := b.read("reloads"); strings.Count(r, "\n") != 3 {
		t.Fatalf("reloaded without a change: %q", r)
	}
	// Edits are noticed.
	b.file("in.j2", "{{ node.name }}: "+hosts)
	b.becomes("me: b ")
	b.stop()
	left, _ := filepath.Glob(b.path(".yp-*"))
	if len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}

func TestServicesNamedByOtherServices(t *testing.T) {
	b := newBench(t, `{% for s in service("index") %}{{ s.node }}={{ service(s.node)|map(attribute="node")|join(",") }} {% endfor %}`)
	b.put("web", "index")
	b.put("db", "index")
	b.put("h1", "web", "db")
	b.put("h2", "web")
	b.start()
	b.becomes("db=h1 web=h1,h2 ")
	b.put("db")
	b.becomes("web=h1,h2 ")
	b.eventually("db is no longer followed", func() bool {
		b.m.mu.Lock()
		defer b.m.mu.Unlock()
		return len(b.m.subs) == 2
	})
}

// Whatever goes wrong, the old file stays, and the next good result replaces it.
func TestFailuresKeepTheOldFile(t *testing.T) {
	b := newBench(t, `{% if not service("web") %}{{ fail("no web") }}{% endif %}`+hosts)
	b.file("out", "old")
	b.tmpl.Check = []string{"sh", "-c", `if grep -q bad "$0"; then echo refused; exit 1; fi`, config.CheckFile}
	b.start()
	logged := func(want string) func() bool { return func() bool { return strings.Contains(b.log.String(), want) } }
	b.eventually("fail()", logged("no web"))
	b.put("bad", "web")
	b.eventually("a refused check", logged("check command failed: refused"))
	b.file("in.j2", "{{ nosuch }}")
	b.eventually("an undefined value", logged("undefined"))
	time.Sleep(250 * time.Millisecond) // a few more tries
	if b.read("out") != "old" {
		t.Fatalf("the file changed: %q", b.read("out"))
	}
	if n := strings.Count(b.log.String(), "undefined"); n != 1 {
		t.Errorf("the same error was logged %d times", n)
	}
	b.file("in.j2", hosts)
	b.put("good", "web")
	b.put("bad")
	b.becomes("good ")
}

func TestNothingIsWrittenWithoutServers(t *testing.T) {
	b := newBench(t, hosts)
	b.file("out", "old")
	gone := httptest.NewServer(nil)
	gone.Close()
	b.cl = client.New(nil, gone.URL)
	b.start()
	b.eventually("a warning", func() bool { return strings.Contains(b.log.String(), "cannot follow") })
	time.Sleep(200 * time.Millisecond)
	if b.read("out") != "old" {
		t.Fatalf("the file changed: %q", b.read("out"))
	}
}

func TestReloadIsRetriedAndOutlivesTheAgent(t *testing.T) {
	defer func(d time.Duration) { firstRetry = d }(firstRetry)
	firstRetry = 50 * time.Millisecond
	b := newBench(t, "x")
	b.tmpl.Reload = []string{"sh", "-c", "echo >>" + b.path("tries") + "; test -e " + b.path("up")}
	b.start()
	b.eventually("a second try", func() bool { return len(b.read("tries")) >= 2 })
	b.stop()
	b.file("tries", "")
	b.file("up", "")
	b.start() // the file is right already, but the program was never told
	b.eventually("a reload by the next agent", func() bool { return b.read("tries") == "\n" })
	time.Sleep(200 * time.Millisecond)
	if n := len(b.read("tries")); n != 1 {
		t.Fatalf("reloaded %d times", n)
	}
}

func TestBurstsAreWrittenTogether(t *testing.T) {
	b := newBench(t, hosts)
	b.tmpl.MinInterval = config.Duration(400 * time.Millisecond)
	b.tmpl.Reload = []string{"sh", "-c", "echo >>" + b.path("reloads")}
	b.put("a", "web")
	b.start()
	b.becomes("a ")
	for i := range 30 {
		b.put(fmt.Sprintf("b%02d", i), "web")
		time.Sleep(5 * time.Millisecond)
	}
	b.eventually("all of them", func() bool { return strings.Count(b.read("out"), " ") == 31 })
	b.stop()
	if n := len(b.read("reloads")); n > 3 {
		t.Fatalf("%d reloads", n)
	}
}

func TestModeOwnerAndLinks(t *testing.T) {
	b := newBench(t, "new")
	b.file("real", "old")
	os.Chmod(b.path("real"), 0o640)
	if err := os.Symlink("real", b.path("out")); err != nil {
		t.Fatal(err)
	}
	mode := func() os.FileMode { i, _ := os.Stat(b.path("real")); return i.Mode().Perm() }
	b.start()
	b.becomes("new")
	if i, _ := os.Lstat(b.path("out")); i.Mode()&os.ModeSymlink == 0 || mode() != 0o640 {
		t.Fatalf("the link or the mode was lost: %v %v", i.Mode(), mode())
	}
	b.stop()
	b.tmpl.Mode = "0600"
	b.start()
	b.eventually("the configured mode", func() bool { return mode() == 0o600 })
}

// A template that kills the agent is given up on after a few times, and tried
// again once it is edited.
func TestCrashingTemplateIsSetAside(t *testing.T) {
	b := newBench(t, "deadly")
	f := newFile(b.tmpl)
	for range maxCrashes {
		if err := f.begin("deadly"); err != nil { // and no end: the process died
			t.Fatal(err)
		}
	}
	b.start()
	b.eventually("a complaint", func() bool { return strings.Contains(b.log.String(), "the agent died 3 times") })
	if b.read("out") != "" {
		t.Fatal("it was rendered")
	}
	b.file("in.j2", "mended")
	b.becomes("mended")
}

func TestStatus(t *testing.T) {
	defer func(d time.Duration) { firstRetry = d }(firstRetry)
	firstRetry = 50 * time.Millisecond
	b := newBench(t, hosts)
	b.tmpl.Reload = []string{"test", "-e", b.path("up")}
	b.start()
	is := func(what string, ok func(Status) bool) {
		t.Helper()
		b.eventually(what, func() bool { return ok(b.m.Status()[0]) })
	}
	b.put("a", "web")
	is("a failing reload leaves the file right", func(s Status) bool {
		return s.Dest == b.tmpl.Dest && s.OK && s.ReloadPending && s.Writes > 0 && s.Failures > 0
	})
	b.file("up", "")
	is("reloaded", func(s Status) bool { return s.OK && !s.ReloadPending })
	b.file("in.j2", "{{ nosuch }}")
	is("a failing template", func(s Status) bool { return !s.OK && !s.ReloadPending })
	b.file("in.j2", hosts)
	is("mended", func(s Status) bool { return s.OK })
}
