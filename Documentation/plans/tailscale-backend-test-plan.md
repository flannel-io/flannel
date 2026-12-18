# Test Plan — flannel `tailscale` backend on a real cluster

This is a manual/integration test plan for the `tailscale` flannel backend on a
**self-managed Linux cluster** where you have root access on every node. It is
tailored for the following setup:

* Control server: **Headscale** (self-hosted)
* IP family: **IPv4 only**
* flannel deployment: the raw manifest `Documentation/kube-flannel.yml`
* Nodes: self-managed Linux, root access, `tailscaled` running and joined

Out of scope: managed clusters without node root/hostPath access, Windows, and
IPv6/dual-stack (can be added later).

## Prerequisites and assumptions

* kubelet and kube-proxy are running; the cluster is ready for a CNI.
* The Tailscale client on every node is **>= v1.80** (Headscale minimum).
* The flannel pod network does **not** overlap `100.64.0.0/10` (the tailnet
  range). Example pod network: `10.244.0.0/16`.
* Each node's `tailscaled` uses the default socket `/var/run/tailscale/tailscaled.sock`.

---

## A. Headscale preparation

Run where the `headscale` CLI is available:

```bash
headscale users create k8s
headscale users list                                   # note the k8s user ID
headscale preauthkeys create --user <ID> --reusable --expiration 24h   # save the key
```

Ensure the Headscale URL is reachable from every node (HTTPS, or HTTP with
`--login-server http://...`).

Route approval — either:

* configure an `autoApprovers` policy for the pod CIDR (preferred), or
* approve after the nodes advertise:

  ```bash
  headscale nodes list-routes
  headscale nodes approve-routes --identifier <nodeID> --routes <nodePodCIDR>
  ```

Each flannel node advertises its own `/24`, so approve each node's route (or
use autoApprovers).

---

## B. Per-node preparation (root on each node)

Join the node to the tailnet:

```bash
tailscale up --login-server https://headscale.example --authkey <key> \
  --hostname <node> --accept-routes --accept-dns=false
```

Verify:

```bash
tailscale status --json | jq -r '.BackendState, .Self.Online, .Self.TailscaleIPs'
ls -l /var/run/tailscale/tailscaled.sock
command -v tailscale          # note the path; used as Backend.TailscaleBin below
sysctl net.ipv4.ip_forward    # must be 1
test -e /proc/sys/net/bridge/bridge-nf-call-iptables && echo br_netfilter-ok
```

If IP forwarding is disabled:

```bash
sysctl -w net.ipv4.ip_forward=1
# persist it in /etc/sysctl.d/ if needed
```

`br_netfilter` is only required for the iptables traffic manager
(`EnableNFTables: false`, the default). The flanneld startup check requires
`/proc/sys/net/bridge/bridge-nf-call-iptables` to exist.

---

## C. Deploy flannel with the tailscale backend (raw manifest)

### C.1 Network config (`kube-flannel-cfg` ConfigMap -> `net-conf.json`)

```json
{
  "Network": "10.244.0.0/16",
  "Backend": {
    "Type": "tailscale",
    "TailscaleBin": "/usr/bin/tailscale",
    "AdvertiseRoutes": true,
    "AcceptRoutes": true
  },
  "EnableNFTables": false
}
```

`TailscaleBin` must match the path found in section B.

### C.2 `kube-flannel-ds` DaemonSet

`hostNetwork: true` is already present in the manifest. Add a pod-level
`volumes` entry:

```yaml
      volumes:
        - name: tailscale-run
          hostPath: { path: /var/run/tailscale, type: DirectoryOrCreate }
        - name: tailscale-bin
          hostPath: { path: /usr/bin/tailscale, type: File }
```

Add the matching mounts to the **`kube-flannel`** container:

```yaml
          volumeMounts:
            - { name: tailscale-run, mountPath: /var/run/tailscale }
            - { name: tailscale-bin, mountPath: /usr/bin/tailscale, readOnly: true }
```

If Tailscale is installed elsewhere (e.g. `/usr/local/bin/tailscale`), use that
path consistently in the hostPath, the mountPath, and `Backend.TailscaleBin`.

Apply and wait for the rollout:

```bash
kubectl apply -f Documentation/kube-flannel.yml
kubectl -n kube-flannel rollout status ds/kube-flannel-ds
```

---

## D. Deployment verification (every node)

```bash
# flannel logs: no errors, and these two lines should be present
kubectl -n kube-flannel logs ds/kube-flannel-ds | grep -E \
  "Advertised flannel routes|tailscale backend running"

# node-local flannel state
cat /run/flannel/subnet.env
# FLANNEL_SUBNET=10.244.x.0/24, FLANNEL_MTU=1280, FLANNEL_IPMASQ=true

# lease annotations written by the kube subnet manager
kubectl get node <n> -o jsonpath='{.metadata.annotations.flannel\.alpha\.coreos\.com/backend-type}{"\n"}'
kubectl get node <n> -o jsonpath='{.metadata.annotations.flannel\.alpha\.coreos\.com/public-ip}{"\n"}'
kubectl get node <n> -o jsonpath='{.metadata.annotations.flannel\.alpha\.coreos\.com/backend-data}{"\n"}'
# expected: "tailscale", the node's 100.x tailnet IP, and {"Hostname":"..."}

# routes advertised/approved, and installed by Tailscale
headscale nodes list-routes          # approve each node's /24 (or autoApprovers)
ip route show table 52 | grep 10.244 # peer pod CIDRs via tailscale0 (Tailscale uses table 52, not main)
ip rule | grep 52                    # Tailscale's policy rule that selects table 52
tailscale status                     # peers Online

# flannel traffic rules
iptables -t nat -S FLANNEL-POSTRTG
iptables -t filter -S FLANNEL-FWD
```

