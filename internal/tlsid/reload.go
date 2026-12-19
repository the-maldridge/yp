package tlsid

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"
)

// Files names the TLS material on disk.
type Files struct {
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
	// CA is the PEM bundle of authorities that sign peers' certificates.
	CA string `yaml:"ca"`
}

// Validate reports whether all three paths are set.
func (f Files) Validate() error {
	if f.Cert == "" || f.Key == "" || f.CA == "" {
		return errors.New("tls needs cert, key and ca")
	}
	return nil
}

// Reloader holds the current certificate and CA pool and swaps them when the
// files change. A failed reload keeps the previous material in service.
type Reloader struct {
	files Files
	log   *slog.Logger

	mu    sync.RWMutex
	cert  *tls.Certificate
	pool  *x509.CertPool
	stamp string
}

// NewReloader loads the files; the initial load must succeed.
func NewReloader(f Files, log *slog.Logger) (*Reloader, error) {
	if err := f.Validate(); err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.Default()
	}
	r := &Reloader{files: f, log: log}
	if err := r.Reload(); err != nil {
		return nil, err
	}
	return r, nil
}

func stamp(paths ...string) (string, error) {
	var s string
	for _, p := range paths {
		fi, err := os.Stat(p)
		if err != nil {
			return "", err
		}
		s += fmt.Sprintf("%s:%d:%d;", p, fi.ModTime().UnixNano(), fi.Size())
	}
	return s, nil
}

// Reload re-reads the files and, if all parse, swaps them in.
func (r *Reloader) Reload() error {
	st, err := stamp(r.files.Cert, r.files.Key, r.files.CA)
	if err != nil {
		return err
	}
	cert, err := tls.LoadX509KeyPair(r.files.Cert, r.files.Key)
	if err != nil {
		return fmt.Errorf("load keypair: %w", err)
	}
	pool, err := LoadCA(r.files.CA)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.cert, r.pool, r.stamp = &cert, pool, st
	r.mu.Unlock()
	return nil
}

// LoadCA reads a PEM bundle of authorities.
func LoadCA(path string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s: no certificates found", path)
	}
	return pool, nil
}

// Watch reloads when the files change, checking every interval, until ctx is
// done. Send on reload to force one (for SIGHUP); it may be nil.
func (r *Reloader) Watch(ctx context.Context, interval time.Duration, reload <-chan struct{}) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		force := false
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-reload:
			force = true
		}
		st, err := stamp(r.files.Cert, r.files.Key, r.files.CA)
		r.mu.RLock()
		same := err == nil && st == r.stamp
		r.mu.RUnlock()
		if same && !force {
			continue
		}
		if err := r.Reload(); err != nil {
			r.log.Error("tls reload failed; keeping previous material", "err", err)
			continue
		}
		r.log.Info("tls material reloaded")
	}
}

// Expiry returns until when the certificate in use is valid.
func (r *Reloader) Expiry() time.Time {
	c, _ := r.current()
	return c.Leaf.NotAfter
}

func (r *Reloader) current() (*tls.Certificate, *x509.CertPool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cert, r.pool
}

// ServerConfig returns a config that presents our certificate and verifies
// client certificates against the current CA pool when one is offered. It does
// not demand one, so read-only API clients need none; handlers that require
// an identity must check the connection state themselves (see PeerNames).
func (r *Reloader) ServerConfig() *tls.Config {
	base := &tls.Config{
		MinVersion: tls.VersionTLS13,
		NextProtos: []string{"h2", "http/1.1"},
		ClientAuth: tls.VerifyClientCertIfGiven,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			c, _ := r.current()
			return c, nil
		},
	}
	base.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
		_, pool := r.current()
		c := base.Clone()
		c.GetConfigForClient = nil
		c.ClientCAs = pool
		return c, nil
	}
	return base
}

// ClientConfig returns a config that presents our certificate and verifies the
// server's against the current CA pool, by the name being dialed.
//
// Verification is done in VerifyConnection rather than by the standard
// library so that a reloaded CA bundle applies to new connections. It performs
// the same chain and name checks the library would.
func (r *Reloader) ClientConfig() *tls.Config {
	c := verifyWith(func() (*x509.CertPool, error) {
		_, pool := r.current()
		return pool, nil
	})
	c.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
		c, _ := r.current()
		return c, nil
	}
	return c
}

// CAConfig returns a client config that presents no certificate and verifies
// the server's against the CA file, which is read for each new connection so
// that it can be replaced.
func CAConfig(path string) *tls.Config {
	return verifyWith(func() (*x509.CertPool, error) { return LoadCA(path) })
}

func verifyWith(roots func() (*x509.CertPool, error)) *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		NextProtos:         []string{"h2", "http/1.1"},
		InsecureSkipVerify: true, // verification happens in VerifyConnection below
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("server presented no certificate")
			}
			pool, err := roots()
			if err != nil {
				return err
			}
			inter := x509.NewCertPool()
			for _, c := range cs.PeerCertificates[1:] {
				inter.AddCert(c)
			}
			_, err = cs.PeerCertificates[0].Verify(x509.VerifyOptions{
				Roots: pool, Intermediates: inter, DNSName: cs.ServerName,
				KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			})
			return err
		},
	}
}

// PeerNames returns the DNS names from the verified client certificate of a
// request, or nil if the client presented none that verified.
func PeerNames(cs *tls.ConnectionState) []string {
	if cs == nil || len(cs.VerifiedChains) == 0 || len(cs.VerifiedChains[0]) == 0 {
		return nil
	}
	return cs.VerifiedChains[0][0].DNSNames
}
