package spec

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/awathieu/containerd-shim-mixed-v2/pkg/config"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

const saTokenMountPrefix = "/var/run/secrets/kubernetes.io/serviceaccount"

// ReadSpec reads and unmarshals config.json from an OCI bundle directory.
func ReadSpec(bundleDir string) (*specs.Spec, error) {
	data, err := os.ReadFile(filepath.Join(bundleDir, "config.json"))
	if err != nil {
		return nil, fmt.Errorf("read config.json in %s: %w", bundleDir, err)
	}
	var s specs.Spec
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("unmarshal config.json in %s: %w", bundleDir, err)
	}
	return &s, nil
}

// WriteSpec marshals and writes an OCI spec to <bundleDir>/config.json.
func WriteSpec(bundleDir string, s *specs.Spec) error {
	if err := os.MkdirAll(bundleDir, 0755); err != nil {
		return fmt.Errorf("mkdir %s: %w", bundleDir, err)
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config.json: %w", err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), data, 0644); err != nil {
		return fmt.Errorf("write config.json in %s: %w", bundleDir, err)
	}
	return nil
}

// BuildContainerSandboxSpec creates an OCI config.json for a container-scoped
// Kata sandbox (microVM) using an isolated loopback-only network namespace and
// preserving the parent Pod's hostname. When parentSpec is non-nil, it clones
// the parent PodSandbox's containerd-generated OCI spec (preserving /proc, /dev,
// capabilities, resources, and /pause) and rewrites its sandbox-id and netns.
func BuildContainerSandboxSpec(csbID, podHostname, isolatedNetNSPath string, parentAnnotations map[string]string, parentSpec ...*specs.Spec) *specs.Spec {
	ann := make(map[string]string)
	for k, v := range parentAnnotations {
		// Forward Kata-specific annotations if present on the Pod.
		if strings.HasPrefix(k, "io.katacontainers.") {
			ann[k] = v
		}
	}
	ann[config.AnnotationCRIContainerType] = "sandbox"
	ann[config.AnnotationCRISandboxID] = csbID
	if podName := parentAnnotations[config.AnnotationCRISandboxName]; podName != "" {
		ann[config.AnnotationCRISandboxName] = podName
	}

	if len(parentSpec) > 0 && parentSpec[0] != nil {
		raw, _ := json.Marshal(parentSpec[0])
		var out specs.Spec
		_ = json.Unmarshal(raw, &out)
		out.Annotations = ann
		if podHostname != "" {
			out.Hostname = podHostname
		}
		if out.Linux == nil {
			out.Linux = &specs.Linux{}
		}
		// Give the container-scoped Kata microVM its own clean cgroup and empty
		// device rules so it is NOT placed inside the parent runc pause container's
		// device cgroup (which blocks /dev/kvm).
		out.Linux.CgroupsPath = "/kata-mixed/" + csbID
		out.Linux.Resources = &specs.LinuxResources{}
		rewrittenNS := make([]specs.LinuxNamespace, 0, len(out.Linux.Namespaces)+1)
		hasNet := false
		for _, ns := range out.Linux.Namespaces {
			if ns.Type == specs.NetworkNamespace {
				rewrittenNS = append(rewrittenNS, specs.LinuxNamespace{
					Type: specs.NetworkNamespace,
					Path: isolatedNetNSPath,
				})
				hasNet = true
			} else {
				rewrittenNS = append(rewrittenNS, specs.LinuxNamespace{Type: ns.Type})
			}
		}
		if !hasNet {
			rewrittenNS = append(rewrittenNS, specs.LinuxNamespace{
				Type: specs.NetworkNamespace,
				Path: isolatedNetNSPath,
			})
		}
		out.Linux.Namespaces = rewrittenNS
		return &out
	}

	return &specs.Spec{
		Version:  specs.Version,
		Hostname: podHostname,
		Process: &specs.Process{
			Terminal:     false,
			User:         specs.User{UID: 0, GID: 0},
			Args:         []string{"/pause"},
			Env:          []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"},
			Cwd:          "/",
			Capabilities: &specs.LinuxCapabilities{},
		},
		Root: &specs.Root{
			Path:     "rootfs",
			Readonly: true,
		},
		Annotations: ann,
		Linux: &specs.Linux{
			Resources: &specs.LinuxResources{},
			Namespaces: []specs.LinuxNamespace{
				{Type: specs.PIDNamespace},
				{Type: specs.IPCNamespace},
				{Type: specs.UTSNamespace},
				{Type: specs.MountNamespace},
				{Type: specs.NetworkNamespace, Path: isolatedNetNSPath},
			},
		},
	}
}

// RewriteContainerSpec rewrites a container's OCI spec so it attaches to the
// container-scoped Kata microVM (csbID) with an isolated loopback-only netns
// instead of joining the parent runc PodSandbox's namespaces.
//
// Ordinary bind mounts (such as shared emptyDir volumes) are preserved so Kata's
// virtiofsd shares them into the guest VM. If stripSAToken is true, any mounted
// Kubernetes ServiceAccount token directory is removed as defense-in-depth.
func RewriteContainerSpec(orig *specs.Spec, csbID, podHostname, isolatedNetNSPath string, stripSAToken bool) *specs.Spec {
	// Deep-copy via JSON to avoid mutating the caller's struct.
	raw, _ := json.Marshal(orig)
	var out specs.Spec
	_ = json.Unmarshal(raw, &out)

	if out.Annotations == nil {
		out.Annotations = make(map[string]string)
	}
	out.Annotations[config.AnnotationCRIContainerType] = "container"
	out.Annotations[config.AnnotationCRISandboxID] = csbID
	if podHostname != "" {
		out.Hostname = podHostname
	}

	if out.Linux == nil {
		out.Linux = &specs.Linux{}
	}
	// Replace namespaces so we NEVER join the parent runc pause container's
	// /proc/<runcPid>/ns/* paths (network, ipc, uts, pid).
	rewrittenNS := make([]specs.LinuxNamespace, 0, len(out.Linux.Namespaces)+1)
	hasNet := false
	for _, ns := range out.Linux.Namespaces {
		switch ns.Type {
		case specs.NetworkNamespace:
			rewrittenNS = append(rewrittenNS, specs.LinuxNamespace{
				Type: specs.NetworkNamespace,
				Path: isolatedNetNSPath,
			})
			hasNet = true
		case specs.IPCNamespace, specs.UTSNamespace, specs.PIDNamespace:
			// Clear Path so Kata places the container in the guest VM's namespace.
			rewrittenNS = append(rewrittenNS, specs.LinuxNamespace{
				Type: ns.Type,
			})
		default:
			rewrittenNS = append(rewrittenNS, ns)
		}
	}
	if !hasNet {
		rewrittenNS = append(rewrittenNS, specs.LinuxNamespace{
			Type: specs.NetworkNamespace,
			Path: isolatedNetNSPath,
		})
	}
	out.Linux.Namespaces = rewrittenNS

	// Optionally strip Kubernetes ServiceAccount token mounts (M1 default-deny).
	if stripSAToken && len(out.Mounts) > 0 {
		filtered := make([]specs.Mount, 0, len(out.Mounts))
		for _, m := range out.Mounts {
			dest := filepath.Clean(m.Destination)
			if dest == saTokenMountPrefix || strings.HasPrefix(dest, saTokenMountPrefix+"/") {
				continue
			}
			filtered = append(filtered, m)
		}
		out.Mounts = filtered
	}

	return &out
}
