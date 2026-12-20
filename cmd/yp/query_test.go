package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/the-maldridge/yp/internal/api"
	"github.com/the-maldridge/yp/internal/catalog"
	"github.com/the-maldridge/yp/internal/model"
	"github.com/the-maldridge/yp/internal/tlsid"
	"github.com/the-maldridge/yp/internal/tlsid/tlstest"
)

// buffer is a bytes.Buffer that can be read while it is written.
type buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) { b.mu.Lock(); defer b.mu.Unlock(); return b.b.Write(p) }
func (b *buffer) String() string              { b.mu.Lock(); defer b.mu.Unlock(); return b.b.String() }

func (b *buffer) wait(t *testing.T, want string) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !strings.Contains(b.String(), want); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no %q in:\n%s", want, b.String())
		}
	}
}

func put(t *testing.T, c *catalog.Catalog, name string, gen uint64, h model.Health, out string) {
	t.Helper()
	_, err := c.Upsert(model.Node{Name: name, DC: "dc1", Address: "10.0.0.1", Generation: gen, Services: []model.Service{
		{Name: "web", ID: "web", Port: 80, Tags: []string{"prod"}, Health: h, HealthOutput: out}}})
	if err != nil {
		t.Fatal(err)
	}
}

func setup(t *testing.T) (*catalog.Catalog, string) {
	t.Helper()
	c := catalog.New()
	c.Spacing = 0
	ts := httptest.NewServer((&api.API{Catalog: c}).Handler())
	t.Cleanup(ts.Close)
	put(t, c, "a", 1, model.Passing, "")
	put(t, c, "b", 1, model.Critical, "line one\n\x1b[2Jline two")
	return c, ts.URL
}

func query(t *testing.T, args ...string) (string, string, error) {
	var out, errs bytes.Buffer
	err := runQuery(t.Context(), "query", args, &out, &errs)
	return out.String(), errs.String(), err
}

func TestQueryJSON(t *testing.T) {
	_, url := setup(t)
	for _, c := range []struct {
		args string
		want []string
	}{
		{"-json web", []string{"a"}},
		{"web -json -health any", []string{"a", "b"}},
		{"-json -health critical -node b", []string{"b"}},
		{"-json -tag nope web", []string{}},
		{"-json nothing", []string{}},
	} {
		out, _, err := query(t, append([]string{"-server", url + "/"}, strings.Fields(c.args)...)...)
		if err != nil {
			t.Fatalf("%s: %v", c.args, err)
		}
		var in []model.Instance
		if err := json.Unmarshal([]byte(out), &in); err != nil || in == nil {
			t.Fatalf("%s: not a JSON array: %q %v", c.args, out, err)
		}
		got := []string{}
		for _, i := range in {
			got = append(got, i.Node)
		}
		if fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("%s: got %v, want %v", c.args, got, c.want)
		}
	}
}

func TestQueryTable(t *testing.T) {
	_, url := setup(t)
	out, _, err := query(t, "-server", url, "-health", "any", "web")
	want := "SERVICE  ID   NODE  DC   ADDRESS      HEALTH    TAGS  OUTPUT\n" +
		"web      web  a     dc1  10.0.0.1:80  passing   prod\n" +
		"web      web  b     dc1  10.0.0.1:80  critical  prod  line one  [2Jline two\n"
	if err != nil || out != want {
		t.Fatalf("%v\ngot:\n%s\nwant:\n%s", err, out, want)
	}
}

// A failure must not look like an empty result.
func TestQueryFailures(t *testing.T) {
	_, url := setup(t)
	gone := httptest.NewServer(nil)
	gone.Close()
	if out, _, err := query(t, "-json", "-server", gone.URL+","+url, "web"); err != nil || !strings.Contains(out, `"a"`) {
		t.Fatalf("did not go on to the second server: %q %v", out, err)
	}
	t.Setenv("YP_CONFIG", "")
	for want, args := range map[string]string{
		"refused":          "-json -server " + gone.URL + " web",
		"no servers":       "-json web",
		"unknown health":   "-health great -server " + url,
		"want one service": "-server " + url + " web db",
	} {
		if out, _, err := query(t, strings.Fields(args)...); err == nil || !strings.Contains(err.Error(), want) || out != "" {
			t.Errorf("%s: output %q, error %v, want %q", args, out, err, want)
		}
	}
}

