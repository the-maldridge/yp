// Package replica keeps a server's copies of the nodes of other datacenters.
package replica

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/the-maldridge/yp/internal/api"
	"github.com/the-maldridge/yp/internal/catalog"
	"github.com/the-maldridge/yp/internal/client"
	"github.com/the-maldridge/yp/internal/config"
	"github.com/the-maldridge/yp/internal/model"
)

const (
	maxWait    = 30 * time.Second // for a change, after which the server answers anyway
	answerTime = 30 * time.Second // beyond the wait, for the answer to arrive
	dialTime   = 5 * time.Second
	// spacing is the least time between two requests that bring changes, so
	// that a burst crosses in a few answers. The first is not delayed.
	spacing    = time.Second
	minBackoff = 100 * time.Millisecond
	maxBackoff = 5 * time.Second
	saveEvery  = 10 * time.Second
	maxAnswer  = 1 << 30
)

// Peer follows one other datacenter.
type Peer struct {
	dc      string
	servers []string
	ttl     time.Duration
	file    string
	cat     *catalog.Catalog
	http    *http.Client
	log     *slog.Logger

	mu sync.Mutex
	// feed and index say what the copy holds, in the terms of the server that
	// it came from. They are empty if that is not known.
	feed  string
	index uint64
	// contact is when a server last answered, or when we started if none has
	// and there was no saved copy.
	contact time.Time
	up      bool
	dead    bool
	dirty   bool // the copy differs from the file
}

// New returns a peer and loads its saved copy, unless that is older than ttl.
// tc is for https servers, and may be nil if there are none.
func New(p config.Peer, ttl time.Duration, stateDir string, tc *tls.Config, cat *catalog.Catalog, log *slog.Logger) *Peer {
	tr := client.NewTransport(tc)
	tr.DialContext = (&net.Dialer{Timeout: dialTime}).DialContext
	tr.TLSHandshakeTimeout = dialTime
	f := &Peer{
		dc: p.DC, ttl: ttl, cat: cat, http: &http.Client{Transport: tr}, contact: time.Now(),
		file: filepath.Join(stateDir, "peer-"+url.PathEscape(p.DC)+".json"),
		log:  log.With("peer", p.DC),
	}
	for _, s := range p.Servers {
		f.servers = append(f.servers, strings.TrimRight(s, "/"))
	}
	if err := f.load(); err != nil && !errors.Is(err, os.ErrNotExist) {
		f.log.Error("cannot load the saved copy of a datacenter; starting without it", "err", err)
	}
	return f
}

// Status describes the peer for the API and metrics.
func (p *Peer) Status() api.PeerStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	return api.PeerStatus{DC: p.dc, Up: p.up, AgeSeconds: p.age().Seconds(), Dead: p.dead}
}

func (p *Peer) age() time.Duration { return max(0, time.Since(p.contact)) }

// Run follows the peer until ctx is done, and then saves the copy.
func (p *Peer) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Go(func() { p.follow(ctx) })
	wg.Go(func() { p.keep(ctx) })
	wg.Wait()
	p.save()
}

func (p *Peer) follow(ctx context.Context) {
	cur, failed, backoff := rand.IntN(len(p.servers)), 0, minBackoff
	for ctx.Err() == nil {
		server := p.servers[cur%len(p.servers)]
		changed, err := p.ask(ctx, server)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			cur++
			failed++
			p.failed(server, err, failed)
			// Try each server at once when the first fails.
			if failed%len(p.servers) == 0 {
				sleep(ctx, backoff/2+rand.N(backoff))
				backoff = min(backoff*2, maxBackoff)
			}
		default:
			failed, backoff = 0, minBackoff
			if changed {
				// This pause and the next wait together must stay well
				// within a short ttl.
				sleep(ctx, min(spacing, p.ttl/10))
			}
		}
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-time.After(d):
	case <-ctx.Done():
	}
}

// failed notes the nth failure in a row.
func (p *Peer) failed(server string, err error, n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if n == 1 {
		p.log.Warn("lost the server being followed; trying the datacenter's others", "server", server, "err", err)
	}
	if n == len(p.servers) {
		p.up = false
		p.log.Error("no server of a datacenter can be reached", "err", err, "dropped_after", p.ttl, "age", p.age().Round(time.Second))
	}
}

