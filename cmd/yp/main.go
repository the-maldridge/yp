// Command yp is the service discovery agent and server, and queries them.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/the-maldridge/yp/internal/agent"
	"github.com/the-maldridge/yp/internal/client"
	"github.com/the-maldridge/yp/internal/config"
	"github.com/the-maldridge/yp/internal/control"
	"github.com/the-maldridge/yp/internal/server"
	"github.com/the-maldridge/yp/internal/tlsid"
)

// version is set by the release build.
var version string

func versionText() string {
	v := version
	if v == "" {
		v = "unknown"
		if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
			v = bi.Main.Version
		}
	}
	return fmt.Sprintf("yp %s (%s, %s/%s)", v, runtime.Version(), runtime.GOOS, runtime.GOARCH)
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "agent":
		err = runAgent(ctx, os.Args[2:])
	case "server":
		err = runServer(ctx, os.Args[2:])
	case "query", "watch", "render":
		// For people and pipelines, so no log format and no timestamps.
		if err := runQuery(ctx, os.Args[1], os.Args[2:], os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "yp:", err)
			os.Exit(1)
		}
	case "leave", "drain":
		run := map[string]func([]string) error{"leave": runLeave, "drain": runDrain}[os.Args[1]]
		if err := run(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "yp:", err)
			os.Exit(1)
		}
	case "version":
		fmt.Println(versionText())
	default:
		usage()
	}
	if err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `usage: yp agent|server -config FILE
       yp leave [-node NAME] [-dc NAME]
       yp drain [-node NAME] [-dc NAME] [-reason TEXT] [-undo] [SERVICE...]
       yp query [flags] [SERVICE]
       yp watch [flags] SERVICE
       yp render [flags] TEMPLATE
       yp version
Run yp query -h, yp render -h, yp leave -h or yp drain -h for the flags.
`)
	os.Exit(2)
}

func configFlag(name string, args []string) string {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	path := fs.String("config", "", "path to the YAML config file")
	fs.Parse(args)
	if *path == "" {
		usage()
	}
	return *path
}

// reloadSignal returns a channel that receives on SIGHUP.
func reloadSignal() <-chan struct{} {
	out := make(chan struct{}, 1)
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP)
	go func() {
		for range ch {
			select {
			case out <- struct{}{}:
			default:
			}
		}
	}()
	return out
}

const tlsPoll = 30 * time.Second

func runAgent(ctx context.Context, args []string) error {
	cfg, err := config.LoadAgent(configFlag("agent", args))
	if err != nil {
		return err
	}
	var httpc *http.Client
	var expiry func() time.Time
	if cfg.TLS != nil {
		rl, err := tlsid.NewReloader(*cfg.TLS, slog.Default())
		if err != nil {
			return err
		}
		go rl.Watch(ctx, tlsPoll, reloadSignal())
		expiry = rl.Expiry
		httpc = &http.Client{
			Timeout:   10 * time.Second,
			Transport: client.NewTransport(rl.ClientConfig()),
		}
	}
	a := agent.New(cfg, httpc, slog.Default())
	if cfg.MetricsListen != "" {
		ln, err := net.Listen("tcp", cfg.MetricsListen)
		if err != nil {
			return err
		}
		srv := server.DefaultLimits.HTTPServer("", a.MetricsHandler(expiry))
		go srv.Serve(ln)
		defer srv.Close()
		slog.Info("serving metrics", "addr", ln.Addr().String())
	}
	// The agent is of use without this, so carry on if it fails.
	if l, err := control.Listen(cfg.DC, cfg.Node); err != nil {
		slog.Warn("yp leave and yp drain will not work", "err", err)
	} else {
		defer l.Close()
		go control.Serve(l, map[string]control.Command{
			"leave":   func(ctx context.Context, _ []string) error { return a.Leave(ctx) },
			"drain":   a.Drain,
			"undrain": a.Undrain,
		})
	}
	return a.Run(ctx)
}

// agentFlags adds the flags that pick the agent to talk to, and returns a
// function that finds it once they are parsed.
func agentFlags(fs *flag.FlagSet) func() (control.Agent, error) {
	node := fs.String("node", "", "the node of the agent, if several run here")
	dc := fs.String("dc", "", "the dc of the agent, if several run here with one node name")
	path := fs.String("config", "", "take the node and dc from this agent config file")
	return func() (control.Agent, error) {
		if *path == "" {
			running, err := control.Running()
			if err != nil {
				return control.Agent{}, err
			}
			return control.Choose(running, *dc, *node)
		}
		if *node != "" || *dc != "" {
			return control.Agent{}, errors.New("-config gives the node and dc, so -node and -dc do not go with it")
		}
		cfg, err := config.LoadAgent(*path)
		if err != nil {
			return control.Agent{}, err
		}
		return control.Agent{DC: cfg.DC, Node: cfg.Node}, nil
	}
}

