package api

import (
	"compress/gzip"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/the-maldridge/yp/internal/catalog"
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
	if r.StatusCode != 200 || len(m["instances"].([]any)) != 1 || r.Header.Get("X-YP-Index") != itoa(uint64(m["index"].(float64))) {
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
	_, s := setup()
	defer s.Close()
	do(t, "PUT", s.URL+"/v1/agent/node", nodeJSON)
	_, m := do(t, "GET", s.URL+"/v1/services?service=web", "")
	idx := itoa(uint64(m["index"].(float64)))

	// Blocks until this service changes, ignoring unrelated changes.
	done := make(chan map[string]any, 1)
	go func() {
		_, m := do(t, "GET", s.URL+"/v1/services?service=web&index="+idx+"&wait=5s", "")
		done <- m
	}()
	time.Sleep(50 * time.Millisecond)
	do(t, "PUT", s.URL+"/v1/agent/node",
		`{"name":"z","dc":"dc1","generation":1,"services":[{"name":"other","id":"other"}]}`)
	select {
	case <-done:
		t.Fatal("an unrelated change woke the query")
	case <-time.After(150 * time.Millisecond):
	}
	do(t, "PUT", s.URL+"/v1/agent/node", strings.Replace(nodeJSON, `"generation":1`, `"generation":2`, 1)+"")
	select {
	case <-done:
		t.Fatal("a renewal with identical content woke the query")
	case <-time.After(150 * time.Millisecond):
	}
	do(t, "PUT", s.URL+"/v1/agent/node", strings.Replace(
		strings.Replace(nodeJSON, `"generation":1`, `"generation":3`, 1), `"passing"`, `"critical"`, 1))
	select {
	case m = <-done:
		if len(m["instances"].([]any)) != 0 {
			t.Fatalf("critical instance should drop out: %v", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocking query did not wake")
	}

	// With nothing new, the wait times out and returns the same index.
	start := time.Now()
	_, m = do(t, "GET", s.URL+"/v1/services?service=web&index="+itoa(uint64(m["index"].(float64)))+"&wait=200ms", "")
	if time.Since(start) < 150*time.Millisecond {
		t.Fatal("wait returned early")
	}
}

func itoa(u uint64) string { b, _ := json.Marshal(u); return string(b) }

func TestServicesGzipAndSharedEncoding(t *testing.T) {
	a, s := setup()
	defer s.Close()
	do(t, "PUT", s.URL+"/v1/agent/node", nodeJSON)

	req, _ := http.NewRequest("GET", s.URL+"/v1/services?service=web", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	tr := &http.Transport{DisableCompression: true}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("not gzipped: %v", resp.Header)
	}
	zr, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.NewDecoder(zr).Decode(&m); err != nil || len(m["instances"].([]any)) != 1 {
		t.Fatalf("decode: %v %v", err, m)
	}

	// Two reads of an unchanged result share one encoding.
	q := catalog.Query{Service: "web"}
	r1 := a.Catalog.Block(t.Context(), q, 0)
	r2 := a.Catalog.Block(t.Context(), q, 0)
	if a.enc.full(q, &r1) != a.enc.full(q, &r2) {
		t.Fatal("encoding was rebuilt for an unchanged result")
	}
}
