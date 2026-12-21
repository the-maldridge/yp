package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/the-maldridge/yp/internal/client"
	"github.com/the-maldridge/yp/internal/config"
	"github.com/the-maldridge/yp/internal/model"
	"github.com/the-maldridge/yp/internal/template"
	"github.com/the-maldridge/yp/internal/tlsid"
)

const queryHelp = `usage: yp query [flags] [SERVICE]
       yp watch [flags] SERVICE

query prints the instances of a service, or of all services. watch prints them,
and then again whenever they change, until interrupted.

With -json, query prints one array of instances, and watch prints such an array
on a line of its own for each change:

  yp query -json web | jq -r '.[] | "\(.address):\(.service.port)"'

Finding no instances is not an error: the result is an empty table or []. If no
server answers, query prints nothing to standard output and exits with status 1.
watch keeps trying.

flags:
`

const renderHelp = `usage: yp render [flags] TEMPLATE

render prints what the agent would write from a Jinja2 template, and changes no
file.

flags:
`

// querySettings is the command line of yp query, yp watch and yp render.
type querySettings struct {
	q       client.Query
	json    bool
	timeout time.Duration
	config  string
	servers string
	ca      string
	// source is the template for render.
	source string
}

func parseQuery(cmd string, args []string, stderr io.Writer) (*querySettings, error) {
	var s querySettings
	fs := flag.NewFlagSet("yp "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	help := queryHelp
	if cmd == "render" {
		help = renderHelp
	} else {
		fs.BoolVar(&s.json, "json", false, "print JSON")
		fs.StringVar(&s.q.Health, "health", "passing", "worst health to include: passing, warning, critical, or any to include drained")
		fs.StringVar(&s.q.DC, "dc", "", "only this datacenter, or any for all of them (default: the server's own)")
		fs.StringVar(&s.q.Node, "node", "", "only this node")
		fs.StringVar(&s.q.Tag, "tag", "", "only instances with this tag")
	}
	fs.Usage = func() { fmt.Fprint(stderr, help); fs.PrintDefaults() }
	fs.StringVar(&s.config, "config", os.Getenv("YP_CONFIG"), "agent config file to take the servers and CA from (default $YP_CONFIG)")
	fs.StringVar(&s.servers, "server", "", "comma-separated server URLs, instead of those in the config")
	fs.StringVar(&s.ca, "ca", "", "PEM file of the CA that signs the servers, instead of the one in the config")
	fs.DurationVar(&s.timeout, "timeout", 5*time.Second, "how long to give each server to answer (not for watch)")
	// Allow flags after the service name too.
	var names []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			break
		}
		names, args = append(names, fs.Arg(0)), fs.Args()[1:]
	}
	if cmd == "render" {
		if len(names) != 1 || names[0] == "" {
			return nil, errors.New("render needs one template file")
		}
		s.source = names[0]
		return &s, nil
	}
	switch {
	case len(names) > 1:
		return nil, fmt.Errorf("want one service, not %q", names)
	case len(names) == 1:
		s.q.Service = names[0]
	}
	if s.q.Service == "" && (cmd == "watch" || len(names) == 1) {
		return nil, errors.New(cmd + " needs the name of a service")
	}
	if s.q.Health != "any" {
		if _, err := model.ParseHealth(s.q.Health); err != nil {
			return nil, err
		}
	}
	return &s, nil
}

// client returns a client for the configured servers, and the agent's config,
// which is nil if none was given. Reads need no client certificate, so it does
// not use the agent's, whose key most users cannot read.
func (s *querySettings) client() (*client.Client, *config.Agent, error) {
	var servers []string
	var cfg *config.Agent
	ca := s.ca
	if s.config != "" {
		var err error
		if cfg, err = config.LoadAgent(s.config); err != nil {
			return nil, nil, err
		}
		servers = cfg.Servers
		if ca == "" && cfg.TLS != nil {
			ca = cfg.TLS.CA
		}
	}
	if s.servers != "" {
		servers = strings.Split(s.servers, ",")
	}
	if len(servers) == 0 {
		return nil, nil, errors.New("no servers: use -config, -server or $YP_CONFIG")
	}
	for i := range servers {
		servers[i] = strings.TrimRight(strings.TrimSpace(servers[i]), "/")
	}
	tc := &tls.Config{MinVersion: tls.VersionTLS13}
	if ca != "" {
		pool, err := tlsid.LoadCA(ca)
		if err != nil {
			return nil, nil, err
		}
		tc.RootCAs = pool
	}
	return client.New(&http.Client{Transport: client.NewTransport(tc)}, servers...), cfg, nil
}

