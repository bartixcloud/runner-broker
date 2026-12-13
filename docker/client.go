// Package docker is the small Docker Engine API client the broker needs for the
// docker tier backend.
//
// It speaks the documented HTTP API over the daemon's unix socket directly:
// metal and the broker image run static Go binaries without a docker CLI or SDK
// (AGENTS.md). Every request and reply is a typed struct; names and ids are
// validated before they become part of a URL, and error text never carries more
// than a short, quoted slice of the daemon's reply (a create-config error can
// echo the Env, which holds the single-use JIT registration).
package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultSocket is where the Docker daemon listens on a stock host.
	DefaultSocket = "/var/run/docker.sock"
	// APIVersion is pinned in every path: a daemon upgrade must not change what
	// the broker sends. v1.43 is the Engine API of Docker 24 and every later daemon.
	APIVersion = "v1.43"
	// CallTimeout bounds one API call; create and start are local operations.
	CallTimeout = 30 * time.Second
	// maxBody keeps a broken reply from filling memory.
	maxBody = 8 << 20
	// maxMessage is the part of an error message we retain.
	maxMessage = 200
)

// nameRe is what Docker accepts as a container name, and nothing in it is
// special in a URL path or query.
var nameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// Client talks to one Docker daemon over its unix socket.
type Client struct {
	socketPath string
	http       *http.Client
	long       *http.Client // no overall timeout: for calls that wait on a container
}

// New returns a client for the daemon at socketPath; "" means DefaultSocket.
func New(socketPath string) *Client {
	if socketPath == "" {
		socketPath = DefaultSocket
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socketPath)
		},
		DisableKeepAlives: true,
	}
	return &Client{
		socketPath: socketPath,
		http:       &http.Client{Transport: tr, Timeout: CallTimeout},
		long:       &http.Client{Transport: tr},
	}
}

// APIError is a non-2xx daemon reply.
type APIError struct {
	Status  int
	Message string
}

// Error quotes the message so a reply with newlines cannot forge a log line.
func (e *APIError) Error() string {
	return fmt.Sprintf("docker API: HTTP %d: %s", e.Status, strconv.Quote(e.Message))
}

// HostConfig is the part of the daemon's HostConfig the broker sets. The bool
// fields that widen privilege are omitted unless true, so a profile never sends
// Privileged:false and a reader of a captured request sees only what matters.
type HostConfig struct {
	Binds          []string          `json:"Binds,omitempty"`
	NetworkMode    string            `json:"NetworkMode,omitempty"`
	CapDrop        []string          `json:"CapDrop,omitempty"`
	CapAdd         []string          `json:"CapAdd,omitempty"`
	SecurityOpt    []string          `json:"SecurityOpt,omitempty"`
	AutoRemove     bool              `json:"AutoRemove,omitempty"`
	Privileged     bool              `json:"Privileged,omitempty"`
	ReadonlyRootfs bool              `json:"ReadonlyRootfs,omitempty"`
	Memory         int64             `json:"Memory,omitempty"`
	NanoCPUs       int64             `json:"NanoCpus,omitempty"`
	PidsLimit      int64             `json:"PidsLimit,omitempty"`
	Tmpfs          map[string]string `json:"Tmpfs,omitempty"`
}

// CreateRequest is a container create call. Name goes into the query string,
// everything else into the body.
type CreateRequest struct {
	Name       string            `json:"-"`
	Image      string            `json:"Image"`
	User       string            `json:"User,omitempty"`
	WorkingDir string            `json:"WorkingDir,omitempty"`
	Entrypoint []string          `json:"Entrypoint,omitempty"`
	Cmd        []string          `json:"Cmd,omitempty"`
	Env        []string          `json:"Env,omitempty"`
	Labels     map[string]string `json:"Labels,omitempty"`
	HostConfig HostConfig        `json:"HostConfig"`
}

// Container is the part of a listed container the broker reads.
type Container struct {
	ID      string
	Name    string
	Created time.Time
	State   string
	Labels  map[string]string
}

// do sends one request and returns the status and the bounded body. A non-2xx
// status is an *APIError except where the caller listed it in tolerated.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body []byte, tolerated ...int) ([]byte, int, error) {
	return c.send(ctx, c.http, method, path, query, body, tolerated...)
}

func (c *Client) send(ctx context.Context, hc *http.Client, method, path string, query url.Values, body []byte, tolerated ...int) ([]byte, int, error) {
	u := "http://docker/" + APIVersion + path
	if path == "/_ping" {
		u = "http://docker" + path
	}
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("docker %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("docker %s %s: %w", method, path, err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return data, resp.StatusCode, nil
	}
	for _, ok := range tolerated {
		if resp.StatusCode == ok {
			return data, resp.StatusCode, nil
		}
	}
	return nil, resp.StatusCode, &APIError{Status: resp.StatusCode, Message: truncate(errorMessage(data), maxMessage)}
}

// errorMessage is the daemon's {"message": ...}, or the raw body when it is not.
func errorMessage(data []byte) string {
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(data, &e) == nil && e.Message != "" {
		return e.Message
	}
	return string(data)
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// Ping proves a Docker daemon answers on the socket. The body must be "OK": a
// different service squatting on the path must not read as a daemon.
func (c *Client) Ping(ctx context.Context) error {
	data, _, err := c.do(ctx, http.MethodGet, "/_ping", nil, nil)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(data)) != "OK" {
		return fmt.Errorf("docker ping on %s: unexpected reply %q", c.socketPath, truncate(string(data), 40))
	}
	return nil
}

