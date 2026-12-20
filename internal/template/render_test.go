package template

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/the-maldridge/yp/internal/client"
	"github.com/the-maldridge/yp/internal/model"
)

// knownDifferences from Python's Jinja2. If an upgrade of gonja changes one,
// the documentation for template authors needs to change too. nil is an error.
var knownDifferences = map[string]*string{
	"percent.j2": nil,                                                  // refused, since gonja would print 0
	"loopctl.j2": ptr("n2,n1,n3"),                                      // needs an extension in Python
	"map.j2":     ptr("10.0.0.2,10.0.0.1,10.0.0.3|[8080,8081,8080]\n"), // no spaces in JSON
	"tojson.j2":  ptr(`[{"address":"10.0.0.2","dc":"dc1","node":"n2"`), // the same; a prefix
	"ns.j2":      ptr("24241 3 3.5 8.0 1\n"),                           // 2 ** 3 is a float
}

func ptr(s string) *string { return &s }

func TestAgreesWithJinja2(t *testing.T) {
	dir := "testdata/jinja2"
	var want map[string]*string
	var data struct {
		Node Node
		Web  []model.Instance
	}
	for name, v := range map[string]any{"expected.json": &want, "data.json": &data} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, v); err != nil {
			t.Fatal(err)
		}
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.j2"))
	if len(files) != len(want) || len(files) < 20 {
		t.Fatalf("%d templates and %d results; run generate.py", len(files), len(want))
	}
	for _, f := range files {
		name := filepath.Base(f)
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		got, err := Render(string(src), data.Node, func(q client.Query) ([]model.Instance, error) {
			if q.Service == "web" {
				return data.Web, nil
			}
			return nil, nil
		})
		ref := want[name]
		if d, ok := knownDifferences[name]; ok {
			if err == nil && ref != nil && got == *ref {
				t.Errorf("%s no longer differs from Jinja2", name)
			}
			if name == "tojson.j2" {
				got = got[:min(len(got), len(*d))]
			}
			ref = d
		}
		switch {
		case ref == nil && err == nil:
			t.Errorf("%s: want an error, got %q", name, got)
		case ref != nil && err != nil:
			t.Errorf("%s: %v", name, err)
		case ref != nil && got != *ref:
			t.Errorf("%s:\n got %q\nwant %q", name, got, *ref)
		}
	}
}

func render(src string) (string, error) {
	return Render(src, Node{Name: "host1"}, func(q client.Query) ([]model.Instance, error) {
		return []model.Instance{{Node: q.Service + "/" + q.Tag + "/" + q.DC + "/" + q.Node + "/" + q.Health}}, nil
	})
}

func TestServiceArguments(t *testing.T) {
	for src, want := range map[string]string{
		`service("web")`: "web////passing",
		`service("web", tag="t", dc="d", node="n", health="any")`: "web/t/d/n/any",
		`service(name="web", health="warning")`:                   "web////warning",
	} {
		if got, err := render("{{ " + src + "[0].node }}"); err != nil || got != want {
			t.Errorf("%s: %q %v", src, got, err)
		}
	}
	// The fields that JSON leaves out when empty.
	if got, err := render(`{% set s = service("web")[0].service %}{{ s.tags|length }}{{ s.labels|length }}{{ s.port }}{{ s.address }}{{ s.health_output }}{{ s.health }}`); err != nil || got != "000passing" {
		t.Errorf("%q %v", got, err)
	}
	for _, src := range []string{`service()`, `service("")`, `service(3)`, `service("a", "b")`, `service("a", tags="b")`, `service("a", health="good")`} {
		if got, err := render("{{ " + src + " }}"); err == nil || !strings.Contains(err.Error(), "service()") {
			t.Errorf("%s: %q %v", src, got, err)
		}
	}
}

