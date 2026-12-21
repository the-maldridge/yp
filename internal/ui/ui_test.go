package ui

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/the-maldridge/yp/internal/api"
	"github.com/the-maldridge/yp/internal/catalog"
	"github.com/the-maldridge/yp/internal/model"
)

func setup(t *testing.T) *UI {
	t.Helper()
	c := catalog.New()
	for _, n := range []model.Node{
		{Name: "n1", DC: "dc1", Address: "10.0.0.1", Services: []model.Service{
			{Name: "web", ID: "web-1", Port: 80, Tags: []string{"prod"}, Labels: map[string]string{"version": "1.2"}},
			{Name: "db", ID: "db", Health: model.Critical, HealthOutput: "<script>alert(1)</script>"}}},
		{Name: "n2", DC: "dc1", Address: "fd00::2", Services: []model.Service{{Name: "web", ID: "web", Port: 8080, Health: model.Warning, Tags: []string{"canary"}}}},
		{Name: "bare", DC: "dc1"},
	} {
		n.Generation = 1
		if _, err := c.Upsert(n); err != nil {
			t.Fatal(err)
		}
	}
	c.Copy("dc2", catalog.Feed{Full: true, Nodes: []model.Node{{Name: "r1", DC: "dc2", Address: "10.2.0.1", Services: []model.Service{{Name: "web", ID: "web", Port: 80}}}}})
	return &UI{Catalog: c, DC: "dc1"}
}

func get(u *UI, path string) (int, string, http.Header) {
	rec := httptest.NewRecorder()
	u.Handler().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec.Code, rec.Body.String(), rec.Header()
}

var tags = regexp.MustCompile(`<[^>]*>`)

// rows returns the text of the first two columns of each row.
func rows(body string) string {
	var out []string
	for _, m := range regexp.MustCompile(`(?s)<tr><td.*?</tr>`).FindAllString(body, -1) {
		c := strings.Split(m, "</td>")
		out = append(out, tags.ReplaceAllString(c[0]+"/"+c[1], ""))
	}
	return strings.Join(out, " ")
}

func TestFilters(t *testing.T) {
	u := setup(t)
	for path, want := range map[string]string{
		"/ui/":                              "db/0 web/2",
		"/ui/?dc=dc2":                       "web/1",
		"/ui/?tag=canary":                   "web/0",
		"/ui/?health=failing":               "db/0 web/2",
		"/ui/?health=passing":               "web/2",
		"/ui/?q=WE":                         "web/2",
		"/ui/?q=nothing":                    "",
		"/ui/instances":                     "db/db web/web-1 web/web web/web",
		"/ui/instances?service=web":         "web/web-1 web/web web/web",
		"/ui/instances?service=we":          "",
		"/ui/instances?service=web&dc=dc2":  "web/web",
		"/ui/instances?service=web&dc=any":  "web/web-1 web/web web/web",
		"/ui/instances?node=n1":             "db/db web/web-1",
		"/ui/instances?tag=prod":            "web/web-1",
		"/ui/instances?health=warning":      "web/web-1 web/web web/web",
		"/ui/instances?health=failing":      "db/db web/web",
		"/ui/instances?health=any&q=alert":  "db/db",
		"/ui/instances?q=version%3D1.2":     "web/web-1",
		"/ui/instances?q=10.0.0.1:80+prod":  "web/web-1",
		"/ui/instances?q=prod+canary":       "",
		"/ui/instances?service=+web+&tag=+": "web/web-1 web/web web/web",
		"/ui/nodes":                         "bare/dc1 n1/dc1 n2/dc1 r1/dc2",
		"/ui/nodes?dc=dc1&health=failing":   "n1/dc1 n2/dc1",
		"/ui/nodes?q=10.2":                  "r1/dc2",
		"/ui/nodes?q=db":                    "n1/dc1",
		"/ui/node?dc=dc1&node=n1":           "db/db web/web-1",
		"/ui/node?node=bare":                "",
	} {
		code, body, _ := get(u, path)
		if got := rows(body); code != 200 || got != want {
			t.Errorf("%s: %d %q, want %q", path, code, got, want)
		}
		if strings.Contains(body, "<script") || strings.Contains(body, "ZgotmplZ") || !strings.HasSuffix(body, "</html>\n") {
			t.Errorf("%s: bad page:\n%s", path, body)
		}
	}
	for path, want := range map[string]int{
		"/ui/instances?health=bad": 400, "/ui/nodes?page=0": 400, "/ui/node?node=gone": 404, "/ui/nothing": 404, "/ui/style.css": 200,
	} {
		if code, _, _ := get(u, path); code != want {
			t.Errorf("%s: %d, want %d", path, code, want)
		}
	}
}

