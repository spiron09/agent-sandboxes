// Command sandbox-bench measures time from "create sandbox" to the first
// command's output, with and without the warm pool, and exec round trips.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/spiron09/agent-sandboxes/internal/docker"
	"github.com/spiron09/agent-sandboxes/internal/sandbox"
)

func main() {
	n := flag.Int("n", 30, "iterations per scenario")
	flag.Parse()
	ctx := context.Background()
	dc := docker.New(docker.DefaultSocket())
	if err := dc.Ping(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "docker:", err)
		os.Exit(1)
	}

	cold := startToFirstExec(ctx, dc, 0, *n)
	warm := startToFirstExec(ctx, dc, 2, *n)
	execs := execRoundTrip(ctx, dc, *n)

	fmt.Printf("%-34s %8s %8s %8s\n", "scenario (n="+fmt.Sprint(*n)+")", "p50", "p95", "max")
	report("create + first exec, cold", cold)
	report("create + first exec, warm pool", warm)
	report("exec round trip (echo)", execs)
}

func manager(dc *docker.Client, pool int) *sandbox.Manager {
	cfg := sandbox.DefaultConfig()
	cfg.PoolSize = pool
	cfg.ReapInterval = time.Hour
	m, err := sandbox.NewManager(cfg, dc)
	if err != nil {
		panic(err)
	}
	if err := m.Start(context.Background()); err != nil {
		panic(err)
	}
	return m
}

func startToFirstExec(ctx context.Context, dc *docker.Client, pool, n int) []time.Duration {
	m := manager(dc, pool)
	defer m.Close(ctx)
	var out []time.Duration
	for range n {
		// Let the pool refill so each warm run measures a hit, not a miss.
		for pool > 0 && m.PoolReady() < pool {
			time.Sleep(50 * time.Millisecond)
		}
		t0 := time.Now()
		sb, err := m.Create(ctx, sandbox.CreateRequest{})
		if err != nil {
			panic(err)
		}
		r, err := m.Exec(ctx, sb.ID, "echo ok", 0)
		if err != nil || r.Stdout != "ok\n" {
			panic(fmt.Sprint(r, err))
		}
		out = append(out, time.Since(t0))
		if pool > 0 && !sb.FromPool {
			panic("warm run missed the pool")
		}
		m.Destroy(ctx, sb.ID)
	}
	return out
}

func execRoundTrip(ctx context.Context, dc *docker.Client, n int) []time.Duration {
	m := manager(dc, 0)
	defer m.Close(ctx)
	sb, err := m.Create(ctx, sandbox.CreateRequest{})
	if err != nil {
		panic(err)
	}
	var out []time.Duration
	for range n {
		t0 := time.Now()
		if _, err := m.Exec(ctx, sb.ID, "echo ok", 0); err != nil {
			panic(err)
		}
		out = append(out, time.Since(t0))
	}
	return out
}

func report(name string, d []time.Duration) {
	slices.Sort(d)
	pct := func(p float64) time.Duration { return d[min(len(d)-1, int(p*float64(len(d))))] }
	ms := func(x time.Duration) string { return fmt.Sprintf("%.0fms", float64(x.Microseconds())/1000) }
	fmt.Printf("%-34s %8s %8s %8s\n", name, ms(pct(0.50)), ms(pct(0.95)), ms(d[len(d)-1]))
}
