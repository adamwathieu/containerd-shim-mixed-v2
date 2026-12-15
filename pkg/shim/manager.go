//go:build linux

package shim

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/awathieu/containerd-shim-mixed-v2/pkg/config"
	"github.com/awathieu/containerd-shim-mixed-v2/pkg/spec"
	"github.com/containerd/containerd/api/types"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	cshim "github.com/containerd/containerd/v2/pkg/shim"
	"github.com/containerd/log"
)

var groupLabels = []string{
	config.AnnotationCRISandboxID,
	"io.containerd.runc.v2.group",
}

// NewManager returns a containerd shim.Manager for io.containerd.mixed.v2.
func NewManager(name string) cshim.Manager {
	return &manager{name: name}
}

type manager struct {
	name string
}

func (m *manager) Name() string {
	return m.name
}

func (m *manager) Info(ctx context.Context, optionsR io.Reader) (*types.RuntimeInfo, error) {
	return &types.RuntimeInfo{
		Name: m.name,
		Version: &types.RuntimeVersion{
			Version: "0.1.0-poc",
		},
	}, nil
}

func (m *manager) Start(ctx context.Context, id string, opts cshim.StartOpts) (_ cshim.BootstrapParams, retErr error) {
	params := cshim.BootstrapParams{
		Version:  3,
		Protocol: "ttrpc",
	}

	cwd, err := os.Getwd()
	if err != nil {
		return params, err
	}

	// Group all containers in the same Pod under a single containerd-shim-mixed-v2 daemon
	// keyed by io.kubernetes.cri.sandbox-id so the shim retains Pod-level routing policy.
	grouping := id
	if s, err := spec.ReadSpec(cwd); err == nil && s.Annotations != nil {
		for _, label := range groupLabels {
			if g, ok := s.Annotations[label]; ok && g != "" {
				grouping = g
				break
			}
		}
	}

	// Use a "mixed-" prefix so our socket path never collides with the child
	// containerd-shim-runc-v2 daemon that hashes the same grouping ID.
	address, err := cshim.SocketAddress(ctx, opts.Address, "mixed-"+grouping, false)
	if err != nil {
		return params, err
	}

	socket, err := cshim.NewSocket(address)
	if err != nil {
		if !cshim.SocketEaddrinuse(err) {
			return params, fmt.Errorf("create mixed shim socket: %w", err)
		}
		if !opts.Debug && cshim.CanConnect(address) {
			params.Address = address
			return params, nil
		}
		if err := cshim.RemoveSocket(address); err != nil {
			return params, fmt.Errorf("remove stale mixed shim socket: %w", err)
		}
		if socket, err = cshim.NewSocket(address); err != nil {
			return params, fmt.Errorf("create mixed shim socket retry: %w", err)
		}
	}
	f, err := socket.File()
	if err != nil {
		_ = socket.Close()
		_ = cshim.RemoveSocket(address)
		return params, err
	}
	defer f.Close()
	defer func() {
		if retErr != nil {
			_ = socket.Close()
			_ = cshim.RemoveSocket(address)
		}
	}()

	cmd, err := newDaemonCommand(ctx, id, opts)
	if err != nil {
		return params, err
	}
	cmd.ExtraFiles = append(cmd.ExtraFiles, f)

	if err := cmd.Start(); err != nil {
		return params, fmt.Errorf("start mixed shim daemon: %w", err)
	}
	defer func() {
		if retErr != nil {
			_ = cmd.Process.Kill()
		}
	}()

	if err := os.WriteFile("address", []byte(address), 0600); err != nil {
		return params, err
	}

	params.Address = address
	return params, nil
}

func (m *manager) Stop(ctx context.Context, id string) (cshim.StopStatus, error) {
	// Best-effort cleanup if containerd invokes `delete` directly on a crashed shim.
	log.G(ctx).WithField("id", id).Debug("mixed shim Stop called")
	return cshim.StopStatus{
		ExitedAt:   time.Now(),
		ExitStatus: 128 + int(syscall.SIGKILL),
	}, nil
}

func newDaemonCommand(ctx context.Context, id string, opts cshim.StartOpts) (*exec.Cmd, error) {
	ns, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return nil, err
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}

	args := []string{
		"-namespace", ns,
		"-id", id,
		"-address", opts.Address,
	}
	if opts.Debug {
		args = append(args, "-debug")
	}

	cmd := exec.Command(self, args...)
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(),
		"GOMAXPROCS=4",
		"OTEL_SERVICE_NAME=containerd-shim-mixed-v2",
	)
	if opts.TTRPCAddress != "" {
		cmd.Env = append(cmd.Env, "TTRPC_ADDRESS="+opts.TTRPCAddress)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
	return cmd, nil
}

// helper used by plugin.go to detect ErrAlreadyExists cleanly if needed.
var _ = errors.Is
