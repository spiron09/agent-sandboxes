// Package sandbox manages short-lived, locked-down containers that AI agents
// use to run code. Every sandbox has a time limit, CPU, memory and process
// caps, no network by default, a read-only root filesystem and a non-root user.
package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spiron09/agent-sandboxes/internal/docker"
)

// Container labels. The deadline label lets any manager instance remove
// containers left behind by a crashed one.
const (
	LabelManaged  = "agent-sandboxes.managed"
	LabelDeadline = "agent-sandboxes.deadline"
	LabelOwner    = "agent-sandboxes.owner"

	Workdir = "/workspace"
	user    = "65534:65534" // nobody
)

var (
	ErrNotFound  = errors.New("sandbox not found")
	ErrLimit     = errors.New("sandbox limit reached")
	ErrBadParams = errors.New("invalid parameters")
)

// Runtime is the container backend. *docker.Client satisfies it; tests use a fake.
type Runtime interface {
	CreateContainer(ctx context.Context, cfg docker.ContainerConfig) (string, error)
	StartContainer(ctx context.Context, id string) error
	RemoveContainer(ctx context.Context, id string) error
	ListContainers(ctx context.Context, label string) ([]docker.Container, error)
	HasImage(ctx context.Context, ref string) (bool, error)
	PullImage(ctx context.Context, ref string) error
	Exec(ctx context.Context, id string, opt docker.ExecOptions) (docker.ExecResult, error)
}

// Limits are the resource caps for one sandbox.
type Limits struct {
	CPUs     float64 // fractional cores
	MemoryMB int64
	Pids     int64
	DiskMB   int64 // size of the /workspace tmpfs
	Network  bool  // false means no network interface at all
	Runtime  string
}

// Config sets server-wide defaults and ceilings.
type Config struct {
	Image          string
	Defaults       Limits
	MaxCPUs        float64
	MaxMemoryMB    int64
	DefaultTTL     time.Duration
	MaxTTL         time.Duration
	MaxSandboxes   int
	AllowNetwork   bool // whether agents may ask for a network
	DefaultTimeout time.Duration
	MaxTimeout     time.Duration
	MaxOutput      int   // bytes kept per stream per exec
	MaxFileBytes   int64 // largest file read or written
	PoolSize       int   // warm containers kept ready for the default image and limits
	PoolMaxAge     time.Duration
	ReapInterval   time.Duration
	Logger         *slog.Logger
}

// DefaultConfig returns conservative defaults.
func DefaultConfig() Config {
	return Config{
		Image:          "python:3.12-alpine",
		Defaults:       Limits{CPUs: 1, MemoryMB: 512, Pids: 128, DiskMB: 256},
		MaxCPUs:        2,
		MaxMemoryMB:    2048,
		DefaultTTL:     15 * time.Minute,
		MaxTTL:         time.Hour,
		MaxSandboxes:   5,
		DefaultTimeout: 30 * time.Second,
		MaxTimeout:     5 * time.Minute,
		MaxOutput:      64 << 10,
		MaxFileBytes:   1 << 20,
		PoolSize:       0,
		PoolMaxAge:     30 * time.Minute,
		ReapInterval:   10 * time.Second,
	}
}

