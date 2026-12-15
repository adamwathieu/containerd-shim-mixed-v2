package config

import "testing"

func TestParsePodPolicy(t *testing.T) {
	tests := []struct {
		name           string
		annotations    map[string]string
		explicitConfig string
		wantContainers []string
		wantStripSA    bool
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
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := ParsePodPolicy(tc.annotations, tc.explicitConfig)
			if p.StripSAToken != tc.wantStripSA {
				t.Fatalf("StripSAToken = %v, want %v", p.StripSAToken, tc.wantStripSA)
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