const agentHelp = `
With one agent running on the host it needs no flags. With several, -node and -dc
pick one, or -config takes them from its config file.
`

const leaveHelp = `usage: yp leave [-node NAME] [-dc NAME]

leave takes this host out of the catalog now, until its agent is started again.
Only root and the agent's own user may use it.
` + agentHelp + `
flags:
`

// runLeave has the agent on this host take it out of the catalog.
func runLeave(args []string) error {
	fs := flag.NewFlagSet("leave", flag.ExitOnError)
	find := agentFlags(fs)
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), leaveHelp)
		fs.PrintDefaults()
	}
	fs.Parse(args)
	if fs.NArg() > 0 {
		fs.Usage()
		os.Exit(2)
	}
	a, err := find()
	if err != nil {
		return err
	}
	if err := control.Send(a.DC, a.Node, "leave"); err != nil {
		return err
	}
	fmt.Printf("%s has left %s until its agent is started again\n", a.Node, a.DC)
	return nil
}

const drainHelp = `usage: yp drain [-node NAME] [-dc NAME] [-reason TEXT] [-undo] [SERVICE...]

drain takes this host's services out of use while it stays up: they stay in the
catalog with the health "drained", which only readers that accept any health see.
With no SERVICE it drains them all; else those with these names or IDs. Their
checks go on running.

A drain lasts until it is undone, also across restarts of the agent, which keeps it
in its state_dir. -undo with no SERVICE undoes every drain of the host.

It returns once every server has the change. Only root and the agent's own user may
use it.
` + agentHelp + `
flags:
`

// runDrain has the agent on this host take services out of use, or put them
// back.
func runDrain(args []string) error {
	fs := flag.NewFlagSet("drain", flag.ExitOnError)
	find := agentFlags(fs)
	reason := fs.String("reason", "", "why, shown with the health")
	undo := fs.Bool("undo", false, "put them back in use")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), drainHelp)
		fs.PrintDefaults()
	}
	fs.Parse(args)
	if *undo && *reason != "" {
		return errors.New("-reason goes with a drain, not with -undo")
	}
	a, err := find()
	if err != nil {
		return err
	}
	names := fs.Args()
	what := a.Node + " is"
	if len(names) > 0 {
		what = strings.Join(names, ", ") + " on " + a.Node
		if len(names) == 1 {
			what += " is"
		} else {
			what += " are"
		}
	}
	if *undo {
		err = control.Send(a.DC, a.Node, append([]string{"undrain"}, names...)...)
	} else {
		err = control.Send(a.DC, a.Node, append([]string{"drain", *reason}, names...)...)
	}
	if err != nil {
		return err
	}
	if *undo {
		fmt.Printf("%s back in use\n", what)
	} else {
		fmt.Printf("%s drained\n", what)
	}
	return nil
}

func runServer(ctx context.Context, args []string) error {
	cfg, err := config.LoadServer(configFlag("server", args))
	if err != nil {
		return err
	}
	s := server.New(cfg, slog.Default())
	srv := server.DefaultLimits.HTTPServer(cfg.Listen, s.Handler())
	servers := []*http.Server{srv}
	var peerTLS *tls.Config
	if cfg.TLS != nil {
		rl, err := tlsid.NewReloader(*cfg.TLS, slog.Default())
		if err != nil {
			return err
		}
		go rl.Watch(ctx, tlsPoll, reloadSignal())
		srv.TLSConfig = rl.ServerConfig()
		peerTLS = rl.ClientConfig()
		s.Expiry = rl.Expiry
	}
	if err := s.FollowPeers(peerTLS); err != nil {
		return err
	}
	running := make(chan struct{})
	go func() { s.Run(ctx); close(running) }()

	errc := make(chan error, 2)
	if cfg.TLS != nil {
		go func() { errc <- srv.ListenAndServeTLS("", "") }()
		slog.Info("server listening with mTLS", "addr", cfg.Listen, "dc", cfg.DC)
	} else {
		slog.Warn("tls is not configured: registration is unauthenticated", "addr", cfg.Listen)
		go func() { errc <- srv.ListenAndServe() }()
	}
	if cfg.PublicListen != "" {
		pub := server.DefaultLimits.HTTPServer(cfg.PublicListen, s.PublicHandler())
		servers = append(servers, pub)
		go func() { errc <- pub.ListenAndServe() }()
		slog.Info("public read-only listener", "addr", cfg.PublicListen)
	}

	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}
	s.Stop()
	c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, sv := range servers {
		sv.Shutdown(c)
	}
	<-running // the copies of peers are saved
	return nil
}
