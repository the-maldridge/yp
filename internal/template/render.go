// Package template writes config files from Jinja2 templates that list services.
//
// It runs inside the agent, whose heartbeats keep the host in the catalog, so a
// mistake in a template must not be able to stop the process. Go cannot recover
// from a stack overflow or running out of memory, and gonja cannot be
// interrupted. Anything that could recurse or run on without limit is therefore
// refused or counted; see guard.
package template

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/nikolalohinski/gonja/v2"
	"github.com/nikolalohinski/gonja/v2/builtins"
	controlStructures "github.com/nikolalohinski/gonja/v2/builtins/control_structures"
	"github.com/nikolalohinski/gonja/v2/config"
	"github.com/nikolalohinski/gonja/v2/exec"
	"github.com/nikolalohinski/gonja/v2/loaders"
	"github.com/nikolalohinski/gonja/v2/nodes"
	"github.com/nikolalohinski/gonja/v2/parser"
	"github.com/nikolalohinski/gonja/v2/tokens"

	"github.com/the-maldridge/yp/internal/client"
	"github.com/the-maldridge/yp/internal/model"
)

const (
	maxSource = 1 << 20
	maxOutput = 16 << 20
	maxDepth  = 100     // macros and blocks within each other
	maxRange  = 100_000 // numbers from range()
)

// maxTime is how long a template may take.
var maxTime = 10 * time.Second

func init() { gonja.SetLoggerOutput(io.Discard) } // errors are returned as well

// Node is the host a template is rendered for.
type Node struct{ Name, DC, Address string }

// Lookup returns the instances that match a query.
type Lookup func(client.Query) ([]model.Instance, error)

// Render renders the template source. An error from lookup ends it and is
// returned, wrapped.
func Render(source string, node Node, lookup Lookup) (out string, err error) {
	defer func() {
		if r := recover(); r != nil {
			out, err = "", fmt.Errorf("the template engine failed: %v", r)
		}
	}()
	if len(source) > maxSource {
		return "", fmt.Errorf("the template is over %d bytes", maxSource)
	}
	c := config.New()
	// As Ansible. LeftStripBlocks also takes spaces from within lines, where
	// Jinja2's does not.
	c.TrimBlocks, c.KeepTrailingNewline, c.StrictUndefined = true, true, true
	if err := refuseFormatting(source, c); err != nil {
		return "", err
	}
	g := &guard{deadline: time.Now().Add(maxTime)}
	const name = "/template"
	// The loader knows only this template, so no other can be read.
	loader, err := loaders.NewMemoryLoader(map[string]string{name: source})
	if err != nil {
		return "", err
	}
	t, err := exec.NewTemplate(name, c, loader, &exec.Environment{
		Context:           exec.EmptyContext().Update(builtins.GlobalFunctions).Update(builtins.GlobalVariables),
		Filters:           builtins.Filters,
		Tests:             builtins.Tests,
		ControlStructures: g.controlStructures(),
		Methods:           methods,
	})
	if err != nil {
		// gonja repeats the whole source before the reason.
		return "", errors.New(strings.Replace(err.Error(), "failed to parse template '"+source+"': ", "", 1))
	}
	var lookupErr error
	w := &limited{guard: g}
	err = t.Execute(w, exec.NewContext(map[string]any{
		"node":  map[string]any{"name": node.Name, "dc": node.DC, "address": node.Address},
		"env":   environ(),
		"fail":  func(message string) (any, error) { return nil, errors.New(message) },
		"range": func(args *exec.VarArgs) (any, error) { return numbers(args) },
		"service": func(args *exec.VarArgs) (any, error) {
			if err := g.check(); err != nil {
				return nil, err
			}
			q, err := queryOf(args)
			if err != nil {
				return nil, err
			}
			in, err := lookup(q)
			if err != nil {
				lookupErr = err
				return nil, err
			}
			return values(in), nil
		},
	}))
	switch {
	case lookupErr != nil:
		return "", lookupErr
	case g.err != nil:
		return "", g.err // whatever gonja made of it
	case err != nil:
		return "", errors.New(strings.TrimPrefix(err.Error(), "unable to execute template: "))
	}
	return w.b.String(), nil
}