// Sandbox is the public view of one sandbox.
type Sandbox struct {
	ID        string    `json:"id"`
	Image     string    `json:"image"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	CPUs      float64   `json:"cpus"`
	MemoryMB  int64     `json:"memory_mb"`
	Network   bool      `json:"network"`
	FromPool  bool      `json:"from_pool"`

	containerID string
}

type pooled struct {
	containerID string
	createdAt   time.Time
}

// Manager owns the sandboxes created by this process.
type Manager struct {
	cfg   Config
	rt    Runtime
	owner string
	log   *slog.Logger
	now   func() time.Time

	mu        sync.Mutex
	sandboxes map[string]*Sandbox
	pending   int // creates in flight, counted against MaxSandboxes
	pool      []pooled
	filling   int
	closed    bool

	stop chan struct{}
	done chan struct{}
}

// NewManager validates cfg and returns a manager. Call Start to begin
// reaping and pool filling, and Close to remove everything it created.
func NewManager(cfg Config, rt Runtime) (*Manager, error) {
	if cfg.Image == "" || cfg.DefaultTTL <= 0 || cfg.MaxTTL < cfg.DefaultTTL || cfg.MaxSandboxes <= 0 {
		return nil, fmt.Errorf("%w: bad config", ErrBadParams)
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return &Manager{
		cfg:       cfg,
		rt:        rt,
		owner:     randID(6),
		log:       cfg.Logger,
		now:       time.Now,
		sandboxes: map[string]*Sandbox{},
		stop:      make(chan struct{}),
		done:      make(chan struct{}),
	}, nil
}

// Start pulls the default image if needed, removes expired containers left
// by earlier runs, fills the warm pool and starts the background reaper.
func (m *Manager) Start(ctx context.Context) error {
	if err := m.ensureImage(ctx, m.cfg.Image); err != nil {
		return err
	}
	m.reapOrphans(ctx)
	m.refillPool()
	go m.loop()
	return nil
}

func (m *Manager) loop() {
	defer close(m.done)
	interval := m.cfg.ReapInterval
	if interval <= 0 {
		interval = 10 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			m.Reap(ctx)
			m.reapOrphans(ctx)
			cancel()
			m.refillPool()
		}
	}
}

// CreateRequest is what an agent asks for. Zero values mean "use the default".
type CreateRequest struct {
	Image    string
	TTL      time.Duration
	CPUs     float64
	MemoryMB int64
	Network  bool
}

// Create starts a sandbox, taking a warm one from the pool when the request
// matches the pool's image and limits.
func (m *Manager) Create(ctx context.Context, req CreateRequest) (*Sandbox, error) {
	lim := m.cfg.Defaults
	image := m.cfg.Image
	if req.Image != "" {
		image = req.Image
	}
	ttl := m.cfg.DefaultTTL
	if req.TTL != 0 {
		ttl = req.TTL
	}
	if req.CPUs != 0 {
		lim.CPUs = req.CPUs
	}
	if req.MemoryMB != 0 {
		lim.MemoryMB = req.MemoryMB
	}
	lim.Network = req.Network
	switch {
	case ttl < 0 || ttl > m.cfg.MaxTTL:
		return nil, fmt.Errorf("%w: ttl must be at most %s", ErrBadParams, m.cfg.MaxTTL)
	case lim.CPUs < 0 || lim.CPUs > m.cfg.MaxCPUs:
		return nil, fmt.Errorf("%w: cpus must be at most %g", ErrBadParams, m.cfg.MaxCPUs)
	case lim.MemoryMB < 16 || lim.MemoryMB > m.cfg.MaxMemoryMB:
		return nil, fmt.Errorf("%w: memory_mb must be between 16 and %d", ErrBadParams, m.cfg.MaxMemoryMB)
	case lim.Network && !m.cfg.AllowNetwork:
		return nil, fmt.Errorf("%w: network access is disabled on this server", ErrBadParams)
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("manager closed")
	}
	if len(m.sandboxes)+m.pending >= m.cfg.MaxSandboxes {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: %d running, destroy one first", ErrLimit, m.cfg.MaxSandboxes)
	}
	var cid string
	fromPool := false
	if image == m.cfg.Image && lim == m.cfg.Defaults {
		cid = m.takePooledLocked()
		fromPool = cid != ""
	}
	m.pending++
	m.mu.Unlock()

	if cid == "" {
		var err error
		cid, err = m.startContainer(ctx, image, lim, m.now().Add(ttl))
		if err != nil {
			m.mu.Lock()
			m.pending--
			m.mu.Unlock()
			return nil, err
		}
	}

	now := m.now()
	sb := &Sandbox{
		ID:          "sb-" + randID(4),
		Image:       image,
		CreatedAt:   now,
		ExpiresAt:   now.Add(ttl),
		CPUs:        lim.CPUs,
		MemoryMB:    lim.MemoryMB,
		Network:     lim.Network,
		FromPool:    fromPool,
		containerID: cid,
	}
	m.mu.Lock()
	m.pending--
	m.sandboxes[sb.ID] = sb
	m.mu.Unlock()
	m.log.Info("sandbox created", "id", sb.ID, "image", image, "ttl", ttl, "from_pool", fromPool)
	if fromPool {
		go m.refillPool()
	}
	out := *sb
	return &out, nil
}

// takePooledLocked pops the newest pooled container that is still young
// enough that its deadline label outlives any TTL we could grant.
func (m *Manager) takePooledLocked() string {
	for len(m.pool) > 0 {
		p := m.pool[len(m.pool)-1]
		m.pool = m.pool[:len(m.pool)-1]
		if m.now().Sub(p.createdAt) < m.cfg.PoolMaxAge {
			return p.containerID
		}
		go m.rt.RemoveContainer(context.Background(), p.containerID)
	}
	return ""
}

func (m *Manager) startContainer(ctx context.Context, image string, lim Limits, deadline time.Time) (string, error) {
	if err := m.ensureImage(ctx, image); err != nil {
		return "", err
	}
	netMode := "none"
	if lim.Network {
		netMode = "bridge"
	}
	cfg := docker.ContainerConfig{
		Image: image,
		// Keeps the container alive; commands run through exec.
		Cmd:             []string{"sleep", "2147483647"},
		User:            user,
		WorkingDir:      Workdir,
		Env:             []string{"HOME=" + Workdir, "TMPDIR=/tmp"},
		NetworkDisabled: !lim.Network,
		Labels: map[string]string{
			LabelManaged:  "true",
			LabelOwner:    m.owner,
			LabelDeadline: strconv.FormatInt(deadline.Unix(), 10),
		},
		HostConfig: docker.HostConfig{
			NanoCPUs:       int64(lim.CPUs * 1e9),
			Memory:         lim.MemoryMB << 20,
			MemorySwap:     lim.MemoryMB << 20, // no swap on top of the cap
			PidsLimit:      lim.Pids,
			NetworkMode:    netMode,
			ReadonlyRootfs: true,
			Tmpfs: map[string]string{
				Workdir: fmt.Sprintf("rw,exec,size=%dm,uid=65534,gid=65534,mode=0755", lim.DiskMB),
				"/tmp":  "rw,noexec,nosuid,size=64m,mode=1777",
			},
			CapDrop:     []string{"ALL"},
			SecurityOpt: []string{"no-new-privileges"},
			Runtime:     lim.Runtime,
			Init:        true, // reaps zombies left by agent commands
		},
	}
	id, err := m.rt.CreateContainer(ctx, cfg)
	if err != nil {
		return "", fmt.Errorf("create container: %w", err)
	}
	if err := m.rt.StartContainer(ctx, id); err != nil {
		m.rt.RemoveContainer(context.Background(), id)
		return "", fmt.Errorf("start container: %w", err)
	}
	return id, nil
}

func (m *Manager) ensureImage(ctx context.Context, image string) error {
	ok, err := m.rt.HasImage(ctx, image)
	if err != nil {
		return fmt.Errorf("check image %s: %w", image, err)
	}
	if ok {
		return nil
	}
	m.log.Info("pulling image", "image", image)
	return m.rt.PullImage(ctx, image)
}

// refillPool starts warm containers until the pool is full. Each pooled
// container's deadline covers its maximum time in the pool plus the maximum TTL.
func (m *Manager) refillPool() {
	m.mu.Lock()
	need := m.cfg.PoolSize - len(m.pool) - m.filling
	if m.closed || need <= 0 {
		m.mu.Unlock()
		return
	}
	m.filling += need
	m.mu.Unlock()

	for range need {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		created := m.now()
		id, err := m.startContainer(ctx, m.cfg.Image, m.cfg.Defaults, created.Add(m.cfg.PoolMaxAge+m.cfg.MaxTTL))
		cancel()
		m.mu.Lock()
		m.filling--
		if err == nil && !m.closed {
			m.pool = append(m.pool, pooled{containerID: id, createdAt: created})
			id = ""
		}
		m.mu.Unlock()
		if err != nil {
			m.log.Warn("pool refill failed", "err", err)
		} else if id != "" {
			m.rt.RemoveContainer(context.Background(), id)
		}
	}
}

// Get returns a copy of the sandbox.
func (m *Manager) Get(id string) (*Sandbox, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sb, ok := m.sandboxes[id]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	out := *sb
	return &out, nil
}

// List returns copies of all live sandboxes.
func (m *Manager) List() []Sandbox {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Sandbox, 0, len(m.sandboxes))
	for _, sb := range m.sandboxes {
		out = append(out, *sb)
	}
	return out
}

// Destroy removes the sandbox and its container.
func (m *Manager) Destroy(ctx context.Context, id string) error {
	m.mu.Lock()
	sb, ok := m.sandboxes[id]
	delete(m.sandboxes, id)
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	m.log.Info("sandbox destroyed", "id", id)
	return m.rt.RemoveContainer(ctx, sb.containerID)
}

// ExecResult is the outcome of a command.
type ExecResult struct {
	ExitCode        int    `json:"exit_code"`
	Stdout          string `json:"stdout"`
	Stderr          string `json:"stderr"`
	TimedOut        bool   `json:"timed_out"`
	StdoutTruncated int    `json:"stdout_truncated_bytes,omitempty"`
	StderrTruncated int    `json:"stderr_truncated_bytes,omitempty"`
	DurationMS      int64  `json:"duration_ms"`
}

// Exec runs a shell command in the sandbox's /workspace. The command is
// wrapped in `timeout -s KILL` so it dies inside the container even if the
// caller goes away.
func (m *Manager) Exec(ctx context.Context, id, command string, timeout time.Duration) (ExecResult, error) {
	sb, err := m.live(id)
	if err != nil {
		return ExecResult{}, err
	}
	if strings.TrimSpace(command) == "" {
		return ExecResult{}, fmt.Errorf("%w: empty command", ErrBadParams)
	}
	if timeout == 0 {
		timeout = m.cfg.DefaultTimeout
	}
	if timeout < time.Second || timeout > m.cfg.MaxTimeout {
		return ExecResult{}, fmt.Errorf("%w: timeout must be between 1s and %s", ErrBadParams, m.cfg.MaxTimeout)
	}
	secs := int(timeout.Round(time.Second) / time.Second)
	// Backstop in case the in-container timeout fails to fire.
	ctx, cancel := context.WithTimeout(ctx, timeout+10*time.Second)
	defer cancel()

	// Every process the command starts inherits this marker, so a timeout
	// can kill children that outlive the shell.
	marker := randID(8)
	start := m.now()
	r, err := m.rt.Exec(ctx, sb.containerID, docker.ExecOptions{
		Cmd:        []string{"timeout", "-s", "KILL", strconv.Itoa(secs), "sh", "-c", command},
		User:       user,
		WorkingDir: Workdir,
		Env:        []string{markerEnv + "=" + marker},
		MaxOutput:  m.cfg.MaxOutput,
	})
	elapsed := m.now().Sub(start)
	timedOut := err == nil && r.ExitCode == 137 && elapsed >= timeout
	if timedOut || ctx.Err() != nil {
		m.killMarked(sb.containerID, marker)
	}
	if err != nil {
		return ExecResult{}, fmt.Errorf("exec: %w", err)
	}
	return ExecResult{
		ExitCode:        r.ExitCode,
		Stdout:          string(r.Stdout),
		Stderr:          string(r.Stderr),
		TimedOut:        timedOut,
		StdoutTruncated: r.StdoutTruncated,
		StderrTruncated: r.StderrTruncated,
		DurationMS:      elapsed.Milliseconds(),
	}, nil
}

const markerEnv = "AGENT_SANDBOX_EXEC"

// killMarked SIGKILLs every process in the container whose environment
// carries the exec marker.
func (m *Manager) killMarked(containerID, marker string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	script := `for p in /proc/[0-9]*; do
  tr '\0' '\n' < "$p/environ" 2>/dev/null | grep -qx "$1" && kill -9 "${p#/proc/}" 2>/dev/null
done; true`
	if _, err := m.rt.Exec(ctx, containerID, docker.ExecOptions{
		Cmd:       []string{"sh", "-c", script, "sh", markerEnv + "=" + marker},
		User:      user,
		MaxOutput: 1024,
	}); err != nil {
		m.log.Warn("cleanup after timeout failed", "err", err)
	}
}

// resolve maps a user path to an absolute path inside /workspace and rejects
// anything that escapes it.
func resolve(p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("%w: empty path", ErrBadParams)
	}
	if !path.IsAbs(p) {
		p = path.Join(Workdir, p)
	}
	p = path.Clean(p)
	if p != Workdir && !strings.HasPrefix(p, Workdir+"/") {
		return "", fmt.Errorf("%w: path must be inside %s", ErrBadParams, Workdir)
	}
	return p, nil
}

// WriteFile writes data to a path under /workspace, creating parent directories.
func (m *Manager) WriteFile(ctx context.Context, id, p string, data []byte) (string, error) {
	sb, err := m.live(id)
	if err != nil {
		return "", err
	}
	if int64(len(data)) > m.cfg.MaxFileBytes {
		return "", fmt.Errorf("%w: file larger than %d bytes", ErrBadParams, m.cfg.MaxFileBytes)
	}
	full, err := resolve(p)
	if err != nil {
		return "", err
	}
	r, err := m.rt.Exec(ctx, sb.containerID, docker.ExecOptions{
		Cmd:       []string{"sh", "-c", `mkdir -p "$(dirname "$1")" && cat > "$1"`, "sh", full},
		User:      user,
		Stdin:     bytes.NewReader(data),
		MaxOutput: 4096,
	})
	if err != nil {
		return "", fmt.Errorf("write: %w", err)
	}
	if r.ExitCode != 0 {
		return "", fmt.Errorf("write %s: %s", full, strings.TrimSpace(string(r.Stderr)))
	}
	return full, nil
}

// ReadFile returns up to MaxFileBytes of a file under /workspace. The bool
// reports whether the file was cut at that limit.
func (m *Manager) ReadFile(ctx context.Context, id, p string) ([]byte, bool, error) {
	sb, err := m.live(id)
	if err != nil {
		return nil, false, err
	}
	full, err := resolve(p)
	if err != nil {
		return nil, false, err
	}
	limit := int(m.cfg.MaxFileBytes)
	r, err := m.rt.Exec(ctx, sb.containerID, docker.ExecOptions{
		Cmd:       []string{"cat", "--", full},
		User:      user,
		MaxOutput: limit,
	})
	if err != nil {
		return nil, false, fmt.Errorf("read: %w", err)
	}
	if r.ExitCode != 0 {
		return nil, false, fmt.Errorf("read %s: %s", full, strings.TrimSpace(string(r.Stderr)))
	}
	return r.Stdout, r.StdoutTruncated > 0, nil
}

// live returns the sandbox if it exists and has not expired.
func (m *Manager) live(id string) (*Sandbox, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sb, ok := m.sandboxes[id]
	if !ok || !m.now().Before(sb.ExpiresAt) {
		return nil, fmt.Errorf("%w: %s (it may have expired)", ErrNotFound, id)
	}
	return sb, nil
}

// Reap destroys sandboxes whose TTL has passed. It returns how many it removed.
func (m *Manager) Reap(ctx context.Context) int {
	now := m.now()
	m.mu.Lock()
	var expired []*Sandbox
	for id, sb := range m.sandboxes {
		if !now.Before(sb.ExpiresAt) {
			expired = append(expired, sb)
			delete(m.sandboxes, id)
		}
	}
	m.mu.Unlock()
	for _, sb := range expired {
		if err := m.rt.RemoveContainer(ctx, sb.containerID); err != nil {
			m.log.Warn("reap failed", "id", sb.ID, "err", err)
			continue
		}
		m.log.Info("sandbox expired", "id", sb.ID)
	}
	return len(expired)
}

// reapOrphans removes managed containers from any instance whose deadline
// label has passed. This cleans up after a crashed or killed server.
func (m *Manager) reapOrphans(ctx context.Context) int {
	list, err := m.rt.ListContainers(ctx, LabelManaged+"=true")
	if err != nil {
		m.log.Warn("list containers failed", "err", err)
		return 0
	}
	now := m.now().Unix()
	n := 0
	for _, c := range list {
		dl, err := strconv.ParseInt(c.Labels[LabelDeadline], 10, 64)
		if err != nil || dl > now {
			continue
		}
		if err := m.rt.RemoveContainer(ctx, c.ID); err == nil {
			n++
			m.log.Info("removed orphaned container", "container", c.ID[:min(12, len(c.ID))])
		}
	}
	return n
}

// Close stops background work and removes every container this manager made.
func (m *Manager) Close(ctx context.Context) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	ids := make([]string, 0, len(m.sandboxes)+len(m.pool))
	for _, sb := range m.sandboxes {
		ids = append(ids, sb.containerID)
	}
	for _, p := range m.pool {
		ids = append(ids, p.containerID)
	}
	m.sandboxes = map[string]*Sandbox{}
	m.pool = nil
	m.mu.Unlock()

	close(m.stop)
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Go(func() { m.rt.RemoveContainer(ctx, id) })
	}
	wg.Wait()
}

func randID(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// PoolReady reports how many warm containers are waiting.
func (m *Manager) PoolReady() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.pool)
}
