package agent

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/the-maldridge/yp/internal/api"
	"github.com/the-maldridge/yp/internal/catalog"
	"github.com/the-maldridge/yp/internal/config"
)

func TestMetricsFollowWhatHappens(t *testing.T) {
	var down atomic.Bool
	h := (&api.API{Catalog: catalog.New()}).Handler()
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() && r.Method == http.MethodPut {
			http.Error(w, "down", 500)
			return
		}
		h.ServeHTTP(w, r)
	}))
	defer flaky.Close()
	dir, files := t.TempDir(), t.TempDir()
	mark := filepath.Join(files, "sick")
	write(t, dir, "web.yaml", "name: web\nid: web-1\ncheck: {type: exec, command: [sh, -c, 'test ! -e "+mark+" || exit 2'], interval: 20ms}\n")
	write(t, files, "in.j2", "x")
	gone := "http://127.0.0.1:1"
	out := filepath.Join(files, "out")
	a := New(&config.Agent{Node: "host1", DC: "dc1", ServicesDir: dir, Servers: []string{flaky.URL, gone},
		Lease: config.Duration(300 * time.Millisecond), Rescan: config.Duration(50 * time.Millisecond),
		Templates: []config.Template{{Source: filepath.Join(files, "in.j2"), Dest: out}}},
		nil, slog.New(slog.DiscardHandler))
	scrape := func() string {
		rec := httptest.NewRecorder()
		a.MetricsHandler(nil).ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
		return rec.Body.String()
	}
	has := func(line string) {
		t.Helper()
		eventually(t, line, func() bool { return strings.Contains(scrape(), "\n"+line+"\n") })
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { a.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	up := `yp_agent_server_up{server="` + flaky.URL + `"} `
	has(up + "1")
	has(`yp_agent_server_up{server="` + gone + `"} 0`)
	has(`yp_agent_service_health{service="web",id="web-1"} 0`)
	has("yp_agent_service_file_errors 0")
	has(`yp_agent_template_ok{dest="` + out + `"} 1`)
	has(`yp_agent_template_writes_total{dest="` + out + `"} 1`)
	if strings.Contains(scrape(), `yp_agent_push_failures_total{server="`+gone+`"} 0`) {
		t.Error("failed pushes are not counted")
	}

	down.Store(true)
	has(up + "0")
	down.Store(false)
	has(up + "1")
	write(t, files, "sick", "")
	has(`yp_agent_service_health{service="web",id="web-1"} 2`)
	write(t, dir, "bad.yaml", "prot: 1\n")
	has("yp_agent_service_file_errors 1")
	os.Remove(filepath.Join(dir, "bad.yaml"))
	has("yp_agent_service_file_errors 0")
	write(t, files, "in.j2", "{{ nosuch }}")
	has(`yp_agent_template_ok{dest="` + out + `"} 0`)
}
