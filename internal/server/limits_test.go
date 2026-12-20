package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/the-maldridge/yp/internal/client"
	"github.com/the-maldridge/yp/internal/config"
)

var short = Limits{Header: 300 * time.Millisecond, Body: 300 * time.Millisecond, Answer: 300 * time.Millisecond, Idle: 300 * time.Millisecond}

// limited serves s with short limits.
func limited(t *testing.T, h http.Handler, useTLS bool) *httptest.Server {
	t.Helper()
	ts := httptest.NewUnstartedServer(nil)
	ts.Config = short.HTTPServer("", h)
	ts.Config.ErrorLog = log.New(io.Discard, "", 0)
	if useTLS {
		ts.EnableHTTP2 = true
		ts.StartTLS()
	} else {
		ts.Start()
	}
	t.Cleanup(ts.Close)
	return ts
}

// closedWithin fails unless the server ends the connection, having perhaps
// answered first.
func closedWithin(t *testing.T, c net.Conn, d time.Duration) {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(d))
	if _, err := io.Copy(io.Discard, c); errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("still open after %v", d)
	}
}

func TestStalledClientsAreDropped(t *testing.T) {
	s := New(&config.Server{DC: "dc1"}, nil)
	plain, secure := limited(t, s.Handler(), false), limited(t, s.Handler(), true)
	for name, c := range map[string]struct {
		ts   *httptest.Server
		send string
	}{
		"nothing sent":   {plain, ""},
		"no handshake":   {secure, ""},
		"half a header":  {plain, "GET /v1/dcs HTTP/1.1\r\nHost: x\r\n"},
		"half a body":    {plain, "PUT /v1/agent/node HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\n{"},
		"idle afterward": {plain, "GET /v1/dcs HTTP/1.1\r\nHost: x\r\n\r\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			conn, err := net.Dial("tcp", c.ts.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			io.WriteString(conn, c.send)
			closedWithin(t, conn, 5*time.Second)
		})
	}
	t.Run("idle after the handshake", func(t *testing.T) {
		t.Parallel()
		conn, err := tls.Dial("tcp", secure.Listener.Addr().String(), &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2"}})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		io.WriteString(conn, "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n\x00\x00\x00\x04\x00\x00\x00\x00\x00") // and empty settings
		closedWithin(t, conn, 5*time.Second)
	})
}

// A client that asks for something large and does not read it.
func TestUnreadAnswerIsGivenUp(t *testing.T) {
	for _, useTLS := range []bool{false, true} {
		done := make(chan error, 1)
		ts := limited(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, err := w.Write(make([]byte, 64<<20))
			done <- err
		}), useTLS)
		resp, err := ts.Client().Get(ts.URL)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("tls=%v: it was all sent", useTLS)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("tls=%v: still sending", useTLS)
		}
		resp.Body.Close()
	}
}

// None of the limits may end a watch that waits for longer than them, nor stop
// the next request on its connection.
func TestLimitsLeaveWatchesAlone(t *testing.T) {
	for _, useTLS := range []bool{false, true} {
		t.Run(fmt.Sprintf("tls=%v", useTLS), func(t *testing.T) {
			t.Parallel()
			s := New(&config.Server{DC: "dc1"}, nil)
			s.Catalog.Spacing = 0
			ts := limited(t, s.Handler(), useTLS)
			put := func(gen int) {
				req, _ := http.NewRequest("PUT", ts.URL+"/v1/agent/node", strings.NewReader(fmt.Sprintf(`{"name":"a","dc":"dc1","generation":%d,"services":[{"name":"web","id":"web","port":%d}]}`, gen, gen)))
				resp, err := ts.Client().Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != 200 {
					t.Error(resp.Status)
				}
			}
			put(1)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			failed := make(chan error, 10)
			ch := client.New(ts.Client(), ts.URL).Watch(ctx, client.Query{Service: "web"}, client.WatchOptions{
				Decode: true, OnError: func(_ string, err error) { failed <- err }})
			var r *client.Response
			for gen := 1; gen <= 3; gen++ {
				if gen > 1 {
					time.Sleep(4 * short.Answer)
					put(gen)
				}
				if r = <-ch; r == nil || len(r.Instances) != 1 || r.Instances[0].Service.Port != gen {
					t.Fatalf("change %d: %+v", gen, r)
				}
			}
			select {
			case err := <-failed:
				t.Fatalf("the watch was interrupted: %v", err)
			default:
			}
		})
	}
}
