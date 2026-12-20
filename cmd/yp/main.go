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
	case "leave":
		if err := runLeave(os.Args[2:]); err != nil {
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
       yp leave -config FILE
       yp query [flags] [SERVICE]
       yp watch [flags] SERVICE
       yp render [flags] TEMPLATE
       yp version
Run yp query -h or yp render -h for the flags.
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
		slog.Warn("yp leave will not work", "err", err)
	} else {
		defer l.Close()
		go control.Serve(l, map[string]func(context.Context) error{"leave": a.Leave})
	}
	return a.Run(ctx)
}

// runLeave has the agent on this host take it out of the catalog.
func runLeave(args []string) error {
	cfg, err := config.LoadAgent(configFlag("leave", args))
	if err != nil {
		return err
	}
	if err := control.Send(cfg.DC, cfg.Node, "leave"); err != nil {
		return err
	}
	fmt.Printf("%s has left %s until its agent is started again\n", cfg.Node, cfg.DC)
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
