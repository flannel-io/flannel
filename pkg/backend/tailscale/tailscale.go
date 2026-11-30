//go:build !windows
// +build !windows

// Copyright 2026 flannel authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package tailscale

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"sync"

	"github.com/flannel-io/flannel/pkg/backend"
	"github.com/flannel-io/flannel/pkg/ip"
	"github.com/flannel-io/flannel/pkg/lease"
	"github.com/flannel-io/flannel/pkg/subnet"
	log "k8s.io/klog/v2"
)

const (
	defaultMTU      = 1280
	tailscale4Range = "100.64.0.0/10"
	tailscale6Range = "fd7a:115c:a1e0::/48"
	tailscaleIface  = "tailscale0"
)

func init() {
	backend.Register("tailscale", New)
}

// tsConfig is the backend-specific configuration parsed from the network
// config's "Backend" object.
type tsConfig struct {
	AdvertiseRoutes bool
	AcceptRoutes    bool
	MTU             int
	TailscaleBin    string
}

func parseConfig(raw json.RawMessage) (tsConfig, error) {
	cfg := tsConfig{AdvertiseRoutes: true, AcceptRoutes: true}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return cfg, fmt.Errorf("error decoding backend config: %w", err)
		}
	}
	return cfg, nil
}

type TailscaleBackend struct {
	sm       subnet.Manager
	extIface *backend.ExternalInterface
}

func New(sm subnet.Manager, extIface *backend.ExternalInterface) (backend.Backend, error) {
	return &TailscaleBackend{sm: sm, extIface: extIface}, nil
}

func resolveTailscaleBinary(override string) (string, error) {
	if override != "" {
		p, err := exec.LookPath(override)
		if err != nil {
			return "", fmt.Errorf("cannot find tailscale binary %q: %w", override, err)
		}
		return p, nil
	}

	if p, err := exec.LookPath("tailscale"); err == nil {
		return p, nil
	}

	for _, p := range []string{"/usr/bin/tailscale", "/usr/local/bin/tailscale", "/usr/sbin/tailscale"} {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p, nil
		}
	}

	return "", fmt.Errorf("tailscale CLI not found; install tailscale or set Backend.TailscaleBin")
}

func validateStatus(st *status) error {
	if st == nil || st.Self == nil {
		return fmt.Errorf("tailscale status has no local node; is tailscaled running?")
	}
	if st.BackendState != "Running" {
		return fmt.Errorf("tailscale is not running (BackendState=%q); run 'tailscale up' on this node first", st.BackendState)
	}
	if !st.Self.Online {
		return fmt.Errorf("tailscale node %q is offline", st.Self.HostName)
	}
	return nil
}

// selfTailnetIPs returns the first IPv4 and IPv6 tailnet addresses of the local
// node. Either may be nil if the node has no address for that family.
func selfTailnetIPs(st *status) (net.IP, net.IP) {
	var v4, v6 net.IP
	for _, s := range st.Self.TailscaleIPs {
		parsed := net.ParseIP(s)
		if parsed == nil {
			continue
		}
		if parsed.To4() != nil {
			if v4 == nil {
				v4 = parsed.To4()
			}
		} else if v6 == nil {
			v6 = parsed
		}
	}
	return v4, v6
}

// validateNetworks rejects flannel pod networks that overlap the tailnet
// address space, since that would create ambiguous routing.
func validateNetworks(config *subnet.Config) error {
	if config.EnableIPv4 {
		if _, n, err := net.ParseCIDR(tailscale4Range); err == nil && config.Network.Overlaps(ip.FromIPNet(n)) {
			return fmt.Errorf("flannel IPv4 network %s overlaps the tailscale range %s", config.Network, tailscale4Range)
		}
	}
	if config.EnableIPv6 {
		if _, n, err := net.ParseCIDR(tailscale6Range); err == nil && config.IPv6Network.Overlaps(ip.FromIP6Net(n)) {
			return fmt.Errorf("flannel IPv6 network %s overlaps the tailscale range %s", config.IPv6Network, tailscale6Range)
		}
	}
	return nil
}

