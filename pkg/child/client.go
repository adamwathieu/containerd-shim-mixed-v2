//go:build linux

package child

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"time"

	task "github.com/containerd/containerd/api/runtime/task/v3"
	"github.com/containerd/containerd/v2/pkg/shim"
	"github.com/containerd/ttrpc"
	"google.golang.org/protobuf/types/known/emptypb"
)

// Client wraps a ttrpc connection to a child containerd shim (v2 or v3).
// Because containerd.task.v2.Task and containerd.task.v3.Task share identical
// protobuf wire definitions, a single Client speaks both protocol versions
// by selecting the appropriate ttrpc service name.
type Client struct {
	Address     string
	Version     int
	ServiceName string
	conn        net.Conn
	ttrpcClient *ttrpc.Client
}

// StartOpts configures how a child shim binary is launched.
type StartOpts struct {
	Binary          string
	Namespace       string
	ID              string
	Bundle          string
	ContainerdAddr  string
	TTRPCAddr       string
	PublishBinary   string
	ExtraEnv        []string
	Debug           bool
}

// Start invokes `<binary> ... start` in opts.Bundle, parses the returned
// BootstrapParams (JSON for v3 shims, raw unix:// address for v2 shims),
// and dials the child shim's ttrpc socket.
func Start(ctx context.Context, opts StartOpts) (*Client, error) {
	args := []string{
		"-namespace", opts.Namespace,
		"-id", opts.ID,
		"-address", opts.ContainerdAddr,
	}
	if opts.PublishBinary != "" {
		args = append(args, "-publish-binary", opts.PublishBinary)
	}
	if opts.Debug {
		args = append(args, "-debug")
	}
	args = append(args, "start")

	cmd := exec.CommandContext(ctx, opts.Binary, args...)
	cmd.Dir = opts.Bundle
	cmd.Env = append(os.Environ(), opts.ExtraEnv...)
	if opts.TTRPCAddr != "" {
		cmd.Env = append(cmd.Env, "TTRPC_ADDRESS="+opts.TTRPCAddr)
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("start child shim %s (id=%s): %w (stderr: %s)",
			opts.Binary, opts.ID, err, strings.TrimSpace(stderr.String()))
	}

	raw := strings.TrimSpace(stdout.String())
	if raw == "" {
		return nil, fmt.Errorf("child shim %s returned empty bootstrap output", opts.Binary)
	}

	var addr string
	version := 2
	if strings.HasPrefix(raw, "{") {
		var bp shim.BootstrapParams
		if err := json.Unmarshal([]byte(raw), &bp); err != nil {
			return nil, fmt.Errorf("parse bootstrap JSON from %s (%q): %w", opts.Binary, raw, err)
		}
		addr = bp.Address
		if bp.Version > 0 {
			version = bp.Version
		}
	} else {
		addr = raw
		version = 2
	}

	return Dial(addr, version)
}

// Dial connects to an already-running child shim socket at addr.
func Dial(addr string, version int) (*Client, error) {
	conn, err := dialShimAddress(addr)
	if err != nil {
		return nil, fmt.Errorf("dial child shim %s: %w", addr, err)
	}
	svcName := "containerd.task.v2.Task"
	if version >= 3 {
		svcName = "containerd.task.v3.Task"
	}
	return &Client{
		Address:     addr,
		Version:     version,
		ServiceName: svcName,
		conn:        conn,
		ttrpcClient: ttrpc.NewClient(conn),
	}, nil
}

func dialShimAddress(addr string) (net.Conn, error) {
	// Handle both unix:///path and abstract sockets (unix://\x00... or \x00...).
	network := "unix"
	target := addr
	if strings.HasPrefix(target, "unix://") {
		target = strings.TrimPrefix(target, "unix://")
	}
	// Retry briefly in case the child shim is still binding its listener.
	var lastErr error
	for i := 0; i < 20; i++ {
		conn, err := net.DialTimeout(network, target, 2*time.Second)
		if err == nil {
			return conn, nil
		}
		lastErr = err
		time.Sleep(50 * time.Millisecond)
	}
	return nil, lastErr
}

