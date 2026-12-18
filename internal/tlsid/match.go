// Package tlsid implements certificate-based node identity: loading and
// hot-reloading TLS material, and deciding whether a certificate may speak for
// a node name.
package tlsid

import "strings"

// Matcher decides whether a certificate's DNS names authorize a node name.
//
// A node's name is its hostname. In some environments hosts present a
// certificate whose first label, the host-atom, carries a site-specific suffix
// (for example host1-mgmt.example.net for node host1). The operator lists
// such suffixes in StripSuffixes; each is removed from the host-atom before
// comparing. Nothing is stripped unless configured.
type Matcher struct {
	// StripSuffixes are removed from the end of the host-atom, case
	// insensitively. At most one is removed. Empty means no stripping.
	StripSuffixes []string
	// AllowedDomains, when non-empty, restricts matching to certificate
	// names inside one of these domains (e.g. "dc1.example.net").
	AllowedDomains []string
}

// Candidates returns the node names a certificate DNS name can speak for: the
// name as presented and with the suffix stripped from its host-atom, each both
// fully qualified and as the bare host-atom. The result is deduplicated and
// lowercase. It is empty if the name lies outside AllowedDomains.
func (m Matcher) Candidates(dns string) []string {
	dns = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(dns), "."))
	if dns == "" || strings.HasPrefix(dns, "*") {
		// A wildcard certificate cannot identify a single host.
		return nil
	}
	atom, domain, _ := strings.Cut(dns, ".")
	if len(m.AllowedDomains) > 0 && !m.inAllowedDomain(domain) {
		return nil
	}
	atoms := []string{atom}
	for _, suf := range m.StripSuffixes {
		suf = strings.ToLower(suf)
		if suf != "" && strings.HasSuffix(atom, suf) && len(atom) > len(suf) {
			atoms = append(atoms, strings.TrimSuffix(atom, suf))
			break
		}
	}
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, a := range atoms {
		add(a)
		if domain != "" {
			add(a + "." + domain)
		}
	}
	return out
}

func (m Matcher) inAllowedDomain(domain string) bool {
	domain = strings.ToLower(domain)
	for _, d := range m.AllowedDomains {
		d = strings.ToLower(strings.TrimPrefix(d, "."))
		if domain == d || strings.HasSuffix(domain, "."+d) {
			return true
		}
	}
	return false
}

// Match reports whether any of the certificate's DNS names may speak for node.
func (m Matcher) Match(node string, dnsNames []string) bool {
	node = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(node), "."))
	if node == "" {
		return false
	}
	for _, name := range dnsNames {
		for _, c := range m.Candidates(name) {
			if c == node {
				return true
			}
		}
	}
	return false
}
