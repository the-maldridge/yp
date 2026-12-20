// Package tlstest generates throwaway CAs and certificates for tests.
package tlstest

import (
	"crypto/x509"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/the-maldridge/yp/internal/tlsid"
	"github.com/the-maldridge/yp/internal/tlsid/devca"
)

// CA is a test certificate authority.
type CA struct{ ca *devca.CA }

// NewCA creates a CA.
func NewCA(t testing.TB, name string) *CA {
	t.Helper()
	ca, err := devca.New(name)
	if err != nil {
		t.Fatal(err)
	}
	return &CA{ca}
}

// Certificate returns the CA's certificate.
func (c *CA) Certificate() *x509.Certificate { return c.ca.Cert }

// Issue writes a certificate for dnsNames (and 127.0.0.1) signed by the CA
// into dir, valid for both client and server use, and returns the file paths
// together with this CA's certificate as the trust bundle.
func (c *CA) Issue(t testing.TB, dir string, dnsNames ...string) tlsid.Files {
	t.Helper()
	iss, err := c.ca.Issue(dnsNames, []net.IP{net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	f := tlsid.Files{
		Cert: filepath.Join(dir, dnsNames[0]+".crt"),
		Key:  filepath.Join(dir, dnsNames[0]+".key"),
		CA:   filepath.Join(dir, "ca.pem"),
	}
	for path, b := range map[string][]byte{f.Cert: iss.CertPEM, f.Key: iss.KeyPEM, f.CA: c.ca.PEM} {
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return f
}