// Close closes the underlying ttrpc client and socket connection.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	if c.ttrpcClient != nil {
		_ = c.ttrpcClient.Close()
	}
	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}

// Task RPC forwarding methods implementing task.TTRPCTaskService.

func (c *Client) State(ctx context.Context, req *task.StateRequest) (*task.StateResponse, error) {
	var resp task.StateResponse
	if err := c.ttrpcClient.Call(ctx, c.ServiceName, "State", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) Create(ctx context.Context, req *task.CreateTaskRequest) (*task.CreateTaskResponse, error) {
	var resp task.CreateTaskResponse
	if err := c.ttrpcClient.Call(ctx, c.ServiceName, "Create", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) Start(ctx context.Context, req *task.StartRequest) (*task.StartResponse, error) {
	var resp task.StartResponse
	if err := c.ttrpcClient.Call(ctx, c.ServiceName, "Start", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) Delete(ctx context.Context, req *task.DeleteRequest) (*task.DeleteResponse, error) {
	var resp task.DeleteResponse
	if err := c.ttrpcClient.Call(ctx, c.ServiceName, "Delete", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) Pids(ctx context.Context, req *task.PidsRequest) (*task.PidsResponse, error) {
	var resp task.PidsResponse
	if err := c.ttrpcClient.Call(ctx, c.ServiceName, "Pids", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) Pause(ctx context.Context, req *task.PauseRequest) (*emptypb.Empty, error) {
	var resp emptypb.Empty
	if err := c.ttrpcClient.Call(ctx, c.ServiceName, "Pause", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) Resume(ctx context.Context, req *task.ResumeRequest) (*emptypb.Empty, error) {
	var resp emptypb.Empty
	if err := c.ttrpcClient.Call(ctx, c.ServiceName, "Resume", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) Checkpoint(ctx context.Context, req *task.CheckpointTaskRequest) (*emptypb.Empty, error) {
	var resp emptypb.Empty
	if err := c.ttrpcClient.Call(ctx, c.ServiceName, "Checkpoint", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) Kill(ctx context.Context, req *task.KillRequest) (*emptypb.Empty, error) {
	var resp emptypb.Empty
	if err := c.ttrpcClient.Call(ctx, c.ServiceName, "Kill", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) Exec(ctx context.Context, req *task.ExecProcessRequest) (*emptypb.Empty, error) {
	var resp emptypb.Empty
	if err := c.ttrpcClient.Call(ctx, c.ServiceName, "Exec", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) ResizePty(ctx context.Context, req *task.ResizePtyRequest) (*emptypb.Empty, error) {
	var resp emptypb.Empty
	if err := c.ttrpcClient.Call(ctx, c.ServiceName, "ResizePty", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) CloseIO(ctx context.Context, req *task.CloseIORequest) (*emptypb.Empty, error) {
	var resp emptypb.Empty
	if err := c.ttrpcClient.Call(ctx, c.ServiceName, "CloseIO", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) Update(ctx context.Context, req *task.UpdateTaskRequest) (*emptypb.Empty, error) {
	var resp emptypb.Empty
	if err := c.ttrpcClient.Call(ctx, c.ServiceName, "Update", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) Wait(ctx context.Context, req *task.WaitRequest) (*task.WaitResponse, error) {
	var resp task.WaitResponse
	if err := c.ttrpcClient.Call(ctx, c.ServiceName, "Wait", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) Stats(ctx context.Context, req *task.StatsRequest) (*task.StatsResponse, error) {
	var resp task.StatsResponse
	if err := c.ttrpcClient.Call(ctx, c.ServiceName, "Stats", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) Connect(ctx context.Context, req *task.ConnectRequest) (*task.ConnectResponse, error) {
	var resp task.ConnectResponse
	if err := c.ttrpcClient.Call(ctx, c.ServiceName, "Connect", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) Shutdown(ctx context.Context, req *task.ShutdownRequest) (*emptypb.Empty, error) {
	var resp emptypb.Empty
	if err := c.ttrpcClient.Call(ctx, c.ServiceName, "Shutdown", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}
