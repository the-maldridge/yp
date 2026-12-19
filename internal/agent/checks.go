package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"svc/internal/config"
	"svc/internal/model"
)

const (
	defaultCheckInterval = config.Duration(10 * time.Second)
	defaultCheckTimeout  = config.Duration(5 * time.Second)
	// maxOutput bounds what a failing check can say. Servers hold it and send
	// it to watchers that ask for failing instances.
	maxOutput = 512
)

// Check describes how the agent determines a service's health. A service
// without one is passing for as long as its agent runs.
type Check struct {
	// Type is "tcp", "http" or "exec".
	//
	// tcp passes if a connection is accepted. http passes if a GET answers
	// 2xx; redirects are not followed and count as failures.
	Type string `yaml:"type"`
	// Target is host:port for tcp, a URL for http. For tcp and http an empty
	// target defaults to the service's own address and port, then to the
	// node's address, then to localhost.
	Target string `yaml:"target,omitempty"`
	// Command is the argv for exec checks; exit 0 is passing, 1 warning,
	// anything else critical. It is run directly, not by a shell, as the
	// agent's user. If it times out, all of its process group is killed.
	Command []string `yaml:"command,omitempty"`
	// Interval is the pause between checks, 10s by default.
	Interval config.Duration `yaml:"interval,omitempty"`
	// Timeout is how long a check may take before it is critical, 5s by
	// default.
	Timeout config.Duration `yaml:"timeout,omitempty"`
	// Failures is how many checks in a row must not pass before a passing
	// service stops being so, 1 by default. Raise it for a service that fails
	// now and then, at the cost of noticing a real failure that many intervals
	// later. It does not apply to the first check after the agent starts, nor
	// to recovery, which takes one check.
	Failures int `yaml:"failures,omitempty"`
}

// validate checks c, which belongs to service s.
func (c *Check) validate(s *model.Service) error {
	if c.Interval < 0 || c.Timeout < 0 {
		return errors.New("check interval and timeout must not be negative")
	}
	if c.Failures < 0 {
		return errors.New("check failures must not be negative")
	}
	switch c.Type {
	case "exec":
		if len(c.Command) == 0 {
			return errors.New("exec check needs a command")
		}
		if c.Target != "" {
			return errors.New("exec check does not use a target")
		}
		return nil
	case "tcp", "http":
	default:
		return fmt.Errorf("unknown check type %q", c.Type)
	}
	if len(c.Command) > 0 {
		return fmt.Errorf("%s check does not use a command", c.Type)
	}
	if c.Target == "" {
		if s.Port == 0 {
			return fmt.Errorf("%s check needs a target, or the service a port", c.Type)
		}
		return nil
	}
	if c.Type == "tcp" {
		if _, port, err := net.SplitHostPort(c.Target); err != nil || port == "" {
			return fmt.Errorf("tcp check target %q is not host:port", c.Target)
		}
		return nil
	}
	if u, err := url.Parse(c.Target); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("http check target %q is not an http or https URL", c.Target)
	}
	return nil
}

// resolve returns c with its defaults filled in.
func (c Check) resolve(s *model.Service, nodeAddr string) Check {
	if c.Interval == 0 {
		c.Interval = defaultCheckInterval
	}
	if c.Timeout == 0 {
		c.Timeout = defaultCheckTimeout
	}
	if c.Failures == 0 {
		c.Failures = 1
	}
	if c.Target == "" && c.Type != "exec" {
		host := s.Address
		if host == "" {
			host = nodeAddr
		}
		if host == "" {
			host = "localhost"
		}
		c.Target = net.JoinHostPort(host, strconv.Itoa(s.Port))
		if c.Type == "http" {
			c.Target = "http://" + c.Target + "/"
		}
	}
	return c
}

// run does the check once. The text explains a result that is not passing.
func (c *Check) run(ctx context.Context) (model.Health, string) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(c.Timeout))
	defer cancel()
	var h model.Health
	var out string
	switch c.Type {
	case "tcp":
		h, out = c.runTCP(ctx)
	case "http":
		h, out = c.runHTTP(ctx)
	case "exec":
		h, out = c.runExec(ctx)
	}
	if h == model.Passing {
		return h, ""
	}
	if ctx.Err() == context.DeadlineExceeded {
		out = strings.TrimSpace(fmt.Sprintf("timed out after %v %s", time.Duration(c.Timeout), out))
	}
	if len(out) > maxOutput {
		out = out[:maxOutput]
	}
	return h, strings.ToValidUTF8(out, "")
}

func (c *Check) runTCP(ctx context.Context) (model.Health, string) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", c.Target)
	if err != nil {
		return model.Critical, err.Error()
	}
	conn.Close()
	return model.Passing, ""
}

