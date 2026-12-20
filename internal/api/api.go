// Package api serves the JSON HTTP API used by agents, peers and
// other programs. All of it is plain JSON over HTTP(S); there is no other RPC.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/the-maldridge/yp/internal/catalog"
	"github.com/the-maldridge/yp/internal/model"
)

// MaxWait bounds blocking queries.
const MaxWait = 5 * time.Minute

// Authorizer decides whether the caller of r may write the named node. The
// default allows everything; mTLS identity checks replace it.
type Authorizer func(r *http.Request, dc, node string) error

// ErrForbidden is returned by an Authorizer to produce a 403.
var ErrForbidden = errors.New("forbidden")

// API wires catalog operations to HTTP handlers.
type API struct {
	Catalog *catalog.Catalog
	// DC is the datacenter that queries mean when they name none.
	DC        string
	Authorize Authorizer
	// Ready reports whether the catalog is complete enough to answer from.
	// While it is false reads fail with 503, so that clients try another
	// server and keep the result they have; writes are still accepted. Nil
	// means always ready.
	Ready func() bool
	// Stopping, if set, is closed when the server is about to stop. Waiting
	// reads then end with 503, as do later ones, so that clients move to
	// another server.
	Stopping <-chan struct{}
	// Peers, if set, describes the other datacenters being followed.
	Peers func() []PeerStatus
	// Answers, if set, counts the answers to service queries.
	Answers *Answers

	enc encodedCache

	feedOnce sync.Once
	feed     string
}

// PeerStatus says how well another datacenter is being followed.
type PeerStatus struct {
	DC string `json:"dc"`
	// Up is false while none of its servers answers.
	Up bool `json:"up"`
	// AgeSeconds is the time since one last did.
	AgeSeconds float64 `json:"age_seconds"`
	// Dead means that this is longer than peer_ttl, so that its nodes have
	// been dropped.
	Dead bool `json:"dead"`
}

// dc returns the datacenter that a request asks for, "" meaning all.
func (a *API) dc(r *http.Request) string {
	switch dc := r.URL.Query().Get("dc"); dc {
	case "":
		return a.DC
	case model.AnyDC:
		return ""
	default:
		return dc
	}
}

// Handler returns the full API: reads and agent writes.
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /v1/agent/node", a.putNode)
	mux.HandleFunc("DELETE /v1/agent/node", a.deleteNode)
	a.reads(mux)
	return mux
}

// ReadHandler returns only the read endpoints, for listeners that must not
// accept registrations.
func (a *API) ReadHandler() http.Handler {
	mux := http.NewServeMux()
	a.reads(mux)
	return mux
}

func (a *API) reads(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/services", a.whenReady(a.services))
	mux.HandleFunc("GET /v1/prometheus", a.whenReady(a.prometheus))
	mux.HandleFunc("GET /v1/nodes", a.whenReady(a.nodes))
	mux.HandleFunc("GET /v1/nodes/{dc}/{name}", a.whenReady(a.node))
	mux.HandleFunc("GET /v1/dcs", a.whenReady(a.dcs))
	mux.HandleFunc("GET /v1/replica", a.whenReady(a.replica))
}

func (a *API) whenReady(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.stopping() {
			a.refuseStopping(w)
			return
		}
		if a.Ready != nil && !a.Ready() {
			httpError(w, http.StatusServiceUnavailable, "server is starting and its catalog is not complete yet")
			return
		}
		h(w, r)
	}
}

func (a *API) stopping() bool {
	select {
	case <-a.Stopping:
		return true
	default:
		return false
	}
}

func (a *API) refuseStopping(w http.ResponseWriter) {
	httpError(w, http.StatusServiceUnavailable, "server is stopping")
}

// waitContext returns a context for a read that may wait: it ends after wait,
// or when the server is stopping.
func (a *API) waitContext(ctx context.Context, wait time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	if a.Stopping != nil {
		go func() {
			select {
			case <-a.Stopping:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	return ctx, cancel
}

func (a *API) authorize(w http.ResponseWriter, r *http.Request, dc, node string) bool {
	if a.Authorize == nil {
		return true
	}
	if err := a.Authorize(r, dc, node); err != nil {
		status := http.StatusForbidden
		if !errors.Is(err, ErrForbidden) {
			status = http.StatusUnauthorized
		}
		httpError(w, status, err.Error())
		return false
	}
	return true
}

func (a *API) putNode(w http.ResponseWriter, r *http.Request) {
	var n model.Node
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&n); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !a.authorize(w, r, n.DC, n.Name) {
		return
	}
	changed, err := a.Catalog.Upsert(n)
	if err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"changed": changed, "index": a.Catalog.Index()})
}

func (a *API) deleteNode(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	dc, node := q.Get("dc"), q.Get("node")
	gen, err := strconv.ParseUint(q.Get("generation"), 10, 64)
	if dc == "" || node == "" || err != nil {
		httpError(w, http.StatusBadRequest, "dc, node and generation are required")
		return
	}
	if !a.authorize(w, r, dc, node) {
		return
	}
	changed := a.Catalog.Delete(dc, node, gen)
	writeJSON(w, http.StatusOK, map[string]any{"changed": changed, "index": a.Catalog.Index()})
}

