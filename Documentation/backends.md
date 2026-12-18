# Backends

Flannel may be paired with several different backends. Once set, the backend should not be changed at runtime.

VXLAN is the recommended choice. host-gw is recommended for more experienced users who want the performance improvement and whose infrastructure support it (typically it can't be used in cloud environments). UDP is suggested for debugging only or for very old kernels that don't support VXLAN.

In case `firewalld` is enabled on the node the port used by the backend needs to be enabled with `firewall-cmd`:
```
firewall-cmd --permanent --zone=public --add-port=[port]/udp
```

For more information on configuration options for Tencent see [TencentCloud VPC Backend for Flannel][tencentcloud-vpc]

## Recommended backends

### VXLAN

Use in-kernel VXLAN to encapsulate the packets.

Type and options:
* `Type` (string): `vxlan`
* `VNI` (number): VXLAN Identifier (VNI) to be used. On Linux, defaults to 1. On Windows should be greater than or equal to 4096.
* `Port` (number): UDP port to use for sending encapsulated packets. On Linux, defaults to kernel default, currently 8472, but on Windows, must be 4789.
* `GBP` (Boolean): Enable [VXLAN Group Based Policy](https://github.com/torvalds/linux/commit/3511494ce2f3d3b77544c79b87511a4ddb61dc89). Defaults to `false`. GBP is not supported on Windows.
* `DirectRouting` (Boolean): Enable direct routes (like `host-gw`) when the hosts are on the same subnet. VXLAN will only be used to encapsulate packets to hosts on different subnets. Defaults to `false`. DirectRouting is not supported on Windows.
* `Learning` (Boolean): Linux only. Controls whether the VXLAN device uses MAC learning (`learning` on the kernel link). Defaults to `false`.
* `MTU` (number): Desired MTU for the outgoing packets. If not defined, the MTU of the external interface is used. Linux only.
* `MacPrefix` (String): Windows only. MAC address prefix for the VXLAN interface, format `xx-xx`. Defaults to `0E-2A`.
* `Name` (String): Windows only. Name of the VXLAN network interface. Defaults to `flannel.<VNI>` (for example `flannel.4096`).

Starting with Ubuntu 21.10, vxlan support on Raspberry Pi has been moved into a separate kernel module. 
```
sudo apt install linux-modules-extra-raspi
```

### host-gw

Use host-gw to create IP routes to subnets via remote machine IPs. Requires direct layer2 connectivity between hosts running flannel.

host-gw provides good performance, with few dependencies, and easy set up.

Type:
* `Type` (string): `host-gw`

### WireGuard

Use in-kernel [WireGuard](https://www.wireguard.com) to encapsulate and encrypt the packets.

Type:
* `Type` (string): `wireguard`
* `PSK` (string): Optional. The pre shared key to use. Use `wg genpsk` to generate a key.
* `ListenPort` (int): Optional. The udp port to listen on. Default is `51820`.
* `ListenPortV6` (int): Optional. The udp port to listen on for ipv6. Default is `51821`.
* `MTU` (number): Desired MTU for the outgoing packets if not defined the MTU of the external interface is used.
* `Mode` (string): Optional.
    * separate - Use separate wireguard tunnels for ipv4 and ipv6 (default)
    * auto - Single wireguard tunnel for both address families; autodetermine the preferred peer address
    * ipv4 - Single wireguard tunnel for both address families; use ipv4 for
      the peer addresses
    * ipv6 - Single wireguard tunnel for both address families; use ipv6 for
      the peer addresses
* `PersistentKeepaliveInterval` (int): Optional. Default is 0 (disabled).

If no private key was generated before the private key is written to `/run/flannel/wgkey`. You can use environment `WIREGUARD_KEY_FILE` to change this path.

The static names of the interfaces are `flannel-wg` and `flannel-wg-v6`. WireGuard tools like `wg show` can be used to debug interfaces and peers.

Users of kernels < 5.6 need to [install](https://www.wireguard.com/install/) an additional Wireguard package.

### UDP

Use UDP only for debugging if your network and kernel prevent you from using VXLAN or host-gw.

Type and options:
* `Type` (string): `udp`
* `Port` (number): UDP port to use for sending encapsulated packets. Defaults to 8285.

## Experimental backends

The following options are experimental and unsupported at this time.

### Alloc

Alloc performs subnet allocation with no forwarding of data packets.

Type:
* `Type` (string): `alloc`

### TencentCloud VPC

Use TencentCloud VPC to create IP routes in a [TencentCloud VPC route table](https://intl.cloud.tencent.com/product/vpc) when running in an TencentCloud VPC. This mitigates the need to create a separate flannel interface.

Requirements:
* Running on an CVM instance that is in an TencentCloud VPC.
* Permission require `accessid` and `keysecret`.
    * `Type` (string): `tencent-vpc`
    * `AccessKeyID` (string): API access key ID. Can also be configured with environment ACCESS_KEY_ID.
    * `AccessKeySecret` (string): API access key secret. Can also be configured with environment ACCESS_KEY_SECRET.

Route Limits: TencentCloud VPC limits the number of entries per route table to 50.


[tencentcloud-vpc]: https://github.com/flannel-io/flannel/blob/master/Documentation/tencentcloud-vpc-backend.md


### IPIP

Use in-kernel IPIP to encapsulate the packets.

IPIP kind of tunnels is the simplest one. It has the lowest overhead, but can incapsulate only IPv4 unicast traffic, so you will not be able to setup OSPF, RIP or any other multicast-based protocol.

Type:
* `Type` (string): `ipip`
* `DirectRouting` (Boolean): Enable direct routes (like `host-gw`) when the hosts are on the same subnet. IPIP will only be used to encapsulate packets to hosts on different subnets. Defaults to `false`.

Note that there may exist two ipip tunnel device `tunl0` and `flannel.ipip`, this is expected and it's not a bug.
`tunl0` is automatically created per network namespace by ipip kernel module on modprobe ipip module. It is the namespace default IPIP device with attributes local=any and remote=any.
When receiving IPIP protocol packets, kernel will forward them to tunl0 as a fallback device if it can't find an option whose local/remote attribute matches their src/dst ip address more precisely.
`flannel.ipip` is created by flannel to achieve one to many ipip network.

### IPSec

Use in-kernel IPSec to encapsulate and encrypt the packets.

[Strongswan](https://www.strongswan.org) is used at the IKEv2 daemon. A single pre-shared key is used for the initial key exchange between hosts and then Strongswan ensures that keys are rotated at regular intervals. 

Type:
* `Type` (string): `ipsec`
* `PSK` (string): Required. The pre shared key to use. It needs to be at least 96 characters long. One method for generating this key is to run `dd if=/dev/urandom count=48 bs=1 status=none | xxd -p -c 48`
* `UDPEncap` (Boolean): Optional, defaults to false. Forces the use UDP encapsulation of packets which can help with some NAT gateways.
* `ESPProposal` (string): Optional, defaults to `aes128gcm16-sha256-prfsha256-ecp256`. Change this string to choose another ESP Proposal.

Hint: 
Add rules to your firewall: Open ports 50 (for ESP protocol), UDP 500 (for IKE, to manage encryption keys) and UDP 4500 (for IPSEC NAT-Traversal mode).

#### Troubleshooting
Logging
* When flannel is run from a container, the Strongswan tools are installed. `swanctl` can be used for interacting with the charon and it provides a logs command. 
* Charon logs are also written to the stdout of the flannel process. 

Troubleshooting
* `ip xfrm state` can be used to interact with the kernel's security association database. This can be used to show the current security associations (SA) and whether a host is successfully establishing ipsec connections to other hosts.
* `ip xfrm policy` can be used to show the installed policies. Flannel installs three policies for each host it connects to. 

Flannel will not restore policies that are manually deleted (unless flannel is restarted). It will also not delete stale policies on startup. They can be removed by rebooting your host or by removing all ipsec state with `ip xfrm state flush && ip xfrm policy flush` and restarting flannel.

### Tailscale

Use a [Tailscale](https://tailscale.com) tailnet as the transport between nodes.
Tailscale uses WireGuard under the hood and handles NAT traversal, encryption
and key management; flannel only advertises each node's pod CIDR as a subnet
route and lets Tailscale route packets between nodes.

This backend requires that `tailscaled` is already running and logged in on
every node; flannel never joins the tailnet or handles auth keys. It is
Linux-only.

Prerequisites:

* `tailscaled` running and the node joined to the tailnet (`tailscale up`).
  The `tailscale` CLI must be available to `flanneld` (in `PATH`, or set
  `TailscaleBin`). When `flanneld` runs in a container, the container needs
  host networking so `tailscale0` is visible, plus access to the `tailscaled`
  socket (for example, mount `/var/run/tailscale/tailscaled.sock`).
* Tailscale must run in kernel TUN mode (for example `--tun=tailscale0`), not
  userspace networking (`--tun=userspace-networking`): the backend relies on
  Tailscale installing kernel routes for the advertised pod CIDRs.
* The `tailscale` CLI must support `--snat-subnet-routes` on `tailscale set`
  (Tailscale >= 1.68). The backend verifies that the advertised routes were
  actually applied and fails otherwise, instead of silently continuing with an
  older CLI.
* The node must not advertise a Tailscale exit node (for example with
  `--advertise-exit-node`). The backend disables subnet-route SNAT to preserve
  pod source IPs, which would break exit-node clients, so co-hosting an exit
  node is rejected at startup.
* Stateful filtering must not be enabled (`--stateful-filtering=true`). With it
  on, Tailscale drops new connections forwarded out of the tailnet interface,
  which blocks cross-node pod connections. Tailscale's default is off. If it was
  enabled, run `tailscale set --stateful-filtering=false`.
* The node must not already advertise non-Flannel subnet routes while SNAT is
  still enabled. Disabling subnet-route SNAT applies to every advertised subnet,
  so those subnets would lose connectivity if their hosts have no return route
  to the tailnet. Disable SNAT yourself first (`tailscale set
  --snat-subnet-routes=false`) if you accept that. On shutdown, flannel only
  withdraws its own routes and leaves SNAT and route-acceptance preferences as
  they are.
* The node must have a tailnet IPv4 address (`100.64.0.0/10`), even for
  IPv6-only pod networks: it identifies the node's subnet lease.
* IP forwarding enabled on the node:
  `net.ipv4.ip_forward=1` and `net.ipv6.conf.all.forwarding=1`.
* The flannel `Network` (and `IPv6Network`) must not overlap the tailnet
  ranges `100.64.0.0/10` or `fd7a:115c:a1e0::/48`.
* Advertised subnet routes must be approved on the tailnet. To automate this,
  configure an `autoApprovers` ACL for the pod CIDR, for example:

  ```json
  {
    "autoApprovers": {
      "routes": {
        "10.244.0.0/16": ["tag:k8s"]
      }
    }
  }
  ```

  Without an `autoApprovers` rule, approve the routes in the Tailscale admin
  console after the nodes start advertising them.

Type and options:

* `Type` (string): `tailscale`
* `AdvertiseRoutes` (Boolean): Advertise this node's flannel pod CIDR as a
  tailnet subnet route. Defaults to `true`. When `false`, flannel does not
  modify tailscale preferences and routing must be managed externally.
* `AcceptRoutes` (Boolean): Accept subnet routes advertised by other tailnet
  nodes so peer pod CIDRs are installed by Tailscale. Defaults to `true`.
  This is required for pod-to-pod traffic across nodes.
* `MTU` (number): MTU for the pod network. Defaults to the `tailscale0`
  interface MTU (typically `1280`).
* `TailscaleBin` (string): Path to the `tailscale` CLI. Defaults to the first
  `tailscale` found in `PATH`.

With the Helm chart, select the backend and point it at the node's CLI and
socket. The chart mounts the host `tailscale` binary and the `tailscaled` socket
into the flannel pod; it does not install or join `tailscaled`.

```yaml
flannel:
  backend: tailscale
  tailscale:
    binPath: /usr/bin/tailscale
    socketDir: /var/run/tailscale
    advertiseRoutes: true
    acceptRoutes: true
```

The backend is compatible with Headscale because it only uses the standard
`tailscale` CLI.
