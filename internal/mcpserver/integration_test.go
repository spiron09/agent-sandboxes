//go:build integration

package mcpserver

import (
	"context"
	"testing"

	"github.com/spiron09/agent-sandboxes/internal/docker"
	"github.com/spiron09/agent-sandboxes/internal/sandbox"
)

// TestAgentSession walks the flow an agent follows: create, write code,
// run it, read the output file, destroy.
func TestAgentSession(t *testing.T) {
	ctx := context.Background()
	dc := docker.New(docker.DefaultSocket())
	if err := dc.Ping(ctx); err != nil {
		t.Skipf("docker not available: %v", err)
	}
	m, err := sandbox.NewManager(sandbox.DefaultConfig(), dc)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close(context.Background()) })
	cs := connect(t, m)

	var sb sandbox.Sandbox
	call(t, cs, "sandbox_create", map[string]any{"ttl_seconds": 120}, &sb)
	if sb.ID == "" {
		t.Fatal("no sandbox id")
	}

	call(t, cs, "sandbox_write_file", map[string]any{
		"id": sb.ID, "path": "fib.py",
		"content": "a, b = 0, 1\nfor _ in range(30):\n    a, b = b, a + b\nopen('out.txt', 'w').write(str(a))\nprint('done')\n",
	}, nil)

	var ex sandbox.ExecResult
	call(t, cs, "sandbox_exec", map[string]any{"id": sb.ID, "command": "python3 fib.py"}, &ex)
	if ex.ExitCode != 0 || ex.Stdout != "done\n" {
		t.Fatalf("exec: %+v", ex)
	}

	var rd readOut
	call(t, cs, "sandbox_read_file", map[string]any{"id": sb.ID, "path": "out.txt"}, &rd)
	if rd.Content != "832040" {
		t.Fatalf("read: %+v", rd)
	}

	var ls listOut
	call(t, cs, "sandbox_list", nil, &ls)
	if len(ls.Sandboxes) != 1 {
		t.Fatalf("list: %+v", ls)
	}

	call(t, cs, "sandbox_destroy", map[string]any{"id": sb.ID}, nil)
	if res := call(t, cs, "sandbox_exec", map[string]any{"id": sb.ID, "command": "true"}, nil); !res.IsError {
		t.Fatal("exec after destroy succeeded")
	}
}
