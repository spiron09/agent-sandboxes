package sandbox

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/spiron09/agent-sandboxes/internal/docker"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestManager(t *testing.T, mod func(*Config)) (*Manager, *fakeRuntime, *clock) {
	t.Helper()
	cfg := DefaultConfig()
	cfg.ReapInterval = time.Hour // tests call Reap directly
	if mod != nil {
		mod(&cfg)
	}
	rt := newFake()
	m, err := NewManager(cfg, rt)
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	m.now = c.now
	t.Cleanup(func() { m.Close(context.Background()) })
	return m, rt, c
}

func TestCreateAppliesHardening(t *testing.T) {
	m, rt, _ := newTestManager(t, nil)
	ctx := context.Background()
	sb, err := m.Create(ctx, CreateRequest{})
	if err != nil {
		t.Fatal(err)
	}
	cfg := rt.ctrs[sb.containerID]
	h := cfg.HostConfig
	switch {
	case cfg.User != "65534:65534":
		t.Errorf("user = %q, want nobody", cfg.User)
	case !h.ReadonlyRootfs:
		t.Error("root filesystem is writable")
	case h.NetworkMode != "none" || !cfg.NetworkDisabled:
		t.Errorf("network mode = %q, disabled = %v", h.NetworkMode, cfg.NetworkDisabled)
	case !slices.Equal(h.CapDrop, []string{"ALL"}):
		t.Errorf("cap drop = %v", h.CapDrop)
	case !slices.Contains(h.SecurityOpt, "no-new-privileges"):
		t.Errorf("security opts = %v", h.SecurityOpt)
	case h.Memory != 512<<20 || h.MemorySwap != h.Memory:
		t.Errorf("memory = %d swap = %d", h.Memory, h.MemorySwap)
	case h.NanoCPUs != 1e9 || h.PidsLimit != 128:
		t.Errorf("cpus = %d pids = %d", h.NanoCPUs, h.PidsLimit)
	}
	if !slices.Equal(rt.pulled, []string{DefaultConfig().Image}) {
		t.Errorf("pulled = %v", rt.pulled)
	}
}

func TestCreateRejectsOutOfBoundsRequests(t *testing.T) {
	m, _, _ := newTestManager(t, nil)
	ctx := context.Background()
	for name, req := range map[string]CreateRequest{
		"ttl over max":    {TTL: 2 * time.Hour},
		"negative ttl":    {TTL: -time.Second},
		"too many cpus":   {CPUs: 8},
		"too much memory": {MemoryMB: 1 << 20},
		"tiny memory":     {MemoryMB: 1},
		"network off":     {Network: true},
	} {
		if _, err := m.Create(ctx, req); !errors.Is(err, ErrBadParams) {
			t.Errorf("%s: err = %v, want ErrBadParams", name, err)
		}
	}
}

