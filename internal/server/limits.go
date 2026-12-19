package server

import (
	"net/http"
	"time"
)

// Limits bounds how long a client can hold a connection without doing its
// part. A stalled client otherwise keeps its descriptor for good, and enough of
// them keep agents out.
//
// The time a watch waits is not limited here. http.Server's ReadTimeout and
// WriteTimeout cannot be used because they would count it.
type Limits struct {
	// Header is for the TLS handshake, and for a request's header.
	Header time.Duration
	// Body is for a request's body.
	Body time.Duration
	// Answer is for the client to take an answer, from when it begins.
	Answer time.Duration
	// Idle is how long a connection may stay open between requests. Agents
	// send one every third of a lease.
	Idle time.Duration
}

// DefaultLimits allow for a full answer of several megabytes over a slow link.
var DefaultLimits = Limits{Header: 10 * time.Second, Body: 20 * time.Second, Answer: 2 * time.Minute, Idle: 2 * time.Minute}

// HTTPServer returns a server for h that applies the limits.
func (l Limits) HTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           l.handler(h),
		ReadHeaderTimeout: l.Header, // and the handshake
		IdleTimeout:       l.Idle,
		// For a client that takes nothing more on the whole connection.
		HTTP2: &http.HTTP2Config{WriteByteTimeout: l.Answer},
	}
}

func (l Limits) handler(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Errors mean that the writer is not a connection's, as in tests.
		rc := http.NewResponseController(w)
		if r.Body != nil && r.Body != http.NoBody {
			rc.SetReadDeadline(time.Now().Add(l.Body))
		}
		// An HTTP/1 connection still has the deadline of its last answer.
		rc.SetWriteDeadline(time.Time{})
		h.ServeHTTP(&limitedWriter{ResponseWriter: w, rc: rc, limit: l.Answer}, r)
	})
}

// limitedWriter starts the clock when the answer begins.
type limitedWriter struct {
	http.ResponseWriter
	rc    *http.ResponseController
	limit time.Duration
	begun bool
}

func (w *limitedWriter) begin() {
	if !w.begun {
		w.begun = true
		w.rc.SetWriteDeadline(time.Now().Add(w.limit))
	}
}

func (w *limitedWriter) WriteHeader(status int) { w.begin(); w.ResponseWriter.WriteHeader(status) }

func (w *limitedWriter) Write(b []byte) (int, error) { w.begin(); return w.ResponseWriter.Write(b) }

// Unwrap is for http.ResponseController.
func (w *limitedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
