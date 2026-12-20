package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/the-maldridge/yp/internal/catalog"
	"github.com/the-maldridge/yp/internal/model"
)

func TestPrometheusTargets(t *testing.T) {
	c := catalog.New()
	ready := true
	a := &API{Catalog: c, DC: "dc1", Ready: func() bool { return ready }}
	get := func(path string) (int, string) {
		t.Helper()
		w := httptest.NewRecorder()
		a.ReadHandler().ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("%s: content type %q", path, ct)
		}
		return w.Code, strings.TrimSpace(w.Body.String())
	}
	// Prometheus takes null for an error.
	if code, body := get("/v1/prometheus"); code != 200 || body != "[]" {
		t.Fatalf("empty: %d %s", code, body)
	}
	for _, n := range []model.Node{
		{Name: "a", DC: "dc1", Address: "10.0.0.1", Generation: 1, Services: []model.Service{
			{Name: "db", ID: "db", Labels: map[string]string{"metrics_port": "9187"}},
			{Name: "mute", ID: "mute"},
			{Name: "web", ID: "web-1", Port: 80, Tags: []string{"metrics", "prod"}, Health: model.Critical,
				Labels: map[string]string{"a-b": "dash", "a_b": "exact", "a.b": "dot", "é": "x"}},
		}},
		{Name: "b", DC: "dc1", Generation: 1, Services: []model.Service{{Name: "web", ID: "web", Port: 80}}},
		{Name: "c", DC: "dc2", Address: "fd00::1", Generation: 1, Services: []model.Service{{Name: "web", ID: "web", Port: 80}}},
	} {
		if _, err := c.Upsert(n); err != nil {
			t.Fatal(err)
		}
	}
	targets := func(query string) string {
		t.Helper()
		code, body := get("/v1/prometheus" + query)
		var groups []targetGroup
		if err := json.Unmarshal([]byte(body), &groups); err != nil || code != http.StatusOK {
			t.Fatalf("%s: %d %v %s", query, code, err, body)
		}
		var all []string
		for _, g := range groups {
			all = append(all, g.Targets...)
		}
		return strings.Join(all, " ")
	}
	for query, want := range map[string]string{
		"":                            "10.0.0.1:9187 10.0.0.1:80 b:80",
		"?service=web":                "10.0.0.1:80 b:80",
		"?service=web&health=passing": "b:80",
		"?service=web&dc=any":         "10.0.0.1:80 b:80 [fd00::1]:80",
		"?tag=metrics":                "10.0.0.1:80",
		"?node=b":                     "b:80",
	} {
		if got := targets(query); got != want {
			t.Errorf("%q: got %s, want %s", query, got, want)
		}
	}

	_, body := get("/v1/prometheus?tag=metrics")
	var groups []targetGroup
	json.Unmarshal([]byte(body), &groups)
	want := map[string]string{
		"__meta_yp_service": "web", "__meta_yp_id": "web-1", "__meta_yp_node": "a", "__meta_yp_dc": "dc1",
		"__meta_yp_health": "critical", "__meta_yp_tags": ",metrics,prod,",
		"__meta_yp_label_a_b": "exact", "__meta_yp_label__": "x",
	}
	if !reflect.DeepEqual(groups[0].Labels, want) {
		t.Errorf("labels: %v", groups[0].Labels)
	}
	if code, _ := get("/v1/prometheus?health=good"); code != 400 {
		t.Errorf("bad health: %d", code)
	}
	ready = false // an empty list here would end all scraping
	if code, _ := get("/v1/prometheus"); code != 503 {
		t.Errorf("not ready: %d", code)
	}
}
