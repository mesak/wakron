// Package docker talks to the Docker Engine API over its Unix socket. Only the
// few exec endpoints the scheduler needs are implemented.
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
	"time"
)

var ErrNotFound = errors.New("not found")

type Client struct{ h *http.Client }

func New(sock string) *Client {
	return &Client{&http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		MaxIdleConnsPerHost: 32,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		}}}}
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://docker/v1.44"+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.h.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode == 404 {
		return ErrNotFound
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("docker: %s: %s", resp.Status, bytes.TrimSpace(b))
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

type Container struct {
	ID    string `json:"Id"`
	State struct {
		Running   bool
		Paused    bool
		StartedAt time.Time
	}
}

func (c *Client) Container(ctx context.Context, name string) (Container, error) {
	var x Container
	return x, c.do(ctx, "GET", "/containers/"+url.PathEscape(name)+"/json", nil, &x)
}

// CreateExec only registers the command. Saving the ID before StartExec is what
// lets a restarted scheduler tell "never started" from "started".
func (c *Client) CreateExec(ctx context.Context, container, user string, env, cmd []string) (string, error) {
	var x struct{ Id string }
	err := c.do(ctx, "POST", "/containers/"+url.PathEscape(container)+"/exec", map[string]any{"User": user, "Env": env, "Cmd": cmd}, &x)
	return x.Id, err
}

func (c *Client) StartExec(ctx context.Context, id string) error {
	return c.do(ctx, "POST", "/exec/"+id+"/start", map[string]any{"Detach": true}, nil)
}

type Exec struct {
	Running  bool
	ExitCode *int
	Pid      int
}

func (c *Client) InspectExec(ctx context.Context, id string) (Exec, error) {
	var x Exec
	return x, c.do(ctx, "GET", "/exec/"+id+"/json", nil, &x)
}