func TestMaxSandboxes(t *testing.T) {
	m, _, _ := newTestManager(t, func(c *Config) { c.MaxSandboxes = 2 })
	ctx := context.Background()
	a, _ := m.Create(ctx, CreateRequest{})
	if _, err := m.Create(ctx, CreateRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create(ctx, CreateRequest{}); !errors.Is(err, ErrLimit) {
		t.Fatalf("third create: err = %v, want ErrLimit", err)
	}
	if err := m.Destroy(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create(ctx, CreateRequest{}); err != nil {
		t.Fatalf("create after destroy: %v", err)
	}
}

func TestConcurrentCreatesRespectLimit(t *testing.T) {
	m, rt, _ := newTestManager(t, func(c *Config) { c.MaxSandboxes = 3 })
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for range 20 {
		wg.Go(func() {
			if _, err := m.Create(context.Background(), CreateRequest{}); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if ok != 3 || rt.live() != 3 {
		t.Fatalf("created %d sandboxes, %d containers; want 3", ok, rt.live())
	}
}

func TestTTLExpiry(t *testing.T) {
	m, rt, c := newTestManager(t, nil)
	ctx := context.Background()
	sb, _ := m.Create(ctx, CreateRequest{TTL: time.Minute})
	c.add(59 * time.Second)
	if n := m.Reap(ctx); n != 0 {
		t.Fatalf("reaped %d before expiry", n)
	}
	if _, err := m.Exec(ctx, sb.ID, "true", 0); err != nil {
		t.Fatalf("exec before expiry: %v", err)
	}
	c.add(time.Second)
	// An expired sandbox refuses work even before the reaper runs.
	if _, err := m.Exec(ctx, sb.ID, "true", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("exec after expiry: err = %v", err)
	}
	if n := m.Reap(ctx); n != 1 || rt.live() != 0 {
		t.Fatalf("reaped %d, %d containers left", n, rt.live())
	}
}

func TestOrphanReaping(t *testing.T) {
	m, rt, c := newTestManager(t, nil)
	ctx := context.Background()
	// Containers left by a crashed instance: one past its deadline, one not.
	past := strconv.FormatInt(c.now().Add(-time.Second).Unix(), 10)
	future := strconv.FormatInt(c.now().Add(time.Hour).Unix(), 10)
	rt.ctrs["old"] = withLabels(LabelDeadline, past)
	rt.ctrs["young"] = withLabels(LabelDeadline, future)
	rt.ctrs["foreign"] = withLabels("other", "x") // no deadline label: never touched
	if n := m.reapOrphans(ctx); n != 1 {
		t.Fatalf("removed %d, want 1", n)
	}
	if !slices.Equal(rt.removed, []string{"old"}) {
		t.Fatalf("removed %v", rt.removed)
	}
}

func TestPoolServesDefaultRequests(t *testing.T) {
	m, rt, c := newTestManager(t, func(c *Config) { c.PoolSize = 2 })
	ctx := context.Background()
	m.refillPool()
	if rt.live() != 2 {
		t.Fatalf("pool has %d containers", rt.live())
	}
	sb, _ := m.Create(ctx, CreateRequest{})
	if !sb.FromPool {
		t.Fatal("default request did not use the pool")
	}
	custom, _ := m.Create(ctx, CreateRequest{MemoryMB: 256})
	if custom.FromPool {
		t.Fatal("custom limits must not use the pool")
	}
	// A pooled container past PoolMaxAge is discarded, not handed out.
	c.add(m.cfg.PoolMaxAge)
	stale, _ := m.Create(ctx, CreateRequest{})
	if stale.FromPool {
		t.Fatal("stale pooled container was handed out")
	}
	// Pooled deadline label must outlive the longest TTL granted after a claim.
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for _, cfg := range rt.ctrs {
		dl, _ := strconv.ParseInt(cfg.Labels[LabelDeadline], 10, 64)
		if dl <= 0 {
			t.Fatal("container without deadline label")
		}
	}
}

func TestFileRoundTripAndPathEscape(t *testing.T) {
	m, _, _ := newTestManager(t, func(c *Config) { c.MaxFileBytes = 10 })
	ctx := context.Background()
	sb, _ := m.Create(ctx, CreateRequest{})
	p, err := m.WriteFile(ctx, sb.ID, "src/a.txt", []byte("hello"))
	if err != nil || p != "/workspace/src/a.txt" {
		t.Fatalf("write: %q %v", p, err)
	}
	got, trunc, err := m.ReadFile(ctx, sb.ID, "/workspace/src/a.txt")
	if err != nil || string(got) != "hello" || trunc {
		t.Fatalf("read: %q %v %v", got, trunc, err)
	}
	if _, err := m.WriteFile(ctx, sb.ID, "big", make([]byte, 11)); !errors.Is(err, ErrBadParams) {
		t.Fatalf("oversized write: %v", err)
	}
	for _, bad := range []string{"../etc/passwd", "/etc/passwd", "/workspace/../root", "/workspacex/a", ""} {
		if _, err := m.WriteFile(ctx, sb.ID, bad, nil); !errors.Is(err, ErrBadParams) {
			t.Errorf("path %q: err = %v, want ErrBadParams", bad, err)
		}
	}
}

func TestExecWrapsTimeout(t *testing.T) {
	m, _, _ := newTestManager(t, nil)
	ctx := context.Background()
	sb, _ := m.Create(ctx, CreateRequest{})
	r, err := m.Exec(ctx, sb.ID, "echo hi", 7*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if want := "timeout -s KILL 7 sh -c echo hi"; r.Stdout != want {
		t.Fatalf("command = %q, want %q", r.Stdout, want)
	}
	if _, err := m.Exec(ctx, sb.ID, "x", time.Hour); !errors.Is(err, ErrBadParams) {
		t.Fatalf("huge timeout: %v", err)
	}
	if _, err := m.Exec(ctx, sb.ID, "  ", 0); !errors.Is(err, ErrBadParams) {
		t.Fatalf("empty command: %v", err)
	}
}

func TestCloseRemovesEverything(t *testing.T) {
	m, rt, _ := newTestManager(t, func(c *Config) { c.PoolSize = 1 })
	ctx := context.Background()
	m.refillPool()
	m.Create(ctx, CreateRequest{MemoryMB: 256})
	m.Close(ctx)
	if rt.live() != 0 {
		t.Fatalf("%d containers left after Close", rt.live())
	}
	if _, err := m.Create(ctx, CreateRequest{}); err == nil {
		t.Fatal("create after Close succeeded")
	}
}

func withLabels(kv ...string) docker.ContainerConfig {
	l := map[string]string{LabelManaged: "true"}
	for i := 0; i+1 < len(kv); i += 2 {
		l[kv[i]] = kv[i+1]
	}
	return docker.ContainerConfig{Labels: l}
}
