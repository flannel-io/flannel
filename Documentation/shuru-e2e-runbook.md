# Running the flannel kind e2e suite in a shuru microVM

This document reproduces the setup used to run `make kind-e2e-test` inside a
[shuru](https://github.com/superhq-ai/shuru) microVM on Apple Silicon (macOS,
arm64).

It exists because the stock shuru guest kernel is intentionally minimal and
**cannot** run the suite as-is:

* it has no loadable modules and lacks `dummy`, `vxlan`, `wireguard`, `ipip`,
  and several netfilter/container features used by flannel backends and by
  Docker/kind;
* it does not mount cgroups, which Docker needs;
* it lacks ext4 security xattrs, which containerd needs to unpack images that
  carry file capabilities (for example `multitool`'s `dumpcap`).

The solution is:

1. Build a custom arm64 kernel from shuru's own `shuru_defconfig` with the
   extra options baked in (all monolithic, `CONFIG_MODULES` off).
2. Validate the kernel.
3. Build a reusable shuru **checkpoint** with Docker, Go 1.26, buildx and
   pre-pulled images.
4. Run `make kind-e2e-test` in a VM booted from that checkpoint with the custom
   kernel.

Everything here was verified with the versions in the appendix at the bottom.

---

## 0. Prerequisites and conventions

* macOS on Apple Silicon (shuru is Darwin/arm64 only).
* `shuru` installed (Homebrew: `brew install superhq-ai/tap/shuru`).
* Network access from the VM (the build and e2e pull packages and images).
* Disk space: ~10 GB for the kernel build VM and ~60 GB for the e2e VM.

Initialize the base shuru OS assets if you have never run shuru:

```bash
shuru init
```

The base assets live in `~/.local/share/shuru/` (`Image`, `rootfs.ext4`,
`initramfs.cpio.gz`). **Do not modify them** — we pass our own kernel explicitly
with `--kernel`, so the stock image stays intact.

Artifacts produced by this guide live outside the repo:

```bash
export ARTIFACTS="$HOME/.local/share/shuru-custom"
mkdir -p "$ARTIFACTS"
```

You will end up with:

```
~/.local/share/shuru-custom/
  extra.config            # kernel options appended to shuru_defconfig
  shuru_defconfig.custom  # base + extra, for reference
  kernel.config           # final resolved .config
  Image                   # custom arm64 kernel (~9 MB)
```

Two shuru checkpoints are involved:

* `flannel-go126` (optional, for unit tests) — Debian + Go 1.26.8 + module cache.
* `flannel-e2e` — Debian + Docker + buildx + Go 1.26.8 + module cache +
  pre-pulled `kindest/node` and `multitool` images (on the custom kernel).

> **shuru mount restriction:** shuru only allows `--mount` host paths that are
> inside the current working directory. To write files back to the host we stage
> a directory inside the repo (e.g. `.shuru-build`), mount it, and move the
> results out afterwards. `--kernel` is *not* a mount and may point anywhere.

---

## 1. Build the custom kernel

### 1.1 Background

shuru 0.7.0 ships kernel **6.12.17** built from the repo
`superhq-ai/shuru@v0.7.0`:

* `kernel/shuru_defconfig` — the exact base config (monolithic, no modules).
* `scripts/build-kernel.sh` — downloads `linux-6.12.17.tar.xz`, applies the
  defconfig, and builds `arch/arm64/boot/Image`. It builds natively when run on
  aarch64 Linux (which is what a shuru VM is).

We reuse that base and append a fragment with everything kind + flannel +
Docker need.

### 1.2 The kernel config fragment

Write `$ARTIFACTS/extra.config`:

```ini
# Flannel backends + common netdevs
CONFIG_DUMMY=y
CONFIG_VETH=y
CONFIG_TUN=y
CONFIG_VXLAN=y
CONFIG_NET_IPIP=y
CONFIG_WIREGUARD=y
CONFIG_BRIDGE_NETFILTER=y

# Container runtime (Docker-in-VM / kind)
CONFIG_FAIR_GROUP_SCHED=y
CONFIG_CFS_BANDWIDTH=y
CONFIG_CPUSETS=y
CONFIG_CGROUP_NET_PRIO=y
CONFIG_CGROUP_NET_CLASSID=y
CONFIG_BLK_CGROUP=y
CONFIG_SECCOMP=y
CONFIG_SECCOMP_FILTER=y
CONFIG_KEYS=y
CONFIG_BPF=y
CONFIG_BPF_SYSCALL=y
CONFIG_BPF_JIT=y
CONFIG_CGROUP_BPF=y
CONFIG_SECURITY=y
CONFIG_EXT4_FS_SECURITY=y

# Netfilter core + nftables (flannel nftables backend, Docker, kube-proxy)
CONFIG_NETFILTER_NETLINK=y
CONFIG_NF_CONNTRACK=y
CONFIG_NF_CONNTRACK_MARK=y
CONFIG_NF_NAT=y
CONFIG_NF_DEFRAG_IPV4=y
CONFIG_NF_DEFRAG_IPV6=y
CONFIG_NF_TABLES=y
CONFIG_NF_TABLES_INET=y
CONFIG_NF_TABLES_IPV4=y
CONFIG_NF_TABLES_IPV6=y
CONFIG_NF_TABLES_ARP=y
CONFIG_NFT_CT=y
CONFIG_NFT_NAT=y
CONFIG_NFT_MASQ=y
CONFIG_NFT_REDIR=y
CONFIG_NFT_CHAIN_NAT=y
CONFIG_NFT_COUNTER=y
CONFIG_NFT_LOG=y
CONFIG_NFT_LIMIT=y
CONFIG_NFT_QUOTA=y
CONFIG_NFT_REJECT=y
CONFIG_NFT_FIB=y
CONFIG_NFT_COMPAT=y

# xtables matches/targets used by flannel, Docker, kube-proxy
CONFIG_NETFILTER_XTABLES=y
CONFIG_NETFILTER_XT_MATCH_ADDRTYPE=y
CONFIG_NETFILTER_XT_MATCH_COMMENT=y
CONFIG_NETFILTER_XT_MATCH_MARK=y
CONFIG_NETFILTER_XT_MATCH_MULTIPORT=y
CONFIG_NETFILTER_XT_MATCH_PKTTYPE=y
CONFIG_NETFILTER_XT_MATCH_STATISTIC=y
CONFIG_NETFILTER_XT_MATCH_LIMIT=y
CONFIG_NETFILTER_XT_MATCH_TCPMSS=y
CONFIG_NETFILTER_XT_NAT=y
CONFIG_NETFILTER_XT_TARGET_LOG=y
CONFIG_NETFILTER_XT_TARGET_MARK=y
CONFIG_NETFILTER_XT_TARGET_CT=y
CONFIG_NETFILTER_XT_TARGET_TCPMSS=y

# iptables (legacy) IPv4 + IPv6
CONFIG_IP_NF_IPTABLES=y
CONFIG_IP_NF_FILTER=y
CONFIG_IP_NF_NAT=y
CONFIG_IP_NF_MANGLE=y
CONFIG_IP_NF_RAW=y
CONFIG_IP_NF_ARPTABLES=y
CONFIG_IP_NF_ARPFILTER=y
CONFIG_IP_NF_ARP_MANGLE=y
CONFIG_IP_NF_TARGET_MASQUERADE=y
CONFIG_IP_NF_TARGET_REDIRECT=y
CONFIG_IP_NF_TARGET_REJECT=y
CONFIG_IP6_NF_IPTABLES=y
CONFIG_IP6_NF_FILTER=y
CONFIG_IP6_NF_NAT=y
CONFIG_IP6_NF_MANGLE=y
CONFIG_IP6_NF_RAW=y
CONFIG_IP6_NF_TARGET_MASQUERADE=y
CONFIG_IP6_NF_TARGET_REJECT=y
```

Why these groups matter:

| Group | Needed by |
|---|---|
| `DUMMY`, `VETH`, `VXLAN`, `NET_IPIP`, `WIREGUARD`, `BRIDGE_NETFILTER` | flannel backend matrix |
| `FAIR_GROUP_SCHED`/`CFS_BANDWIDTH`/`CPUSETS`/`SECCOMP`/`KEYS` | Docker + containerd/runc |
| `BPF`/`BPF_SYSCALL`/`CGROUP_BPF` | cgroup v2 **device** controller used by Docker |
| `SECURITY` + `EXT4_FS_SECURITY` | `security.capability` xattrs when unpacking image layers |
| `NF_TABLES`/`NFT_*`/xtables/`IP_NF_*`/`IP6_NF_*` | flannel nftables+iptables managers, Docker, kube-proxy |

The base defconfig already has virtio-pci, virtio-blk, virtio-console (`hvc0`),
virtio-fs, vsock, ext4, overlayfs, cgroups and namespaces, so we keep those.

### 1.3 Build inside a shuru VM

shuru cannot mount `$ARTIFACTS` (outside the CWD), so stage an output directory
inside the repo first:

```bash
cd /path/to/flannel
mkdir -p .shuru-build
cp "$ARTIFACTS/extra.config" .shuru-build/extra.config
```

Build (run from the repo root; this takes roughly 10–30 minutes):

```bash
shuru run --allow-net --cpus 6 --memory 8192 --disk-size 40960 \
  --mount "$PWD/.shuru-build":/out:rw --allow-host-writes -- sh -c '
set -e
export HOME=/root DEBIAN_FRONTEND=noninteractive

apt-get update -qq
apt-get install -y -qq --no-install-recommends \
  build-essential bc flex bison libelf-dev libssl-dev curl xz-utils ca-certificates >/dev/null

mkdir -p /root/shuru/scripts /root/shuru/kernel
curl -fsSL https://raw.githubusercontent.com/superhq-ai/shuru/v0.7.0/scripts/build-kernel.sh \
  -o /root/shuru/scripts/build-kernel.sh
curl -fsSL https://raw.githubusercontent.com/superhq-ai/shuru/v0.7.0/kernel/shuru_defconfig \
  -o /root/shuru/kernel/shuru_defconfig

cat /out/extra.config >> /root/shuru/kernel/shuru_defconfig
cp /root/shuru/kernel/shuru_defconfig /out/shuru_defconfig.custom
chmod +x /root/shuru/scripts/build-kernel.sh

KERNEL_VERSION=6.12.17 /root/shuru/scripts/build-kernel.sh

KDIR=/root/.local/share/shuru/kernel-build/linux-6.12.17
cp /root/.local/share/shuru/Image /out/Image
cp "$KDIR/.config" /out/kernel.config

# Fail fast if an option did not make it into the final config.
cd "$KDIR"
MISSING=""
for o in \
  CONFIG_DUMMY CONFIG_VETH CONFIG_VXLAN CONFIG_NET_IPIP CONFIG_WIREGUARD \
  CONFIG_BRIDGE_NETFILTER CONFIG_NF_TABLES CONFIG_NFT_COMPAT \
  CONFIG_IP6_NF_IPTABLES CONFIG_SECCOMP CONFIG_CPUSETS CONFIG_OVERLAY_FS \
  CONFIG_VIRTIO_FS CONFIG_VIRTIO_PCI CONFIG_VIRTIO_CONSOLE CONFIG_VSOCKETS \
  CONFIG_NETFILTER_XT_NAT CONFIG_NETFILTER_XT_MATCH_ADDRTYPE \
  CONFIG_IP_NF_TARGET_MASQUERADE CONFIG_CGROUP_BPF CONFIG_BPF_SYSCALL \
  CONFIG_EXT4_FS_SECURITY CONFIG_SECURITY; do
  grep -q "^$o=y" .config || MISSING="$MISSING $o"
done
[ -z "$MISSING" ] || { echo "MISSING CONFIG:$MISSING"; exit 1; }

echo "BUILT $(du -h /out/Image | cut -f1)"
'
```

> **Gotcha:** set `HOME=/root` explicitly. Without it shuru's non-interactive
> shell may have an empty `HOME`, and `build-kernel.sh` writes to
> `/.local/share/shuru` instead of `/root/.local/share/shuru`, breaking the
> subsequent `cp`.

### 1.4 Move artifacts out of the repo

```bash
cp .shuru-build/Image              "$ARTIFACTS/Image"
cp .shuru-build/kernel.config      "$ARTIFACTS/kernel.config"
cp .shuru-build/shuru_defconfig.custom "$ARTIFACTS/"
rm -rf .shuru-build

file "$ARTIFACTS/Image"
# Linux kernel ARM64 boot executable Image, little-endian, 4K pages
```

The base `~/.local/share/shuru/Image` is untouched; the custom kernel is only
used when you pass `--kernel "$ARTIFACTS/Image"`.

---

## 2. Validate the kernel

Boot the custom kernel and exercise every capability flannel/kind needs:

```bash
shuru run --kernel "$ARTIFACTS/Image" --allow-net --cpus 4 --memory 4096 -- sh -c '
set -e
export HOME=/root DEBIAN_FRONTEND=noninteractive
echo "kernel: $(uname -r)"
apt-get update -qq
apt-get install -y -qq --no-install-recommends iproute2 iptables nftables >/dev/null

ip link add d0 type dummy && echo DUMMY_OK && ip link del d0
ip link add v0 type veth peer name v1 && echo VETH_OK && ip link del v0
ip link add vx0 type vxlan id 1 dstport 8472 && echo VXLAN_OK && ip link del vx0
ip link add i0 type ipip local 10.0.0.1 remote 10.0.0.2 && echo IPIP_OK && ip link del i0
ip link add w0 type wireguard && echo WG_OK && ip link del w0
ip link add br0 type bridge && echo BRIDGE_OK && ip link del br0
test -e /proc/sys/net/bridge/bridge-nf-call-iptables && echo BRNETFILTER_OK
iptables -t nat -L >/dev/null && echo IPTABLES_NAT_OK
iptables -t mangle -L >/dev/null && echo IPTABLES_MANGLE_OK
nft add table inet t && nft add chain inet t c && nft add rule inet t c counter \
  && nft delete table inet t && echo NFT_OK
'
```

Expected: `DUMMY_OK VETH_OK VXLAN_OK IPIP_OK WG_OK BRIDGE_OK BRNETFILTER_OK
IPTABLES_NAT_OK IPTABLES_MANGLE_OK NFT_OK`.

Notes:

* `ip link add ... type tun` fails via rtnetlink by design; TUN is used through
  `/dev/net/tun` + ioctl, which is what Docker/kind/tailscale rely on.
* If `uname -r` is not `6.12.17`, you are not booting the custom kernel.

---

## 3. Build the e2e checkpoint

### 3.1 Why not the official `docker` recipe?

`shuru checkpoint create docker --recipe docker` from the current catalog is not
compatible with shuru 0.7.0 — it fails with
`guest error: failed to spawn: No such file or directory` and still saves a
broken checkpoint. We build the environment manually instead.

### 3.2 Create the checkpoint

This installs Docker Engine (Debian 13 `docker.io`), buildx, Go 1.26.8, mounts
cgroup2 so `dockerd` starts, warms the Go module cache, and pre-pulls
`kindest/node` and `multitool` (the latter also validates security-xattr support).

```bash
shuru checkpoint create flannel-e2e --kernel "$ARTIFACTS/Image" \
  --allow-net --cpus 6 --memory 8192 --disk-size 61440 \
  --mount "$PWD":/src:ro -- sh -c '
set -e
export HOME=/root DEBIAN_FRONTEND=noninteractive

apt-get update -qq
apt-get install -y -qq --no-install-recommends \
  docker.io ca-certificates curl git make sudo iproute2 iptables nftables xz-utils >/dev/null

# buildx: Debian package first, GitHub release as a fallback.
apt-get install -y -qq docker-buildx >/dev/null 2>&1 || true
if ! docker buildx version >/dev/null 2>&1; then
  mkdir -p /usr/local/lib/docker/cli-plugins
  curl -fsSL https://github.com/docker/buildx/releases/download/v0.39.1/buildx-v0.39.1.linux-arm64 \
    -o /usr/local/lib/docker/cli-plugins/docker-buildx
  chmod +x /usr/local/lib/docker/cli-plugins/docker-buildx
fi
docker buildx version

# Go toolchain.
curl -fsSL https://go.dev/dl/go1.26.8.linux-arm64.tar.gz -o /root/go.tgz
rm -rf /usr/local/go && tar -C /usr/local -xzf /root/go.tgz && rm -f /root/go.tgz
export PATH=/usr/local/go/bin:$PATH TMPDIR=/root/tmp GOCACHE=/root/gocache \
  GOMODCACHE=/root/gomodcache GOFLAGS=-mod=mod GOTOOLCHAIN=local GOSUMDB=off
mkdir -p /root/tmp /root/gocache /root/gomodcache /opt/cni/bin
go version

# Docker needs cgroup2 mounted; device control uses eBPF (CONFIG_CGROUP_BPF).
mkdir -p /sys/fs/cgroup
mount -t cgroup2 none /sys/fs/cgroup 2>/dev/null || true
echo "+cpu +memory +pids +io +cpuset +hugetlb" \
  > /sys/fs/cgroup/cgroup.subtree_control 2>/dev/null || true

dockerd > /var/log/dockerd.log 2>&1 &
for i in $(seq 1 60); do docker info >/dev/null 2>&1 && break; sleep 2; done
docker info >/dev/null 2>&1 || { echo DOCKERD_FAILED; tail -30 /var/log/dockerd.log; exit 1; }
echo DOCKER_OK

cd /src && go mod download && echo GOMOD_OK

docker pull -q kindest/node:v1.36.1@sha256:3489c7674813ba5d8b1a9977baea8a6e553784dab7b84759d1014dbd78f7ebd5 \
  && echo PULL_KINDEST_OK
docker pull -q wbitt/network-multitool:alpine-extra && echo PULL_MULTITOOL_OK

pkill -TERM dockerd || true
sleep 3
echo CHECKPOINT_READY
'
```

Expected output ends with `DOCKER_OK`, `GOMOD_OK`, `PULL_KINDEST_OK`,
`PULL_MULTITOOL_OK`, `CHECKPOINT_READY`, then
`shuru: checkpoint 'flannel-e2e' saved` (about 3 GB).

If creation fails partway, delete the half-written checkpoint before retrying:

```bash
shuru checkpoint delete flannel-e2e
```

---

## 4. Run `make kind-e2e-test`

The suite writes temporary files into the repo (`e2e/kind-image-*.tar`,
`dist/*.docker`), so we copy the read-only `/src` mount to a writable
`/workspace` inside the VM before running make. We also:

* mount cgroup2 and start `dockerd`;
* use `GOFLAGS=-mod=mod` because the repo's `vendor/` can be stale vs `go.mod`;
* set `ARCH=arm64` (the VM is arm64) and `TAG` from `git describe`;
* preload `multitool` into the kind nodes by patching the ephemeral copy only
  (see the next note).

```bash
shuru run --from flannel-e2e --kernel "$ARTIFACTS/Image" \
  --allow-net --cpus 6 --memory 8192 --disk-size 61440 \
  --mount "$PWD":/src:ro -- sh -c '
set -e
export HOME=/root PATH=/usr/local/go/bin:$PATH TMPDIR=/root/tmp GOCACHE=/root/gocache \
  GOMODCACHE=/root/gomodcache GOFLAGS=-mod=mod GOTOOLCHAIN=local CGO_ENABLED=0 GOSUMDB=off

mkdir -p /sys/fs/cgroup
mount -t cgroup2 none /sys/fs/cgroup 2>/dev/null || true
echo "+cpu +memory +pids +io +cpuset +hugetlb" \
  > /sys/fs/cgroup/cgroup.subtree_control 2>/dev/null || true

dockerd > /var/log/dockerd.log 2>&1 &
for i in $(seq 1 60); do docker info >/dev/null 2>&1 && break; sleep 2; done
if ! docker info >/dev/null 2>&1; then echo DOCKERD_FAILED; tail -40 /var/log/dockerd.log; exit 1; fi

rm -rf /workspace && mkdir -p /workspace && cp -a /src/. /workspace/

cd /workspace
export ARCH=arm64 IP_FAMILY=ipv4 TAG=$(git describe --tags --always)
echo "TAG=$TAG ARCH=$ARCH"
make kind-e2e-test
'
```

### Image preloading

`createCluster` loads the flannel and iperf3 images into every kind node; these
are built locally and are single-platform. The `wbitt/network-multitool` image
is intentionally **not** preloaded: it is multi-arch, and
`docker save` + `ctr images import --all-platforms` rejects the archive
(`content digest ... not found`). Instead the kind nodes pull it on first use,
and the connectivity spec waits up to 5 minutes for the test pods to become
ready so that a slow first pull (e.g. through shuru's userspace network proxy)
does not look like a connectivity failure.

### Expected result

```
Ran 12 of 18 Specs in ... seconds
SUCCESS! -- 12 Passed | 0 Failed | 0 Pending | 6 Skipped
--- PASS: TestE2E
```

The 6 skipped specs are expected on arm64/IPv4:

* 4 dual-stack specs (`IP_FAMILY=ipv4`),
* 2 `udp` specs (that backend is `amd64`-only).

> The kind log line `Waiting ≤ 5m0s for control-plane = Ready ✗ Timed out` is
> **benign**: with `disableDefaultCNI: true` the control-plane only becomes
> Ready once flannel is installed, which happens later in the spec. The suite
> proceeds and passes.

---

## 4b. Tailscale (Headscale) e2e

There is a separate, isolated target for the `tailscale` backend. It sets
`E2E_TAILSCALE=1`, which runs **only** the tailscale spec (the standard backend
matrix and the resilience/DNS suites are skipped to avoid tailscale0 route
conflicts in the shared cluster).

Use the same shuru invocation as section 4 but run the tailscale target:

```bash
shuru run --from flannel-e2e --kernel "$ARTIFACTS/Image" \
  --allow-net --cpus 6 --memory 8192 --disk-size 61440 \
  --mount "$PWD":/src:ro -- sh -c '
set -e
export HOME=/root PATH=/usr/local/go/bin:$PATH TMPDIR=/root/tmp GOCACHE=/root/gocache \
  GOMODCACHE=/root/gomodcache GOFLAGS=-mod=mod GOTOOLCHAIN=local CGO_ENABLED=0 GOSUMDB=off
mkdir -p /sys/fs/cgroup
mount -t cgroup2 none /sys/fs/cgroup 2>/dev/null || true
echo "+cpu +memory +pids +io +cpuset +hugetlb" > /sys/fs/cgroup/cgroup.subtree_control 2>/dev/null || true
dockerd > /var/log/dockerd.log 2>&1 &
for i in $(seq 1 90); do docker info >/dev/null 2>&1 && break; sleep 2; done
docker info >/dev/null 2>&1 || { echo DOCKERD_FAILED; tail -40 /var/log/dockerd.log; exit 1; }
rm -rf /workspace && mkdir -p /workspace && cp -a /src/. /workspace/
cd /workspace
export ARCH=arm64 IP_FAMILY=ipv4 TAG=$(git describe --tags --always)
make kind-e2e-test-tailscale
'
```

What the harness does for this target:

* pulls `headscale/headscale:v0.29.8` on the host and lets the kind nodes pull
  `tailscale/tailscale:v1.80.3` via the DaemonSet (both have arm64 variants).
  The tailscale image is not preloaded because it is multi-arch and
  `ctr images import --all-platforms` rejects a docker-save archive that lacks
  the other platforms' blobs;
* starts Headscale as a container on the `kind` Docker network, derives the
  control URL from the container IP (so node DNS is not required), creates a
  user and a reusable preauth key, and supplies a minimal local DERP map
  (Headscale refuses to start with an empty one);
* ensures each kind node has a `/dev/net/tun` device, then runs a privileged
  `tailscale/tailscale` DaemonSet (hostNetwork) that joins each node to
  Headscale via `containerboot`;
* installs flannel with `Backend.Type=tailscale`, then approves the advertised
  per-node pod CIDR routes through the Headscale CLI;
* verifies bidirectional pod-to-pod connectivity and flannel's masquerade and
  forward rules.

Prerequisites specific to this target: outbound network access for the two
image pulls (the shuru proxy covers this), and a guest kernel with TUN support
(the custom kernel in section 1 has `CONFIG_TUN=y`).

Expected result:

```
Ran 1 of 1 Specs ...
SUCCESS! -- 1 Passed | 0 Failed | 0 Pending | 0 Skipped
--- PASS: TestE2E
```

## 5. Re-running and iterating

The checkpoint keeps the expensive parts (Docker, Go, module cache, images).
Subsequent runs only rebuild the flannel image (a few minutes) and run the
suite. Reuse the command in section 4.

If you change flannel source and want to avoid the image rebuild, note that the
Makefile target `dist/flanneld-$(TAG)-$(ARCH).docker` has no prerequisites: if
that file already exists, `make` skips rebuilding. It is created inside the
ephemeral `/workspace`, so within one VM run it is reused; across runs it is
gone.

Useful variations:

* Different tag/arch: override `TAG`/`ARCH` in the run script.
* Dual-stack: `IP_FAMILY=dual` — also requires the kind Docker network to have
  IPv6 enabled inside the VM (not covered here).
* Only rebuild the checkpoint after a kernel change: rebuild the kernel (section
  1) and re-create the checkpoint (section 3) with the new `Image`.

---

## 6. Troubleshooting (issues hit while building this)

| Symptom | Cause | Fix |
|---|---|---|
| `mount host path '…' is outside the current working directory` | shuru only allows mounts under the CWD | stage a dir under the repo (`.shuru-build`) and move results out |
| Build writes to `/.local/share/shuru/Image` and later `cd` fails | `HOME` empty in non-interactive shuru shell | `export HOME=/root` in the script |
| `no space left on device` during `go test` | `/tmp` is a 2 GB tmpfs; Go cache/work dirs and etcd test data land there | put `TMPDIR`/`GOCACHE`/`GOMODCACHE` under `/root` |
| `inconsistent vendoring` / `missing go.sum entry` | repo `vendor/` stale vs `go.mod` | `GOFLAGS=-mod=mod` (or run `make deps` in a writable copy) |
| `failed to start daemon: Devices cgroup isn't mounted` | cgroups not mounted; cgroup v2 devices need eBPF | mount cgroup2 + `CONFIG_CGROUP_BPF` |
| `failed to register layer: lsetxattr security.capability … operation not supported` | ext4 security xattrs disabled | `CONFIG_SECURITY` + `CONFIG_EXT4_FS_SECURITY` |
| `docker recipe … failed to spawn: No such file or directory` | official recipe incompatible with shuru 0.7.0 | build the checkpoint manually (section 3) |
| First `host-gw … pod-to-pod` times out ~60 s | cold `multitool` pull through the proxy | preload multitool into kind nodes (section 4) |
| vxlan **unit** test `operation not supported` | stock shuru kernel lacks `dummy`/`vxlan` | use the custom kernel (or skip that test for the stock kernel) |

---

## 7. Artifacts and cleanup

Artifacts (outside the repo):

```
~/.local/share/shuru-custom/{Image,extra.config,shuru_defconfig.custom,kernel.config}
```

Checkpoints:

```bash
shuru checkpoint list
shuru checkpoint delete flannel-e2e
shuru checkpoint delete flannel-go126   # if created for unit tests
```

The stock shuru OS image is unchanged (`~/.local/share/shuru/Image`).

Security note: the `flannel-e2e` checkpoint contains a Docker install, a Go
toolchain and cached images; treat checkpoints like any other local build cache
and prune them when done.

---

## Appendix: verified versions

| Component | Version |
|---|---|
| shuru | 0.7.0 |
| Guest kernel | 6.12.17 (custom, monolithic) |
| Distro (guest) | Debian 13 (trixie), arm64 |
| Go | 1.26.8 |
| Docker Engine | 26.1.5+dfsg1 |
| docker buildx | 0.13.1+ds1 (Debian package) |
| kind node image | kindest/node:v1.36.1 |
| flannel image | quay.io/coreos/flannel:<git-describe>-arm64 |
| multitool image | wbitt/network-multitool:alpine-extra (arm64) |
