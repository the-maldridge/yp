// Package client is the Go client for the server's JSON API: pushing node
// state, and querying or watching services with blocking long polls.
package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"time"

	"github.com/the-maldridge/yp/internal/model"
)

// Query selects services. It mirrors the API's query parameters.
type Query struct {
	DC      string
	Node    string
	Service string
	Tag     string
	// Health is "" or "passing" (default), "warning", "critical", or "any" to include drained.
	Health string
}

func (q Query) values() url.Values {
	v := url.Values{}
	for k, s := range map[string]string{"dc": q.DC, "node": q.Node, "service": q.Service, "tag": q.Tag, "health": q.Health} {
		if s != "" {
			v.Set(k, s)
		}
	}
	return v
}

// Client talks to one or more servers of a datacenter.
//
// The http.Client must not set a Timeout: watches are long polls, and every
// request here carries its own context deadline.
type Client struct {
	HTTP    *http.Client
	Servers []string
	// Wait is how long a server may hold a watch before answering unchanged.
	Wait time.Duration
}

// A dead server is noticed within about pingAfter+pingTimeout. A shorter
// timeout drops live connections when a server's link is full: at 8000 agents
// and more churn than the link could carry, 4s caused four times the
// reconnects that 6s did, and twice the failed heartbeats.
const (
	pingAfter   = 2 * time.Second
	pingTimeout = 6 * time.Second
)

// NewTransport returns the transport to use with a server; tc may be nil for
// plain HTTP.
//
// A watch can wait a minute without hearing anything, so a server that
// vanishes without its reset arriving would go unnoticed until something else
// was sent on the connection. An HTTP/2 connection that has been silent for
// pingAfter is therefore pinged, and dropped if no answer comes.
func NewTransport(tc *tls.Config) *http.Transport {
	return &http.Transport{
		TLSClientConfig:     tc,
		ForceAttemptHTTP2:   true,
		MaxIdleConnsPerHost: 2,
		HTTP2:               &http.HTTP2Config{SendPingTimeout: pingAfter, PingTimeout: pingTimeout},
	}
}

// New returns a client. A nil httpc uses a default client, which does not
// notice a silent server; see NewTransport.
func New(httpc *http.Client, servers ...string) *Client {
	if httpc == nil {
		httpc = &http.Client{}
	}
	return &Client{HTTP: httpc, Servers: servers, Wait: 55 * time.Second}
}

// PutNode registers or renews a node on one server.
func (c *Client) PutNode(ctx context.Context, server string, n model.Node) error {
	b, err := json.Marshal(n)
	if err != nil {
		return err
	}
	return c.send(ctx, http.MethodPut, server+"/v1/agent/node", b)
}

// DeleteNode deregisters a node on one server.
func (c *Client) DeleteNode(ctx context.Context, server, dc, node string, generation uint64) error {
	u := fmt.Sprintf("%s/v1/agent/node?dc=%s&node=%s&generation=%d",
		server, url.QueryEscape(dc), url.QueryEscape(node), generation)
	return c.send(ctx, http.MethodDelete, u, nil)
}

func (c *Client) send(ctx context.Context, method, u string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s: %s", resp.Status, bytes.TrimSpace(b))
	}
	io.Copy(io.Discard, resp.Body)
	return nil
}

// Response is one answer to a services query.
type Response struct {
	// Index identifies the result on the server that sent it. Indexes are
	// per server: compare only for equality, never across servers.
	Index uint64
	// Count is the number of instances, available even when the body was not
	// decoded.
	Count int
	// Instances is nil when decoding was skipped. A watch builds its next
	// result from this one, so do not modify it.
	Instances []model.Instance
	// Server is the server that answered.
	Server string
	// At is when the response body was fully received.
	At time.Time
}

// Services queries one server. With index > 0 it blocks, for up to the
// client's Wait, until the result differs from the one identified by index.
// With decode false the body is consumed but not parsed.
func (c *Client) Services(ctx context.Context, server string, q Query, index uint64, decode bool) (*Response, error) {
	return c.services(ctx, server, q, index, decode, nil)
}

// errBadDelta means that a server's delta does not fit the result held.
var errBadDelta = errors.New("delta does not fit the result held")

