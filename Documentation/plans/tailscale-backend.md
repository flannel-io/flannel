# Implementation Plan: Flannel `tailscale` Backend

## Goal
Add a new flannel backend named `tailscale` that lets pod traffic between
Kubernetes nodes traverse a Tailscale tailnet. Linux, IPv4 + IPv6 dual-stack.

## Decisions (confirmed)
- **Lifecycle:** Assume `tailscaled` is already running and logged in on every
  node. Flannel never joins the tailnet or handles auth keys.
- **API:** Shell out to the `tailscale` CLI (`status`, `set`/`up`). No new Go
  dependency.
- **Scope:** Linux only (Windows stub errors); IPv4 + IPv6 dual-stack.
- **Route approval:** Document an `autoApprovers` ACL example; flannel only
  advertises.

## Key design note
Tailscale forwards only to peers that advertise the destination CIDR as a
subnet route and when the local node runs `--accept-routes`. So do **not**
program per-peer kernel routes. Instead each node advertises its flannel pod
CIDR; Tailscale installs peer routes itself. No changes to traffic management
(iptables/nftables MASQ/FORWARD already generic).

## Files to add — `pkg/backend/tailscale/`

### `tailscale.go` (`//go:build !windows`)
- `init()` -> `backend.Register("tailscale", New)`.
- `New(sm, extIface)` — store deps, resolve binary (`exec.LookPath`, override
  `TailscaleBin`).
- `RegisterNetwork`:
  1. Parse `config.Backend`:
     ```go
     type tsConfig struct {
         AdvertiseRoutes bool   // default true
         AcceptRoutes    bool   // default true
         MTU             int    // default tailscale0 MTU, fallback 1280
         TailscaleBin    string
     }
     ```
  2. Discover self via `tailscale status --json`: `Self.TailscaleIPs`
     (v4 100.64/10, v6 fd7a:...), `Self.HostName`, `Self.Online`,
     `BackendState == "Running"`. Error if not ready.
  3. Validate pod CIDR does not overlap tailnet ranges
     (100.64.0.0/10, fd7a:115c:a1e0::/48).
  4. `sm.AcquireLease` with
     `LeaseAttrs{BackendType:"tailscale", PublicIP:<v4 tailnet>, PublicIPv6:<v6 tailnet>, BackendData:{Hostname}}`.
  5. Build routes from `lease.Subnet` / `lease.IPv6Subnet` per `EnableIPv4/6`;
     run `tailscale set --advertise-routes=<list>` + `--accept-routes=true`
     (fallback to `tailscale up` for older CLIs).
  6. If advertisement is pending approval, log guidance (autoApprovers/admin
     console).
  7. Return `network`.

### `tailscale_network.go`
- `network` implements `backend.Network`:
  - `Lease()`, `MTU()` (configured/tailscale0 MTU).
  - `Run(ctx)`: watch own lease via `subnet.WatchLeases`; re-advertise on
    change; periodic resync (~5 min) to self-heal; return on `ctx.Done()`.

### `tailscale_client.go`
- Interface `tailscaleClient { Status(ctx); SetPrefs(ctx, advertise []string, accept bool) }`
  with CLI impl + a mockable seam.

### `tailscale_windows.go` (`//go:build windows`)
- `New` returns `errors.New("tailscale backend not supported on windows")`
  (follow `wireguard_windows.go`).

### `tailscale_test.go`
- Config default/parse tests.
- Advertise-routes string builder (v4-only, v6-only, dual).
- Mocked client: `RegisterNetwork` happy path + failure cases.

## Files to modify
- **`main.go`** — add `_ "github.com/flannel-io/flannel/pkg/backend/tailscale"`
  to the blank-import block.
- **`Documentation/backends.md`** — new "Tailscale" section: `Type: tailscale`,
  options (`AdvertiseRoutes`, `AcceptRoutes`, `MTU`, `TailscaleBin`);
  prerequisites (tailscaled login, `--accept-routes`,
  `net.ipv4.ip_forward=1` + `net.ipv6.conf.all.forwarding=1`, non-overlapping
  CIDR, Headscale-compatible); `autoApprovers` ACL example:
  ```json
  "autoApprovers": { "routes": { "10.244.0.0/16": ["tag:k8s"] } }
  ```
- **`Documentation/configuration.md`** — add `tailscale` to the
  dual-stack-supported backends note.
- **`Makefile`** — add `pkg/backend/tailscale` to `TEST_PACKAGES`.
- No `go.mod` change (CLI shell-out only).

## Verification
```bash
make gofmt
TEST_PACKAGES="pkg/backend/tailscale" make unit-test
CGO_ENABLED=1 make dist/flanneld
```
Manual (needs real tailnet): deploy with `Backend.Type=tailscale`; confirm
`tailscale status` shows the pod CIDR advertised/approved, peer pod CIDRs
appear via `tailscale0` (installed by Tailscale, not flannel), and pod-to-pod
across nodes works.

## Limitations / notes
- No CI e2e (requires tailnet creds); optional gated/manual e2e later.
- Startup succeeds even while routes await approval; traffic flows only after
  approval (logged).
- `extIface` from `ipmatch` remains required by `main.go` but is unused for
  transport.
- Optional extensions: `Hostname`-based node validation; `Hostname` config
  field.
