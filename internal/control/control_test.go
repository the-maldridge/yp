package control

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestCommands(t *testing.T) {
	node := fmt.Sprint("test-", os.Getpid())
	if err := Send("dc1", node, "leave"); err == nil || !strings.Contains(err.Error(), "no agent is running") {
		t.Fatalf("without an agent: %v", err)
	}
	l, err := Listen("dc1", node)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Listen("dc1", node); err == nil {
		t.Error("two agents of one node share a socket")
	}
	n := 0
	done := make(chan struct{})
	go func() {
		Serve(l, map[string]func(context.Context) error{
			"leave": func(context.Context) error { n++; return nil },
			"fail":  func(context.Context) error { return errors.New("a\nb") },
		})
		close(done)
	}()
	if err := Send("dc1", node, "leave"); err != nil || n != 1 {
		t.Errorf("leave: %v, ran %d times", err, n)
	}
	if err := Send("dc1", node, "fail"); err == nil || err.Error() != "a; b" {
		t.Errorf("fail: %v", err)
	}
	if err := Send("dc1", node, "nosuch"); err == nil || !strings.Contains(err.Error(), "does not know") {
		t.Errorf("unknown: %v", err)
	}
	l.Close()
	<-done
}

func TestAllowed(t *testing.T) {
	for _, c := range []struct {
		uid, own int
		want     bool
	}{{0, 1000, true}, {1000, 1000, true}, {1001, 1000, false}, {1000, 0, false}} {
		if allowed(c.uid, c.own) != c.want {
			t.Errorf("%+v", c)
		}
	}
}
