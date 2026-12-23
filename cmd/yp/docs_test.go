package main

import (
	"bytes"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/goccy/go-yaml"

	"github.com/the-maldridge/yp/internal/agent"
	"github.com/the-maldridge/yp/internal/config"
	"github.com/the-maldridge/yp/internal/server"
)

// keys lists the YAML keys of a struct, and of those inside it.
func keys(t reflect.Type, into map[string]bool) {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return
	}
	for i := range t.NumField() {
		if k, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ","); k != "" {
			into[k] = true
			keys(t.Field(i).Type, into)
		}
	}
}

// Every setting and metric is in the reference, and every link in the
// documentation leads to a file.
func TestDocumentation(t *testing.T) {
	b, err := os.ReadFile("../../docs/reference.md")
	if err != nil {
		t.Fatal(err)
	}
	ref := string(b)
	want := map[string]bool{}
	for _, v := range []any{config.Server{}, config.Agent{}, agent.ServiceDef{}} {
		keys(reflect.TypeOf(v), want)
	}
	if len(want) < 40 {
		t.Fatalf("only %d keys: %v", len(want), want)
	}
	for k := range want {
		if !strings.Contains(ref, "`"+k+"`") && !strings.Contains(ref, "."+k+"`") {
			t.Errorf("the key %s is not in the reference", k)
		}
	}
	s := server.New(&config.Server{DC: "dc1", StateDir: t.TempDir(), PeerTTL: 1, Peers: []config.Peer{{DC: "dc2", Servers: []string{"http://127.0.0.1:1"}}}}, nil)
	if err := s.FollowPeers(nil); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	typed := regexp.MustCompile(`(?m)^# TYPE (\S+)`)
	names := typed.FindAllSubmatch(rec.Body.Bytes(), -1)
	if len(names) < 10 {
		t.Fatalf("%s", rec.Body)
	}
	// An agent with a drained service, so that every metric has a sample.
	svcDir, stateDir := t.TempDir(), t.TempDir()
	os.WriteFile(svcDir+"/web.yaml", []byte("name: web\n"), 0o644)
	os.WriteFile(stateDir+"/drain.json", []byte(`{"node": {"since": "2026-01-01T00:00:00Z"}}`), 0o644)
	ag := agent.New(&config.Agent{Servers: []string{"http://127.0.0.1:1"}, ServicesDir: svcDir, StateDir: stateDir,
		Templates: []config.Template{{Source: "/a", Dest: "/b"}}}, nil, nil)
	if _, err := ag.Loader().Scan(); err != nil {
		t.Fatal(err)
	}
	arec := httptest.NewRecorder()
	ag.MetricsHandler(time.Now).ServeHTTP(arec, httptest.NewRequest("GET", "/metrics", nil))
	agents := typed.FindAllSubmatch(arec.Body.Bytes(), -1)
	if len(agents) < 10 {
		t.Fatalf("%s", arec.Body)
	}
	names = append(names, agents...)
	for _, m := range names {
		if !bytes.Contains(b, m[1]) {
			t.Errorf("the metric %s is not in the reference", m[1])
		}
	}

	// The alerts use only metrics that exist, and labels that those have.
	exported := rec.Body.String() + arec.Body.String()
	raw, err := os.ReadFile("../../packaging/prometheus/alerts.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var alerts struct {
		Groups []struct {
			Rules []struct {
				Alert, Expr string
				Annotations map[string]string
			}
		}
	}
	if err := yaml.Unmarshal(raw, &alerts); err != nil {
		t.Fatal(err)
	}
	rules := 0
	for _, g := range alerts.Groups {
		for _, r := range g.Rules {
			rules++
			used := regexp.MustCompile(`\b(yp|process)_\w+`).FindAllString(r.Expr, -1)
			series := ""
			for _, m := range used {
				if !strings.Contains(exported, "# TYPE "+m+" ") {
					t.Errorf("%s uses %s, which does not exist", r.Alert, m)
				}
				series += strings.Join(regexp.MustCompile(`(?m)^`+m+`\{.*`).FindAllString(exported, -1), "\n")
			}
			for _, l := range regexp.MustCompile(`\$labels\.(\w+)`).FindAllStringSubmatch(r.Annotations["summary"], -1) {
				if l[1] != "instance" && !strings.Contains(series, l[1]+`="`) {
					t.Errorf("%s names the label %s, which its metrics lack", r.Alert, l[1])
				}
			}
		}
	}
	if rules < 10 {
		t.Errorf("only %d alerts", rules)
	}

	for _, dir := range []string{"../../", "../../docs/", "../../packaging/", "../../docs/results/"} {
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			if !strings.HasSuffix(e.Name(), ".md") {
				continue
			}
			b, _ := os.ReadFile(dir + e.Name())
			for _, m := range regexp.MustCompile(`\]\(([^)#:]+)(#[^)]*)?\)`).FindAllSubmatch(b, -1) {
				if _, err := os.Stat(dir + string(m[1])); err != nil {
					t.Errorf("%s%s links to %s, which does not exist", dir, e.Name(), m[1])
				}
			}
		}
	}
}