// waitParams reads ?index=N&wait=D. have is false when no index was given.
func waitParams(r *http.Request) (index uint64, wait time.Duration, have bool, err error) {
	q := r.URL.Query()
	s := q.Get("index")
	if s == "" {
		return 0, 0, false, nil
	}
	if index, err = strconv.ParseUint(s, 10, 64); err != nil {
		return 0, 0, false, errors.New("bad index")
	}
	wait = MaxWait
	if ws := q.Get("wait"); ws != "" {
		d, err := time.ParseDuration(ws)
		if err != nil || d < 0 {
			return 0, 0, false, errors.New("bad wait")
		}
		wait = min(d, MaxWait)
	}
	return index, wait, true, nil
}

type servicesResponse struct {
	// Index identifies this result. Pass it back as ?index= to block until
	// the result changes. It is per server; compare only for equality.
	Index     uint64           `json:"index"`
	Instances []model.Instance `json:"instances"`
}

// deltaResponse answers a query with ?delta=1 when the server knows how the
// result differs from the one the caller holds. It is marked by the header
// X-YP-Since, and has neither list when nothing changed.
type deltaResponse struct {
	Index uint64 `json:"index"`
	// Since is the ?index= the caller gave, which this is the difference from.
	Since uint64 `json:"since"`
	// Removed names instances no longer in the result. Ignore unknown ones.
	Removed []model.InstanceKey `json:"removed,omitempty"`
	// Changed holds new and altered instances, whole.
	Changed []model.Instance `json:"changed,omitempty"`
}

// query reads which instances a request asks for. health is the worst to
// include if it does not say.
func (a *API) query(r *http.Request, health string) (catalog.Query, error) {
	v := r.URL.Query()
	q := catalog.Query{DC: a.dc(r), Node: v.Get("node"), Service: v.Get("service"), Tag: v.Get("tag")}
	if h := v.Get("health"); h != "" {
		health = h
	}
	if health == "any" {
		q.AnyHealth = true
		return q, nil
	}
	var err error
	q.MaxHealth, err = model.ParseHealth(health)
	return q, err
}

func (a *API) services(w http.ResponseWriter, r *http.Request) {
	index, wait, have, err := waitParams(r)
	if err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	v := r.URL.Query()
	delta := false
	if s := v.Get("delta"); s != "" {
		if delta, err = strconv.ParseBool(s); err != nil {
			httpError(w, http.StatusBadRequest, "bad delta")
			return
		}
	}
	q, err := a.query(r, "passing")
	if err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	if have {
		var cancel context.CancelFunc
		ctx, cancel = a.waitContext(ctx, wait)
		defer cancel()
	} else {
		index = 0
	}
	// With no index given this returns at once: no version is 0.
	res := a.Catalog.Block(ctx, q, index)
	if a.stopping() {
		a.refuseStopping(w)
		return
	}
	kind, e := answerFull, (*encoded)(nil)
	if have && delta && res.Knows(index) {
		kind = answerDelta
		if index == res.Version {
			kind = answerUnchanged
		}
		e = a.enc.delta(q, &res, index)
		w.Header().Set("X-YP-Since", strconv.FormatUint(index, 10))
	} else {
		e = a.enc.full(q, &res)
	}
	w.Header().Set("X-YP-Index", strconv.FormatUint(res.Version, 10))
	w.Header().Set("X-YP-Count", strconv.Itoa(len(res.Instances)))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Add("Vary", "Accept-Encoding")
	body := e.plain
	if e.gz != nil && acceptsGzip(r) {
		w.Header().Set("Content-Encoding", "gzip")
		body = e.gz
	}
	a.Answers.count(kind, len(body))
	w.Write(body)
}

func acceptsGzip(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept-Encoding"), "gzip")
}

func (a *API) nodes(w http.ResponseWriter, r *http.Request) {
	index, wait, have, err := waitParams(r)
	if err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if have {
		ctx, cancel := a.waitContext(r.Context(), wait)
		defer cancel()
		a.Catalog.Wait(ctx, index)
		if a.stopping() {
			a.refuseStopping(w)
			return
		}
	}
	idx := a.Catalog.Index()
	ns := a.Catalog.Nodes(a.dc(r))
	if ns == nil {
		ns = []model.Node{}
	}
	w.Header().Set("X-YP-Index", strconv.FormatUint(idx, 10))
	writeJSON(w, http.StatusOK, map[string]any{"index": idx, "nodes": ns})
}

func (a *API) node(w http.ResponseWriter, r *http.Request) {
	n, ok := a.Catalog.Node(r.PathValue("dc"), r.PathValue("name"))
	if !ok {
		httpError(w, http.StatusNotFound, "no such node")
		return
	}
	writeJSON(w, http.StatusOK, n)
}

func (a *API) dcs(w http.ResponseWriter, r *http.Request) {
	d := a.Catalog.DCs()
	if d == nil {
		d = []string{}
	}
	peers := []PeerStatus{}
	if a.Peers != nil {
		peers = a.Peers()
	}
	writeJSON(w, http.StatusOK, map[string]any{"dcs": d, "peers": peers})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func httpError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
