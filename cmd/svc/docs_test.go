package main

import (
	"bytes"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"svc/internal/agent"
	"svc/internal/config"
	"svc/internal/server"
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
	names := regexp.MustCompile(`(?m)^# TYPE (\S+)`).FindAllSubmatch(rec.Body.Bytes(), -1)
	if len(names) < 10 {
		t.Fatalf("%s", rec.Body)
	}
	for _, m := range names {
		if !bytes.Contains(b, m[1]) {
			t.Errorf("the metric %s is not in the reference", m[1])
		}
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
