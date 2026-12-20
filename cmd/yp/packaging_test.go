package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/the-maldridge/yp/internal/agent"
	"github.com/the-maldridge/yp/internal/config"
)

// uncomment turns on the settings that an example shows commented out. Prose
// comments have a space after the #.
func uncomment(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "x.yaml")
	text := regexp.MustCompile(`(?m)^#([^ ]|  )`).ReplaceAllString(string(b), "$1")
	if text == string(b) {
		t.Fatalf("%s: nothing is commented out", path)
	}
	os.WriteFile(out, []byte(text), 0o600)
	return out
}

func TestPackagedExamples(t *testing.T) {
	dir := "../../packaging/config/"
	for _, p := range []string{dir + "server.yaml", uncomment(t, dir+"server.yaml")} {
		if _, err := config.LoadServer(p); err != nil {
			t.Error(err)
		}
	}
	for _, p := range []string{dir + "agent.yaml", uncomment(t, dir+"agent.yaml")} {
		if _, err := config.LoadAgent(p); err != nil {
			t.Error(err)
		}
	}
	b, err := os.ReadFile(dir + "services.d/web.yaml.example")
	if err != nil {
		t.Fatal(err)
	}
	services := t.TempDir()
	os.WriteFile(filepath.Join(services, "web.yaml"), b, 0o600)
	l := agent.NewLoader(services, nil)
	if _, err := l.Scan(); err != nil {
		t.Fatal(err)
	}
	if d := l.Definitions(); len(d) != 1 || d[0].Check == nil {
		t.Fatalf("%+v", d)
	}
}

func TestVersion(t *testing.T) {
	defer func(v string) { version = v }(version)
	version = "1.2.3"
	if v := versionText(); !strings.HasPrefix(v, "yp 1.2.3 (go1.") {
		t.Fatal(v)
	}
	version = ""
	if v := versionText(); strings.HasPrefix(v, "yp  ") {
		t.Fatal(v)
	}
}