// queryOf reads the arguments of service().
func queryOf(args *exec.VarArgs) (client.Query, error) {
	q := client.Query{Health: "passing"}
	if len(args.Args) > 1 {
		return q, errors.New("service() takes one name, and the rest as tag=, dc=, node= or health=")
	}
	set := func(to *string, name string, v *exec.Value) error {
		if !v.IsString() {
			return fmt.Errorf("service(): %s must be text", name)
		}
		*to = v.String()
		return nil
	}
	for _, v := range args.Args {
		if err := set(&q.Service, "the name", v); err != nil {
			return q, err
		}
	}
	for k, v := range args.KwArgs {
		to := map[string]*string{"name": &q.Service, "tag": &q.Tag, "dc": &q.DC, "node": &q.Node, "health": &q.Health}[k]
		if to == nil {
			return q, fmt.Errorf("service() does not take %s=", k)
		}
		if err := set(to, k, v); err != nil {
			return q, err
		}
	}
	if q.Service == "" {
		return q, errors.New("service() needs the name of a service")
	}
	if q.Health != "any" {
		if _, err := model.ParseHealth(q.Health); err != nil {
			return q, fmt.Errorf("service(): %w", err)
		}
	}
	return q, nil
}

// values gives instances the form of the JSON API, but with the fields that it
// leaves out when empty, since using an undefined value is an error.
func values(in []model.Instance) []any {
	out := make([]any, len(in))
	for i := range in {
		s := &in[i].Service
		tags := make([]any, len(s.Tags))
		for j, t := range s.Tags {
			tags[j] = t
		}
		labels := make(map[string]any, len(s.Labels))
		for k, v := range s.Labels {
			labels[k] = v
		}
		out[i] = map[string]any{
			"node": in[i].Node, "dc": in[i].DC, "address": in[i].Address,
			"service": map[string]any{
				"name": s.Name, "id": s.ID, "address": s.Address, "port": s.Port, "tags": tags, "labels": labels,
				"health": s.Health.String(), "health_output": s.HealthOutput,
			},
		}
	}
	return out
}

