package sandbox

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/spiron09/agent-sandboxes/internal/docker"
)

// fakeRuntime keeps containers in memory. Exec understands the two commands
// the manager sends for files (cat > path, cat -- path) and echoes anything else.
type fakeRuntime struct {
	mu      sync.Mutex
	n       int
	ctrs    map[string]docker.ContainerConfig
	files   map[string][]byte // containerID + path
	removed []string
	pulled  []string
}

func newFake() *fakeRuntime {
	return &fakeRuntime{ctrs: map[string]docker.ContainerConfig{}, files: map[string][]byte{}}
}

func (f *fakeRuntime) CreateContainer(_ context.Context, cfg docker.ContainerConfig) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	id := fmt.Sprintf("c%03d", f.n)
	f.ctrs[id] = cfg
	return id, nil
}

func (f *fakeRuntime) StartContainer(context.Context, string) error { return nil }

func (f *fakeRuntime) RemoveContainer(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.ctrs, id)
	f.removed = append(f.removed, id)
	return nil
}

func (f *fakeRuntime) ListContainers(context.Context, string) ([]docker.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []docker.Container
	for id, c := range f.ctrs {
		out = append(out, docker.Container{ID: id, Labels: c.Labels})
	}
	return out, nil
}

func (f *fakeRuntime) HasImage(_ context.Context, ref string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.pulled {
		if p == ref {
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeRuntime) PullImage(_ context.Context, ref string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pulled = append(f.pulled, ref)
	return nil
}

func (f *fakeRuntime) Exec(_ context.Context, id string, opt docker.ExecOptions) (docker.ExecResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.ctrs[id]; !ok {
		return docker.ExecResult{}, fmt.Errorf("no such container %s", id)
	}
	cmd := opt.Cmd
	switch {
	case len(cmd) == 5 && strings.Contains(cmd[2], "cat >"):
		b, _ := io.ReadAll(opt.Stdin)
		f.files[id+cmd[4]] = b
		return docker.ExecResult{}, nil
	case len(cmd) == 3 && cmd[0] == "cat":
		b, ok := f.files[id+cmd[2]]
		if !ok {
			return docker.ExecResult{ExitCode: 1, Stderr: []byte("cat: no such file")}, nil
		}
		if opt.MaxOutput > 0 && len(b) > opt.MaxOutput {
			return docker.ExecResult{Stdout: b[:opt.MaxOutput], StdoutTruncated: len(b) - opt.MaxOutput}, nil
		}
		return docker.ExecResult{Stdout: b}, nil
	}
	return docker.ExecResult{Stdout: []byte(strings.Join(cmd, " "))}, nil
}

func (f *fakeRuntime) live() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.ctrs)
}