// advertisedRoutes builds the list of subnet routes to advertise for the given
// lease. It returns nil when advertisement is disabled.
func advertisedRoutes(config *subnet.Config, l *lease.Lease, advertise bool) ([]string, error) {
	if !advertise {
		return nil, nil
	}

	var routes []string
	if config.EnableIPv4 {
		if l.Subnet.Empty() {
			return nil, fmt.Errorf("IPv4 is enabled but the lease has no IPv4 subnet")
		}
		routes = append(routes, l.Subnet.String())
	}
	if config.EnableIPv6 {
		if l.IPv6Subnet.Empty() {
			return nil, fmt.Errorf("IPv6 is enabled but the lease has no IPv6 subnet")
		}
		routes = append(routes, l.IPv6Subnet.String())
	}
	return routes, nil
}

func resolveMTU(cfg tsConfig) int {
	if cfg.MTU > 0 {
		return cfg.MTU
	}
	if ifi, err := net.InterfaceByName(tailscaleIface); err == nil && ifi.MTU > 0 {
		return ifi.MTU
	}
	return defaultMTU
}

func (be *TailscaleBackend) RegisterNetwork(ctx context.Context, wg *sync.WaitGroup, config *subnet.Config) (backend.Network, error) {
	cfg, err := parseConfig(config.Backend)
	if err != nil {
		return nil, err
	}

	if err := validateNetworks(config); err != nil {
		return nil, err
	}

	bin, err := resolveTailscaleBinary(cfg.TailscaleBin)
	if err != nil {
		return nil, err
	}
	tc := newCLIClient(bin)

	st, err := tc.Status(ctx)
	if err != nil {
		return nil, err
	}
	if err := validateStatus(st); err != nil {
		return nil, err
	}

	v4, v6 := selfTailnetIPs(st)

	attrs := lease.LeaseAttrs{BackendType: "tailscale"}
	if config.EnableIPv4 {
		if v4 == nil {
			return nil, fmt.Errorf("IPv4 is enabled but the tailscale node has no IPv4 (100.64/10) address")
		}
		attrs.PublicIP = ip.FromIP(v4)
	}
	if config.EnableIPv6 {
		if v6 == nil {
			log.Warningf("IPv6 is enabled but the tailscale node has no IPv6 address; continuing without a tailnet IPv6")
		} else {
			attrs.PublicIPv6 = ip.FromIP6(v6)
		}
	}
	if data, err := json.Marshal(map[string]string{"Hostname": st.Self.HostName}); err == nil {
		attrs.BackendData = data
	}

	l, err := be.sm.AcquireLease(ctx, &attrs)
	switch err {
	case nil:
	case context.Canceled, context.DeadlineExceeded:
		return nil, err
	default:
		return nil, fmt.Errorf("failed to acquire lease: %w", err)
	}

	nw := &network{
		lease:           l,
		client:          tc,
		mtu:             resolveMTU(cfg),
		advertiseRoutes: cfg.AdvertiseRoutes,
		acceptRoutes:    cfg.AcceptRoutes,
		config:          config,
	}

	if cfg.AdvertiseRoutes {
		routes, err := advertisedRoutes(config, l, true)
		if err != nil {
			return nil, err
		}
		if err := tc.SetPrefs(ctx, routes, cfg.AcceptRoutes); err != nil {
			return nil, fmt.Errorf("failed to configure tailscale routes: %w", err)
		}
		log.Infof("Advertised flannel routes %v on the tailnet; subnet routes must be approved (use an autoApprovers ACL to automate this)", routes)
	} else {
		log.Infof("AdvertiseRoutes is disabled; not modifying tailscale route preferences")
	}

	return nw, nil
}