// checkHTTP connects anew each time, since a check is of whether clients can,
// and does not use a proxy, whose health would be checked instead.
var checkHTTP = &http.Client{
	Transport:     &http.Transport{DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (c *Check) runHTTP(ctx context.Context) (model.Health, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Target, nil)
	if err != nil {
		return model.Critical, err.Error()
	}
	req.Header.Set("User-Agent", "svc-agent")
	resp, err := checkHTTP.Do(req)
	if err != nil {
		return model.Critical, err.Error()
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return model.Critical, "GET " + c.Target + ": " + resp.Status
	}
	return model.Passing, ""
}

// head keeps the first maxOutput bytes written to it.
type head struct{ bytes.Buffer }

func (h *head) Write(p []byte) (int, error) {
	if room := maxOutput - h.Len(); room > 0 {
		h.Buffer.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

func (c *Check) runExec(ctx context.Context) (model.Health, string) {
	cmd := exec.CommandContext(ctx, c.Command[0], c.Command[1:]...)
	var out head
	cmd.Stdout, cmd.Stderr = &out, &out
	// A script's children must not outlive it when it is timed out.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	// Something left holding the output open must not hold up the check.
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	text := strings.TrimSpace(out.String())
	if cmd.ProcessState == nil {
		return model.Critical, err.Error()
	}
	switch cmd.ProcessState.ExitCode() {
	case 0:
		return model.Passing, ""
	case 1:
		return model.Warning, text
	}
	if text == "" {
		text = cmd.ProcessState.String()
	}
	return model.Critical, text
}

// checker runs the checks of all loaded services and holds their results.
type checker struct {
	nodeAddr string
	log      *slog.Logger
	// onChange is called when a service's health changes.
	onChange func()

	mu sync.Mutex
	m  map[string]*checked // by service id
	wg sync.WaitGroup
}

// checked is one service's running check and its latest result.
type checked struct {
	check  Check
	cancel context.CancelFunc
	first  chan struct{} // closed at the first result
	known  bool
	health model.Health
	output string
	failed int // checks in a row that did not pass
}

func newChecker(nodeAddr string, log *slog.Logger, onChange func()) *checker {
	return &checker{nodeAddr: nodeAddr, log: log, onChange: onChange, m: map[string]*checked{}}
}

// set makes the running checks those of defs, until ctx is done. A check that
// did not change is left alone. One that did starts over, but its service keeps
// the health it had until there is a new result.
func (k *checker) set(ctx context.Context, defs []Definition) {
	k.mu.Lock()
	defer k.mu.Unlock()
	keep := map[string]bool{}
	for _, d := range defs {
		if d.Check == nil {
			continue
		}
		id := d.Service.ID
		keep[id] = true
		c := &checked{check: d.Check.resolve(&d.Service, k.nodeAddr), first: make(chan struct{})}
		if old := k.m[id]; old != nil {
			if reflect.DeepEqual(old.check, c.check) {
				continue
			}
			old.cancel()
			c.known, c.health, c.output = old.known, old.health, old.output
		}
		var cctx context.Context
		cctx, c.cancel = context.WithCancel(ctx)
		k.m[id] = c
		k.wg.Add(1)
		go func() {
			defer k.wg.Done()
			k.loop(cctx, id, c)
		}()
	}
	for id, c := range k.m {
		if !keep[id] {
			c.cancel()
			delete(k.m, id)
		}
	}
}

func (k *checker) loop(ctx context.Context, id string, c *checked) {
	interval := time.Duration(c.check.Interval)
	// The second check comes early by a random amount, so that checks started
	// together drift apart.
	pause := time.Duration(rand.Int64N(int64(interval))) + 1
	for first := true; ; first = false {
		h, out := c.check.run(ctx)
		if !k.record(ctx, id, c, h, out) {
			return
		}
		if first {
			close(c.first)
		}
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return
		}
		pause = interval
	}
}

// record stores a result, and reports false if the check has been stopped. The
// output is that of the check that changed the health: if it followed each
// check, one that prints the time would be a change for the whole fleet to
// hear of at every interval.
func (k *checker) record(ctx context.Context, id string, c *checked, h model.Health, out string) bool {
	k.mu.Lock()
	if ctx.Err() != nil {
		k.mu.Unlock()
		return false
	}
	if h == model.Passing {
		c.failed = 0
	} else {
		c.failed++
	}
	if c.known && c.health == model.Passing && h != model.Passing && c.failed < c.check.Failures {
		failed := c.failed
		k.mu.Unlock()
		k.log.Info("check failed", "service", id, "failures", failed, "of", c.check.Failures, "health", h, "output", out)
		return true
	}
	changed := !c.known || c.health != h
	if changed {
		c.known, c.health, c.output = true, h, out
	}
	k.mu.Unlock()
	if changed {
		level := slog.LevelInfo
		if h != model.Passing {
			level = slog.LevelWarn
		}
		k.log.Log(ctx, level, "service health", "service", id, "health", h, "output", out)
		k.onChange()
	}
	return true
}

// health returns a service's health. One whose check has no result yet is
// critical, so that nothing is sent to it before it is known to work.
func (k *checker) health(d *Definition) (model.Health, string) {
	if d.Check == nil {
		return model.Passing, ""
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if c := k.m[d.Service.ID]; c != nil && c.known {
		return c.health, c.output
	}
	return model.Critical, "not checked yet"
}

// awaitFirst waits until every check has a result, or for at most d.
func (k *checker) awaitFirst(ctx context.Context, d time.Duration) {
	k.mu.Lock()
	var firsts []chan struct{}
	for _, c := range k.m {
		firsts = append(firsts, c.first)
	}
	k.mu.Unlock()
	t := time.NewTimer(d)
	defer t.Stop()
	for _, ch := range firsts {
		select {
		case <-ch:
		case <-t.C:
			return
		case <-ctx.Done():
			return
		}
	}
}
