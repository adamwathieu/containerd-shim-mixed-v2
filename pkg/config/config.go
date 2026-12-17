package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	// AnnotationSandboxContainers is a Pod annotation (forwarded via containerd's
	// pod_annotations = ["mixed.k8s.io/*"]) containing a comma-separated list of
	// container names that should run inside per-container Kata microVMs.
	AnnotationSandboxContainers = "mixed.k8s.io/sandbox-containers"

	// AnnotationStripSAToken controls whether the shim strips mounted Kubernetes
	// ServiceAccount token directories from sandboxed containers as defense-in-depth
	// (defaults to true unless explicitly set to "false").
	AnnotationStripSAToken = "mixed.k8s.io/strip-sa-token"

	// AnnotationProxyVeth, when set to "true", wires a point-to-point /30 veth
	// pair (169.254.200.1/30 in the Pod netns <-> 169.254.200.2/30 on eth0 in
	// the sandboxed container's isolated netns, with no default route) so the
	// sandboxed microVM can reach an unsandboxed proxy sidecar in the same Pod
	// without gaining any route to the cluster, metadata server, or internet.
	AnnotationProxyVeth = "mixed.k8s.io/proxy-veth"

	// AnnotationContainerRuntimeHandler is an optional per-container OCI annotation
	// mirroring the proposed CRI CreateContainerRequest.runtime_handler field.
	// Any non-empty value other than "runc" routes the container to Kata.
	AnnotationContainerRuntimeHandler = "io.kubernetes.sandbox.runtime-handler"

	// Standard CRI annotations embedded in OCI config.json by containerd.
	AnnotationCRIContainerType = "io.kubernetes.cri.container-type"
	AnnotationCRIContainerName = "io.kubernetes.cri.container-name"
	AnnotationCRISandboxID     = "io.kubernetes.cri.sandbox-id"
	AnnotationCRISandboxName   = "io.kubernetes.cri.sandbox-name"

	// Default child shim binaries and Kata config paths.
	DefaultRuncShimBinary = "containerd-shim-runc-v2"
	DefaultKataShimBinary = "containerd-shim-kata-v2"
	DefaultKataConfigPath = "/opt/kata/share/defaults/kata-containers/runtime-rs/configuration-clh-runtime-rs.toml"
)

// PodPolicy holds the routing policy parsed from the PodSandbox's OCI annotations.
type PodPolicy struct {
	SandboxContainers map[string]struct{}
	StripSAToken      bool
	ProxyVeth         bool
	KataConfigPath    string
}

// ParsePodPolicy extracts mixed-pod routing rules from the PodSandbox OCI annotations.
func ParsePodPolicy(annotations map[string]string, kataConfigPath string) PodPolicy {
	policy := PodPolicy{
		SandboxContainers: make(map[string]struct{}),
		StripSAToken:      true,
		KataConfigPath:    ResolveKataConfigPath(kataConfigPath),
	}
	if annotations == nil {
		return policy
	}
	if raw := strings.TrimSpace(annotations[AnnotationSandboxContainers]); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			name := strings.TrimSpace(part)
			if name != "" {
				policy.SandboxContainers[name] = struct{}{}
			}
		}
	}
	if strings.EqualFold(strings.TrimSpace(annotations[AnnotationStripSAToken]), "false") {
		policy.StripSAToken = false
	}
	if strings.EqualFold(strings.TrimSpace(annotations[AnnotationProxyVeth]), "true") {
		policy.ProxyVeth = true
	}
	return policy
}

// ShouldSandboxContainer returns true if the container described by containerAnnotations
// should be routed to an isolated per-container Kata microVM rather than runc.
func (p PodPolicy) ShouldSandboxContainer(containerAnnotations map[string]string) bool {
	if containerAnnotations == nil {
		return false
	}
	// PodSandbox pause container always runs in runc (owns Pod CNI netns + 1 Pod IP).
	if containerAnnotations[AnnotationCRIContainerType] == "sandbox" {
		return false
	}
	// 1. Check per-container runtime-handler annotation (if present).
	if rh := strings.TrimSpace(containerAnnotations[AnnotationContainerRuntimeHandler]); rh != "" && rh != "runc" {
		return true
	}
	// 2. Check Pod-level mixed.k8s.io/sandbox-containers allowlist by container name.
	ctrName := strings.TrimSpace(containerAnnotations[AnnotationCRIContainerName])
	if ctrName != "" {
		if _, ok := p.SandboxContainers[ctrName]; ok {
			return true
		}
	}
	return false
}

// ResolveKataConfigPath returns the Kata TOML config path using precedence:
// explicit option -> MIXED_SHIM_KATA_CONFIG env -> DefaultKataConfigPath.
func ResolveKataConfigPath(explicit string) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return s
	}
	if s := strings.TrimSpace(os.Getenv("MIXED_SHIM_KATA_CONFIG")); s != "" {
		return s
	}
	return DefaultKataConfigPath
}

// ResolveRuncShimBinary returns the runc shim binary path/name.
func ResolveRuncShimBinary() string {
	return resolveBinary("MIXED_SHIM_RUNC_BINARY", DefaultRuncShimBinary, nil)
}

// ResolveKataShimBinary returns the Kata shim binary path/name.
func ResolveKataShimBinary() string {
	return resolveBinary("MIXED_SHIM_KATA_BINARY", DefaultKataShimBinary, []string{
		"/opt/kata/runtime-rs/bin/" + DefaultKataShimBinary,
	})
}

// ResolveContainerdBinary returns the containerd binary path for -publish-binary.
func ResolveContainerdBinary() string {
	return resolveBinary("", "containerd", nil)
}

func resolveBinary(envVar, defaultName string, extraCandidates []string) string {
	if envVar != "" {
		if s := strings.TrimSpace(os.Getenv(envVar)); s != "" {
			return s
		}
	}
	if p, err := exec.LookPath(defaultName); err == nil {
		return p
	}
	var candidates []string
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), defaultName))
	}
	candidates = append(candidates,
		filepath.Join("/home/kubernetes/bin", defaultName),
		filepath.Join("/usr/local/bin", defaultName),
	)
	candidates = append(candidates, extraCandidates...)
	candidates = append(candidates, filepath.Join("/usr/bin", defaultName))
	return firstExecutable(candidates, defaultName)
}

func firstExecutable(candidates []string, fallback string) string {
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() && fi.Mode()&0111 != 0 {
			return c
		}
	}
	return fallback
}
