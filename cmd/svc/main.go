// Command svc is the service discovery agent and server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"svc/internal/agent"
	"svc/internal/config"
	"svc/internal/server"
	"svc/internal/tlsid"
)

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
	default:
		usage()
	}
	if err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: svc agent|server -config FILE")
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
	var client *http.Client
	if cfg.TLS != nil {
		rl, err := tlsid.NewReloader(*cfg.TLS, slog.Default())
		if err != nil {
			return err
		}
		go rl.Watch(ctx, tlsPoll, reloadSignal())
		client = &http.Client{
			Timeout:   10 * time.Second,
			Transport: &http.Transport{TLSClientConfig: rl.ClientConfig(), ForceAttemptHTTP2: true, MaxIdleConnsPerHost: 2},
		}
	}
	return agent.New(cfg, client, slog.Default()).Run(ctx)
}

func runServer(ctx context.Context, args []string) error {
	cfg, err := config.LoadServer(configFlag("server", args))
	if err != nil {
		return err
	}
	s := server.New(cfg, slog.Default())
	go s.Run(ctx)

	srv := &http.Server{Addr: cfg.Listen, Handler: s.Handler()}
	servers := []*http.Server{srv}
	errc := make(chan error, 2)
	if cfg.TLS != nil {
		rl, err := tlsid.NewReloader(*cfg.TLS, slog.Default())
		if err != nil {
			return err
		}
		go rl.Watch(ctx, tlsPoll, reloadSignal())
		srv.TLSConfig = rl.ServerConfig()
		go func() { errc <- srv.ListenAndServeTLS("", "") }()
		slog.Info("server listening with mTLS", "addr", cfg.Listen, "dc", cfg.DC)
	} else {
		slog.Warn("tls is not configured: registration is unauthenticated", "addr", cfg.Listen)
		go func() { errc <- srv.ListenAndServe() }()
	}
	if cfg.PublicListen != "" {
		pub := &http.Server{Addr: cfg.PublicListen, Handler: s.PublicHandler()}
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
	c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, sv := range servers {
		sv.Shutdown(c)
	}
	return nil
}
