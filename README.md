# containerd-shim-mixed-v2

An out-of-tree containerd v2 shim (`io.containerd.mixed.v2`) that lets you POC Milestone 1 Container-level Sandboxing (Mixed Pods) on an unmodified Kubernetes and containerd node—with no patches to `kubelet`, `cri-api`, `containerd`, or `Kata Containers`.

Feedback is welcome!

## Prerequisites & Requirements

- **OS & Architecture:** Linux (`amd64` by default in the `Makefile`). Root/`sudo` access on target node(s) is required to install the shim binary and edit `/etc/containerd/config.toml` (not supported on GKE Autopilot).
- **Hardware Virtualization:** `/dev/kvm` available on the target node(s) (bare metal, nested virtualization, or a GKE microVM node pool).
- **Kubernetes & containerd:**
  - Unmodified Kubernetes cluster with `kubectl` access.
  - Unmodified **containerd v1.7 or v2.0+** (supports both `systemd` and `cgroupfs` cgroup drivers).
- **Child Runtimes on Target Node(s):**
  - `containerd-shim-runc-v2` (standard `runc` shim, typically bundled with containerd).
  - **Kata Containers** (`containerd-shim-kata-v2`, a VMM such as Cloud Hypervisor, `virtiofsd`, and a Kata configuration TOML).
    - Default Kata config path: `/opt/kata/share/defaults/kata-containers/runtime-rs/configuration-clh-runtime-rs.toml`.
    - Child shim binaries are auto-discovered in `$PATH`, the mixed shim's directory, `/home/kubernetes/bin`, `/usr/local/bin`, `/opt/kata/runtime-rs/bin`, and `/usr/bin`.
- **Build Toolchain:** Go (matching [`go.mod`](go.mod)) and `make` (needed only on your build machine or target node; `make build` produces a static `CGO_ENABLED=0` Linux binary).

## Quick Start

### 1. Clone, Build, and Install the Shim

On each target node (or build on a workstation and copy `bin/containerd-shim-mixed-v2` to `/usr/local/bin/containerd-shim-mixed-v2` on the target node):

```bash
git clone https://github.com/adamwathieu/containerd-shim-mixed-v2.git
cd containerd-shim-mixed-v2

make build
sudo make install   # installs /usr/local/bin/containerd-shim-mixed-v2
```

### 2. Configure containerd

Append the `mixed-kata` runtime handler to `/etc/containerd/config.toml` (also available in deploy directory).

> **containerd config version note:** The snippet below is for **containerd config version > 2** (containerd v2.0+). If your `/etc/containerd/config.toml` uses `version = 2` or below (e.g., containerd v1.7), replace `'io.containerd.cri.v1.runtime'` with `'io.containerd.grpc.v1.cri'`.

```toml
[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.mixed-kata]
  runtime_type = "io.containerd.mixed.v2"
  privileged_without_host_devices = true
  pod_annotations = [
    "mixed.k8s.io/*",
    "io.katacontainers.*",
  ]
  [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.mixed-kata.options]
    ConfigPath = "/opt/kata/share/defaults/kata-containers/runtime-rs/configuration-clh-runtime-rs.toml"
```

Adjust `ConfigPath` if your Kata configuration file lives at a different path. Then restart `containerd`:

```bash
sudo systemctl restart containerd
```

### 3. Create the `RuntimeClass`

Create a `RuntimeClass` pointing to the `mixed-kata` handler (see also [`deploy/runtimeclass.yaml`](deploy/runtimeclass.yaml)):

```yaml
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata:
  name: mixed-kata
handler: mixed-kata
```

If the shim is installed only on a subset of nodes, add a node selector to the runtimeClass and to the nodes

```yaml
scheduling:
  nodeSelector:
    runtime.k8s.io/mixed-kata: "true"
```

On each node that has the shim:

```bash
kubectl label node <node-name> runtime.k8s.io/mixed-kata=true
```

