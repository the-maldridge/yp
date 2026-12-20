package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/the-maldridge/yp/internal/client"
	"github.com/the-maldridge/yp/internal/config"
	"github.com/the-maldridge/yp/internal/model"
)

// A server that is stopped in good order must not hold on to its watchers.
func TestStopSendsWatchersElsewhere(t *testing.T) {
	var srv [2]*Server
	var ts [2]*httptest.Server
	for i := range srv {
		srv[i] = New(&config.Server{DC: "dc1"}, nil)
		srv[i].Catalog.Spacing = 0
		ts[i] = httptest.NewServer(srv[i].Handler())
		defer ts[i].Close()
	}
	put := func(s *Server, name string) {
		if _, err := s.Catalog.Upsert(model.Node{Name: name, DC: "dc1", Generation: 1,
			Services: []model.Service{{Name: "web", ID: "web"}}}); err != nil {
			t.Fatal(err)
		}
	}
	put(srv[0], "a")
	put(srv[1], "a")

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	nodes := make(chan error, 1)
	go func() {
		resp, err := http.Get(fmt.Sprintf("%s/v1/nodes?index=%d&wait=20s", ts[0].URL, srv[0].Catalog.Index()))
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode != http.StatusServiceUnavailable {
				err = fmt.Errorf("a waiting read of nodes got %s", resp.Status)
			}
		}
		nodes <- err
	}()
	ch := client.New(nil, ts[0].URL, ts[1].URL).Watch(ctx, client.Query{Service: "web"}, client.WatchOptions{})
	if r := <-ch; r == nil || r.Server != ts[0].URL {
		t.Fatalf("first: %+v", r)
	}
	time.Sleep(100 * time.Millisecond) // until both are waiting

	start := time.Now()
	srv[0].Stop()
	srv[0].Stop() // harmless
	if err := ts[0].Config.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("the listener took %v to shut down", d)
	}
	if err := <-nodes; err != nil {
		t.Error(err)
	}
	put(srv[1], "b")
	if r := <-ch; r == nil || r.Server != ts[1].URL || r.Count != 2 {
		t.Fatalf("after the stop: %+v", r)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("the watcher took %v to hear of a change on the other server", d)
	}
}

func TestStoppingRefusesReadsButTakesWrites(t *testing.T) {
	s := New(&config.Server{DC: "dc1"}, nil)
	s.Stop()
	for _, c := range []struct {
		method, path, body string
		want               int
	}{
		{"GET", "/v1/services?service=web", "", 503},
		{"GET", "/ready", "", 503},
		{"GET", "/metrics", "", 200},
		{"PUT", "/v1/agent/node", `{"name":"a","dc":"dc1","generation":1}`, 200},
	} {
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest(c.method, c.path, strings.NewReader(c.body)))
		if w.Code != c.want {
			t.Errorf("%s %s: %d %s, want %d", c.method, c.path, w.Code, w.Body, c.want)
		}
	}
}
