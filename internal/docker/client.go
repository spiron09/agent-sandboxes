// Package docker is a small Docker Engine API client that talks HTTP over the
// daemon's unix socket. It covers only the calls the sandbox manager needs:
// create, start, remove, list, image pull and exec with attached stdin.
package docker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

const apiVersion = "v1.47"

// ErrNotFound is returned when the daemon answers 404.
var ErrNotFound = errors.New("docker: not found")

// Client talks to one Docker daemon.
type Client struct {
	socket string
	http   *http.Client
}

// DefaultSocket finds the daemon socket the way the docker CLI does:
// DOCKER_HOST first, then the active docker context, then the standard path.
func DefaultSocket() string {
	if h := os.Getenv("DOCKER_HOST"); strings.HasPrefix(h, "unix://") {
		return strings.TrimPrefix(h, "unix://")
	}
	if s := contextSocket(); s != "" {
		return s
	}
	return "/var/run/docker.sock"
}

// contextSocket reads the current context from ~/.docker/config.json and
// returns its unix socket, or "" if there is none.
func contextSocket() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	dir := filepath.Join(home, ".docker")
	if d := os.Getenv("DOCKER_CONFIG"); d != "" {
		dir = d
	}
	name := os.Getenv("DOCKER_CONTEXT")
	if name == "" {
		var cfg struct {
			CurrentContext string `json:"currentContext"`
		}
		b, err := os.ReadFile(filepath.Join(dir, "config.json"))
		if err != nil || json.Unmarshal(b, &cfg) != nil {
			return ""
		}
		name = cfg.CurrentContext
	}
	if name == "" || name == "default" {
		return ""
	}
	sum := sha256.Sum256([]byte(name))
	b, err := os.ReadFile(filepath.Join(dir, "contexts", "meta", hex.EncodeToString(sum[:]), "meta.json"))
	if err != nil {
		return ""
	}
	var meta struct {
		Endpoints map[string]struct{ Host string }
	}
	if json.Unmarshal(b, &meta) != nil {
		return ""
	}
	if h := meta.Endpoints["docker"].Host; strings.HasPrefix(h, "unix://") {
		return strings.TrimPrefix(h, "unix://")
	}
	return ""
}

