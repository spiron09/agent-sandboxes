package mcpserver

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spiron09/agent-sandboxes/internal/sandbox"
)

// connect starts the server on in-memory transports and returns a client session.
func connect(t *testing.T, m *sandbox.Manager) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	if _, err := New(m).Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// call invokes a tool and decodes its structured output into out.
func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, out any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if out != nil && !res.IsError {
		b, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("%s: decode: %v", name, err)
		}
	}
	return res
}

func TestToolsAreListed(t *testing.T) {
	m, err := sandbox.NewManager(sandbox.DefaultConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	cs := connect(t, m)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
		if tool.InputSchema == nil {
			t.Errorf("%s has no input schema", tool.Name)
		}
	}
	slices.Sort(names)
	want := []string{"sandbox_create", "sandbox_destroy", "sandbox_exec", "sandbox_list", "sandbox_read_file", "sandbox_write_file"}
	if !slices.Equal(names, want) {
		t.Fatalf("tools = %v", names)
	}
}

func TestErrorsReachTheAgent(t *testing.T) {
	m, _ := sandbox.NewManager(sandbox.DefaultConfig(), nil)
	cs := connect(t, m)
	// Tool errors come back as an error result the model can read,
	// not as a protocol failure.
	res := call(t, cs, "sandbox_exec", map[string]any{"id": "sb-missing", "command": "ls"}, nil)
	if !res.IsError {
		t.Fatal("want IsError for unknown sandbox")
	}
	res = call(t, cs, "sandbox_create", map[string]any{"ttl_seconds": 999999}, nil)
	if !res.IsError {
		t.Fatal("want IsError for ttl past the max")
	}
}
