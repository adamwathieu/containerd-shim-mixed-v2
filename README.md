# `containerd-shim-mixed-v2`

An out-of-tree **multiplexing containerd v2 shim** (`io.containerd.mixed.v2`) that lets you POC **Milestone 1 Container-level Sandboxing (Mixed Pods)** on an **unmodified Kubernetes** and **unmodified containerd** node—with zero patches to `kubelet`, `cri-api`, `containerd`, or `Kata Containers`.

## How It Works

A single Pod uses `runtimeClassName: mixed-kata` (`io.containerd.mixed.v2`) and declares which containers should be sandboxed via Pod annotation `mixed.k8s.io/sandbox-containers` (or per-container OCI annotation `io.kubernetes.sandbox.runtime-handler`).

```
Unmodified containerd (v1.7 / v2.0+)
  │  ttrpc (containerd.task.v3.Task)
  ▼
containerd-shim-mixed-v2  (one daemon per Pod, grouped by io.kubernetes.cri.sandbox-id)
  ├── PodSandbox + unsandboxed containers ──▶ child containerd-shim-runc-v2 (host kernel, Pod CNI eth0 + 1 Pod IP)
  └── Sandboxed containers                ──▶ per-container child containerd-shim-kata-v2
                                              • isolated loopback-only netns (/var/run/netns/mixed-*, 0 Pod IPs, no CNI)
                                              • separate KVM guest kernel (Cloud Hypervisor)
                                              • same Pod UTS hostname
                                              • shared emptyDir bind mounts via virtio-fs
                                              • optional SA token mount stripping (defense-in-depth)
                                              • automatic microVM + netns teardown on container Delete/Shutdown
```

### Routing Rules
1. **PodSandbox pause container** (`io.kubernetes.cri.container-type=sandbox`): always routed to `containerd-shim-runc-v2` (owns the single Pod CNI network namespace and Pod IP).
2. **Workload containers** (`io.kubernetes.cri.container-type=container`):
   - Routed to a **container-scoped Kata microVM** if either:
     - Its `io.kubernetes.cri.container-name` is listed in the Pod annotation `mixed.k8s.io/sandbox-containers` (comma-separated, forwarded via `pod_annotations = ["mixed.k8s.io/*"]`), **OR**
     - It carries per-container OCI annotation `io.kubernetes.sandbox.runtime-handler` set to any non-empty value other than `"runc"`.
   - Otherwise routed to the Pod's `containerd-shim-runc-v2` child shim.

## Build & Test

```bash
make test
make build
sudo make install   # installs /usr/local/bin/containerd-shim-mixed-v2
```

## Configure Unmodified `containerd` & Kubernetes

1. Add the runtime handler from [`deploy/containerd-config.toml`](deploy/containerd-config.toml) to `/etc/containerd/config.toml` and restart `containerd`.
2. Apply [`deploy/runtimeclass.yaml`](deploy/runtimeclass.yaml) and [`deploy/mixed-pod.yaml`](deploy/mixed-pod.yaml):
   ```bash
   kubectl apply -f deploy/runtimeclass.yaml
   kubectl apply -f deploy/mixed-pod.yaml
   ```

## Known POC Limitations (Why Upstream KEP/CRI Work Still Matters)

This out-of-tree shim is a **rapid POC/experimentation vehicle**, not a replacement for upstream Kubernetes/CRI support:
1. **Per-container overhead accounting (`containerFixed`):** Unmodified Kubernetes only supports Pod-level `RuntimeClass.overhead.podFixed`. Kubelet/scheduler cannot account for per-container microVM overhead across N sandboxed containers or enforce `VMM <= container limit + overhead` in host cgroups.
2. **Kubelet network-probe blindness:** Because kubelet thinks the entire Pod uses one runtime, admission will not automatically reject HTTP/TCP probes, `hostPort`, or `shareProcessNamespace` on sandboxed containers (KEP-6313 validation).
3. **Default-deny ServiceAccount token:** Workloads must set `automountServiceAccountToken: false` and explicitly project the token onto trusted containers (the shim strips `/var/run/secrets/kubernetes.io/serviceaccount` mounts from sandboxed containers as defense-in-depth, unless `mixed.k8s.io/strip-sa-token: "false"`).
4. **Managed platforms (e.g., GKE Autopilot):** Installing custom node binaries and editing `/etc/containerd/config.toml` is not permitted on Autopilot nodes.
5. **No containerd restart recovery:** In-memory container-to-Kata routing state is not persisted across shim/node restarts in this POC.
