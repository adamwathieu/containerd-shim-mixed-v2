package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParsePodPolicy(t *testing.T) {
	tests := []struct {
		name           string
		annotations    map[string]string
		explicitConfig string
		wantContainers []string
		wantStripSA    bool
		wantProxyVeth  bool
		wantKataConfig string
	}{
		{
			name:           "empty annotations default",
			annotations:    nil,
			explicitConfig: "",
			wantContainers: nil,
			wantStripSA:    true,
			wantKataConfig: DefaultKataConfigPath,
		},
		{
			name: "comma-separated containers with spaces",
			annotations: map[string]string{
				AnnotationSandboxContainers: " untrusted-builder, code-runner , ",
			},
			explicitConfig: "/etc/kata/custom.toml",
			wantContainers: []string{"untrusted-builder", "code-runner"},
			wantStripSA:    true,
			wantKataConfig: "/etc/kata/custom.toml",
		},
		{
			name: "opt out of SA token stripping",
			annotations: map[string]string{
				AnnotationSandboxContainers: "worker",
				AnnotationStripSAToken:      "false",
			},
			wantContainers: []string{"worker"},
			wantStripSA:    false,
			wantKataConfig: DefaultKataConfigPath,
		},
		{
			name: "enable point-to-point proxy veth",
			annotations: map[string]string{
				AnnotationSandboxContainers: "sandbox",
				AnnotationProxyVeth:         "true",
			},
			wantContainers: []string{"sandbox"},
			wantStripSA:    true,
			wantProxyVeth:  true,
			wantKataConfig: DefaultKataConfigPath,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := ParsePodPolicy(tc.annotations, tc.explicitConfig)
			if p.StripSAToken != tc.wantStripSA {
				t.Fatalf("StripSAToken = %v, want %v", p.StripSAToken, tc.wantStripSA)
			}
			if p.ProxyVeth != tc.wantProxyVeth {
				t.Fatalf("ProxyVeth = %v, want %v", p.ProxyVeth, tc.wantProxyVeth)
			}
			if p.KataConfigPath != tc.wantKataConfig {
				t.Fatalf("KataConfigPath = %q, want %q", p.KataConfigPath, tc.wantKataConfig)
			}
			if len(p.SandboxContainers) != len(tc.wantContainers) {
				t.Fatalf("SandboxContainers len = %d, want %d (%v)", len(p.SandboxContainers), len(tc.wantContainers), p.SandboxContainers)
			}
			for _, name := range tc.wantContainers {
				if _, ok := p.SandboxContainers[name]; !ok {
					t.Errorf("expected container %q in SandboxContainers", name)
				}
			}
		})
	}
}

func TestShouldSandboxContainer(t *testing.T) {
	policy := ParsePodPolicy(map[string]string{
		AnnotationSandboxContainers: "untrusted-builder,eval",
	}, "")

	tests := []struct {
		name        string
		annotations map[string]string
		want        bool
	}{
		{
			name: "pod sandbox pause container always goes to runc",
			annotations: map[string]string{
				AnnotationCRIContainerType:  "sandbox",
				AnnotationCRIContainerName:  "untrusted-builder",
				AnnotationSandboxContainers: "untrusted-builder",
			},
			want: false,
		},
		{
			name: "trusted-helper not in allowlist goes to runc",
			annotations: map[string]string{
				AnnotationCRIContainerType: "container",
				AnnotationCRIContainerName: "trusted-helper",
			},
			want: false,
		},
		{
			name: "untrusted-builder in pod allowlist goes to kata",
			annotations: map[string]string{
				AnnotationCRIContainerType: "container",
				AnnotationCRIContainerName: "untrusted-builder",
			},
			want: true,
		},
		{
			name: "per-container runtime-handler annotation overrides to kata",
			annotations: map[string]string{
				AnnotationCRIContainerType:        "container",
				AnnotationCRIContainerName:        "adhoc-runner",
				AnnotationContainerRuntimeHandler: "kata-clh",
			},
			want: true,
		},
		{
			name: "per-container runtime-handler=runc stays in runc",
			annotations: map[string]string{
				AnnotationCRIContainerType:        "container",
				AnnotationCRIContainerName:        "helper",
				AnnotationContainerRuntimeHandler: "runc",
			},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := policy.ShouldSandboxContainer(tc.annotations); got != tc.want {
				t.Fatalf("ShouldSandboxContainer() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestResolveBinary(t *testing.T) {
	tmp := t.TempDir()
	execPath := filepath.Join(tmp, "containerd-shim-kata-v2")
	nonExecPath := filepath.Join(tmp, "not-exec")
	if err := os.WriteFile(execPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nonExecPath, []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}

	// 1. Env override takes precedence.
	t.Setenv("TEST_SHIM_BIN", "/custom/path/shim")
	if got := resolveBinary("TEST_SHIM_BIN", "does-not-exist-xyz", nil); got != "/custom/path/shim" {
		t.Fatalf("env override = %q, want /custom/path/shim", got)
	}

	// 2. firstExecutable skips missing/non-executable files and picks first executable candidate.
	got := firstExecutable([]string{
		filepath.Join(tmp, "missing"),
		nonExecPath,
		tmp, // directory should be skipped
		execPath,
	}, "fallback-bin")
	if got != execPath {
		t.Fatalf("firstExecutable() = %q, want %q", got, execPath)
	}

	// 3. Falls back to defaultName when no candidate is executable.
	if got := firstExecutable([]string{filepath.Join(tmp, "missing"), nonExecPath}, "fallback-bin"); got != "fallback-bin" {
		t.Fatalf("firstExecutable() fallback = %q, want fallback-bin", got)
	}

	// 4. resolveBinary finds extraCandidate when binary is not in PATH.
	t.Setenv("TEST_SHIM_BIN", "")
	if got := resolveBinary("TEST_SHIM_BIN", "nonexistent-shim-binary-12345", []string{execPath}); got != execPath {
		t.Fatalf("resolveBinary() extraCandidate = %q, want %q", got, execPath)
	}
}