// services is Services, except that if held is not nil it is the result that
// index identifies, and the server may answer with the difference from it.
func (c *Client) services(ctx context.Context, server string, q Query, index uint64, decode bool, held *Response) (*Response, error) {
	v := q.values()
	if held != nil {
		v.Set("delta", "1")
	}
	if index > 0 {
		v.Set("index", strconv.FormatUint(index, 10))
		v.Set("wait", c.Wait.String())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server+"/v1/services?"+v.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		// The URL is long and differs from one request of a watch to the next.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("%s: %s", resp.Status, bytes.TrimSpace(b))
	}
	idx, err := strconv.ParseUint(resp.Header.Get("X-YP-Index"), 10, 64)
	if err != nil {
		return nil, errors.New("response has no valid X-YP-Index")
	}
	out := &Response{Index: idx, Server: server}
	out.Count, _ = strconv.Atoi(resp.Header.Get("X-YP-Count"))
	since := resp.Header.Get("X-YP-Since")
	if since != "" && (held == nil || since != strconv.FormatUint(index, 10)) {
		return nil, errBadDelta
	}
	if decode {
		var body struct {
			Instances []model.Instance    `json:"instances"`
			Removed   []model.InstanceKey `json:"removed"`
			Changed   []model.Instance    `json:"changed"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			return nil, err
		}
		if since != "" {
			out.Instances = apply(held.Instances, body.Removed, body.Changed)
			if len(out.Instances) != out.Count {
				return nil, errBadDelta
			}
		} else {
			out.Instances = body.Instances
			out.Count = len(body.Instances)
		}
	} else if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return nil, err
	}
	out.At = time.Now()
	return out, nil
}

// Get returns the current result of q from the first server that answers,
// giving each at most perServer. If none does, the error says why for each.
func (c *Client) Get(ctx context.Context, q Query, perServer time.Duration) (*Response, error) {
	errs := []error{errors.New("no server answered")}
	for _, server := range c.Servers {
		sctx, cancel := context.WithTimeout(ctx, perServer)
		r, err := c.Services(sctx, server, q, 0, true)
		cancel()
		if err == nil {
			return r, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		errs = append(errs, fmt.Errorf("%s: %w", server, err))
	}
	return nil, errors.Join(errs...)
}

// apply returns held with a delta applied. It does not modify held, which the
// watch's reader may still be using.
func apply(held []model.Instance, removed []model.InstanceKey, changed []model.Instance) []model.Instance {
	if len(removed) == 0 && len(changed) == 0 {
		return held
	}
	drop := make(map[model.InstanceKey]bool, len(removed)+len(changed))
	for _, k := range removed {
		drop[k] = true
	}
	for i := range changed {
		drop[changed[i].Key()] = true
	}
	out := make([]model.Instance, 0, len(held)+len(changed))
	for i := range held {
		if !drop[held[i].Key()] {
			out = append(out, held[i])
		}
	}
	out = append(out, changed...)
	model.SortInstances(out)
	return out
}

// WatchOptions tunes Watch.
type WatchOptions struct {
	// Decode parses each result; without it only Index and Count are set.
	Decode bool
	// First is the server to try first; the rest are failover candidates.
	First int
	// MinBackoff and MaxBackoff bound retry delay after errors.
	MinBackoff, MaxBackoff time.Duration
	// OnError, if set, is called with each failure, after which the watch
	// tries again. It must not block.
	OnError func(server string, err error)
}

// Watch delivers the current result of q and then each change, until ctx is
// done, when the channel is closed. A slow reader sees only the latest result.
//
// Each server numbers results itself, so after failing over to another server
// the watch fetches afresh and delivers a result only if it differs from the
// last one delivered; it never resumes from another server's index. While it
// follows one server it is sent only what changed, if that server can tell.
func (c *Client) Watch(ctx context.Context, q Query, opt WatchOptions) <-chan *Response {
	if opt.MinBackoff == 0 {
		opt.MinBackoff = 100 * time.Millisecond
	}
	if opt.MaxBackoff == 0 {
		opt.MaxBackoff = 5 * time.Second
	}
	out := make(chan *Response, 1)
	go func() {
		defer close(out)
		var (
			cur     = opt.First
			last    *Response // last delivered
			held    *Response // latest from the server being followed, nil if none
			backoff = opt.MinBackoff
		)
		for ctx.Err() == nil {
			server := c.Servers[cur%len(c.Servers)]
			var index uint64
			if held != nil {
				index = held.Index
			}
			r, err := c.services(ctx, server, q, index, opt.Decode, held)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				if opt.OnError != nil {
					opt.OnError(server, err)
				}
				// After a bad delta the same server can still give a full result.
				if !errors.Is(err, errBadDelta) {
					cur++
				}
				held = nil
				sleep(ctx, jitter(backoff))
				backoff = min(backoff*2, opt.MaxBackoff)
				continue
			}
			backoff = opt.MinBackoff
			if changed(last, held, r, opt.Decode) {
				deliver(out, r)
				last = r
			}
			held = r
		}
	}()
	return out
}

// changed reports whether r should be delivered after last. held is the result
// before r from the same server, or nil if r is the first from it.
func changed(last, held, r *Response, decode bool) bool {
	if last == nil {
		return true
	}
	if held != nil {
		// Same server: a returned index equal to the one asked for is a timeout.
		return r.Index != held.Index
	}
	if decode {
		return !reflect.DeepEqual(last.Instances, r.Instances)
	}
	return r.Count != last.Count
}

func deliver(out chan *Response, r *Response) {
	for {
		select {
		case out <- r:
			return
		default:
			select {
			case <-out:
			default:
			}
		}
	}
}

func jitter(d time.Duration) time.Duration {
	return d/2 + time.Duration(rand.Int64N(int64(d)))
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}