// The agent's config gives the servers and the CA. Its key is not needed.
func TestQueryWithTheAgentsConfig(t *testing.T) {
	dir := t.TempDir()
	ca := tlstest.NewCA(t, "test")
	rl, err := tlsid.NewReloader(ca.Issue(t, dir, "server"), nil)
	if err != nil {
		t.Fatal(err)
	}
	c := catalog.New()
	put(t, c, "a", 1, model.Passing, "")
	ts := httptest.NewUnstartedServer((&api.API{Catalog: c}).Handler())
	ts.TLS = rl.ServerConfig()
	ts.StartTLS()
	defer ts.Close()
	files := ca.Issue(t, dir, "host")
	os.Remove(files.Key)
	path := filepath.Join(dir, "agent.yaml")
	os.WriteFile(path, fmt.Appendf(nil, "dc: dc1\nservices_dir: /x\nservers: [%q]\ntls: {cert: %q, key: %q, ca: %q}\n",
		ts.URL, files.Cert, files.Key, files.CA), 0o600)

	t.Setenv("YP_CONFIG", path)
	if out, _, err := query(t, "-json", "web"); err != nil || !strings.Contains(out, `"a"`) {
		t.Fatalf("%q %v", out, err)
	}
	if _, _, err := query(t, "-json", "-config", "", "-server", ts.URL, "web"); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("a server signed by an unknown CA was trusted: %v", err)
	}
}

func watch(t *testing.T, args ...string) (out, errs *buffer, stop func() error) {
	out, errs = &buffer{}, &buffer{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runQuery(ctx, "watch", args, out, errs) }()
	return out, errs, func() error { cancel(); return <-done }
}

func TestWatchCommand(t *testing.T) {
	c, url := setup(t)
	table, _, stopTable := watch(t, "-server", url, "-health", "any", "web")
	lines, _, stopLines := watch(t, "-server", url, "-json", "web")
	table.wait(t, "critical")
	lines.wait(t, "]\n")

	put(t, c, "c", 1, model.Passing, "")
	table.wait(t, "+ web  web  c")
	put(t, c, "b", 2, model.Passing, "")
	table.wait(t, "~ web  web  b  dc1  10.0.0.1:80  passing")
	c.Delete("dc1", "a", 1)
	table.wait(t, "- web  web  a")
	if strings.Count(table.String(), "SERVICE") != 1 {
		t.Errorf("want one table and then changes:\n%s", table)
	}

	want := `"node":"b"`
	lines.wait(t, want)
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		all := strings.Split(strings.TrimSpace(lines.String()), "\n")
		var in []model.Instance
		if err := json.Unmarshal([]byte(all[len(all)-1]), &in); err == nil && len(in) == 2 && in[0].Node == "b" && in[1].Node == "c" {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("the last line is not the final result:\n%s", lines)
		}
	}
	for _, stop := range []func() error{stopTable, stopLines} {
		if err := stop(); err != nil {
			t.Errorf("an interrupted watch is not a failure: %v", err)
		}
	}
}

func TestWatchSaysWhyItIsWaiting(t *testing.T) {
	gone := httptest.NewServer(nil)
	gone.Close()
	out, errs, stop := watch(t, "-server", gone.URL, "web")
	errs.wait(t, "refused")
	time.Sleep(500 * time.Millisecond) // several more tries
	stop()
	if n := strings.Count(errs.String(), "\n"); n != 1 || out.String() != "" {
		t.Fatalf("%d complaints, output %q:\n%s", n, out, errs)
	}
	if err := runQuery(t.Context(), "watch", []string{"-server", gone.URL}, out, errs); err == nil {
		t.Fatal("watch without a service must fail")
	}
}

func TestRenderCommand(t *testing.T) {
	_, url := setup(t)
	path := filepath.Join(t.TempDir(), "in.j2")
	os.WriteFile(path, []byte(`{% for s in service("web", health="any") %}{{ s.node }}:{{ s.service.port }} {% endfor %}`), 0o600)
	var out bytes.Buffer
	if err := runQuery(t.Context(), "render", []string{"-server", url, path}, &out, &out); err != nil || out.String() != "a:80 b:80 " {
		t.Fatalf("%q %v", out.String(), err)
	}
	out.Reset()
	os.WriteFile(path, []byte(`x{{ nosuch }}`), 0o600)
	if err := runQuery(t.Context(), "render", []string{path, "-server", url}, &out, &out); err == nil || out.String() != "" {
		t.Fatalf("%q %v", out.String(), err)
	}
}