func runQuery(ctx context.Context, cmd string, args []string, stdout, stderr io.Writer) error {
	s, err := parseQuery(cmd, args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	c, cfg, err := s.client()
	if err != nil {
		return err
	}
	if cmd == "render" {
		var n template.Node
		if cfg != nil {
			n = template.Node{Name: cfg.Node, DC: cfg.DC, Address: cfg.Address}
		} else if n.Name, err = os.Hostname(); err != nil {
			return err
		}
		text, err := template.Once(ctx, s.source, n, c, s.timeout)
		if err != nil {
			return err
		}
		_, err = io.WriteString(stdout, text)
		return err
	}
	if cmd == "query" {
		r, err := c.Get(ctx, s.q, s.timeout)
		if err != nil {
			return err
		}
		if s.json {
			return json.NewEncoder(stdout).Encode(r.Instances)
		}
		return printTable(stdout, r.Instances)
	}

	var last []model.Instance
	first := true
	for r := range c.Watch(ctx, s.q, client.WatchOptions{Decode: true, OnError: complain(stderr)}) {
		switch {
		case s.json:
			err = json.NewEncoder(stdout).Encode(r.Instances)
		case first:
			err = printTable(stdout, r.Instances)
		default:
			err = printChanges(stdout, r.At, last, r.Instances)
		}
		if err != nil {
			return err
		}
		first, last = false, r.Instances
	}
	return nil
}

// complain returns a function that prints a server's error, but the same one
// at most once a minute.
func complain(w io.Writer) func(string, error) {
	type said struct {
		text string
		at   time.Time
	}
	m := map[string]said{}
	return func(server string, err error) {
		if was := m[server]; was.text == err.Error() && time.Since(was.at) < time.Minute {
			return
		}
		m[server] = said{err.Error(), time.Now()}
		fmt.Fprintf(w, "yp: %s: %v (still trying)\n", server, err)
	}
}

func columns(in *model.Instance) string {
	addr := in.Address
	if in.Service.Port != 0 {
		addr = net.JoinHostPort(in.Address, strconv.Itoa(in.Service.Port))
	}
	f := []string{in.Service.Name, in.Service.ID, in.Node, in.DC, addr, in.Service.Health.String(),
		strings.Join(in.Service.Tags, ","), in.Service.HealthOutput}
	for i := range f {
		f[i] = printable(f[i])
	}
	return strings.TrimRight(strings.Join(f, "\t"), "\t")
}

// printable keeps text from other hosts to one line, and from controlling the
// terminal.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, s)
}

func printTable(w io.Writer, in []model.Instance) error {
	t := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(t, "SERVICE\tID\tNODE\tDC\tADDRESS\tHEALTH\tTAGS\tOUTPUT")
	for i := range in {
		fmt.Fprintln(t, columns(&in[i]))
	}
	return t.Flush()
}

// printChanges prints what differs between two results: + for an instance that
// is new, - for one that is gone and ~ for one that is different.
func printChanges(w io.Writer, at time.Time, old, next []model.Instance) error {
	was := make(map[model.InstanceKey]*model.Instance, len(old))
	for i := range old {
		was[old[i].Key()] = &old[i]
	}
	t := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	line := func(mark string, in *model.Instance) {
		fmt.Fprintf(t, "%s %s %s\n", at.Format(time.TimeOnly), mark, columns(in))
	}
	for i := range next {
		k := next[i].Key()
		if o := was[k]; o == nil {
			line("+", &next[i])
		} else if !reflect.DeepEqual(o, &next[i]) {
			line("~", &next[i])
		}
		delete(was, k)
	}
	for i := range old {
		if was[old[i].Key()] != nil {
			line("-", &old[i])
		}
	}
	return t.Flush()
}
