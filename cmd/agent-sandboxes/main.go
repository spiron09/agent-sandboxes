// Command agent-sandboxes is an MCP server (stdio) that gives AI agents
// disposable, locked-down Docker sandboxes for running code.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spiron09/agent-sandboxes/internal/docker"
	"github.com/spiron09/agent-sandboxes/internal/mcpserver"
	"github.com/spiron09/agent-sandboxes/internal/sandbox"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "agent-sandboxes:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg := sandbox.DefaultConfig()
	socket := flag.String("docker-socket", docker.DefaultSocket(), "Docker daemon unix socket")
	flag.StringVar(&cfg.Image, "image", cfg.Image, "default sandbox image")
	flag.DurationVar(&cfg.DefaultTTL, "ttl", cfg.DefaultTTL, "default sandbox lifetime")
	flag.DurationVar(&cfg.MaxTTL, "max-ttl", cfg.MaxTTL, "longest lifetime an agent may request")
	flag.IntVar(&cfg.MaxSandboxes, "max-sandboxes", cfg.MaxSandboxes, "sandboxes allowed at once")
	flag.Float64Var(&cfg.Defaults.CPUs, "cpus", cfg.Defaults.CPUs, "default CPU cores per sandbox")
	flag.Int64Var(&cfg.Defaults.MemoryMB, "memory-mb", cfg.Defaults.MemoryMB, "default memory cap per sandbox, MiB")
	flag.Int64Var(&cfg.Defaults.Pids, "pids", cfg.Defaults.Pids, "process limit per sandbox")
	flag.Int64Var(&cfg.Defaults.DiskMB, "disk-mb", cfg.Defaults.DiskMB, "size of /workspace, MiB")
	flag.StringVar(&cfg.Defaults.Runtime, "runtime", "", `OCI runtime, e.g. "runsc" for gVisor (must be installed in the daemon)`)
	flag.BoolVar(&cfg.AllowNetwork, "allow-network", false, "let agents request a sandbox with outbound network")
	flag.IntVar(&cfg.PoolSize, "pool", 2, "warm sandboxes kept ready for the default image")
	verbose := flag.Bool("v", false, "debug logging to stderr")
	flag.Parse()

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	// stdout carries MCP messages, so logs go to stderr.
	cfg.Logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dc := docker.New(*socket)
	if err := dc.Ping(ctx); err != nil {
		return fmt.Errorf("docker not reachable at %s: %w", *socket, err)
	}
	m, err := sandbox.NewManager(cfg, dc)
	if err != nil {
		return err
	}
	if err := m.Start(ctx); err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		m.Close(ctx)
	}()

	err = mcpserver.New(m).Run(ctx, &mcp.StdioTransport{})
	if ctx.Err() != nil {
		return nil
	}
	return err
}