// ask gets one answer and applies it. It reports whether that said anything.
func (p *Peer) ask(ctx context.Context, server string) (bool, error) {
	p.mu.Lock()
	feed, index := p.feed, p.index
	p.mu.Unlock()
	// With a short ttl, hear from an idle datacenter well within it.
	wait := min(maxWait, p.ttl/3)
	ctx, cancel := context.WithTimeout(ctx, wait+answerTime)
	defer cancel()
	v := url.Values{}
	if feed != "" {
		v = url.Values{"feed": {feed}, "index": {strconv.FormatUint(index, 10)}, "wait": {wait.String()}}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server+"/v1/replica?"+v.Encode(), nil)
	if err != nil {
		return false, err
	}
	resp, err := p.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // without the long URL
		}
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return false, fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	var r api.Replica
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(&r); err != nil {
		return false, err
	}
	switch {
	case r.DC != p.dc:
		return false, fmt.Errorf("the server is of datacenter %q", r.DC)
	case r.Feed == "" || (!r.Full && r.Feed != feed):
		return false, errors.New("the answer does not follow from the copy held")
	}
	p.apply(server, feed, r)
	return len(r.Nodes)+len(r.Removed) > 0, nil
}

func (p *Peer) apply(server, asked string, r api.Replica) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !r.Full && p.feed != asked {
		return // dropped since we asked; ask again for everything
	}
	n, refused := p.cat.Copy(p.dc, catalog.Feed{Full: r.Full, Nodes: r.Nodes, Removed: r.Removed})
	if len(refused) > 0 {
		p.log.Error("refused nodes that are invalid or not of the server's datacenter", "server", server, "count", len(refused), "first", refused[0])
	}
	if !p.up || r.Full {
		p.log.Info("following a datacenter", "server", server, "changed", n)
	}
	p.feed, p.index, p.contact = r.Feed, r.Index, time.Now()
	p.up, p.dead = true, false
	p.dirty = p.dirty || n > 0 || r.Full
}

// keep drops the copy when it is too old, and saves it now and then.
func (p *Peer) keep(ctx context.Context) {
	check := time.NewTicker(min(time.Second, p.ttl/4+1))
	defer check.Stop()
	save := time.NewTicker(saveEvery)
	defer save.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-check.C:
			p.expire()
		case <-save.C:
			p.save()
		}
	}
}

// expire takes the whole datacenter to be dead once none of its servers has
// answered for ttl.
func (p *Peer) expire() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dead || p.age() <= p.ttl {
		return
	}
	n, _ := p.cat.Copy(p.dc, catalog.Feed{Full: true})
	// The copy is now empty, so the next answer must be a full one.
	p.feed, p.index, p.up, p.dead, p.dirty = "", 0, false, true, false
	p.log.Error("no server of a datacenter has answered for peer_ttl; it is taken to be dead and its nodes are dropped", "peer_ttl", p.ttl, "nodes", n)
	if err := os.Remove(p.file); err != nil && !errors.Is(err, os.ErrNotExist) {
		p.log.Error("cannot remove the saved copy of a dead datacenter", "err", err)
	}
}

// saved is the file's content. Its modification time is that of the last
// contact, which changes more often than the nodes do.
type saved struct {
	DC    string       `json:"dc"`
	Nodes []model.Node `json:"nodes"`
}

// save writes the copy if it changed, and the time of the last contact. Only
// one call may run at a time, and not together with expire.
func (p *Peer) save() {
	p.mu.Lock()
	dirty, contact, known := p.dirty, p.contact, p.feed != ""
	s := saved{DC: p.dc}
	if dirty {
		s.Nodes = p.cat.Nodes(p.dc)
		p.dirty = false
	}
	p.mu.Unlock()
	if !known {
		return // nothing heard since the file was loaded
	}
	var err error
	if dirty {
		err = writeFile(p.file, s)
	}
	if err = cmp.Or(err, os.Chtimes(p.file, contact, contact)); err != nil {
		p.log.Error("cannot save the copy of a datacenter", "err", err)
		p.mu.Lock()
		p.dirty = true
		p.mu.Unlock()
	}
}

func writeFile(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := path + ".new"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	return err
}

// load fills the copy from the file. Reads are refused while the server warms
// up, so it is normally replaced by the peer's answer before anyone sees it.
func (p *Peer) load() error {
	info, err := os.Stat(p.file)
	if err != nil {
		return err
	}
	if age := time.Since(info.ModTime()); age > p.ttl {
		p.log.Warn("the saved copy of a datacenter is older than peer_ttl and is not used", "age", age.Round(time.Second))
		return os.Remove(p.file)
	}
	b, err := os.ReadFile(p.file)
	if err != nil {
		return err
	}
	var s saved
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("%s: %w", p.file, err)
	}
	n, _ := p.cat.Copy(p.dc, catalog.Feed{Full: true, Nodes: s.Nodes})
	if t := info.ModTime(); t.Before(p.contact) {
		p.contact = t
	}
	p.log.Info("loaded the saved copy of a datacenter", "nodes", n, "age", p.age().Round(time.Second))
	return nil
}