If you are running this lab on a GKE microVM pool, you’ll also need some tolerations on the runtimeclass:

```yaml
scheduling:
  tolerations:
    - effect: NoSchedule
      key: sandbox.gke.io/runtime
      operator: Equal
      value: microvm
```

### 4. Run a Mixed Pod

Target a Pod by setting `spec.runtimeClassName: mixed-kata` and listing the containers to sandbox in the `mixed.k8s.io/sandbox-containers` annotation (comma-separated):

```yaml
metadata:
  annotations:
    mixed.k8s.io/sandbox-containers: "untrusted-container"
spec:
  runtimeClassName: mixed-kata
```

Here is a minimal Pod with one unsandboxed (`regular`) container and one Kata-sandboxed (`sandboxed`) container sharing an `emptyDir` volume:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: simple-mixed-pod
  annotations:
    # Whether to strip the ServiceAccount token mounted into sandboxed containers (default: "true").
    mixed.k8s.io/strip-sa-token: "false"
    mixed.k8s.io/sandbox-containers: "sandboxed"
spec:
  runtimeClassName: mixed-kata
  containers:
    - name: regular
      image: alpine:3.21
      command: ["sleep", "3600"]
      volumeMounts:
        - name: shared
          mountPath: /workspace
    - name: sandboxed
      image: alpine:3.21
      command: ["sleep", "3600"]
      volumeMounts:
        - name: shared
          mountPath: /workspace
  volumes:
    - name: shared
      emptyDir: {}
```

### 5. Verify Isolation & Shared Volumes

1. **Different kernels** (`regular` runs on the host kernel; `sandboxed` runs inside a Kata guest kernel):

   ```bash
   kubectl exec simple-mixed-pod -c regular -- uname -r
   kubectl exec simple-mixed-pod -c sandboxed -- uname -r
   ```

2. **Network isolation** (`regular` has the Pod CNI `eth0`; `sandboxed` has only loopback `lo` and no Pod IP):

   ```bash
   kubectl exec simple-mixed-pod -c regular -- ip -o addr show
   kubectl exec simple-mixed-pod -c sandboxed -- ip -o addr show
   ```

3. **Shared `emptyDir` via `virtio-fs`:**

   ```bash
   kubectl exec simple-mixed-pod -c sandboxed -- sh -c 'echo "hello from microVM" > /workspace/msg.txt'
   kubectl exec simple-mixed-pod -c regular -- cat /workspace/msg.txt
   ```

## Uninstall

1. **Delete Pods using `mixed-kata` first** (so the shim cleanly tears down its Kata microVMs and isolated network namespaces), then remove the `RuntimeClass` and optional node label:

   ```bash
   kubectl delete pod simple-mixed-pod
   kubectl delete runtimeclass mixed-kata
   # If you labeled specific node(s):
   kubectl label node <node-name> runtime.k8s.io/mixed-kata-
   ```

2. **Remove the `mixed-kata` runtime handler** (including its `.options` block) from `/etc/containerd/config.toml` on each target node and restart `containerd`:

   ```bash
   sudo systemctl restart containerd
   ```

3. **Remove the shim binary** on each target node:

   ```bash
   sudo rm -f /usr/local/bin/containerd-shim-mixed-v2
   ```

4. *(Optional)* **Clean up any leftover runtime state** if a Pod did not terminate cleanly before uninstalling:

   ```bash
   for ns in /var/run/netns/mixed-*; do
     [ -e "$ns" ] && sudo umount -l "$ns" && sudo rm -f "$ns"
   done
   sudo rm -rf /run/mixed-shim
   ```

## Configuration Reference

### Pod Annotations

| Annotation | Default | Description |
| --- | --- | --- |
| `mixed.k8s.io/sandbox-containers` | *(none)* | Comma-separated list of container names to run inside per-container Kata microVMs. |
| `mixed.k8s.io/strip-sa-token` | `"true"` | Strips `/var/run/secrets/kubernetes.io/serviceaccount` mounts from sandboxed containers as defense-in-depth. Set to `"false"` to disable. |
| `mixed.k8s.io/proxy-veth` | `"false"` | When `"true"`, wires a point-to-point `/30` veth (`169.254.200.1/30` in Pod netns ↔ `169.254.200.2/30` in the sandboxed container's netns, with no default route) so the microVM can reach an unsandboxed proxy sidecar without cluster or internet access. |
| `io.katacontainers.*` | *(none)* | Forwarded to container-scoped Kata microVMs. |

### Environment Variables

- `MIXED_SHIM_KATA_CONFIG`: Fallback Kata TOML config path when `ConfigPath` is not set in containerd runtime options.
- `MIXED_SHIM_RUNC_BINARY`: Override path/name for `containerd-shim-runc-v2`.
- `MIXED_SHIM_KATA_BINARY`: Override path/name for `containerd-shim-kata-v2`.

## Design

A single Pod uses `runtimeClassName: mixed-kata` (`io.containerd.mixed.v2`) and declares which containers should be sandboxed via Pod annotation `mixed.k8s.io/sandbox-containers` (or per-container OCI annotation `io.kubernetes.sandbox.runtime-handler`).

```
Unmodified containerd (v1.7 / v2.0+)
  │  ttrpc (containerd.task.v3.Task)
  ▼
