// Package ui serves read-only web pages that show what is in the catalog.
//
// They are plain HTML made on the server, without scripts. Every filter is in
// the URL, so that a view can be bookmarked or sent to someone. Links are
// relative, so that a proxy can serve the pages under any prefix.
package ui

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/the-maldridge/yp/internal/api"
	"github.com/the-maldridge/yp/internal/catalog"
	"github.com/the-maldridge/yp/internal/model"
)

const (
	perPage        = 200
	refreshSeconds = "10"
	maxTags        = 8 // shown for each service
)

//go:embed page.html style.css
var files embed.FS

var pages = template.Must(template.New("page.html").Funcs(template.FuncMap{
	"hostport": hostport,
	"age":      func(s float64) string { return (time.Duration(s) * time.Second).String() },
	"more":     func(tags []string) int { return max(0, len(tags)-maxTags) },
	"first":    func(tags []string) []string { return tags[:min(len(tags), maxTags)] },
	"lease":    func(ms int64) string { return (time.Duration(ms) * time.Millisecond).String() },
}).ParseFS(files, "page.html"))

// UI serves the pages.
type UI struct {
	Catalog *catalog.Catalog
	// DC is the server's own datacenter.
	DC string
	// Ready, if set, says why the catalog cannot be shown, or "".
	Ready func() string
	// Peers describes the other datacenters.
	Peers func() []api.PeerStatus
}

// Handler serves the pages under /ui/.
func (u *UI) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ui/{$}", u.page("services", u.services))
	mux.HandleFunc("GET /ui/instances", u.page("instances", u.instances))
	mux.HandleFunc("GET /ui/nodes", u.page("nodes", u.nodes))
	mux.HandleFunc("GET /ui/node", u.page("node", u.node))
	mux.HandleFunc("GET /ui/style.css", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=300")
		http.ServeFileFS(w, r, files, "style.css")
	})
	return mux
}

// view is what page.html is given.
type view struct {
	Page  string
	Title string
	DC    string // the server's
	DCs   []string
	Peers []api.PeerStatus
	At    time.Time
	// Error replaces the rest of the page.
	Error string

	F filters
	// Total rows match, of which those from First to Last are shown.
	Total, First, Last int

	Services  []catalog.ServiceSummary
	Instances []model.Instance
	Nodes     []nodeRow
	Node      *model.Node
}

type nodeRow struct {
	model.Node
	Passing, Warning, Critical, Drained int
}

// filters is what the URL asks for. The names are those of yp query's flags.
type filters struct {
	Service, Tag, Node string
	// DC is "" for all. The pages show everything unless told otherwise,
	// unlike a query, which is for finding something to connect to.
	DC string
	// Health is "" for any, the worst to include, "failing" for warning and
	// critical, or "drained" for only those drained.
	Health string
	// Q is words that must all be found somewhere in a row.
	Q       string
	Refresh bool
	page    int
}

var errNoNode = errors.New("This node is not in the catalog. It may have stopped, or lost its lease.")

func parse(r *http.Request) (f filters, err error) {
	v := r.URL.Query()
	get := func(k string) string { return strings.TrimSpace(v.Get(k)) }
	f = filters{Service: get("service"), Tag: get("tag"), Node: get("node"), DC: get("dc"), Health: get("health"), Q: get("q"),
		Refresh: v.Get("refresh") != "", page: 1}
	if f.DC == model.AnyDC {
		f.DC = ""
	}
	if f.Health == "any" {
		f.Health = ""
	}
	if f.Health != "" && f.Health != "failing" && f.Health != "drained" {
		if _, err := model.ParseHealth(f.Health); err != nil {
			return f, err
		}
	}
	if s := v.Get("page"); s != "" {
		if f.page, err = strconv.Atoi(s); err != nil || f.page < 1 {
			return f, errors.New("bad page")
		}
	}
	return f, nil
}

// Link returns a page's address with these filters, changed by pairs of a name
// and a value.
func (f filters) Link(page string, pairs ...string) string {
	v := url.Values{}
	set := func(k, s string) {
		if v.Del(k); s != "" {
			v.Set(k, s)
		}
	}
	for k, s := range map[string]string{"service": f.Service, "tag": f.Tag, "node": f.Node, "dc": f.DC, "health": f.Health, "q": f.Q} {
		set(k, s)
	}
	if f.Refresh {
		set("refresh", "1")
	}
	for i := 0; i+1 < len(pairs); i += 2 {
		set(pairs[i], pairs[i+1])
	}
	if len(v) == 0 {
		return page
	}
	return page + "?" + v.Encode()
}

// Go is Link without any of the filters but the datacenter.
func (f filters) Go(page string, pairs ...string) string {
	return filters{DC: f.DC, Refresh: f.Refresh}.Link(page, pairs...)
}

// API returns the address of the same instances as JSON, or "" if the API has
// no such filter.
func (f filters) API() string {
	if f.Q != "" || f.Health == "failing" {
		return ""
	}
	g := f
	g.Refresh = false
	return g.Link("../v1/services", "dc", or(f.DC, model.AnyDC), "health", or(f.Health, "any"))
}

// Filtered reports whether anything is left out.
func (f filters) Filtered() bool {
	return f.Service+f.Tag+f.Node+f.DC+f.Health+f.Q != ""
}

func (f filters) Prev() int { return f.page - 1 }
func (f filters) Next() int { return f.page + 1 }

func or(s, other string) string {
	if s == "" {
		return other
	}
	return s
}

