package client

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/the-maldridge/yp/internal/api"
	"github.com/the-maldridge/yp/internal/catalog"
	"github.com/the-maldridge/yp/internal/model"
)

// silentProxy forwards TCP to a server until silenced. It then swallows
// everything and closes nothing, as when a host vanishes or a reset is lost.
func silentProxy(t *testing.T, to string) (addr string, silence func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var silent atomic.Bool
	pipe := func(dst, src net.Conn) {
		b := make([]byte, 32<<10)
		for {
			n, err := src.Read(b)
			if err != nil {
				if !silent.Load() {
					dst.Close()
				}
				return
			}
			if !silent.Load() {
				dst.Write(b[:n])
			}
		}
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { c.Close() })
			s, err := net.Dial("tcp", to)
			if err != nil {
				c.Close()
				continue
			}
			t.Cleanup(func() { s.Close() })
			go pipe(s, c)
			go pipe(c, s)
		}
	}()
	return ln.Addr().String(), func() { silent.Store(true) }
}

func TestWatchLeavesASilentServer(t *testing.T) {
	t.Parallel()
	h2 := func() (*catalog.Catalog, *httptest.Server) {
		cat := catalog.New()
		ts := httptest.NewUnstartedServer((&api.API{Catalog: cat}).Handler())
		ts.EnableHTTP2 = true
		ts.StartTLS()
		t.Cleanup(func() { ts.CloseClientConnections(); ts.Close() })
		return cat, ts
	}
	cat1, ts1 := h2()
	cat2, ts2 := h2()
	cat1.Upsert(node("a", 1, model.Passing))
	cat2.Upsert(node("a", 1, model.Passing))
	addr, silence := silentProxy(t, ts1.Listener.Addr().String())

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c := New(&http.Client{Transport: NewTransport(&tls.Config{InsecureSkipVerify: true})}, "https://"+addr, ts2.URL)
	ch := c.Watch(ctx, Query{Service: "web"}, WatchOptions{})
	if r := recv(t, ch, 3*time.Second); r == nil || r.Count != 1 {
		t.Fatalf("initial: %+v", r)
	}

	silence()
	start := time.Now()
	cat2.Upsert(node("b", 1, model.Passing))
	r := recv(t, ch, pingAfter+pingTimeout+2*time.Second)
	if r == nil || r.Count != 2 || r.Server != ts2.URL {
		t.Fatalf("watch did not move to the live server: %+v", r)
	}
	t.Logf("moved after %v", time.Since(start).Round(time.Millisecond))
}

// A quiet watch on a live server must not be mistaken for a dead one.
func TestPingsKeepAQuietWatch(t *testing.T) {
	t.Parallel()
	cat := catalog.New()
	cat.Upsert(node("a", 1, model.Passing))
	var requests atomic.Int32
	h := (&api.API{Catalog: cat}).Handler()
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		h.ServeHTTP(w, r)
	}))
	ts.EnableHTTP2 = true
	ts.StartTLS()
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), pingAfter+pingTimeout+2*time.Second)
	defer cancel()
	c := New(&http.Client{Transport: NewTransport(&tls.Config{InsecureSkipVerify: true})}, ts.URL)
	for range c.Watch(ctx, Query{Service: "web"}, WatchOptions{}) {
	}
	if n := requests.Load(); n != 2 {
		t.Fatalf("want the first query and one uninterrupted wait, got %d requests", n)
	}
}
