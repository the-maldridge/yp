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
	"svc/internal/api"
	"svc/internal/catalog"
	"svc/internal/config"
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

func runAgent(ctx context.Context, args []string) error {
	cfg, err := config.LoadAgent(configFlag("agent", args))
	if err != nil {
		return err
	}
	return agent.New(cfg, nil, slog.Default()).Run(ctx)
}

func runServer(ctx context.Context, args []string) error {
	cfg, err := config.LoadServer(configFlag("server", args))
	if err != nil {
		return err
	}
	cat := catalog.New()
	srv := &http.Server{Addr: cfg.Listen, Handler: (&api.API{Catalog: cat}).Handler()}
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(c)
	}()
	slog.Info("server listening", "addr", cfg.Listen, "dc", cfg.DC)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
