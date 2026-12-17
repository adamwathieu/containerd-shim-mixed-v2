//go:build linux

package shim

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/awathieu/containerd-shim-mixed-v2/pkg/child"
	"github.com/awathieu/containerd-shim-mixed-v2/pkg/config"
	"github.com/awathieu/containerd-shim-mixed-v2/pkg/netns"
	"github.com/awathieu/containerd-shim-mixed-v2/pkg/spec"
	"github.com/containerd/containerd/api/types"
	task "github.com/containerd/containerd/api/runtime/task/v3"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	runcoptions "github.com/containerd/containerd/api/types/runc/options"
	runtimeoptions "github.com/containerd/containerd/api/types/runtimeoptions/v1"
	"github.com/containerd/containerd/v2/pkg/shutdown"
	"github.com/containerd/errdefs"
	"github.com/containerd/errdefs/pkg/errgrpc"
	"github.com/containerd/log"
	"github.com/containerd/ttrpc"
	"github.com/containerd/typeurl/v2"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
)

const stateRootDir = "/run/mixed-shim"

type sandboxedContainer struct {
	containerID  string
	csbID        string
	netNSPath    string
	podNetNSPath string
	proxyPodIf   string
	workDir      string
	logFifo      *os.File
	client       *child.Client
}

// Service implements containerd.task.v3.Task by multiplexing containers within a
// single Pod across two backends:
//   - PodSandbox + unsandboxed containers -> child containerd-shim-runc-v2
//   - Sandboxed containers                -> per-container child containerd-shim-kata-v2
//                                            with an isolated loopback-only netns
type Service struct {
	mu sync.RWMutex

	namespace      string
	containerdAddr string
	ttrpcAddr      string
	publishBinary  string
	sd             shutdown.Service

	podID          string
	podHostname    string
	podNetNSPath   string
	podAnnotations map[string]string
	podSpec        *specs.Spec
	podRootfs      []*types.Mount
	podPolicy      config.PodPolicy

	runcClient *child.Client
	routes     map[string]*child.Client       // containerID -> backend client (runc or kata)
	kataBoxes  map[string]*sandboxedContainer // containerID -> container-scoped Kata microVM
}

// NewService creates a new multiplexing Task service for a Pod.
func NewService(ctx context.Context, containerdAddr, publishBinary string, sd shutdown.Service) (*Service, error) {
	ns, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return nil, err
	}
	return &Service{
		namespace:      ns,
		containerdAddr: containerdAddr,
		ttrpcAddr:      os.Getenv("TTRPC_ADDRESS"),
		publishBinary:  publishBinary,
		sd:             sd,
		podPolicy:      config.ParsePodPolicy(nil, ""),
		routes:         make(map[string]*child.Client),
		kataBoxes:      make(map[string]*sandboxedContainer),
	}, nil
}

// RegisterTTRPC registers this service on the shim's ttrpc server.
func (s *Service) RegisterTTRPC(server *ttrpc.Server) error {
	task.RegisterTTRPCTaskService(server, s)
	return nil
}

func (s *Service) extractKataConfigPath(opts *anypb.Any) string {
	if opts == nil {
		return ""
	}
	v, err := typeurl.UnmarshalAny(opts)
	if err != nil {
		return ""
	}
	if ro, ok := v.(*runtimeoptions.Options); ok && ro.ConfigPath != "" {
		return ro.ConfigPath
	}
	return ""
}

func (s *Service) ensureRuncChild(ctx context.Context, id, bundle string) (*child.Client, error) {
	s.mu.Lock()
	if s.runcClient != nil {
		c := s.runcClient
		s.mu.Unlock()
		return c, nil
	}
	s.mu.Unlock()

	c, err := child.Start(ctx, child.StartOpts{
		Binary:         config.ResolveRuncShimBinary(),
		Namespace:      s.namespace,
		ID:             id,
		Bundle:         bundle,
		ContainerdAddr: s.containerdAddr,
		TTRPCAddr:      s.ttrpcAddr,
		PublishBinary:  s.publishBinary,
	})
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	if s.runcClient == nil {
		s.runcClient = c
	} else {
		_ = c.Close()
		c = s.runcClient
	}
	s.mu.Unlock()
	return c, nil
}

func (s *Service) routeFor(id string) (*child.Client, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if c, ok := s.routes[id]; ok && c != nil {
		return c, nil
	}
	if s.runcClient != nil {
		return s.runcClient, nil
	}
	return nil, errgrpc.ToGRPCf(errdefs.ErrNotFound, "no backend shim found for task %q", id)
}

