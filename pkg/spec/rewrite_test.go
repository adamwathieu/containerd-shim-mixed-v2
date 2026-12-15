package spec

import (
	"testing"

	"github.com/awathieu/containerd-shim-mixed-v2/pkg/config"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

func TestRewriteContainerSpec(t *testing.T) {
	orig := &specs.Spec{
		Version:  specs.Version,
		Hostname: "",
		Annotations: map[string]string{
			config.AnnotationCRIContainerType: "container",
			config.AnnotationCRISandboxID:     "parent-runc-pod-1234",
			config.AnnotationCRIContainerName: "untrusted-builder",
		},
		Mounts: []specs.Mount{
			{Destination: "/workspace", Source: "/var/lib/kubelet/pods/p1/volumes/empty-dir/ws", Type: "bind"},
			{Destination: "/var/run/secrets/kubernetes.io/serviceaccount", Source: "/var/lib/kubelet/pods/p1/volumes/projected/sa", Type: "bind"},
			{Destination: "/etc/hosts", Source: "/var/lib/containerd/hosts", Type: "bind"},
		},
		Linux: &specs.Linux{
			Namespaces: []specs.LinuxNamespace{
				{Type: specs.PIDNamespace, Path: "/proc/999/ns/pid"},
				{Type: specs.IPCNamespace, Path: "/proc/999/ns/ipc"},
				{Type: specs.UTSNamespace, Path: "/proc/999/ns/uts"},
				{Type: specs.NetworkNamespace, Path: "/var/run/netns/cni-parent-pod"},
				{Type: specs.MountNamespace},
			},
		},
	}

	got := RewriteContainerSpec(orig, "csb-abcd1234", "ci-job-mixed-pod", "/var/run/netns/mixed-abcd1234", true)

	if got.Annotations[config.AnnotationCRISandboxID] != "csb-abcd1234" {
		t.Fatalf("sandbox-id = %q, want csb-abcd1234", got.Annotations[config.AnnotationCRISandboxID])
	}
	if got.Hostname != "ci-job-mixed-pod" {
		t.Fatalf("hostname = %q, want ci-job-mixed-pod", got.Hostname)
	}

	// Verify parent runc namespace paths are stripped and network points to isolated netns.
	for _, ns := range got.Linux.Namespaces {
		switch ns.Type {
		case specs.NetworkNamespace:
			if ns.Path != "/var/run/netns/mixed-abcd1234" {
				t.Errorf("network ns path = %q, want /var/run/netns/mixed-abcd1234", ns.Path)
			}
		case specs.PIDNamespace, specs.IPCNamespace, specs.UTSNamespace:
			if ns.Path != "" {
				t.Errorf("%s ns path = %q, want empty (guest VM namespace)", ns.Type, ns.Path)
			}
		}
	}

	// Verify SA token mount stripped while /workspace emptyDir mount is preserved.
	hasWorkspace := false
	for _, m := range got.Mounts {
		if m.Destination == "/var/run/secrets/kubernetes.io/serviceaccount" {
			t.Errorf("expected SA token mount to be stripped")
		}
		if m.Destination == "/workspace" {
			hasWorkspace = true
		}
	}
	if !hasWorkspace {
		t.Errorf("expected /workspace mount to be preserved")
	}

	// Verify original spec was not mutated.
	if orig.Annotations[config.AnnotationCRISandboxID] != "parent-runc-pod-1234" {
		t.Errorf("original spec was mutated")
	}
}

func TestRewriteContainerSpecKeepSAToken(t *testing.T) {
	orig := &specs.Spec{
		Mounts: []specs.Mount{
			{Destination: "/var/run/secrets/kubernetes.io/serviceaccount", Source: "/tmp/sa", Type: "bind"},
		},
	}
	got := RewriteContainerSpec(orig, "csb-1", "pod-1", "/var/run/netns/mixed-1", false)
	if len(got.Mounts) != 1 {
		t.Fatalf("expected SA mount to be kept when stripSAToken=false, got %d mounts", len(got.Mounts))
	}
}

func TestBuildContainerSandboxSpec(t *testing.T) {
	s := BuildContainerSandboxSpec("csb-1234", "my-pod", "/var/run/netns/mixed-1234", map[string]string{
		"io.katacontainers.config.hypervisor.default_vcpus": "2",
		"unrelated.annotation":                              "ignore-me",
		config.AnnotationCRISandboxName:                     "my-pod",
	})
	if s.Hostname != "my-pod" {
		t.Fatalf("hostname = %q, want my-pod", s.Hostname)
	}
	if s.Annotations[config.AnnotationCRIContainerType] != "sandbox" {
		t.Fatalf("container-type = %q, want sandbox", s.Annotations[config.AnnotationCRIContainerType])
	}
	if s.Annotations["io.katacontainers.config.hypervisor.default_vcpus"] != "2" {
		t.Fatalf("expected kata annotation to be forwarded")
	}
	if _, exists := s.Annotations["unrelated.annotation"]; exists {
		t.Fatalf("did not expect unrelated annotation to be forwarded")
	}
}