func TestErrorsAreUseful(t *testing.T) {
	for src, want := range map[string]string{
		"a\n{{ nosuch }}":              "line 2",
		"a\n{% if %}":                  "controlStructure \"if\"",
		"a\n{{ '%d' % 3 }}":            "line 2: formatting with %",
		`{{ fail("no web servers") }}`: "no web servers",
	} {
		_, err := render(src)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", src, err)
		}
	}
	mine := errors.New("not known yet")
	_, err := Render(`{{ service("web") | default("x") }}`, Node{}, func(client.Query) ([]model.Instance, error) { return nil, mine })
	if !errors.Is(err, mine) {
		t.Errorf("the lookup's error was lost: %v", err)
	}
}

// None of these may crash the process, hang, or be allowed.
func TestRunawayTemplates(t *testing.T) {
	before := runtime.NumGoroutine()
	for src, want := range map[string]string{
		`{% include "/template" %}`:                                                             "single file",
		`{% extends "/template" %}`:                                                             "single file",
		`{% import "/template" as x %}`:                                                         "single file",
		`{% from "/template" import x %}`:                                                       "single file",
		`{% block a %}{{ self.a() }}{% endblock %}`:                                             "single file",
		`{% for x in [1] recursive %}{{ loop([1]) }}{% endfor %}`:                               "recursive",
		`{% macro f() %}{{ f() }}{% endmacro %}{{ f() }}`:                                       "macro call itself",
		`{% macro f() %}{% if true %}{{ f() }}{% endif %}{% endmacro %}{{ f() }}`:               "macro call itself",
		`{% macro f() %}{{ g() }}{% endmacro %}{% macro g() %}{{ f() }}{% endmacro %}{{ f() }}`: "macro call itself",
		`{% macro f() %}{{ caller() }}{% endmacro %}{% call f() %}x{% endcall %}`:               "not supported",
		`{% macro f() %}{{ f() }}{% endmacro %}{% set h = f %}{{ h() }}`:                        "macro call itself",
		`{% macro f() %}{{ [1]|map("f")|list }}{{ f() }}{% endmacro %}{{ f() }}`:                "",
		`{% for i in range(1000000000000) %}{% endfor %}`:                                       "range() is over",
		`{% for i in range(100000) %}{{ "x" * 1000 }}{% endfor %}`:                              "output is over",
	} {
		start := time.Now()
		got, err := render(src)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %.50q %v", src, got, err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("%s took %v", src, d)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if n := runtime.NumGoroutine(); n > before+2 {
		t.Errorf("%d goroutines were left behind", n-before)
	}
}

func TestEndlessTemplateIsStopped(t *testing.T) {
	defer func(d time.Duration) { maxTime = d }(maxTime)
	maxTime = time.Second
	start := time.Now()
	_, err := render(`{% for i in range(100000) %}{% for j in range(1000) %}{% if i == -1 %}x{% endif %}{% endfor %}{% endfor %}`)
	if err == nil || !strings.Contains(err.Error(), "took over") {
		t.Fatal(err)
	}
	if d := time.Since(start); d > maxTime+5*time.Second {
		t.Fatalf("took %v", d)
	}
}

// The documented way to prefer this site's instances.
func TestFallBackToOtherDatacenters(t *testing.T) {
	for local, want := range map[string]string{"": "any ", "here": "here "} {
		got, err := Render(`{% for s in service("web") or service("web", dc="any") %}{{ s.node }} {% endfor %}`, Node{}, func(q client.Query) ([]model.Instance, error) {
			if q.DC == "" && local == "" {
				return nil, nil
			}
			return []model.Instance{{Node: q.DC + local}}, nil
		})
		if local != "" && err == nil && got != want || local == "" && got != want || err != nil {
			t.Errorf("%q: %q %v", local, got, err)
		}
	}
}

// Nesting that stops by itself is fine.
func TestBoundedRecursion(t *testing.T) {
	got, err := render(`{% macro f(n) %}{{ n }}{% if n > 0 %}{{ f(n - 1) }}{% endif %}{% endmacro %}{{ f(9) }}`)
	if err != nil || got != "9876543210" {
		t.Fatalf("%q %v", got, err)
	}
}
