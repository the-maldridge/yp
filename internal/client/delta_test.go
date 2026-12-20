package client

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/the-maldridge/yp/internal/api"
	"github.com/the-maldridge/yp/internal/catalog"
	"github.com/the-maldridge/yp/internal/model"
)

// recorder serves an API that can be replaced, and counts the kinds of answer.
type recorder struct {
	api     atomic.Pointer[http.Handler]
	request func(*http.Request) // may alter requests
	answer  func(http.Header)   // may alter answers
	deltas  atomic.Int64
	fulls   atomic.Int64
}

type tamper struct {
	http.ResponseWriter
	rec *recorder
}

func (w tamper) Write(b []byte) (int, error) {
	if w.rec.answer != nil {
		w.rec.answer(w.Header())
	}
	if w.Header().Get("X-YP-Since") != "" {
		w.rec.deltas.Add(1)
	} else {
		w.rec.fulls.Add(1)
	}
	return w.ResponseWriter.Write(b)
}

func (rec *recorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if rec.request != nil {
		rec.request(r)
	}
	(*rec.api.Load()).ServeHTTP(tamper{w, rec}, r)
}

func (rec *recorder) serve(c *catalog.Catalog) {
	h := (&api.API{Catalog: c}).Handler()
	rec.api.Store(&h)
}

func fleet(n int) *catalog.Catalog {
	c := catalog.New()
	c.Spacing = 0 // each change is to arrive on its own
	for i := range n {
		c.Upsert(node(fmt.Sprintf("h%02d", i), 1, model.Passing))
	}
	return c
}

// checkWatch makes changes and checks that each is delivered as the full list.
func checkWatch(t *testing.T, rec *recorder, next func(round int, c *catalog.Catalog) *catalog.Catalog) {
	t.Helper()
	cat := fleet(20)
	rec.serve(cat)
	ts := httptest.NewServer(rec)
	defer ts.Close()
	c := New(nil, ts.URL)
	c.Wait = 50 * time.Millisecond // so that unchanged answers are mixed in
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	ch := c.Watch(ctx, Query{Service: "web"}, WatchOptions{Decode: true, MinBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond})
	defer func() {
		cancel()
		for range ch {
		}
	}()
	var before *Response
	var copied []model.Instance
	for round := range 8 {
		if round > 0 {
			cat = next(round, cat)
		}
		want, _ := cat.Services(catalog.Query{Service: "web"})
		r := recv(t, ch, 5*time.Second)
		if r == nil || r.Count != len(want) || !reflect.DeepEqual(r.Instances, want) {
			t.Fatalf("round %d: got %+v\nwant %+v", round, r, want)
		}
		if before != nil && !reflect.DeepEqual(before.Instances, copied) {
			t.Fatal("a delivered result was modified afterwards")
		}
		before, copied = r, append([]model.Instance(nil), r.Instances...)
		if x := recv(t, ch, 80*time.Millisecond); x != nil {
			t.Fatalf("round %d: delivered again without a change: %+v", round, x)
		}
	}
	t.Logf("%d deltas, %d full", rec.deltas.Load(), rec.fulls.Load())
}

// change fails one host and returns another.
func change(round int, c *catalog.Catalog) *catalog.Catalog {
	h := model.Critical
	if round%2 == 0 {
		h = model.Passing
	}
	c.Upsert(node(fmt.Sprintf("h%02d", (round-1)/2), uint64(round+1), h))
	return c
}

func TestWatchIsSentDeltas(t *testing.T) {
	rec := &recorder{}
	checkWatch(t, rec, change)
	if rec.fulls.Load() != 1 || rec.deltas.Load() < 7 {
		t.Fatal("want one full result and then only deltas")
	}
}

func TestWatchWithAServerThatHasNoDeltas(t *testing.T) {
	rec := &recorder{request: func(r *http.Request) {
		q := r.URL.Query()
		q.Del("delta")
		r.URL.RawQuery = q.Encode()
	}}
	checkWatch(t, rec, change)
	if rec.deltas.Load() != 0 {
		t.Fatal("got a delta from a server without them")
	}
}

// The server restarts behind the same address without the watch seeing an error.
func TestWatchAcrossAnUnseenRestart(t *testing.T) {
	rec := &recorder{}
	checkWatch(t, rec, func(round int, c *catalog.Catalog) *catalog.Catalog {
		c = fleet(20 + round)
		rec.serve(c)
		return c
	})
}

func TestWatchRefusesADeltaThatDoesNotFit(t *testing.T) {
	for _, header := range []string{"X-YP-Since", "X-YP-Count"} {
		t.Run(header, func(t *testing.T) {
			rec := &recorder{answer: func(h http.Header) {
				if h.Get("X-YP-Since") != "" {
					h.Set(header, "7")
				}
			}}
			checkWatch(t, rec, change)
			if rec.fulls.Load() < 8 {
				t.Fatal("bad deltas were not replaced by full results")
			}
		})
	}
}