func (s *Service) Create(ctx context.Context, req *task.CreateTaskRequest) (*task.CreateTaskResponse, error) {
	ociSpec, err := spec.ReadSpec(req.Bundle)
	if err != nil {
		return nil, errgrpc.ToGRPCf(errdefs.ErrInvalidArgument, "read bundle spec: %v", err)
	}

	ann := ociSpec.Annotations
	isPodSandbox := ann[config.AnnotationCRIContainerType] == "sandbox"

	if isPodSandbox {
		kataCfg := s.extractKataConfigPath(req.Options)
		policy := config.ParsePodPolicy(ann, kataCfg)

		s.mu.Lock()
		s.podID = req.ID
		s.podHostname = ociSpec.Hostname
		s.podAnnotations = ann
		s.podSpec = ociSpec
		s.podRootfs = req.Rootfs
		s.podPolicy = policy
		s.mu.Unlock()

		log.G(ctx).Infof("mixed-shim: PodSandbox %s (hostname=%s, sandbox-containers=%v, kata-config=%s)",
			req.ID, ociSpec.Hostname, policy.SandboxContainers, policy.KataConfigPath)

		runcClient, err := s.ensureRuncChild(ctx, req.ID, req.Bundle)
		if err != nil {
			return nil, err
		}
		// Strip runtimeoptions/v1.Options (Kata ConfigPath) before forwarding to runc shim,
		// and enable SystemdCgroup when the OCI spec uses a systemd cgroupsPath.
		runcReq := cloneCreateReqForRunc(req, ociSpec)
		resp, err := runcClient.Create(ctx, runcReq)
		if err != nil {
			return nil, err
		}
		podNetNS := extractNetNSPath(ociSpec)
		if podNetNS == "" && resp.Pid > 0 {
			podNetNS = fmt.Sprintf("/proc/%d/ns/net", resp.Pid)
		}
		s.mu.Lock()
		s.podNetNSPath = podNetNS
		s.routes[req.ID] = runcClient
		s.mu.Unlock()
		return resp, nil
	}

	s.mu.RLock()
	policy := s.podPolicy
	podHostname := s.podHostname
	podNetNSPath := s.podNetNSPath
	podAnnotations := s.podAnnotations
	podSpec := s.podSpec
	podRootfs := s.podRootfs
	s.mu.RUnlock()

	if !policy.ShouldSandboxContainer(ann) {
		log.G(ctx).Infof("mixed-shim: routing container %s (%s) -> runc",
			req.ID, ann[config.AnnotationCRIContainerName])
		runcClient, err := s.ensureRuncChild(ctx, req.ID, req.Bundle)
		if err != nil {
			return nil, err
		}
		runcReq := cloneCreateReqForRunc(req, ociSpec)
		resp, err := runcClient.Create(ctx, runcReq)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.routes[req.ID] = runcClient
		s.mu.Unlock()
		return resp, nil
	}

	// Sandboxed container -> spin up a dedicated, container-scoped Kata microVM
	// with an isolated loopback-only network namespace (0 Pod IPs, no CNI).
	log.G(ctx).Infof("mixed-shim: routing container %s (%s) -> Kata microVM (config=%s)",
		req.ID, ann[config.AnnotationCRIContainerName], policy.KataConfigPath)

	shortID := req.ID
	if len(shortID) > 16 {
		shortID = shortID[:16]
	}
	csbID := "csb-" + shortID
	workDir := filepath.Join(stateRootDir, req.ID)
	sandboxBundle := filepath.Join(workDir, "sandbox")
	containerBundle := filepath.Join(workDir, "container")

	cleanupOnErr := true
	var nsPath string
	var proxyPodIf string
	var logFifo *os.File
	var kataClient *child.Client
	defer func() {
		if !cleanupOnErr {
			return
		}
		if kataClient != nil {
			dctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, _ = kataClient.Shutdown(dctx, &task.ShutdownRequest{ID: csbID})
			_ = kataClient.Close()
		}
		if logFifo != nil {
			_ = logFifo.Close()
		}
		if proxyPodIf != "" {
			_ = netns.DetachProxyVeth(podNetNSPath, proxyPodIf)
		}
		if nsPath != "" {
			_ = netns.Remove(nsPath)
		}
		_ = os.RemoveAll(workDir)
	}()

	// 1. Create isolated loopback-only Linux netns (no CNI, no eth0).
	nsPath, err = netns.CreateIsolatedLoopback("mixed-" + shortID)
	if err != nil {
		return nil, fmt.Errorf("create isolated netns: %w", err)
	}

	// 1b. Optionally wire a point-to-point /30 veth between the parent Pod's
	// netns (169.254.200.1/30) and this isolated netns (eth0 = 169.254.200.2/30,
	// no default route) so the Kata microVM can reach an unsandboxed proxy
	// sidecar in the same Pod while remaining air-gapped from the cluster.
	if policy.ProxyVeth {
		proxyPodIf = netns.PodIfName(shortID)
		if err := netns.AttachProxyVeth(podNetNSPath, nsPath, proxyPodIf); err != nil {
			return nil, fmt.Errorf("attach proxy veth (%s <-> %s): %w", podNetNSPath, nsPath, err)
		}
		log.G(ctx).Infof("mixed-shim: wired /30 proxy veth %s (%s/30) <-> %s (%s/30) for container %s",
			proxyPodIf, netns.DefaultProxyPodIP, netns.DefaultSandboxIfName, netns.DefaultProxySandboxIP, req.ID)
	}

	// 2. Write container-scoped Kata sandbox bundle (pause rootfs + isolated netns + Pod hostname).
	if err := os.MkdirAll(filepath.Join(sandboxBundle, "rootfs"), 0755); err != nil {
		return nil, fmt.Errorf("mkdir sandbox rootfs: %w", err)
	}
	// Go containerd v1.7 shims (including GKE COS's containerd-shim-kata-v2) require
	// a "log" FIFO inside the bundle directory; open O_RDWR so writes never block.
	logFifoPath := filepath.Join(sandboxBundle, "log")
	if err := unix.Mkfifo(logFifoPath, 0600); err != nil && !os.IsExist(err) {
		return nil, fmt.Errorf("mkfifo %s: %w", logFifoPath, err)
	}
	logFifo, err = os.OpenFile(logFifoPath, os.O_RDWR|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, fmt.Errorf("open log fifo %s: %w", logFifoPath, err)
	}
	csbSpec := spec.BuildContainerSandboxSpec(csbID, podHostname, nsPath, podAnnotations, podSpec)
	if err := spec.WriteSpec(sandboxBundle, csbSpec); err != nil {
		return nil, fmt.Errorf("write sandbox spec: %w", err)
	}

	// 3. Spawn upstream containerd-shim-kata-v2 for this container-scoped sandbox.
	// Note: Kata 4.x runtime-rs rejects KATA_CONF_FILE env and reads ConfigPath
	// exclusively from CreateTaskRequest.Options (runtimeoptions/v1.Options).
	kataClient, err = child.Start(ctx, child.StartOpts{
		Binary:         config.ResolveKataShimBinary(),
		Namespace:      s.namespace,
		ID:             csbID,
		Bundle:         sandboxBundle,
		ContainerdAddr: s.containerdAddr,
		TTRPCAddr:      s.ttrpcAddr,
		PublishBinary:  s.publishBinary,
	})
	if err != nil {
		return nil, fmt.Errorf("start child kata shim: %w", err)
	}

	// 4. Create & Start the container-scoped Kata sandbox (boots Cloud Hypervisor microVM).
	kataOptsAny, err := typeurl.MarshalAnyToProto(&runtimeoptions.Options{
		ConfigPath: policy.KataConfigPath,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal kata runtime options: %w", err)
	}
	if _, err := kataClient.Create(ctx, &task.CreateTaskRequest{
		ID:      csbID,
		Bundle:  sandboxBundle,
		Rootfs:  podRootfs,
		Options: kataOptsAny,
	}); err != nil {
		return nil, fmt.Errorf("kata Create(sandbox=%s): %w", csbID, err)
	}
	if _, err := kataClient.Start(ctx, &task.StartRequest{ID: csbID}); err != nil {
		return nil, fmt.Errorf("kata Start(sandbox=%s): %w", csbID, err)
	}

	// 5. Rewrite container OCI spec to target csbID + isolated netns (preserving /workspace bind mounts).
	if err := os.MkdirAll(filepath.Join(containerBundle, "rootfs"), 0755); err != nil {
		return nil, fmt.Errorf("mkdir container rootfs: %w", err)
	}
	rewrittenSpec := spec.RewriteContainerSpec(ociSpec, csbID, podHostname, nsPath, policy.StripSAToken)
	if err := spec.WriteSpec(containerBundle, rewrittenSpec); err != nil {
		return nil, fmt.Errorf("write rewritten container spec: %w", err)
	}

	// 6. Create the actual workload container inside the Kata microVM.
	kataCreateReq := &task.CreateTaskRequest{
		ID:               req.ID,
		Bundle:           containerBundle,
		Rootfs:           req.Rootfs,
		Terminal:         req.Terminal,
		Stdin:            req.Stdin,
		Stdout:           req.Stdout,
		Stderr:           req.Stderr,
		Checkpoint:       req.Checkpoint,
		ParentCheckpoint: req.ParentCheckpoint,
		Options:          kataOptsAny,
	}
	resp, err := kataClient.Create(ctx, kataCreateReq)
	if err != nil {
		return nil, fmt.Errorf("kata Create(container=%s): %w", req.ID, err)
	}

	cleanupOnErr = false
	s.mu.Lock()
	s.routes[req.ID] = kataClient
	s.kataBoxes[req.ID] = &sandboxedContainer{
		containerID:  req.ID,
		csbID:        csbID,
		netNSPath:    nsPath,
		podNetNSPath: podNetNSPath,
		proxyPodIf:   proxyPodIf,
		workDir:      workDir,
		logFifo:      logFifo,
		client:       kataClient,
	}
	s.mu.Unlock()

	log.G(ctx).Infof("mixed-shim: container %s running inside Kata microVM %s (netns=%s)", req.ID, csbID, nsPath)
	return resp, nil
}

func (s *Service) teardownKataBox(ctx context.Context, box *sandboxedContainer) {
	if box == nil {
		return
	}
	log.G(ctx).Infof("mixed-shim: tearing down Kata microVM %s for container %s", box.csbID, box.containerID)
	dctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if box.client != nil {
		_, _ = box.client.Kill(dctx, &task.KillRequest{
			ID:     box.csbID,
			Signal: uint32(syscall.SIGKILL),
			All:    true,
		})
		_, _ = box.client.Delete(dctx, &task.DeleteRequest{ID: box.csbID})
		_, _ = box.client.Shutdown(dctx, &task.ShutdownRequest{ID: box.csbID})
		_ = box.client.Close()
	}
	if box.logFifo != nil {
		_ = box.logFifo.Close()
	}
	if box.proxyPodIf != "" {
		if err := netns.DetachProxyVeth(box.podNetNSPath, box.proxyPodIf); err != nil {
			log.G(ctx).WithError(err).Warnf("mixed-shim: detach proxy veth %s", box.proxyPodIf)
		}
	}
	if err := netns.Remove(box.netNSPath); err != nil {
		log.G(ctx).WithError(err).Warnf("mixed-shim: remove netns %s", box.netNSPath)
	}
	_ = os.RemoveAll(box.workDir)
}

func extractNetNSPath(s *specs.Spec) string {
	if s == nil || s.Linux == nil {
		return ""
	}
	for _, ns := range s.Linux.Namespaces {
		if ns.Type == specs.NetworkNamespace && ns.Path != "" {
			return ns.Path
		}
	}
	return ""
}

func (s *Service) Delete(ctx context.Context, req *task.DeleteRequest) (*task.DeleteResponse, error) {
	c, err := s.routeFor(req.ID)
	if err != nil {
		return nil, err
	}
	resp, err := c.Delete(ctx, req)
	if err != nil {
		return nil, err
	}

	// Only tear down the container-scoped Kata microVM when the container itself
	// (not an exec process) is deleted.
	if req.ExecID == "" {
		s.mu.Lock()
		box := s.kataBoxes[req.ID]
		delete(s.kataBoxes, req.ID)
		delete(s.routes, req.ID)
		s.mu.Unlock()

		if box != nil {
			s.teardownKataBox(ctx, box)
		}
	}
	return resp, nil
}

func (s *Service) Shutdown(ctx context.Context, req *task.ShutdownRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	boxes := make([]*sandboxedContainer, 0, len(s.kataBoxes))
	for id, box := range s.kataBoxes {
		boxes = append(boxes, box)
		delete(s.kataBoxes, id)
	}
	runcClient := s.runcClient
	s.runcClient = nil
	s.routes = make(map[string]*child.Client)
	s.mu.Unlock()

	for _, box := range boxes {
		s.teardownKataBox(ctx, box)
	}
	if runcClient != nil {
		_, _ = runcClient.Shutdown(ctx, req)
		_ = runcClient.Close()
	}
	s.sd.Shutdown()
	return &emptypb.Empty{}, nil
}

// Straightforward 1:1 Task RPC proxies.

func (s *Service) State(ctx context.Context, req *task.StateRequest) (*task.StateResponse, error) {
	c, err := s.routeFor(req.ID)
	if err != nil {
		return nil, err
	}
	return c.State(ctx, req)
}

func (s *Service) Start(ctx context.Context, req *task.StartRequest) (*task.StartResponse, error) {
	c, err := s.routeFor(req.ID)
	if err != nil {
		return nil, err
	}
	return c.Start(ctx, req)
}

func (s *Service) Pids(ctx context.Context, req *task.PidsRequest) (*task.PidsResponse, error) {
	c, err := s.routeFor(req.ID)
	if err != nil {
		return nil, err
	}
	return c.Pids(ctx, req)
}

func (s *Service) Pause(ctx context.Context, req *task.PauseRequest) (*emptypb.Empty, error) {
	c, err := s.routeFor(req.ID)
	if err != nil {
		return nil, err
	}
	return c.Pause(ctx, req)
}

func (s *Service) Resume(ctx context.Context, req *task.ResumeRequest) (*emptypb.Empty, error) {
	c, err := s.routeFor(req.ID)
	if err != nil {
		return nil, err
	}
	return c.Resume(ctx, req)
}

func (s *Service) Checkpoint(ctx context.Context, req *task.CheckpointTaskRequest) (*emptypb.Empty, error) {
	c, err := s.routeFor(req.ID)
	if err != nil {
		return nil, err
	}
	return c.Checkpoint(ctx, req)
}

func (s *Service) Kill(ctx context.Context, req *task.KillRequest) (*emptypb.Empty, error) {
	c, err := s.routeFor(req.ID)
	if err != nil {
		return nil, err
	}
	return c.Kill(ctx, req)
}

func (s *Service) Exec(ctx context.Context, req *task.ExecProcessRequest) (*emptypb.Empty, error) {
	c, err := s.routeFor(req.ID)
	if err != nil {
		return nil, err
	}
	return c.Exec(ctx, req)
}

func (s *Service) ResizePty(ctx context.Context, req *task.ResizePtyRequest) (*emptypb.Empty, error) {
	c, err := s.routeFor(req.ID)
	if err != nil {
		return nil, err
	}
	return c.ResizePty(ctx, req)
}

func (s *Service) CloseIO(ctx context.Context, req *task.CloseIORequest) (*emptypb.Empty, error) {
	c, err := s.routeFor(req.ID)
	if err != nil {
		return nil, err
	}
	return c.CloseIO(ctx, req)
}

func (s *Service) Update(ctx context.Context, req *task.UpdateTaskRequest) (*emptypb.Empty, error) {
	c, err := s.routeFor(req.ID)
	if err != nil {
		return nil, err
	}
	return c.Update(ctx, req)
}

func (s *Service) Wait(ctx context.Context, req *task.WaitRequest) (*task.WaitResponse, error) {
	c, err := s.routeFor(req.ID)
	if err != nil {
		return nil, err
	}
	return c.Wait(ctx, req)
}

func (s *Service) Stats(ctx context.Context, req *task.StatsRequest) (*task.StatsResponse, error) {
	c, err := s.routeFor(req.ID)
	if err != nil {
		return nil, err
	}
	return c.Stats(ctx, req)
}

func (s *Service) Connect(ctx context.Context, req *task.ConnectRequest) (*task.ConnectResponse, error) {
	c, err := s.routeFor(req.ID)
	if err != nil {
		return nil, err
	}
	return c.Connect(ctx, req)
}

func cloneCreateReqForRunc(req *task.CreateTaskRequest, ociSpec *specs.Spec) *task.CreateTaskRequest {
	var opts *anypb.Any
	if ociSpec != nil && ociSpec.Linux != nil && strings.Contains(ociSpec.Linux.CgroupsPath, ":") {
		opts, _ = typeurl.MarshalAnyToProto(&runcoptions.Options{
			SystemdCgroup: true,
		})
	}
	return &task.CreateTaskRequest{
		ID:               req.ID,
		Bundle:           req.Bundle,
		Rootfs:           req.Rootfs,
		Terminal:         req.Terminal,
		Stdin:            req.Stdin,
		Stdout:           req.Stdout,
		Stderr:           req.Stderr,
		Checkpoint:       req.Checkpoint,
		ParentCheckpoint: req.ParentCheckpoint,
		Options:          opts,
	}
}