// Every link on every page leads somewhere.
func TestLinks(t *testing.T) {
	u := setup(t)
	mux := http.NewServeMux()
	mux.Handle("/ui/", u.Handler())
	mux.Handle("/v1/", (&api.API{Catalog: u.Catalog, DC: "dc1"}).Handler())
	seen, queue := map[string]bool{}, []string{"/ui/"}
	for len(queue) > 0 && len(seen) < 3000 {
		at := queue[0]
		queue = queue[1:]
		if seen[at] {
			continue
		}
		seen[at] = true
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", at, nil))
		if rec.Code != 200 {
			t.Fatalf("%s: %d", at, rec.Code)
		}
		if !strings.HasPrefix(at, "/ui/") {
			continue
		}
		base, _ := url.Parse(at)
		for _, m := range regexp.MustCompile(`href="([^"]*)"`).FindAllStringSubmatch(rec.Body.String(), -1) {
			to, err := base.Parse(strings.ReplaceAll(m[1], "&amp;", "&"))
			if err != nil {
				t.Fatal(err)
			}
			if to.Scheme == "" {
				queue = append(queue, to.String())
			}
		}
	}
	if len(seen) < 30 || !seen["/v1/services?dc=any&health=any&service=web"] {
		t.Fatalf("only %d pages: %v", len(seen), seen)
	}
}

func TestPaging(t *testing.T) {
	u := &UI{Catalog: catalog.New(), DC: "dc1"}
	for i := range 2*perPage + 1 {
		u.Catalog.Upsert(model.Node{Name: fmt.Sprintf("n%04d", i), DC: "dc1", Generation: 1})
	}
	for page, want := range map[string][2]int{"1": {200, 0}, "2": {200, 200}, "3": {1, 400}, "99": {1, 400}} {
		_, body, _ := get(u, "/ui/nodes?page="+page)
		got := strings.Fields(rows(body))
		if len(got) != want[0] || got[0] != fmt.Sprintf("n%04d/dc1", want[1]) {
			t.Errorf("page %s: %d rows from %s", page, len(got), got[0])
		}
		if strings.Contains(body, ">Next<") != (want[0] == 200) || strings.Contains(body, ">Previous<") != (page != "1") {
			t.Errorf("page %s: wrong links", page)
		}
	}
}

func TestNoticesAndHeaders(t *testing.T) {
	u := setup(t)
	u.Peers = func() []api.PeerStatus {
		return []api.PeerStatus{{DC: "dc2", AgeSeconds: 90}, {DC: "dc3", Dead: true, AgeSeconds: 7200}, {DC: "dc4", Up: true}}
	}
	_, body, h := get(u, "/ui/?refresh=1")
	for _, want := range []string{"answered for 1m30s. Anything", "for 2h0m0s. It is taken to be dead", "<option>dc4</option>"} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q", want)
		}
	}
	if strings.Count(body, `class="notice`) != 2 || h.Get("Refresh") != "10" || !strings.Contains(h.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Errorf("%v\n%s", h, body)
	}
	u.Ready = func() string { return "not yet" }
	if code, body, h := get(u, "/ui/"); code != 503 || !strings.Contains(body, "not yet") || rows(body) != "" || h.Get("Refresh") == "" {
		t.Errorf("%d %s", code, body)
	}
}

func TestDrained(t *testing.T) {
	u := setup(t)
	n := model.Node{Name: "n3", DC: "dc1", Generation: 1, Services: []model.Service{
		{Name: "cache", ID: "cache", Health: model.Drained, HealthOutput: "drained: disk (check: passing)"},
		{Name: "web", ID: "web", Health: model.Drained}}}
	if _, err := u.Catalog.Upsert(n); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"/ui/?health=drained":           "cache/0 web/2",
		"/ui/?health=failing":           "db/0 web/2",
		"/ui/instances?health=drained":  "cache/cache web/web",
		"/ui/instances?health=failing":  "db/db web/web",
		"/ui/instances?health=critical": "db/db web/web-1 web/web web/web",
		"/ui/instances?service=cache":   "cache/cache",
		"/ui/nodes?health=drained":      "n3/dc1",
		"/ui/nodes?health=failing":      "n1/dc1 n2/dc1",
	} {
		code, body, _ := get(u, path)
		if got := rows(body); code != 200 || got != want {
			t.Errorf("%s: %d %q, want %q", path, code, got, want)
		}
	}
	_, body, _ := get(u, "/ui/")
	if !strings.Contains(body, `<span class="h drained">1</span>`) || !strings.Contains(body, `<th class="n">Drained</th>`) {
		t.Error("no drained column")
	}
	if _, body, _ := get(u, "/ui/instances?service=cache"); !strings.Contains(body, `<span class="h drained">drained</span>`) || !strings.Contains(body, "drained: disk") {
		t.Error("the instance does not show why")
	}
}
