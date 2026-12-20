package server

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/the-maldridge/yp/internal/config"
	"github.com/the-maldridge/yp/internal/tlsid"
	"github.com/the-maldridge/yp/internal/tlsid/tlstest"
)

const nodeBody = `{"name":"%s","dc":"%s","generation":%d,"services":[{"name":"web","id":"web"}]}`

type mtlsEnv struct {
	srvURL string
	srv    *Server
	ca     *tlstest.CA
}

func newMTLSEnv(t *testing.T, strip []string) *mtlsEnv {
	t.Helper()
	ca := tlstest.NewCA(t, "test ca")
	files := ca.Issue(t, t.TempDir(), "server1.dc1.example.net")
	cfg := &config.Server{
		DC: "dc1", TLS: &files, Identity: config.Identity{StripSuffixes: strip},
		DefaultLease: config.Duration(3600e9), TombstoneTTL: config.Duration(3600e9),
	}
	s := New(cfg, nil)
	rl, err := tlsid.NewReloader(files, nil)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewUnstartedServer(s.Handler())
	ts.TLS = rl.ServerConfig()
	ts.StartTLS()
	t.Cleanup(ts.Close)
	return &mtlsEnv{srvURL: ts.URL, srv: s, ca: ca}
}

// client returns an http client that presents the certificate in files and
// trusts caFiles' CA, or presents nothing when files is nil.
func (e *mtlsEnv) client(t *testing.T, files *tlsid.Files, trust *tlstest.CA) *http.Client {
	t.Helper()
	var cfg *tls.Config
	if files != nil {
		rl, err := tlsid.NewReloader(*files, nil)
		if err != nil {
			t.Fatal(err)
		}
		cfg = rl.ClientConfig()
	} else {
		pool := x509.NewCertPool()
		pool.AddCert(e.ca.Certificate())
		cfg = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS13}
	}
	_ = trust
	return &http.Client{Transport: &http.Transport{TLSClientConfig: cfg, ForceAttemptHTTP2: true}}
}

func put(t *testing.T, c *http.Client, url, body string) (int, error) {
	t.Helper()
	req, _ := http.NewRequest("PUT", url+"/v1/agent/node", strings.NewReader(body))
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

func body(node, dc string, gen int) string {
	return fmt.Sprintf(nodeBody, node, dc, gen)
}

func TestRegistrationRequiresMatchingCertificate(t *testing.T) {
	env := newMTLSEnv(t, []string{"-mgmt"})
	agent := env.ca.Issue(t, t.TempDir(), "host1-mgmt.dc1.example.net")
	c := env.client(t, &agent, nil)

	if code, err := put(t, c, env.srvURL, body("host1", "dc1", 1)); err != nil || code != 200 {
		t.Fatalf("own node with stripped -mgmt suffix: code=%d err=%v", code, err)
	}
	if code, _ := put(t, c, env.srvURL, body("host2", "dc1", 1)); code != 403 {
		t.Fatalf("another host's node: want 403, got %d", code)
	}
	if code, _ := put(t, c, env.srvURL, body("host1", "dc2", 2)); code != 403 {
		t.Fatalf("another dc: want 403, got %d", code)
	}
	if n := len(env.srv.Catalog.Nodes("")); n != 1 {
		t.Fatalf("catalog should hold only host1, has %d nodes", n)
	}
}

func TestStripSuffixIsConfigurable(t *testing.T) {
	env := newMTLSEnv(t, nil) // no stripping configured
	agent := env.ca.Issue(t, t.TempDir(), "host1-mgmt.dc1.example.net")
	c := env.client(t, &agent, nil)
	if code, _ := put(t, c, env.srvURL, body("host1", "dc1", 1)); code != 403 {
		t.Fatalf("without strip_suffixes the -mgmt cert must not speak for host1: got %d", code)
	}
	if code, err := put(t, c, env.srvURL, body("host1-mgmt", "dc1", 1)); err != nil || code != 200 {
		t.Fatalf("a cert still speaks for its own name: code=%d err=%v", code, err)
	}
}

func TestNoCertificateIsUnauthorized(t *testing.T) {
	env := newMTLSEnv(t, nil)
	c := env.client(t, nil, nil)
	if code, err := put(t, c, env.srvURL, body("host1", "dc1", 1)); err != nil || code != 401 {
		t.Fatalf("no client cert: want 401, got code=%d err=%v", code, err)
	}
	// Reads need no certificate.
	resp, err := c.Get(env.srvURL + "/v1/dcs")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("read without cert: %v %v", resp, err)
	}
	resp.Body.Close()
}

