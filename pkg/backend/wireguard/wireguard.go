//go:build !windows
// +build !windows

// Copyright 2021 flannel authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package wireguard

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/flannel-io/flannel/pkg/backend"
	"github.com/flannel-io/flannel/pkg/ip"
	"github.com/flannel-io/flannel/pkg/lease"
	"github.com/flannel-io/flannel/pkg/subnet"
)

type Mode string

const (
	Separate Mode = "separate"
	Auto     Mode = "auto"
	Ipv4     Mode = "ipv4"
	Ipv6     Mode = "ipv6"
)

func init() {
	backend.Register("wireguard", New)
}

type WireguardBackend struct {
	sm       subnet.Manager
	extIface *backend.ExternalInterface
}

func New(sm subnet.Manager, extIface *backend.ExternalInterface) (backend.Backend, error) {
	be := &WireguardBackend{
		sm:       sm,
		extIface: extIface,
	}

	return be, nil
}

func newSubnetAttrs(publicIP net.IP, publicIPv6 net.IP, enableIPv4, enableIPv6 bool, publicKey string, v4Port, v6Port uint16) (*lease.LeaseAttrs, error) {
	v4Data, err := json.Marshal(&wireguardLeaseAttrs{
		PublicKey: publicKey,
		Port:      v4Port,
	})
	if err != nil {
		return nil, err
	}
	v6Data, err := json.Marshal(&wireguardLeaseAttrs{
		PublicKey: publicKey,
		Port:      v6Port,
	})
	if err != nil {
		return nil, err
	}

	leaseAttrs := &lease.LeaseAttrs{
		BackendType: "wireguard",
	}

	if publicIP != nil {
		leaseAttrs.PublicIP = ip.FromIP(publicIP)
	}

	if enableIPv4 {
		leaseAttrs.BackendData = json.RawMessage(v4Data)
	}

	if publicIPv6 != nil {
		leaseAttrs.PublicIPv6 = ip.FromIP6(publicIPv6)
	}

	if enableIPv6 {
		leaseAttrs.BackendV6Data = json.RawMessage(v6Data)
	}

	return leaseAttrs, nil
}

func createWGDev(ctx context.Context, wg *sync.WaitGroup, name string, psk string, keepalive *time.Duration, listenPort int, mtu int) (*wgDevice, error) {
	devAttrs := wgDeviceAttrs{
		keepalive:  keepalive,
		listenPort: listenPort,
		name:       name,
		MTU:        mtu,
	}
	err := devAttrs.setupKeys(psk)
	if err != nil {
		return nil, err
	}
	return newWGDevice(&devAttrs, ctx, wg)
}

type wireguardConfig struct {
	ListenPort                  int
	ListenPortV6                int
	MTU                         int
	PSK                         string
	PersistentKeepaliveInterval time.Duration
	Mode                        Mode
}

func parseWireguardConfig(config json.RawMessage, defaultMTU int) (wireguardConfig, error) {
	cfg := wireguardConfig{
		ListenPort:                  51820,
		ListenPortV6:                51821,
		MTU:                         defaultMTU,
		PersistentKeepaliveInterval: 0,
		Mode:                        Separate,
	}

	if len(config) > 0 {
		if err := json.Unmarshal(config, &cfg); err != nil {
			return wireguardConfig{}, fmt.Errorf("error decoding backend config: %w", err)
		}
	}

	if cfg.ListenPort < 1 || cfg.ListenPort > 65535 {
		return wireguardConfig{}, fmt.Errorf("invalid ListenPort %d: must be between 1 and 65535", cfg.ListenPort)
	}
	if cfg.ListenPortV6 < 1 || cfg.ListenPortV6 > 65535 {
		return wireguardConfig{}, fmt.Errorf("invalid ListenPortV6 %d: must be between 1 and 65535", cfg.ListenPortV6)
	}
	if cfg.MTU <= overhead {
		return wireguardConfig{}, fmt.Errorf("invalid MTU %d: must be greater than the wireguard overhead %d", cfg.MTU, overhead)
	}
	if cfg.PersistentKeepaliveInterval < 0 {
		return wireguardConfig{}, fmt.Errorf("invalid PersistentKeepaliveInterval %d: must not be negative", cfg.PersistentKeepaliveInterval)
	}

	return cfg, nil
}

func (be *WireguardBackend) RegisterNetwork(ctx context.Context, wg *sync.WaitGroup, config *subnet.Config) (backend.Network, error) {
	cfg, err := parseWireguardConfig(config.Backend, be.extIface.Iface.MTU)
	if err != nil {
		return nil, err
	}

	keepalive := cfg.PersistentKeepaliveInterval * time.Second

	var dev, v6Dev *wgDevice
	var publicKey string
	switch cfg.Mode {
	case Separate:
		if config.EnableIPv4 {
			dev, err = createWGDev(ctx, wg, "flannel-wg", cfg.PSK, &keepalive, cfg.ListenPort, cfg.MTU)
			if err != nil {
				return nil, err
			}
			publicKey = dev.attrs.publicKey.String()
		}
		if config.EnableIPv6 {
			v6Dev, err = createWGDev(ctx, wg, "flannel-wg-v6", cfg.PSK, &keepalive, cfg.ListenPortV6, cfg.MTU)
			if err != nil {
				return nil, err
			}
			publicKey = v6Dev.attrs.publicKey.String()
		}
	case Auto, Ipv4, Ipv6:
		dev, err = createWGDev(ctx, wg, "flannel-wg", cfg.PSK, &keepalive, cfg.ListenPort, cfg.MTU)
		if err != nil {
			return nil, err
		}
		publicKey = dev.attrs.publicKey.String()
	default:
		return nil, fmt.Errorf("no valid Mode configured")
	}

	subnetAttrs, err := newSubnetAttrs(be.extIface.ExtAddr, be.extIface.ExtV6Addr, config.EnableIPv4, config.EnableIPv6, publicKey, uint16(cfg.ListenPort), uint16(cfg.ListenPortV6))
	if err != nil {
		return nil, err
	}

	lease, err := be.sm.AcquireLease(ctx, subnetAttrs)
	switch err {
	case nil:
	case context.Canceled, context.DeadlineExceeded:
		return nil, err
	default:
		return nil, fmt.Errorf("failed to acquire lease: %w", err)

	}

	if config.EnableIPv4 {
		if lease.Subnet.Empty() {
			return nil, fmt.Errorf("failed to configure wg interface: IPv4 is enabled but the lease has no IPv4")
		}

		err = dev.Configure(lease.Subnet.IP, config.Network)
		if err != nil {
			return nil, err
		}
	}

	if config.EnableIPv6 {
		if lease.IPv6Subnet.Empty() {
			return nil, fmt.Errorf("failed to configure wg interface: IPv6 is enabled but the lease has no IPv6")
		}

		if cfg.Mode == Separate {
			err = v6Dev.ConfigureV6(lease.IPv6Subnet.IP, config.IPv6Network)
		} else {
			err = dev.ConfigureV6(lease.IPv6Subnet.IP, config.IPv6Network)
		}
		if err != nil {
			return nil, err
		}
	}

	return newNetwork(be.sm, be.extIface, dev, v6Dev, cfg.Mode, lease, cfg.MTU)
}
