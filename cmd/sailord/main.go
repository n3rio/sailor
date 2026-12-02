// Command sailord is the sailor daemon: it watches Go modules, keeps their
// code graph current, and serves queries over a unix socket.
//
// It runs until SIGINT or SIGTERM.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/n3rio/sailor/internal/buildinfo"
	"github.com/n3rio/sailor/internal/config"
	"github.com/n3rio/sailor/internal/daemon"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	env, err := config.FromOS()
	if err != nil {
		fmt.Fprintln(stderr, "sailord:", err)
		return 1
	}

	fs := flag.NewFlagSet("sailord", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", config.DefaultPath(env), "path to config file")
	version := fs.Bool("version", false, "print version and exit")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *version {
		fmt.Fprintln(stdout, "sailord", buildinfo.String())
		return 0
	}

	log := slog.New(slog.NewTextHandler(stderr, nil))
	cfg, err := config.Load(*cfgPath, env)
	if err != nil {
		log.Error("load config", "err", err)
		return 1
	}
	log.Info("config loaded",
		"version", buildinfo.String(),
		"config", *cfgPath,
		"roots", cfg.Roots,
		"db", cfg.DBPath,
		"socket", cfg.SocketPath,
	)
	if err := daemon.New(cfg, log).Run(ctx); err != nil {
		log.Error("sailord stopped", "err", err)
		return 1
	}
	return 0
}
