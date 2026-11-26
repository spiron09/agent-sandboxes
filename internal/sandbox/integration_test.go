//go:build integration

// These tests run real containers. Run with: go test -tags integration ./...
// Each one tries to break out of a limit and checks that the limit held.
package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spiron09/agent-sandboxes/internal/docker"
)

func realManager(t *testing.T, mod func(*Config)) (*Manager, *docker.Client) {
	t.Helper()
	dc := docker.New(docker.DefaultSocket())
	ctx := context.Background()
	if err := dc.Ping(ctx); err != nil {
		t.Skipf("docker not available: %v", err)
	}
	cfg := DefaultConfig()
	cfg.ReapInterval = time.Hour
	if mod != nil {
		mod(&cfg)
	}
	m, err := NewManager(cfg, dc)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ensureImage(ctx, cfg.Image); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close(context.Background()) })
	return m, dc
}

func mustCreate(t *testing.T, m *Manager, req CreateRequest) *Sandbox {
	t.Helper()
	sb, err := m.Create(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return sb
}

func run(t *testing.T, m *Manager, id, cmd string, timeout time.Duration) ExecResult {
	t.Helper()
	r, err := m.Exec(context.Background(), id, cmd, timeout)
	if err != nil {
		t.Fatalf("exec %q: %v", cmd, err)
	}
	return r
}

func TestIntegrationRunsCode(t *testing.T) {
	m, _ := realManager(t, nil)
	sb := mustCreate(t, m, CreateRequest{})
	r := run(t, m, sb.ID, `python3 -c 'print(sum(range(10)))'; echo oops >&2; exit 3`, 0)
	if r.Stdout != "45\n" || r.Stderr != "oops\n" || r.ExitCode != 3 {
		t.Fatalf("got %+v", r)
	}
}

func TestIntegrationRunsAsNobody(t *testing.T) {
	m, _ := realManager(t, nil)
	sb := mustCreate(t, m, CreateRequest{})
	r := run(t, m, sb.ID, "id -u; grep CapEff /proc/self/status", 0)
	if !strings.HasPrefix(r.Stdout, "65534\n") || !strings.Contains(r.Stdout, "0000000000000000") {
		t.Fatalf("want uid 65534 and no capabilities, got %q", r.Stdout)
	}
}

func TestIntegrationNoNetwork(t *testing.T) {
	m, _ := realManager(t, nil)
	sb := mustCreate(t, m, CreateRequest{})
	r := run(t, m, sb.ID, `python3 -c "
import socket
try:
    socket.create_connection(('1.1.1.1', 53), timeout=3)
    print('CONNECTED')
except OSError as e:
    print('blocked', e)
"; ls /sys/class/net`, 0)
	if strings.Contains(r.Stdout, "CONNECTED") || strings.Contains(r.Stdout, "eth0") {
		t.Fatalf("sandbox reached the network: %q", r.Stdout)
	}
}

func TestIntegrationReadOnlyRoot(t *testing.T) {
	m, _ := realManager(t, nil)
	sb := mustCreate(t, m, CreateRequest{})
	r := run(t, m, sb.ID, "touch /usr/bin/evil 2>&1; touch /etc/evil 2>&1; touch /workspace/ok && echo workspace-ok", 0)
	if !strings.Contains(r.Stdout, "Read-only file system") || !strings.Contains(r.Stdout, "workspace-ok") {
		t.Fatalf("got %q", r.Stdout)
	}
}

func TestIntegrationMemoryCap(t *testing.T) {
	m, _ := realManager(t, nil)
	sb := mustCreate(t, m, CreateRequest{MemoryMB: 64})
	// Try to hold 512 MiB under a 64 MiB cap. The kernel OOM-kills it.
	r := run(t, m, sb.ID, `python3 -c "b = bytearray(512*1024*1024); print('ALLOCATED')"`, 30*time.Second)
	if strings.Contains(r.Stdout, "ALLOCATED") || r.ExitCode == 0 {
		t.Fatalf("allocation past the cap succeeded: %+v", r)
	}
	// The sandbox survives and keeps working.
	if r := run(t, m, sb.ID, "echo alive", 0); r.Stdout != "alive\n" {
		t.Fatalf("sandbox dead after OOM: %+v", r)
	}
}

func TestIntegrationPidsCap(t *testing.T) {
	m, _ := realManager(t, nil)
	sb := mustCreate(t, m, CreateRequest{})
	// Fork bomb, bounded to 500 tries, against a 128-process limit.
	r := run(t, m, sb.ID, `python3 -c "
import os, time
pids = []
for _ in range(500):
    try:
        pid = os.fork()
    except OSError:
        break
    if pid == 0:
        time.sleep(30)
        os._exit(0)
    pids.append(pid)
print(len(pids))
for p in pids:
    os.kill(p, 9)
"`, 30*time.Second)
	n, err := strconv.Atoi(strings.TrimSpace(r.Stdout))
	if err != nil || n >= 128 || n < 50 {
		t.Fatalf("forked %q processes, want fewer than the 128 cap: %+v", r.Stdout, r)
	}
	t.Logf("fork bomb stopped after %d processes", n)
}

func TestIntegrationTimeoutKills(t *testing.T) {
	m, _ := realManager(t, nil)
	sb := mustCreate(t, m, CreateRequest{})
	start := time.Now()
	r := run(t, m, sb.ID, "echo started; sleep 60", 2*time.Second)
	if !r.TimedOut || r.Stdout != "started\n" || time.Since(start) > 10*time.Second {
		t.Fatalf("got %+v after %s", r, time.Since(start))
	}
	if r := run(t, m, sb.ID, "ps -o args | grep '[s]leep 60' || echo none", 0); r.Stdout != "none\n" {
		t.Fatalf("killed command left processes: %q", r.Stdout)
	}
}

func TestIntegrationOutputCap(t *testing.T) {
	m, _ := realManager(t, func(c *Config) { c.MaxOutput = 1000 })
	sb := mustCreate(t, m, CreateRequest{})
	r := run(t, m, sb.ID, "head -c 5000000 /dev/zero | tr '\\0' a", 0)
	if len(r.Stdout) != 1000 || r.StdoutTruncated != 5000000-1000 {
		t.Fatalf("kept %d, dropped %d", len(r.Stdout), r.StdoutTruncated)
	}
}

func TestIntegrationFiles(t *testing.T) {
	m, _ := realManager(t, nil)
	sb := mustCreate(t, m, CreateRequest{})
	ctx := context.Background()
	bin := make([]byte, 300_000)
	rand.Read(bin)
	if _, err := m.WriteFile(ctx, sb.ID, "data/blob.bin", bin); err != nil {
		t.Fatal(err)
	}
	got, trunc, err := m.ReadFile(ctx, sb.ID, "data/blob.bin")
	if err != nil || trunc || !bytes.Equal(got, bin) {
		t.Fatalf("binary round trip failed: len %d trunc %v err %v", len(got), trunc, err)
	}
	m.WriteFile(ctx, sb.ID, "main.py", []byte("print(open('data/blob.bin','rb').read()[:0] == b'')\n"))
	if r := run(t, m, sb.ID, "python3 main.py", 0); r.Stdout != "True\n" {
		t.Fatalf("got %+v", r)
	}
	// A symlink inside /workspace pointing out of it must not let a write land on the root fs.
	run(t, m, sb.ID, "ln -s /etc /workspace/etc-link", 0)
	if _, err := m.WriteFile(ctx, sb.ID, "etc-link/pwned", []byte("x")); err == nil {
		t.Fatal("write through symlink to /etc succeeded")
	}
}

func TestIntegrationTTLAndOrphans(t *testing.T) {
	m, dc := realManager(t, nil)
	ctx := context.Background()
	sb := mustCreate(t, m, CreateRequest{TTL: time.Second})
	time.Sleep(1100 * time.Millisecond)
	if n := m.Reap(ctx); n != 1 {
		t.Fatalf("reaped %d", n)
	}

	// Simulate a crashed server: a second manager starts a sandbox and is
	// dropped without Close. The first manager's orphan sweep must remove it
	// once its deadline passes.
	other, _ := NewManager(m.cfg, dc)
	lost, err := other.Create(ctx, CreateRequest{TTL: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	m.reapOrphans(ctx)
	list, _ := dc.ListContainers(ctx, LabelOwner+"="+other.owner)
	if len(list) != 0 {
		t.Fatalf("orphan %s still present", lost.containerID)
	}
	_ = sb
}