containerd-shim-mixed-v2  (one daemon per Pod, grouped by io.kubernetes.cri.sandbox-id)
  ├── PodSandbox + unsandboxed containers ──▶ child containerd-shim-runc-v2 (host kernel, Pod CNI eth0 + 1 Pod IP)
  └── Sandboxed containers                ──▶ per-container child containerd-shim-kata-v2
                                              • isolated loopback-only netns (/var/run/netns/mixed-*, no CNI or Pod IP; optional /30 proxy-veth)
                                              • separate KVM guest kernel (Cloud Hypervisor)
                                              • same Pod UTS hostname
                                              • shared emptyDir bind mounts via virtio-fs
                                              • optional SA token mount stripping (defense-in-depth)
                                              • automatic microVM + netns teardown on container Delete/Shutdown
```

### Routing Rules

1. The pause container (`io.kubernetes.cri.container-type=sandbox`) is routed to `containerd-shim-runc-v2` as usual.
2. Workload containers (`io.kubernetes.cri.container-type=container`):
   - Routed to a container-scoped Kata microVM if its `io.kubernetes.cri.container-name` is listed in `mixed.k8s.io/sandbox-containers` (or if `io.kubernetes.sandbox.runtime-handler` is set to a value other than `runc`).
   - Otherwise routed to the Pod's `containerd-shim-runc-v2` child shim.

## Known POC Limitations

Note that this out-of-tree shim is a rapid POC **generated by AI**, not a replacement for upstream Kubernetes/CRI support:

1. Unmodified Kubernetes only supports Pod-level `RuntimeClass.overhead.podFixed`. Kubelet/scheduler cannot account for per-container microVM overhead across N sandboxed containers or enforce `VMM <= container limit + overhead` in host cgroups.
2. Because kubelet thinks the entire Pod uses one runtime, admission will not automatically reject HTTP/TCP probes, `hostPort`, or `shareProcessNamespace` on sandboxed containers (KEP-6313 validation).
3. Workloads should set `automountServiceAccountToken: false` and explicitly project the token onto trusted containers (the shim strips `/var/run/secrets/kubernetes.io/serviceaccount` mounts from sandboxed containers as defense-in-depth, unless `mixed.k8s.io/strip-sa-token: "false"`).
4. Installing custom node binaries and editing `/etc/containerd/config.toml` is not permitted on Autopilot nodes.
5. In-memory container-to-Kata routing state is not persisted across shim/node restarts in this POC.
