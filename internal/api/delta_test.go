package api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/the-maldridge/yp/internal/catalog"
	"github.com/the-maldridge/yp/internal/model"
)

func addWeb(t *testing.T, c *catalog.Catalog, name string, gen uint64, h model.Health) {
	t.Helper()
	_, err := c.Upsert(model.Node{Name: name, DC: "dc1", Address: "10.0.0.1", Generation: gen,
		Services: []model.Service{{Name: "web", ID: "web", Port: 80, Health: h}}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestDeltaAnswers(t *testing.T) {
	a, s := setup()
	defer s.Close()
	a.Answers = &Answers{}
	for i := range 10 {
		addWeb(t, a.Catalog, fmt.Sprint("h", i), 1, model.Passing)
	}
	get := func(query string) (*http.Response, map[string]any) {
		t.Helper()
		r, m := do(t, "GET", s.URL+"/v1/services?service=web"+query, "")
		if r.StatusCode != 200 {
			t.Fatalf("%s: %d %v", query, r.StatusCode, m)
		}
		return r, m
	}
	r, m := get("&delta=1")
	first := r.Header.Get("X-YP-Index")
	if r.Header.Get("X-YP-Since") != "" || len(m["instances"].([]any)) != 10 {
		t.Fatalf("a caller holding nothing needs the full result: %v %v", r.Header, m)
	}

	// Unchanged: neither list, and no instances.
	r, m = get("&delta=1&wait=10ms&index=" + first)
	if r.Header.Get("X-YP-Since") != first || r.Header.Get("X-YP-Index") != first || len(m) != 2 {
		t.Fatalf("unchanged: %v %v", r.Header, m)
	}

	// One gone and one new, each since the first version, joined.
	addWeb(t, a.Catalog, "h3", 2, model.Critical)
	get("")
	addWeb(t, a.Catalog, "new", 1, model.Passing)
	r, m = get("&delta=1&index=" + first)
	removed, changed := m["removed"].([]any), m["changed"].([]any)
	if r.Header.Get("X-YP-Since") != first || r.Header.Get("X-YP-Count") != "10" ||
		len(removed) != 1 || removed[0].(map[string]any)["node"] != "h3" ||
		len(changed) != 1 || changed[0].(map[string]any)["node"] != "new" || m["instances"] != nil {
		t.Fatalf("delta: %v %v", r.Header, m)
	}

	// Full results for a version the server does not know, for a caller that
	// did not ask for a delta, and for a query that names no service.
	for _, q := range []string{"&delta=1&index=12345", "&index=" + first, "&delta=0&index=" + first} {
		if r, m = get(q); r.Header.Get("X-YP-Since") != "" || len(m["instances"].([]any)) != 10 {
			t.Fatalf("%s: %v %v", q, r.Header, m)
		}
	}
	if r, m := do(t, "GET", s.URL+"/v1/services?delta=1&index=1", ""); r.Header.Get("X-YP-Since") != "" || m["instances"] == nil {
		t.Fatalf("no service: %v %v", r.Header, m)
	}
	if r, _ := do(t, "GET", s.URL+"/v1/services?service=web&delta=maybe", ""); r.StatusCode != 400 {
		t.Fatalf("bad delta: %d", r.StatusCode)
	}

	var b strings.Builder
	a.Answers.WriteMetrics(&b)
	for _, want := range []string{`answers_total{kind="full"} 6`, `answers_total{kind="delta"} 1`, `answers_total{kind="unchanged"} 1`} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("metrics lack %s:\n%s", want, b.String())
		}
	}
}
