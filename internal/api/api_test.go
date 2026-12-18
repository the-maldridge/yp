package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"svc/internal/catalog"
)

const nodeJSON = `{"name":"a","dc":"dc1","address":"10.0.0.1","generation":1,
"services":[{"name":"web","id":"web","port":80,"health":"passing"}]}`

func setup() (*API, *httptest.Server) {
	a := &API{Catalog: catalog.New()}
	return a, httptest.NewServer(a.Handler())
}

func do(t *testing.T, method, url, body string) (*http.Response, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	json.NewDecoder(resp.Body).Decode(&m)
	return resp, m
}

func TestPushAndQuery(t *testing.T) {
	_, s := setup()
	defer s.Close()
	if r, m := do(t, "PUT", s.URL+"/v1/agent/node", nodeJSON); r.StatusCode != 200 || m["changed"] != true {
		t.Fatalf("put: %d %v", r.StatusCode, m)
	}
	r, m := do(t, "GET", s.URL+"/v1/services?service=web", "")
	if r.StatusCode != 200 || len(m["instances"].([]any)) != 1 || r.Header.Get("X-Svc-Index") != "1" {
		t.Fatalf("services: %d %v %v", r.StatusCode, m, r.Header)
	}
	if _, m := do(t, "GET", s.URL+"/v1/dcs", ""); m["dcs"].([]any)[0] != "dc1" {
		t.Fatalf("dcs: %v", m)
	}
	if r, _ := do(t, "GET", s.URL+"/v1/nodes/dc1/zzz", ""); r.StatusCode != 404 {
		t.Fatalf("missing node: %d", r.StatusCode)
	}
}

func TestStrictAndInvalid(t *testing.T) {
	_, s := setup()
	defer s.Close()
	if r, _ := do(t, "PUT", s.URL+"/v1/agent/node", `{"name":"a","dc":"d","bogus":1}`); r.StatusCode != 400 {
		t.Fatalf("unknown field: %d", r.StatusCode)
	}
	if r, _ := do(t, "PUT", s.URL+"/v1/agent/node", `{"name":"a"}`); r.StatusCode != 400 {
		t.Fatalf("invalid node: %d", r.StatusCode)
	}
}

func TestAuthorizer(t *testing.T) {
	a, s := setup()
	defer s.Close()
	a.Authorize = func(r *http.Request, dc, node string) error { return ErrForbidden }
	if r, _ := do(t, "PUT", s.URL+"/v1/agent/node", nodeJSON); r.StatusCode != 403 {
		t.Fatalf("want 403, got %d", r.StatusCode)
	}
	if r, _ := do(t, "DELETE", s.URL+"/v1/agent/node?dc=dc1&node=a&generation=1", ""); r.StatusCode != 403 {
		t.Fatalf("delete want 403, got %d", r.StatusCode)
	}
}

func TestBlockingQuery(t *testing.T) {
	a, s := setup()
	defer s.Close()
	done := make(chan map[string]any, 1)
	go func() {
		_, m := do(t, "GET", s.URL+"/v1/services?index=0&wait=5s&service=web", "")
		done <- m
	}()
	time.Sleep(50 * time.Millisecond)
	do(t, "PUT", s.URL+"/v1/agent/node", nodeJSON)
	select {
	case m := <-done:
		if len(m["instances"].([]any)) != 1 {
			t.Fatalf("blocking result: %v", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocking query did not wake")
	}
	// A wait with nothing new returns after the timeout with the same index.
	start := time.Now()
	do(t, "GET", s.URL+"/v1/services?index="+itoa(a.Catalog.Index())+"&wait=200ms", "")
	if time.Since(start) < 150*time.Millisecond {
		t.Fatal("wait returned early")
	}
}

func itoa(u uint64) string { b, _ := json.Marshal(u); return string(b) }
