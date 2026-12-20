package api

import (
	"cmp"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/the-maldridge/yp/internal/model"
)

// targetGroup is an entry of what Prometheus expects of HTTP service
// discovery.
type targetGroup struct {
	Targets []string          `json:"targets"`
	Labels  map[string]string `json:"labels"`
}

// prometheus answers a service query in the form of Prometheus' HTTP service
// discovery. Health does not matter unless asked for, as a service that is not
// well is one to keep an eye on.
func (a *API) prometheus(w http.ResponseWriter, r *http.Request) {
	q, err := a.query(r, "any")
	if err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	instances, _ := a.Catalog.Services(q)
	groups := []targetGroup{} // and not null, which Prometheus refuses
	for i := range instances {
		if g, ok := target(&instances[i]); ok {
			groups = append(groups, g)
		}
	}
	writeJSON(w, http.StatusOK, groups)
}

// target describes an instance, or reports false if it has no port and so
// cannot be scraped.
func target(in *model.Instance) (targetGroup, bool) {
	s := &in.Service
	port := strconv.Itoa(s.Port)
	if s.Port == 0 {
		if port = s.Labels["metrics_port"]; port == "" {
			return targetGroup{}, false
		}
	}
	l := map[string]string{
		"__meta_yp_service": s.Name,
		"__meta_yp_id":      s.ID,
		"__meta_yp_node":    in.Node,
		"__meta_yp_dc":      in.DC,
		"__meta_yp_health":  s.Health.String(),
	}
	if len(s.Tags) > 0 {
		// Commas at both ends let a pattern match a whole tag: .*,prod,.*
		l["__meta_yp_tags"] = "," + strings.Join(s.Tags, ",") + ","
	}
	for _, k := range slices.Sorted(maps.Keys(s.Labels)) {
		name := "__meta_yp_label_" + labelName(k)
		if _, taken := l[name]; !taken || labelName(k) == k {
			l[name] = s.Labels[k]
		}
	}
	// A node without an address is at least known by its hostname.
	return targetGroup{[]string{net.JoinHostPort(cmp.Or(in.Address, in.Node), port)}, l}, true
}

// labelName replaces what Prometheus does not allow in the name of a label.
func labelName(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '_' || '0' <= r && r <= '9' || 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' {
			return r
		}
		return '_'
	}, s)
}