// New returns a client for the daemon listening on socket.
func New(socket string) *Client {
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}
	return &Client{
		socket: socket,
		http:   &http.Client{Transport: &http.Transport{DialContext: dial}},
	}
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	u := "http://docker/" + apiVersion + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, r)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("%w: %s", ErrNotFound, apiMessage(msg))
	}
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("docker %s %s: %d %s", method, path, resp.StatusCode, apiMessage(msg))
	}
	if out == nil {
		_, err = io.Copy(io.Discard, resp.Body)
		return err
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func apiMessage(b []byte) string {
	var m struct{ Message string }
	if json.Unmarshal(b, &m) == nil && m.Message != "" {
		return m.Message
	}
	return strings.TrimSpace(string(b))
}

// Ping checks that the daemon answers.
func (c *Client) Ping(ctx context.Context) error {
	return c.do(ctx, http.MethodGet, "/_ping", nil, nil, nil)
}

// HostConfig is the subset of the Engine API HostConfig the manager sets.
type HostConfig struct {
	NanoCPUs       int64             `json:"NanoCpus,omitempty"`
	Memory         int64             `json:"Memory,omitempty"`
	MemorySwap     int64             `json:"MemorySwap,omitempty"`
	PidsLimit      int64             `json:"PidsLimit,omitempty"`
	NetworkMode    string            `json:"NetworkMode,omitempty"`
	ReadonlyRootfs bool              `json:"ReadonlyRootfs"`
	Tmpfs          map[string]string `json:"Tmpfs,omitempty"`
	CapDrop        []string          `json:"CapDrop,omitempty"`
	SecurityOpt    []string          `json:"SecurityOpt,omitempty"`
	Runtime        string            `json:"Runtime,omitempty"`
	Init           bool              `json:"Init"`
}

// ContainerConfig is the subset of the create-container body the manager sets.
type ContainerConfig struct {
	Image           string            `json:"Image"`
	Cmd             []string          `json:"Cmd,omitempty"`
	User            string            `json:"User,omitempty"`
	WorkingDir      string            `json:"WorkingDir,omitempty"`
	Env             []string          `json:"Env,omitempty"`
	Labels          map[string]string `json:"Labels,omitempty"`
	NetworkDisabled bool              `json:"NetworkDisabled"`
	HostConfig      HostConfig        `json:"HostConfig"`
}

// CreateContainer creates a container and returns its ID.
func (c *Client) CreateContainer(ctx context.Context, cfg ContainerConfig) (string, error) {
	var out struct {
		ID string `json:"Id"`
	}
	err := c.do(ctx, http.MethodPost, "/containers/create", nil, cfg, &out)
	return out.ID, err
}

// StartContainer starts a created container.
func (c *Client) StartContainer(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/containers/"+id+"/start", nil, nil, nil)
}

// RemoveContainer force-removes a container. A missing container is not an error.
func (c *Client) RemoveContainer(ctx context.Context, id string) error {
	err := c.do(ctx, http.MethodDelete, "/containers/"+id, url.Values{"force": {"1"}, "v": {"1"}}, nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// Container is one entry from the container list.
type Container struct {
	ID     string            `json:"Id"`
	Labels map[string]string `json:"Labels"`
	State  string            `json:"State"`
}

// ListContainers lists all containers, running or not, that carry label.
func (c *Client) ListContainers(ctx context.Context, label string) ([]Container, error) {
	filters, _ := json.Marshal(map[string][]string{"label": {label}})
	var out []Container
	err := c.do(ctx, http.MethodGet, "/containers/json", url.Values{"all": {"1"}, "filters": {string(filters)}}, nil, &out)
	return out, err
}

// HasImage reports whether the image is present locally.
func (c *Client) HasImage(ctx context.Context, ref string) (bool, error) {
	err := c.do(ctx, http.MethodGet, "/images/"+ref+"/json", nil, nil, nil)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// PullImage pulls ref and waits for the pull to finish.
func (c *Client) PullImage(ctx context.Context, ref string) error {
	name, tag := ref, "latest"
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		name, tag = ref[:i], ref[i+1:]
	}
	u := "http://docker/" + apiVersion + "/images/create?" + url.Values{"fromImage": {name}, "tag": {tag}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("pull %s: %d %s", ref, resp.StatusCode, apiMessage(msg))
	}
	// The daemon streams JSON progress lines and reports failures inline.
	dec := json.NewDecoder(resp.Body)
	for {
		var msg struct{ Error string }
		if err := dec.Decode(&msg); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		if msg.Error != "" {
			return fmt.Errorf("pull %s: %s", ref, msg.Error)
		}
	}
}

// ExecOptions describes one command to run inside a container.
type ExecOptions struct {
	Cmd        []string
	User       string
	WorkingDir string
	Env        []string
	Stdin      io.Reader // optional
	// MaxOutput caps the bytes kept per stream. Extra bytes are counted and dropped.
	MaxOutput int
}

// ExecResult is the outcome of an exec.
type ExecResult struct {
	ExitCode        int
	Stdout, Stderr  []byte
	StdoutTruncated int // bytes dropped past MaxOutput
	StderrTruncated int
}

// Exec runs a command in a running container and waits for it to exit.
// Cancelling ctx closes the connection; the process inside the container
// is not killed by that, so callers should also bound it with a timeout
// inside the container.
func (c *Client) Exec(ctx context.Context, id string, opt ExecOptions) (ExecResult, error) {
	var created struct {
		ID string `json:"Id"`
	}
	body := map[string]any{
		"AttachStdin":  opt.Stdin != nil,
		"AttachStdout": true,
		"AttachStderr": true,
		"Tty":          false,
		"Cmd":          opt.Cmd,
		"User":         opt.User,
		"WorkingDir":   opt.WorkingDir,
		"Env":          opt.Env,
	}
	if err := c.do(ctx, http.MethodPost, "/containers/"+id+"/exec", nil, body, &created); err != nil {
		return ExecResult{}, err
	}

	res, err := c.startExec(ctx, created.ID, opt)
	if err != nil {
		return res, err
	}

	var inspect struct {
		ExitCode int
		Running  bool
	}
	if err := c.do(ctx, http.MethodGet, "/exec/"+created.ID+"/json", nil, nil, &inspect); err != nil {
		return res, err
	}
	res.ExitCode = inspect.ExitCode
	return res, nil
}

// startExec starts the exec on a hijacked connection so stdin can be streamed
// in and the multiplexed stdout/stderr stream read back.
func (c *Client) startExec(ctx context.Context, execID string, opt ExecOptions) (ExecResult, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.socket)
	if err != nil {
		return ExecResult{}, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	b, _ := json.Marshal(map[string]bool{"Detach": false, "Tty": false})
	req, err := http.NewRequest(http.MethodPost, "http://docker/"+apiVersion+"/exec/"+execID+"/start", bytes.NewReader(b))
	if err != nil {
		return ExecResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "tcp")
	if err := req.Write(conn); err != nil {
		return ExecResult{}, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return ExecResult{}, ctxErr(ctx, err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols && resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return ExecResult{}, fmt.Errorf("exec start: %d %s", resp.StatusCode, apiMessage(msg))
	}

	if opt.Stdin != nil {
		go func() {
			io.Copy(conn, opt.Stdin)
			if cw, ok := conn.(interface{ CloseWrite() error }); ok {
				cw.CloseWrite()
			}
		}()
	}

	var res ExecResult
	err = demux(br, opt.MaxOutput, &res)
	return res, ctxErr(ctx, err)
}

func ctxErr(ctx context.Context, err error) error {
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// demux reads Docker's multiplexed stream: each frame is an 8-byte header
// (stream type, 3 zero bytes, big-endian uint32 length) followed by the payload.
func demux(r io.Reader, limit int, res *ExecResult) error {
	if limit <= 0 {
		limit = 1 << 20
	}
	var hdr [8]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		n := int(binary.BigEndian.Uint32(hdr[4:]))
		var buf *[]byte
		var dropped *int
		switch hdr[0] {
		case 1:
			buf, dropped = &res.Stdout, &res.StdoutTruncated
		case 2:
			buf, dropped = &res.Stderr, &res.StderrTruncated
		default:
			if _, err := io.CopyN(io.Discard, r, int64(n)); err != nil {
				return err
			}
			continue
		}
		keep := max(0, min(n, limit-len(*buf)))
		if keep > 0 {
			chunk := make([]byte, keep)
			if _, err := io.ReadFull(r, chunk); err != nil {
				return err
			}
			*buf = append(*buf, chunk...)
		}
		if rest := n - keep; rest > 0 {
			*dropped += rest
			if _, err := io.CopyN(io.Discard, r, int64(rest)); err != nil {
				return err
			}
		}
	}
}