func TestCertificateFromAnotherCARejected(t *testing.T) {
	env := newMTLSEnv(t, nil)
	rogue := tlstest.NewCA(t, "rogue")
	files := rogue.Issue(t, t.TempDir(), "host1.dc1.example.net")
	// Trust the real CA so only the client's certificate is at fault.
	real := env.ca.Issue(t, t.TempDir(), "unused.example.net")
	files.CA = real.CA
	c := env.client(t, &files, nil)
	if code, err := put(t, c, env.srvURL, body("host1", "dc1", 1)); err == nil {
		t.Fatalf("a certificate from another CA must fail the handshake, got code %d", code)
	}
}

func TestAgentRejectsServerFromAnotherCA(t *testing.T) {
	env := newMTLSEnv(t, nil)
	rogue := tlstest.NewCA(t, "rogue")
	files := rogue.Issue(t, t.TempDir(), "host1.dc1.example.net") // trusts only the rogue CA
	c := env.client(t, &files, nil)
	if _, err := put(t, c, env.srvURL, body("host1", "dc1", 1)); err == nil {
		t.Fatal("agent must not talk to a server its CA did not sign")
	}
}

func TestCertificateReloadChangesIdentity(t *testing.T) {
	env := newMTLSEnv(t, []string{"-mgmt"})
	dir := t.TempDir()
	files := env.ca.Issue(t, dir, "host1-mgmt.dc1.example.net")
	rl, err := tlsid.NewReloader(files, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: rl.ClientConfig(), ForceAttemptHTTP2: true}}
	if code, _ := put(t, c, env.srvURL, body("host1", "dc1", 1)); code != 200 {
		t.Fatalf("before reload: %d", code)
	}

	// Replace the files on disk with host2's identity; a broken reload first.
	good, _ := os.ReadFile(files.Cert)
	os.WriteFile(files.Cert, []byte("garbage"), 0o600)
	if err := rl.Reload(); err == nil {
		t.Fatal("garbage certificate must fail to reload")
	}
	os.WriteFile(files.Cert, good, 0o600)
	if code, _ := put(t, c, env.srvURL, body("host1", "dc1", 2)); code != 200 {
		t.Fatalf("failed reload must keep the old identity in service: %d", code)
	}

	h2 := env.ca.Issue(t, t.TempDir(), "host2-mgmt.dc1.example.net")
	for src, dst := range map[string]string{h2.Cert: files.Cert, h2.Key: files.Key} {
		b, _ := os.ReadFile(src)
		os.WriteFile(dst, b, 0o600)
	}
	if err := rl.Reload(); err != nil {
		t.Fatal(err)
	}
	c.CloseIdleConnections()
	if code, _ := put(t, c, env.srvURL, body("host2", "dc1", 1)); code != 200 {
		t.Fatalf("after reload as host2: %d", code)
	}
	if code, _ := put(t, c, env.srvURL, body("host1", "dc1", 3)); code != 403 {
		t.Fatalf("after reload host1 must be forbidden: %d", code)
	}
}

func TestPublicListenerHasNoWrites(t *testing.T) {
	s := New(&config.Server{DC: "dc1", DefaultLease: config.Duration(3600e9), TombstoneTTL: config.Duration(3600e9)}, nil)
	ts := httptest.NewServer(s.PublicHandler())
	defer ts.Close()
	if code, _ := put(t, ts.Client(), ts.URL, body("host1", "dc1", 1)); code == 200 {
		t.Fatal("the public listener must not accept registrations")
	}
	resp, err := ts.Client().Get(ts.URL + "/v1/dcs")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("public read: %v %v", resp, err)
	}
	resp.Body.Close()
}