func environ() map[string]any {
	m := map[string]any{}
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

// numbers is range() with a limit. gonja's own also leaves a goroutine behind
// whenever a loop ends early.
func numbers(args *exec.VarArgs) ([]any, error) {
	start, stop, step := 0, 0, 1
	to := [][]*int{{&stop}, {&start, &stop}, {&start, &stop, &step}}
	if n := len(args.Args); n < 1 || n > 3 || len(args.KwArgs) > 0 {
		return nil, errors.New("range() takes one to three numbers")
	}
	for i, p := range to[len(args.Args)-1] {
		if !args.Args[i].IsInteger() {
			return nil, errors.New("range() takes whole numbers")
		}
		*p = args.Args[i].Integer()
	}
	if step == 0 {
		return nil, errors.New("range() step must not be 0")
	}
	out := []any{}
	for i := start; (step > 0 && i < stop) || (step < 0 && i > stop); i += step {
		if len(out) == maxRange {
			return nil, fmt.Errorf("range() is over %d numbers", maxRange)
		}
		out = append(out, i)
	}
	return out, nil
}

// refuseFormatting refuses "..." % x, for which gonja quietly gives 0.
func refuseFormatting(source string, c *config.Config) error {
	s := tokens.LexAll(source, c)
	for prev := s.Current(); prev != nil && !s.End(); {
		next := s.Next()
		if next == nil {
			return nil
		}
		if prev.Type == tokens.String && next.Type == tokens.Modulo {
			return fmt.Errorf("line %d: formatting with %% is not supported; use the format filter", next.Line)
		}
		prev = next
	}
	return nil
}

// guard stops a render that nests too deeply or takes too long. gonja passes
// through it at every tag, macro call and write.
type guard struct {
	deadline time.Time
	depth    int
	err      error
}

func (g *guard) check() error {
	if g.err == nil && time.Now().After(g.deadline) {
		g.err = fmt.Errorf("the template took over %v", maxTime)
	}
	return g.err
}

func (g *guard) enter() error {
	if g.depth >= maxDepth && g.err == nil {
		g.err = fmt.Errorf("the template nests over %d deep; does a macro call itself?", maxDepth)
	}
	if err := g.check(); err != nil {
		return err
	}
	g.depth++
	return nil
}

// limited collects output up to maxOutput.
type limited struct {
	guard *guard
	b     strings.Builder
}

func (l *limited) Write(p []byte) (int, error) {
	if l.b.Len()+len(p) > maxOutput && l.guard.err == nil {
		l.guard.err = fmt.Errorf("the output is over %d bytes", maxOutput)
	}
	if err := l.guard.check(); err != nil {
		return 0, err
	}
	return l.b.Write(p)
}

// refused are the tags that read other templates, or are of use only with them.
// Each could come back to itself without end.
var refused = []string{"include", "import", "from", "extends", "block"}

var allowed = []string{"autoescape", "break", "continue", "do", "filter", "for", "if", "macro", "raw", "set", "trans", "with"}

func (g *guard) controlStructures() *exec.ControlStructureSet {
	m := map[string]parser.ControlStructureParser{}
	for _, name := range refused {
		m[name] = func(*parser.Parser, *parser.Parser) (nodes.ControlStructure, error) {
			return nil, fmt.Errorf("{%% %s %%} is not allowed: a template must be a single file", name)
		}
	}
	m["call"] = func(*parser.Parser, *parser.Parser) (nodes.ControlStructure, error) {
		return nil, errors.New("{% call %} is not supported: gonja loses caller() inside loops")
	}
	for _, name := range allowed {
		parse, ok := builtins.ControlStructures.Get(name)
		if !ok {
			continue
		}
		m[name] = func(p, args *parser.Parser) (nodes.ControlStructure, error) {
			cs, err := parse(p, args)
			if err != nil {
				return nil, err
			}
			if f, ok := cs.(*controlStructures.ForControlStructure); ok && f.Recursive {
				return nil, errors.New("recursive loops are not allowed")
			}
			run, ok := cs.(exec.ControlStructure)
			if !ok {
				return cs, nil
			}
			return &guarded{run, g}, nil
		}
	}
	return exec.NewControlStructureSet(m)
}

// guarded is a tag that passes through the guard.
type guarded struct {
	exec.ControlStructure
	guard *guard
}

func (c *guarded) Execute(r *exec.Renderer, tag *nodes.ControlStructureBlock) error {
	if err := c.guard.enter(); err != nil {
		return err
	}
	defer func() { c.guard.depth-- }()
	if err := c.ControlStructure.Execute(r, tag); err != nil {
		return err
	}
	m, ok := c.ControlStructure.(*controlStructures.MacroControlStructure)
	if !ok {
		return nil
	}
	// A macro is called long after its tag has run, so guard the calls too.
	v, _ := r.Environment.Context.Get(m.Name)
	call, ok := v.(exec.Macro)
	if !ok {
		return fmt.Errorf("macro %s cannot be guarded", m.Name)
	}
	r.Environment.Context.Set(m.Name, exec.Macro(func(args *exec.VarArgs) *exec.Value {
		if err := c.guard.enter(); err != nil {
			return exec.AsValue(err)
		}
		defer func() { c.guard.depth-- }()
		return call(args)
	}))
	return nil
}

// methods are gonja's, with a replace() for text that, as in Python, does not
// insist on a count.
var methods = func() exec.Methods {
	names := []string{"upper", "capitalize", "startswith", "lower", "casefold", "center", "count", "encode", "endswith",
		"expandtabs", "find", "format", "index", "isalnum", "isalpha", "isascii", "isdecimal", "isdigit", "isidentifier",
		"islower", "isnumeric", "isprintable", "isspace", "istitle", "isupper", "join", "ljust", "lstrip", "partition",
		"removeprefix", "removesuffix", "rfind", "rindex", "rjust", "rpartition", "rsplit", "rstrip", "split", "splitlines",
		"strip", "swapcase", "title", "zfill"}
	m := map[string]exec.Method[string]{}
	for _, n := range names {
		if f, ok := builtins.Methods.Str.Get(n); ok {
			m[n] = f
		}
	}
	m["replace"] = func(self string, _ *exec.Value, args *exec.VarArgs) (any, error) {
		var old, new string
		count := -1
		if err := args.Take(
			exec.PositionalArgument("old", nil, exec.StringArgument(&old)),
			exec.PositionalArgument("new", nil, exec.StringArgument(&new)),
			exec.PositionalArgument("count", exec.AsValue(-1), exec.IntArgument(&count)),
		); err != nil {
			return nil, exec.ErrInvalidCall(err)
		}
		return strings.Replace(self, old, new, count), nil
	}
	out := builtins.Methods
	out.Str = exec.NewMethodSet(m)
	return out
}()
