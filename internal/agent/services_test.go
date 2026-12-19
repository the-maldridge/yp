package agent

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestParseForms(t *testing.T) {
	single, err := ParseServiceFile(strings.NewReader("name: web\nport: 80\ntags: [a]\n"))
	if err != nil || len(single) != 1 || single[0].Name != "web" {
		t.Fatalf("single: %v %v", single, err)
	}
	multi, err := ParseServiceFile(strings.NewReader("services:\n- name: a\n- name: b\n"))
	if err != nil || len(multi) != 2 {
		t.Fatalf("multi: %v %v", multi, err)
	}
	if _, err := ParseServiceFile(strings.NewReader("name: a\nservices:\n- name: b\n")); err == nil {
		t.Fatal("mixed form must fail")
	}
	if _, err := ParseServiceFile(strings.NewReader("name: a\ndc: x\n")); err == nil {
		t.Fatal("dc must not be accepted in service files")
	}
}

func TestScanKeepsLastGood(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "web.yaml", "name: web\nport: 80\n")
	l := NewLoader(dir, nil)
	if changed, err := l.Scan(); !changed || err != nil {
		t.Fatalf("scan: %v %v", changed, err)
	}
	write(t, dir, "web.yaml", "name: web\nport: [oops\n")
	if changed, _ := l.Scan(); changed {
		t.Fatal("broken file must not change the set")
	}
	if got := l.Definitions(); len(got) != 1 || got[0].Service.Port != 80 {
		t.Fatalf("last good lost: %+v", got)
	}
	if len(l.Errors()) != 1 {
		t.Fatalf("errors: %v", l.Errors())
	}
}

func TestDuplicateIDs(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.yaml", "name: web\n")
	write(t, dir, "b.yml", "name: web\n")
	if _, err := NewLoader(dir, nil).Scan(); err == nil {
		t.Fatal("duplicate ids must be rejected")
	}
}

func TestCheckValidation(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.yaml", "name: web\ncheck:\n  type: exec\n")
	l := NewLoader(dir, nil)
	l.Scan()
	if len(l.Errors()) != 1 {
		t.Fatal("exec check without command must error")
	}
}

func TestRunDetectsNewFile(t *testing.T) {
	dir := t.TempDir()
	l := NewLoader(dir, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	changes := make(chan struct{}, 8)
	go l.Run(ctx, time.Hour, func() { changes <- struct{}{} })
	time.Sleep(100 * time.Millisecond)
	write(t, dir, "new.yaml", "name: db\nport: 5432\n")
	select {
	case <-changes:
	case <-ctx.Done():
		t.Fatal("no change notification")
	}
	if len(l.Definitions()) != 1 {
		t.Fatalf("defs: %+v", l.Definitions())
	}
}

func TestMistakesInServiceFilesAreLoggedOnce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "web.yaml")
	var log bytes.Buffer
	l := NewLoader(dir, slog.New(slog.NewTextHandler(&log, nil)))
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := l.Scan(); err != nil {
			t.Fatal(err)
		}
	}
	write("name: web\n")
	write("name: web\nprot: 1\n")
	write("name: web\nprot: 1\n")
	if n := strings.Count(log.String(), "web.yaml"); n != 1 || !strings.Contains(log.String(), "prot") {
		t.Fatalf("logged %d times: %s", n, &log)
	}
	if len(l.Definitions()) != 1 {
		t.Fatal("the last good content is gone")
	}
	write("name: web\nport: 1\n")
	write("name: web\nprot: 1\n") // the same mistake again is news
	if n := strings.Count(log.String(), "web.yaml"); n != 2 {
		t.Fatalf("logged %d times: %s", n, &log)
	}
}
