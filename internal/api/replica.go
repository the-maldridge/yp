package api

import (
	"crypto/rand"
	"net/http"

	"github.com/the-maldridge/yp/internal/model"
)

// Replica is the answer to GET /v1/replica: the nodes registered with this
// server, or what has changed since the caller last asked.
type Replica struct {
	DC string `json:"dc"`
	// Feed identifies the server process. Index means something only with it.
	Feed  string `json:"feed"`
	Index uint64 `json:"index"`
	// The rest is as in catalog.Feed.
	Full    bool         `json:"full,omitempty"`
	Nodes   []model.Node `json:"nodes,omitempty"`
	Removed []string     `json:"removed,omitempty"`
}

func (a *API) replica(w http.ResponseWriter, r *http.Request) {
	index, wait, _, err := waitParams(r)
	if err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	a.feedOnce.Do(func() { a.feed = rand.Text() })
	if r.URL.Query().Get("feed") != a.feed {
		index = 0
	}
	ctx, cancel := a.waitContext(r.Context(), wait)
	defer cancel()
	f := a.Catalog.Feed(ctx, index)
	if a.stopping() {
		a.refuseStopping(w)
		return
	}
	var e encoded
	e.build(Replica{DC: a.DC, Feed: a.feed, Index: f.Index, Full: f.Full, Nodes: f.Nodes, Removed: f.Removed}, minGzip)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Add("Vary", "Accept-Encoding")
	body := e.plain
	if e.gz != nil && acceptsGzip(r) {
		w.Header().Set("Content-Encoding", "gzip")
		body = e.gz
	}
	w.Write(body)
}