If `EnableNFTables` is ever enabled, inspect with `nft list table ip flannel-ipv4`
instead of iptables.

---

## E. Functional test cases (IPv4)

| ID | Test | How | Pass criteria |
|----|------|-----|---------------|
| T1 | Cross-node ICMP | `kubectl exec <podA> -- ping -c5 <podB IP>` (both directions, pods on different nodes) | 0% loss both ways |
| T2 | Cross-node TCP/UDP | `nc`/`curl` between pods on different nodes | succeeds |
| T3 | Throughput | `iperf3 -s` in a pod on node A; `iperf3 -c` from a pod on node B | stable, reasonable for the link/DERP |
| T4 | Same-node connectivity | two pods on the same node ping each other | succeeds |
| T5 | Services | ClusterIP service whose endpoint is on another node; NodePort | reachable |
| T6 | DNS | `nslookup kubernetes.default` and a Service name from a pod | resolves |
| T7 | Egress/NAT | pod -> external IP (manifest enables `--ip-masq`) | succeeds (source-NATed) |
| T8 | MTU | `ping -M do -s 1200 <peerIP>` works; `ping -M do -s 1400 <peerIP>` fails | confirms pod MTU ~1280 |
| T9 | AdvertiseRoutes=false (optional) | set to false, restart flannel; check logs | "AdvertiseRoutes is disabled...", prefs untouched |
| T10 | AcceptRoutes=false (optional) | set to false | documented asymmetric reachability |

---

## F. Resilience / operational tests

| ID | Action | Pass criteria |
|----|--------|---------------|
| R1 | `systemctl restart tailscaled` on a node | flannel stays healthy; advertisement re-asserted within ~5 min; traffic recovers |
| R2 | Delete a flannel pod | lease re-acquired, advertisement re-applied, no duplicate routes |
| R3 | Reboot a node | tailscale state persists; flannel re-registers; traffic recovers |
| R4 | Add a new node | joins the tailnet, advertises its `/24`, route approved, peers install it |
| R5 | Revoke a route approval in Headscale | peers stop routing to that node; re-approving restores connectivity |
| R6 | Scale to ~10 nodes | convergence within a few minutes; route tables sane |
| R7 | Soak (e.g. 24h) | stable connectivity; periodic resync does not leak or duplicate routes |

---

## G. Negative tests

| ID | Setup | Expected |
|----|-------|----------|
| N1 | Pod network overlaps `100.64.0.0/10` | flannel fails fast: "flannel IPv4 network ... overlaps the tailscale range" |
| N2 | `tailscaled` stopped / not logged in | flannel errors on `BackendState`/offline |
| N3 | Tailscale CLI/socket missing on a node | flannel errors: "tailscale CLI not found" / socket error |
| N4 | Route advertised but not approved | remote peers cannot reach the pod CIDR until approved |
| N5 | Operator had advertised other (non-flannel) routes with SNAT already disabled (`--snat-subnet-routes=false`), then flannel starts | those routes are preserved alongside the flannel `/24`; on shutdown only flannel's route is withdrawn |
| N6 | `net.ipv4.ip_forward=0` | cross-node pod traffic fails (node is not a working subnet router) |
| N7 | Node advertises an exit node (`--advertise-exit-node`) | flannel refuses to start; a later exit node makes the periodic resync skip with an error; shutdown still keeps the default routes and does not touch SNAT |
| N8 | Stateful filtering enabled (`--stateful-filtering=true`) | flannel refuses to start with a hint to run `tailscale set --stateful-filtering=false` |
| N9 | Operator advertised other routes with SNAT still enabled, then flannel starts | flannel refuses to start rather than disabling SNAT for those subnets |
| N10 | Node has no tailnet IPv4 address | flannel fails: the tailnet IPv4 address is required to identify the lease |

---

## H. Evidence to collect

* flannel pod logs on every node (`kubectl -n kube-flannel logs ds/kube-flannel-ds`)
* `tailscale status --json`, `ip route` and `ip route show table 52`, `ip rule`, `ip -d link show tailscale0`
* `/run/flannel/subnet.env`
* node annotations (`backend-type`, `backend-data`, `public-ip`)
* `iptables-save` (or `nft list ruleset`)
* `headscale nodes list-routes` output (and route approval state)

---

## I. Pass criteria

* Section D passes on every node.
* T1-T8 pass (T9-T10 if exercised).
* R1-R5 pass within the documented recovery windows.
* No flannel crash loops; N1-N4 behave as documented.

---

## J. Rollback

1. Restore the previous `net-conf.json` backend and remove the DaemonSet
   `tailscale-run` / `tailscale-bin` volumes and mounts.
2. `kubectl apply -f Documentation/kube-flannel.yml` and wait for the rollout.
3. Optionally withdraw/disapprove advertised routes in Headscale and remove any
   `autoApprovers` entries.

---

## K. Known limitations

* The backend requires operator-managed `tailscaled` and route approval; it
  never joins the tailnet or handles auth keys itself.
* The backend manages only the flannel pod CIDR in `--advertise-routes`: other
  advertised routes are preserved. It disables subnet-route SNAT
  (`--snat-subnet-routes=false`), which applies to every advertised subnet, so
  it refuses to start when other subnets are advertised with SNAT enabled, when
  the node is an exit node, or when stateful filtering is enabled.
* Pod MTU is capped by `tailscale0` (typically ~1280); large-packet workloads may
  need tuning.
* Advertisement is re-asserted every 5 minutes; approval may be needed again
  after a node re-registration.
* Cross-node connectivity relies on Tailscale being able to reach peers directly
  or via DERP; `--accept-routes` must be enabled (the backend sets it).
