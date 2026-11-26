// Package mcpserver exposes the sandbox manager as MCP tools.
package mcpserver

import (
	"context"
	"encoding/base64"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spiron09/agent-sandboxes/internal/sandbox"
)

// Version is set at build time.
var Version = "0.1.0"

type createIn struct {
	Image      string  `json:"image,omitempty" jsonschema:"container image, e.g. python:3.12-alpine; defaults to the server's image"`
	TTLSeconds int     `json:"ttl_seconds,omitempty" jsonschema:"seconds until the sandbox is destroyed; defaults to the server's TTL"`
	CPUs       float64 `json:"cpus,omitempty" jsonschema:"CPU cores, fractional allowed"`
	MemoryMB   int64   `json:"memory_mb,omitempty" jsonschema:"memory cap in MiB"`
	Network    bool    `json:"network,omitempty" jsonschema:"request outbound network; refused unless the server allows it"`
}

type idIn struct {
	ID string `json:"id" jsonschema:"sandbox id returned by sandbox_create"`
}

type execIn struct {
	ID             string `json:"id" jsonschema:"sandbox id"`
	Command        string `json:"command" jsonschema:"shell command, run with sh -c in /workspace"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty" jsonschema:"kill the command after this many seconds"`
}

type writeIn struct {
	ID       string `json:"id" jsonschema:"sandbox id"`
	Path     string `json:"path" jsonschema:"file path, relative to /workspace or absolute inside it"`
	Content  string `json:"content" jsonschema:"file content"`
	Encoding string `json:"encoding,omitempty" jsonschema:"utf8 (default) or base64"`
}

type writeOut struct {
	Path  string `json:"path"`
	Bytes int    `json:"bytes"`
}

type readOut struct {
	Path      string `json:"path"`
	Content   string `json:"content"`
	Encoding  string `json:"encoding"`
	Truncated bool   `json:"truncated"`
}

type listOut struct {
	Sandboxes []sandbox.Sandbox `json:"sandboxes"`
}

type okOut struct {
	OK bool `json:"ok"`
}

// New builds an MCP server with the sandbox tools registered.
func New(m *sandbox.Manager) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "agent-sandboxes", Version: Version}, &mcp.ServerOptions{
		Instructions: "Disposable Linux sandboxes for running untrusted code. Create one, write files, run commands, read results, then destroy it. " +
			"Sandboxes have no network unless the server allows it, a read-only root filesystem with a writable /workspace, " +
			"CPU, memory and process caps, and are destroyed automatically when their TTL ends.",
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sandbox_create",
		Description: "Create a new isolated sandbox. Returns its id and expiry time.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in createIn) (*mcp.CallToolResult, *sandbox.Sandbox, error) {
		sb, err := m.Create(ctx, sandbox.CreateRequest{
			Image:    in.Image,
			TTL:      time.Duration(in.TTLSeconds) * time.Second,
			CPUs:     in.CPUs,
			MemoryMB: in.MemoryMB,
			Network:  in.Network,
		})
		return nil, sb, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sandbox_exec",
		Description: "Run a shell command in a sandbox and return exit code, stdout and stderr. Output is capped per stream.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in execIn) (*mcp.CallToolResult, sandbox.ExecResult, error) {
		r, err := m.Exec(ctx, in.ID, in.Command, time.Duration(in.TimeoutSeconds)*time.Second)
		return nil, r, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sandbox_write_file",
		Description: "Write a file into the sandbox's /workspace, creating parent directories.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in writeIn) (*mcp.CallToolResult, writeOut, error) {
		data := []byte(in.Content)
		switch in.Encoding {
		case "", "utf8":
		case "base64":
			var err error
			if data, err = base64.StdEncoding.DecodeString(in.Content); err != nil {
				return nil, writeOut{}, fmt.Errorf("decode base64: %w", err)
			}
		default:
			return nil, writeOut{}, fmt.Errorf("encoding must be utf8 or base64")
		}
		p, err := m.WriteFile(ctx, in.ID, in.Path, data)
		return nil, writeOut{Path: p, Bytes: len(data)}, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sandbox_read_file",
		Description: "Read a file from the sandbox's /workspace. Binary files come back base64-encoded.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		ID   string `json:"id" jsonschema:"sandbox id"`
		Path string `json:"path" jsonschema:"file path, relative to /workspace or absolute inside it"`
	}) (*mcp.CallToolResult, readOut, error) {
		data, truncated, err := m.ReadFile(ctx, in.ID, in.Path)
		if err != nil {
			return nil, readOut{}, err
		}
		out := readOut{Path: in.Path, Truncated: truncated, Encoding: "utf8", Content: string(data)}
		if !utf8.Valid(data) {
			out.Encoding, out.Content = "base64", base64.StdEncoding.EncodeToString(data)
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sandbox_list",
		Description: "List live sandboxes and when each expires.",
	}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, listOut, error) {
		return nil, listOut{Sandboxes: m.List()}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sandbox_destroy",
		Description: "Destroy a sandbox and everything in it.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in idIn) (*mcp.CallToolResult, okOut, error) {
		return nil, okOut{OK: true}, m.Destroy(ctx, in.ID)
	})

	return s
}
