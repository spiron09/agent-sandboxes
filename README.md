# agent-sandboxes

An MCP server that gives AI coding agents, such as Claude Code and Codex, disposable Linux sandboxes for running code. An agent creates a sandbox, writes files into it, runs commands, reads the results and destroys it. If the agent forgets to destroy it, the sandbox expires on its own.

Written in Go. It talks to the Docker Engine API directly over the unix socket, with no Docker SDK.

## Tools

| Tool | What it does |
|---|---|
| `sandbox_create` | Start a sandbox. Optional image, TTL, CPU and memory. |
| `sandbox_exec` | Run a shell command in `/workspace`. Returns exit code, stdout, stderr and whether it timed out. |
| `sandbox_write_file` | Write a file under `/workspace`. UTF-8 or base64. |
| `sandbox_read_file` | Read a file under `/workspace`. Binary comes back base64. |
| `sandbox_list` | List live sandboxes and their expiry times. |
| `sandbox_destroy` | Remove a sandbox. |

## Isolation

Every sandbox container gets these settings:

- It runs as user `nobody` (65534), with all Linux capabilities dropped and `no-new-privileges` set.
- The root filesystem is read-only. `/workspace` is a writable tmpfs, 256 MiB by default. `/tmp` is a 64 MiB tmpfs mounted `noexec`.
- There is no network interface by default. A sandbox gets network only if the server runs with `--allow-network` and the agent asks for it.
- Memory is capped with swap disabled, at 512 MiB by default. CPU is capped at 1 core by default, and processes at 128.
- Each command runs under `timeout -s KILL`. On a timeout the server also kills every process that the command started, including background children. It finds them through a per-command marker in their environment.
- Output is capped at 64 KiB per stream, and file reads and writes at 1 MiB. File paths that resolve outside `/workspace` are rejected.
- `--runtime runsc` runs sandboxes under gVisor if the Docker daemon has it installed. CI does not test this yet.

Docker containers share the host kernel. Without gVisor, a kernel exploit can escape the sandbox. Run it on a machine you can afford to lose, or use gVisor.

## Lifecycle

- Each sandbox has a TTL: 15 minutes by default, 1 hour at most. A reaper checks every 10 seconds and removes expired sandboxes. An expired sandbox refuses commands even before the reaper gets to it.
- Each container carries a deadline label. Every server instance removes managed containers whose deadline has passed, so a server that crashes or is killed with `kill -9` does not leave containers running.
- When the server shuts down, either on SIGTERM or when stdin closes, it removes every container it created.
- The server allows 5 sandboxes at once by default. Concurrent creates cannot go over this limit.
- A warm pool keeps containers started ahead of time for the default image and limits. A pooled container that has waited past its maximum age is discarded, not handed out.

## Numbers

Measured with `make bench`, 30 runs per scenario, on an M-series MacBook using OrbStack. "First exec" means the time from the create call until `echo ok` returns.

| Scenario | p50 | p95 |
|---|---|---|
| Create + first exec, cold | 584 ms | 944 ms |
| Create + first exec, warm pool | 72 ms | 152 ms |
| Exec round trip | 48 ms | 65 ms |

## Tests

`make test` runs the unit tests against a fake runtime. They cover limit validation, TTL expiry on a fake clock, orphan reaping, pool expiry, concurrent creates against the cap, and path escapes.

`make integration` runs against a real Docker daemon. Each test tries to break one limit:

- Connect out to 1.1.1.1. The connection is blocked, and the container has no network interface.
- Write to `/usr/bin` and `/etc`. Both writes fail because the filesystem is read-only.
- Allocate 512 MiB under a 64 MiB cap. The process is OOM-killed, and the sandbox keeps working.
- Fork 500 processes. Forking stops at the 128-process limit.
- Leave `sleep 60` running past a 2 second timeout. The command is killed, and no child process is left.
- Print 5 MB. The server keeps 64 KiB and reports how many bytes it dropped.
- Write through a symlink to `/etc`. The write is refused.
- Round-trip 300 KB of random binary data through the file tools. The bytes come back unchanged.
- Kill a manager without cleanup. Another instance removes its containers after their deadline.
- Run the full flow through a real MCP client: create, write, exec, read, list and destroy.

GitHub Actions runs both suites on every push.

## Use it

```bash
make build
claude mcp add sandboxes -- "$PWD/bin/agent-sandboxes"
```

Flags: `--image`, `--ttl`, `--max-ttl`, `--max-sandboxes`, `--cpus`, `--memory-mb`, `--pids`, `--disk-mb`, `--pool`, `--allow-network`, `--runtime`, `--docker-socket`. The server finds the Docker socket the same way the docker CLI does: from `DOCKER_HOST`, then the active docker context.

## Not done yet

- An egress allowlist. Network is currently all or nothing.
- Snapshots, and moving whole directories in or out as a tarball.
- Firecracker microVMs. These need a host with KVM.
