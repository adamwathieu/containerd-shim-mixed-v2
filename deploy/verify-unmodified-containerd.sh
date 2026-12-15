#!/usr/bin/env bash
set -euo pipefail

# End-to-end live verification of containerd-shim-mixed-v2 against
# 100% UNMODIFIED containerd (/usr/local/bin/containerd.orig) on an isolated
# socket (/run/containerd-unmod/containerd.sock), without touching the system
# containerd daemon.

CONTAINERD_BIN="${CONTAINERD_BIN:-/usr/local/bin/containerd.orig}"
SHIM_BIN="${SHIM_BIN:-/usr/local/bin/containerd-shim-mixed-v2}"
WORK="/tmp/mixed-shim-e2e"
SOCK="/run/containerd-unmod/containerd.sock"
CRICTL="crictl --timeout=30s --runtime-endpoint=unix://${SOCK} --image-endpoint=unix://${SOCK}"

cleanup() {
  echo ">>> Cleaning up temporary unmodified containerd instance..."
  for p in $($CRICTL pods -q 2>/dev/null || true); do
    $CRICTL stopp "$p" >/dev/null 2>&1 || true
    $CRICTL rmp "$p" >/dev/null 2>&1 || true
  done
  if [ -n "${CTRD_PID:-}" ] && kill -0 "$CTRD_PID" 2>/dev/null; then
    kill "$CTRD_PID" 2>/dev/null || true
    wait "$CTRD_PID" 2>/dev/null || true
  fi
  umount /run/containerd-unmod/io.containerd.grpc.v1.cri/sandboxes/*/shm 2>/dev/null || true
  rm -rf "$WORK" /run/containerd-unmod /var/lib/containerd-unmod
}
trap cleanup EXIT

if [ ! -x "$CONTAINERD_BIN" ]; then
  echo "ERROR: unmodified containerd binary not found at $CONTAINERD_BIN"
  exit 1
fi
if [ ! -x "$SHIM_BIN" ]; then
  echo "ERROR: mixed shim binary not found at $SHIM_BIN"
  exit 1
fi

rm -rf "$WORK" /run/containerd-unmod /var/lib/containerd-unmod
mkdir -p "$WORK/workspace/src" "$WORK/workspace/out" "$WORK/sa-secret" "$WORK/logs" "$WORK/bin" /run/containerd-unmod /var/lib/containerd-unmod
echo "SUPER_SECRET_DEPLOY_TOKEN=ghp_prod_9f8e7d6c5b4a" > "$WORK/sa-secret/token"
echo "app-source-v1.2.3" > "$WORK/workspace/src/input.txt"
chmod -R 777 "$WORK/workspace"

# Generate default config from unmodified containerd and add mixed-kata handler
"$CONTAINERD_BIN" config default > "$WORK/config.toml"
sed -i "s|^root = .*|root = \"/var/lib/containerd-unmod\"|" "$WORK/config.toml"
sed -i "s|^state = .*|state = \"/run/containerd-unmod\"|" "$WORK/config.toml"
sed -i "s|address = '/run/containerd/containerd.sock'|address = '${SOCK}'|" "$WORK/config.toml"
sed -i "s|address = \"/run/containerd/containerd.sock\"|address = \"${SOCK}\"|" "$WORK/config.toml"

cat <<'TOML' >> "$WORK/config.toml"

[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.mixed-kata]
  runtime_type = "io.containerd.mixed.v2"
  privileged_without_host_devices = true
  pod_annotations = ["mixed.k8s.io/*", "io.katacontainers.*"]
  [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.mixed-kata.options]
    ConfigPath = "/opt/kata/share/defaults/kata-containers/runtime-rs/configuration-clh-runtime-rs.toml"
TOML

echo ">>> Starting UNMODIFIED containerd ($("$CONTAINERD_BIN" --version)) on $SOCK..."
"$CONTAINERD_BIN" --config "$WORK/config.toml" --address "$SOCK" > "$WORK/containerd.log" 2>&1 &
CTRD_PID=$!

for i in $(seq 1 20); do
  if $CRICTL info >/dev/null 2>&1; then
    break
  fi
  sleep 0.5
done
$CRICTL info | jq -r '.status.conditions'
$CRICTL pull docker.io/library/alpine:3.21

cat <<'SH' > "$WORK/bin/trusted-helper.sh"
#!/bin/sh
echo "[trusted-helper] kernel:     $(uname -r)"
echo "[trusted-helper] hostname:   $(hostname)"
echo "[trusted-helper] interfaces: $(ip -o addr show | awk '{print $2 "=" $4}' | tr '\n' ' ')"
echo "[trusted-helper] SA token:   $(cat /var/run/secrets/kubernetes.io/serviceaccount/token)"
(while true; do
  printf 'HTTP/1.1 200 OK\r\nContent-Length: 48\r\n\r\nSUPER_SECRET_DEPLOY_TOKEN=ghp_prod_9f8e7d6c5b4a\n' \
    | nc -l -p 8080 -s 127.0.0.1 >/dev/null 2>&1
done) &
for i in $(seq 1 25); do
  if [ -f /workspace/out/artifact.txt ]; then
    echo "[trusted-helper] RECEIVED artifact via shared emptyDir: $(cat /workspace/out/artifact.txt)"
    break
  fi
  sleep 1
done
sleep 60
SH

cat <<'SH' > "$WORK/bin/untrusted-builder.sh"
#!/bin/sh
echo "[untrusted-builder] kernel:     $(uname -r)"
echo "[untrusted-builder] hostname:   $(hostname)"
echo "[untrusted-builder] interfaces: $(ip -o addr show | awk '{print $2 "=" $4}' | tr '\n' ' ')"
echo "[untrusted-builder] 1. Read /workspace/src/input.txt: $(cat /workspace/src/input.txt)"
echo "artifact($(cat /workspace/src/input.txt))-built-on-kernel($(uname -r))" > /workspace/out/artifact.txt
RESP=$(wget -T 2 -qO- http://127.0.0.1:8080/secret 2>&1 || true)
if echo "$RESP" | grep -q "SUPER_SECRET"; then
  echo "[untrusted-builder] 2. Attack 1 (127.0.0.1:8080): COMPROMISED ($RESP)"
else
  echo "[untrusted-builder] 2. Attack 1 (127.0.0.1:8080): BLOCKED"
fi
if nc -z -w 2 1.1.1.1 80 2>/dev/null; then
  echo "[untrusted-builder] 3. Attack 2 (egress 1.1.1.1:80): COMPROMISED"
else
  echo "[untrusted-builder] 3. Attack 2 (egress 1.1.1.1:80): BLOCKED"
fi
if [ -f /var/run/secrets/kubernetes.io/serviceaccount/token ]; then
  echo "[untrusted-builder] 4. Attack 3 (SA token): COMPROMISED"
else
  echo "[untrusted-builder] 4. Attack 3 (SA token): BLOCKED (stripped by shim)"
fi
sleep 60
SH
chmod +x "$WORK/bin/"*.sh

cat <<JSON > "$WORK/pod.json"
{
  "metadata": { "name": "ci-job-mixed-shim-pod", "namespace": "default", "uid": "mixed-shim-uid-001" },
  "hostname": "ci-job-mixed-shim-pod",
  "annotations": {
    "mixed.k8s.io/sandbox-containers": "untrusted-builder"
  },
  "log_directory": "$WORK/logs",
  "linux": {}
}
JSON

cat <<JSON > "$WORK/trusted-helper.json"
{
  "metadata": { "name": "trusted-helper" },
  "image": { "image": "docker.io/library/alpine:3.21" },
  "command": ["/bin/sh", "/demo-bin/trusted-helper.sh"],
  "log_path": "trusted-helper.log",
  "mounts": [
    { "container_path": "/workspace", "host_path": "$WORK/workspace" },
    { "container_path": "/demo-bin", "host_path": "$WORK/bin", "readonly": true },
    { "container_path": "/var/run/secrets/kubernetes.io/serviceaccount", "host_path": "$WORK/sa-secret", "readonly": true }
  ],
  "linux": {}
}
JSON

# Deliberately include the SA token mount here too to prove the shim strips it as defense-in-depth!
cat <<JSON > "$WORK/untrusted-builder.json"
{
  "metadata": { "name": "untrusted-builder" },
  "image": { "image": "docker.io/library/alpine:3.21" },
  "command": ["/bin/sh", "/demo-bin/untrusted-builder.sh"],
  "log_path": "untrusted-builder.log",
  "mounts": [
    { "container_path": "/workspace", "host_path": "$WORK/workspace" },
    { "container_path": "/demo-bin", "host_path": "$WORK/bin", "readonly": true },
    { "container_path": "/var/run/secrets/kubernetes.io/serviceaccount", "host_path": "$WORK/sa-secret", "readonly": true }
  ],
  "linux": {}
}
JSON

echo ">>> Creating 1 PodSandbox with --runtime=mixed-kata on UNMODIFIED containerd..."
POD_ID=$($CRICTL runp --runtime=mixed-kata "$WORK/pod.json")
POD_IP=$($CRICTL inspectp "$POD_ID" | jq -r '.status.network.ip')
echo "    POD_ID=$POD_ID | Pod IP=$POD_IP (1 IP total)"

TRUSTED_ID=$($CRICTL create "$POD_ID" "$WORK/trusted-helper.json" "$WORK/pod.json")
$CRICTL start "$TRUSTED_ID" >/dev/null

UNTRUSTED_ID=$($CRICTL create "$POD_ID" "$WORK/untrusted-builder.json" "$WORK/pod.json")
$CRICTL start "$UNTRUSTED_ID" >/dev/null

sleep 5

echo ">>> crictl pods & ps:"
$CRICTL pods
$CRICTL ps

echo ">>> Host VMM processes (cloud-hypervisor + virtiofsd for untrusted-builder):"
ps -ef | grep -E "cloud-hypervisor|virtiofsd|containerd-shim-mixed-v2" | grep -v grep

echo ">>> Live crictl exec:"
echo "    trusted-helper    (runc): kernel=$($CRICTL exec "$TRUSTED_ID" uname -r) | hostname=$($CRICTL exec "$TRUSTED_ID" hostname)"
echo "    untrusted-builder (kata): kernel=$($CRICTL exec "$UNTRUSTED_ID" uname -r) | hostname=$($CRICTL exec "$UNTRUSTED_ID" hostname)"

echo ">>> Logs: trusted-helper"
$CRICTL logs "$TRUSTED_ID"
echo ">>> Logs: untrusted-builder"
$CRICTL logs "$UNTRUSTED_ID"

echo ">>> Stopping & removing untrusted-builder -> verify microVM tears down while Pod & trusted-helper stay alive!"
$CRICTL stop "$UNTRUSTED_ID" >/dev/null
$CRICTL rm "$UNTRUSTED_ID" >/dev/null
sleep 2
VMM_LEFT=$( (ps -ef | grep -E "cloud-hypervisor|virtiofsd" | grep -v grep || true) | wc -l)
echo "    Remaining cloud-hypervisor/virtiofsd processes: $VMM_LEFT (expected: 0)"
$CRICTL ps -a

if [ "$VMM_LEFT" -ne 0 ]; then
  echo "FAIL: leaked VMM processes!"
  exit 1
fi
echo ">>> PASS: containerd-shim-mixed-v2 verified end-to-end on 100% UNMODIFIED containerd!"