// Create creates (does not start) a container and returns its id.
func (c *Client) Create(ctx context.Context, r CreateRequest) (string, error) {
	if !nameRe.MatchString(r.Name) {
		return "", fmt.Errorf("docker create: %q is not a valid container name", r.Name)
	}
	body, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	data, _, err := c.do(ctx, http.MethodPost, "/containers/create", url.Values{"name": {r.Name}}, body)
	if err != nil {
		return "", err
	}
	var reply struct {
		ID string `json:"Id"`
	}
	if err := json.Unmarshal(data, &reply); err != nil || reply.ID == "" {
		return "", errors.New("docker create: reply has no container id")
	}
	return reply.ID, nil
}

// Start starts a created container. 304 (already started) is success.
func (c *Client) Start(ctx context.Context, id string) error {
	if !nameRe.MatchString(id) {
		return fmt.Errorf("docker start: %q is not a valid container id", id)
	}
	_, _, err := c.do(ctx, http.MethodPost, "/containers/"+id+"/start", nil, nil, http.StatusNotModified)
	return err
}

// List returns every container, stopped ones included, that carries all of the
// label selectors ("key=value"). An empty selector list is refused: the broker
// must never enumerate containers it does not manage.
func (c *Client) List(ctx context.Context, labelSelector ...string) ([]Container, error) {
	if len(labelSelector) == 0 {
		return nil, errors.New("docker list: a label selector is required")
	}
	filters, err := json.Marshal(map[string][]string{"label": labelSelector})
	if err != nil {
		return nil, err
	}
	data, _, err := c.do(ctx, http.MethodGet, "/containers/json", url.Values{"all": {"1"}, "filters": {string(filters)}}, nil)
	if err != nil {
		return nil, err
	}
	var reply []struct {
		ID      string            `json:"Id"`
		Names   []string          `json:"Names"`
		Created int64             `json:"Created"`
		State   string            `json:"State"`
		Labels  map[string]string `json:"Labels"`
	}
	if err := json.Unmarshal(data, &reply); err != nil {
		return nil, fmt.Errorf("docker list: reply is not the expected JSON: %w", err)
	}
	out := make([]Container, 0, len(reply))
	for _, r := range reply {
		name := ""
		if len(r.Names) > 0 {
			name = strings.TrimPrefix(r.Names[0], "/")
		}
		out = append(out, Container{ID: r.ID, Name: name, Created: time.Unix(r.Created, 0).UTC(), State: r.State, Labels: r.Labels})
	}
	return out, nil
}

// Remove deletes one container and its anonymous volumes. An unknown id is nil:
// AutoRemove may already have taken it, and cleanup must be repeatable.
func (c *Client) Remove(ctx context.Context, id string, force bool) error {
	if !nameRe.MatchString(id) {
		return fmt.Errorf("docker remove: %q is not a valid container id", id)
	}
	q := url.Values{"v": {"1"}}
	if force {
		q.Set("force", "1")
	}
	_, _, err := c.do(ctx, http.MethodDelete, "/containers/"+id, q, nil, http.StatusNotFound)
	return err
}

// Wait blocks until the container has stopped and returns its exit code. The
// caller's context is the only deadline.
func (c *Client) Wait(ctx context.Context, id string) (int, error) {
	if !nameRe.MatchString(id) {
		return 0, fmt.Errorf("docker wait: %q is not a valid container id", id)
	}
	data, _, err := c.send(ctx, c.long, http.MethodPost, "/containers/"+id+"/wait", url.Values{"condition": {"not-running"}}, nil)
	if err != nil {
		return 0, err
	}
	var reply struct {
		StatusCode *int `json:"StatusCode"`
	}
	if err := json.Unmarshal(data, &reply); err != nil || reply.StatusCode == nil {
		return 0, errors.New("docker wait: reply has no StatusCode")
	}
	return *reply.StatusCode, nil
}

// Logs returns the container's stdout and stderr, interleaved in write order,
// for a container created without a TTY (the daemon then frames each chunk).
func (c *Client) Logs(ctx context.Context, id string) ([]byte, error) {
	if !nameRe.MatchString(id) {
		return nil, fmt.Errorf("docker logs: %q is not a valid container id", id)
	}
	data, _, err := c.do(ctx, http.MethodGet, "/containers/"+id+"/logs", url.Values{"stdout": {"1"}, "stderr": {"1"}}, nil)
	if err != nil {
		return nil, err
	}
	return demuxLogs(data)
}

// demuxLogs strips the 8-byte frame headers ([stream,0,0,0,size big-endian]) of
// the daemon's multiplexed log stream. A stream that is not framed is an error,
// never passed through as if it were output.
func demuxLogs(raw []byte) ([]byte, error) {
	var out []byte
	for len(raw) > 0 {
		if len(raw) < 8 || raw[0] > 2 || raw[1] != 0 || raw[2] != 0 || raw[3] != 0 {
			return nil, errors.New("docker logs: malformed log stream")
		}
		n := int(raw[4])<<24 | int(raw[5])<<16 | int(raw[6])<<8 | int(raw[7])
		if n < 0 || len(raw)-8 < n {
			return nil, errors.New("docker logs: truncated log frame")
		}
		out = append(out, raw[8:8+n]...)
		raw = raw[8+n:]
	}
	return out, nil
}