// words returns a function that reports whether all of f.Q's words are in any
// of the given texts.
func (f filters) words() func(texts ...string) bool {
	want := strings.Fields(strings.ToLower(f.Q))
	return func(texts ...string) bool {
		if len(want) == 0 {
			return true
		}
		// The separator keeps a word from matching across two texts.
		all := strings.ToLower(strings.Join(texts, "\n"))
		return !slices.ContainsFunc(want, func(w string) bool { return !strings.Contains(all, w) })
	}
}

// cut keeps the rows of the page asked for.
func cut[T any](v *view, rows []T) []T {
	v.Total = len(rows)
	if pages := (len(rows) + perPage - 1) / perPage; v.F.page > pages {
		v.F.page = max(1, pages) // the list has become shorter
	}
	from := (v.F.page - 1) * perPage
	to := min(from+perPage, len(rows))
	v.First, v.Last = from+1, to
	return rows[from:to]
}

// page wraps a function that fills in a view.
func (u *UI) page(name string, fill func(*view) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v := view{Page: name, Title: name, DC: u.DC, At: time.Now()}
		status := http.StatusOK
		f, err := parse(r)
		v.F = f
		why := ""
		if u.Ready != nil {
			why = u.Ready()
		}
		switch {
		case why != "":
			status, v.Error = http.StatusServiceUnavailable, why
			v.F.Refresh = true // until it is ready
		case err != nil:
			status, v.Error = http.StatusBadRequest, err.Error()
		default:
			if u.Peers != nil {
				v.Peers = u.Peers()
			}
			v.DCs = append(u.Catalog.DCs(), u.DC)
			for _, p := range v.Peers {
				v.DCs = append(v.DCs, p.DC)
			}
			if f.DC != "" {
				v.DCs = append(v.DCs, f.DC)
			}
			slices.Sort(v.DCs)
			v.DCs = slices.Compact(v.DCs)
			if err := fill(&v); err != nil {
				status, v.Error = http.StatusNotFound, err.Error()
			}
		}
		var b bytes.Buffer
		if err := pages.Execute(&b, &v); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		// What is shown was written by other hosts. It is escaped, and this
		// keeps it harmless even if that failed.
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; img-src data:; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		if v.F.Refresh {
			h.Set("Refresh", refreshSeconds)
		}
		w.WriteHeader(status)
		w.Write(b.Bytes())
	}
}

func (u *UI) services(v *view) error {
	match := v.F.words()
	rows := slices.DeleteFunc(u.Catalog.Overview(v.F.DC, v.F.Tag), func(s catalog.ServiceSummary) bool {
		switch {
		case v.F.Health == "failing" && s.Warning+s.Critical == 0,
			v.F.Health == "drained" && s.Drained == 0,
			v.F.Health == "passing" && s.Passing == 0,
			v.F.Health == "warning" && s.Passing+s.Warning == 0:
			return true
		}
		return !match(append(s.Tags, s.Name)...)
	})
	v.Services = cut(v, rows)
	return nil
}

func (u *UI) instances(v *view) error {
	q := catalog.Query{DC: v.F.DC, Node: v.F.Node, Service: v.F.Service, Tag: v.F.Tag, AnyHealth: true}
	failing, drained := v.F.Health == "failing", v.F.Health == "drained"
	if v.F.Health != "" && !failing && !drained {
		q.AnyHealth = false
		q.MaxHealth, _ = model.ParseHealth(v.F.Health)
	}
	match := v.F.words()
	all, _ := u.Catalog.ServicesShared(q)
	rows := all
	if failing || drained || v.F.Q != "" {
		rows = nil // all is shared
		for i := range all {
			in := &all[i]
			s := &in.Service
			if (failing && (s.Health == model.Passing || s.Health == model.Drained)) || (drained && s.Health != model.Drained) {
				continue
			}
			texts := append([]string{s.Name, s.ID, in.Node, in.DC, hostport(in.Address, s.Port), s.Health.String(), s.HealthOutput}, s.Tags...)
			for k, l := range s.Labels {
				texts = append(texts, k+"="+l)
			}
			if match(texts...) {
				rows = append(rows, *in)
			}
		}
	}
	v.Instances = cut(v, rows)
	if v.F.Service != "" {
		v.Title = v.F.Service
	}
	return nil
}

func (u *UI) nodes(v *view) error {
	match := v.F.words()
	var rows []nodeRow
	for _, n := range u.Catalog.Nodes(v.F.DC) {
		r := nodeRow{Node: n}
		texts := []string{n.Name, n.DC, n.Address}
		for i := range n.Services {
			texts = append(texts, n.Services[i].Name)
			switch n.Services[i].Health {
			case model.Passing:
				r.Passing++
			case model.Warning:
				r.Warning++
			case model.Drained:
				r.Drained++
			default:
				r.Critical++
			}
		}
		if (v.F.Health == "failing" && r.Warning+r.Critical == 0) || (v.F.Health == "drained" && r.Drained == 0) || (v.F.Node != "" && n.Name != v.F.Node) || !match(texts...) {
			continue
		}
		rows = append(rows, r)
	}
	v.Nodes = cut(v, rows)
	return nil
}

func (u *UI) node(v *view) error {
	n, ok := u.Catalog.Node(or(v.F.DC, u.DC), v.F.Node)
	if !ok {
		return errNoNode
	}
	slices.SortFunc(n.Services, func(a, b model.Service) int {
		return strings.Compare(a.Name+"\x00"+a.ID, b.Name+"\x00"+b.ID)
	})
	v.Node, v.Title = &n, n.Name
	return nil
}

func hostport(addr string, port int) string {
	if port == 0 {
		return addr
	}
	return net.JoinHostPort(addr, fmt.Sprint(port))
}
