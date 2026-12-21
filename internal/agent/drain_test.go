package agent

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/the-maldridge/yp/internal/catalog"
	"github.com/the-maldridge/yp/internal/model"
)

const twoServices = "services:\n- {name: web, id: web-1}\n- {name: db}\n"

// health is how each service of the node stands in the catalog, by ID.
func (h *host) health() map[string]model.Service {
	in, _ := h.cat.Services(catalog.Query{AnyHealth: true})
	m := map[string]model.Service{}
	for _, i := range in {
		m[i.Service.ID] = i.Service
	}
	return m
}

func (h *host) is(want map[string]model.Health) bool {
	got := h.health()
	if len(got) != len(want) {
		return false
	}
	for id, w := range want {
		if got[id].Health != w {
			return false
		}
	}
	return true
}

func TestDrain(t *testing.T) {
	h := newHost(t, time.Minute, twoServices)
	h.cfg.StateDir = t.TempDir()
	a, stop := h.start()
	eventually(t, "registered", func() bool { return h.is(map[string]model.Health{"web-1": model.Passing, "db": model.Passing}) })

	// One service, by name. The command returns once the servers have it.
	if err := a.Drain(t.Context(), []string{"deploy", "web"}); err != nil {
		t.Fatal(err)
	}
	if !h.is(map[string]model.Health{"web-1": model.Drained, "db": model.Passing}) {
		t.Fatalf("after draining web: %+v", h.health())
	}
	if out := h.health()["web-1"].HealthOutput; out != "drained: deploy (check: passing)" {
		t.Errorf("output %q", out)
	}
	if in, _ := h.cat.Services(catalog.Query{Service: "web"}); len(in) != 0 {
		t.Error("a reader of passing services still sees it")
	}
	rec := httptest.NewRecorder()
	a.MetricsHandler(nil).ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	for _, m := range []string{
		`yp_agent_drained{service="web",id="web-1"} 1`, `yp_agent_drained{service="db",id="db"} 0`,
		`yp_agent_drained_since_timestamp_seconds{service="web",id="web-1"} `,
		`yp_agent_service_health{service="web",id="web-1"} 0`, // what the check says
	} {
		if !strings.Contains(rec.Body.String(), m) {
			t.Errorf("metrics lack %s", m)
		}
	}
	if strings.Contains(rec.Body.String(), `yp_agent_drained_since_timestamp_seconds{service="db"`) {
		t.Error("db has a drain time")
	}

	for _, bad := range [][]string{{"", "nosuch"}, {"", ""}} {
		if err := a.Drain(t.Context(), bad); err == nil {
			t.Errorf("drained %q", bad[1:])
		}
	}
	if err := a.Undrain(t.Context(), []string{"web-1"}); err == nil || !strings.Contains(err.Error(), "not drained") {
		t.Errorf("undid a drain by another name: %v", err)
	}

	// It lasts across a restart, from the first push on.
	stop()
	if !h.cat.Delete("dc1", "host1", a.gen.Load()) { // as if every server had lost it
		t.Fatal("not deleted")
	}
	a, stop = h.start()
	eventually(t, "back", func() bool { return len(h.health()) == 2 })
	if !h.is(map[string]model.Health{"web-1": model.Drained, "db": model.Passing}) {
		t.Fatalf("after a restart: %+v", h.health())
	}

	// The whole node.
	if err := a.Drain(t.Context(), []string{"kernel"}); err != nil {
		t.Fatal(err)
	}
	if !h.is(map[string]model.Health{"web-1": model.Drained, "db": model.Drained}) {
		t.Fatalf("after draining the node: %+v", h.health())
	}
	if err := a.Undrain(t.Context(), []string{"web"}); err == nil {
		t.Error("undid one service of a drained node")
	}
	if err := a.Undrain(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if !h.is(map[string]model.Health{"web-1": model.Passing, "db": model.Passing}) {
		t.Fatalf("after undoing: %+v", h.health())
	}
	if _, err := os.Stat(filepath.Join(h.cfg.StateDir, drainFile)); !os.IsNotExist(err) {
		t.Errorf("the file is still there: %v", err)
	}
	stop()
}

// Draining again keeps the time it started, and takes the new reason.
func TestDrainAgainKeepsTheTime(t *testing.T) {
	h := newHost(t, time.Minute, twoServices)
	h.cfg.StateDir = t.TempDir()
	a, _ := h.start()
	eventually(t, "registered", func() bool { return len(h.health()) == 2 })
	a.Drain(t.Context(), []string{"one", "db"})
	first := a.drainedSince(a.loader.Definitions())["db"]
	time.Sleep(1100 * time.Millisecond)
	a.Drain(t.Context(), []string{"two", "db"})
	if again := a.drainedSince(a.loader.Definitions())["db"]; !again.Equal(first) {
		t.Errorf("since %v, then %v", first, again)
	}
	if out := h.health()["db"].HealthOutput; !strings.HasPrefix(out, "drained: two ") {
		t.Errorf("output %q", out)
	}
}

// A file that cannot be read drains everything, rather than put back in use
// what may have been taken out.
func TestUnreadableDrainsDrainTheNode(t *testing.T) {
	h := newHost(t, time.Minute, twoServices)
	h.cfg.StateDir = t.TempDir()
	write(t, h.cfg.StateDir, drainFile, "{not json")
	a, _ := h.start()
	eventually(t, "registered", func() bool { return len(h.health()) == 2 })
	if !h.is(map[string]model.Health{"web-1": model.Drained, "db": model.Drained}) {
		t.Fatalf("%+v", h.health())
	}
	if err := a.Undrain(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if !h.is(map[string]model.Health{"web-1": model.Passing, "db": model.Passing}) {
		t.Fatalf("after undoing: %+v", h.health())
	}
}

// Without anywhere to keep it, a drain works but says that a restart ends it,
// and a server that is not told is named.
func TestDrainProblems(t *testing.T) {
	h := newHost(t, time.Minute, twoServices)
	h.cfg.Servers = append(h.cfg.Servers, "http://127.0.0.1:1")
	a, _ := h.start()
	eventually(t, "registered", func() bool { return len(h.health()) == 2 })
	err := a.Drain(t.Context(), []string{"", "db"})
	if err == nil || !strings.Contains(err.Error(), "restart") || !strings.Contains(err.Error(), "127.0.0.1:1") {
		t.Fatalf("%v", err)
	}
	if h.health()["db"].Health != model.Drained {
		t.Error("not drained")
	}
	if err := a.Leave(t.Context()); err == nil {
		t.Log("left") // the unreachable server makes this an error
	}
	if err := a.Drain(t.Context(), nil); err == nil || !strings.Contains(err.Error(), "left") {
		t.Errorf("drained a node that left: %v", err)
	}
}
