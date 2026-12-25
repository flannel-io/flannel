// Copyright 2015 flannel authors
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
//go:build !windows
// +build !windows

package vxlan

// Some design notes and history:
// VXLAN encapsulates L2 packets (though flannel is L3 only so don't expect to be able to send L2 packets across hosts)
// The first versions of vxlan for flannel registered the flannel daemon as a handler for both "L2" and "L3" misses
// - When a container sends a packet to a new IP address on the flannel network (but on a different host) this generates
//   an L2 miss (i.e. an ARP lookup)
// - The flannel daemon knows which flannel host the packet is destined for so it can supply the VTEP MAC to use.
//   This is stored in the ARP table (with a timeout) to avoid constantly looking it up.
// - The packet can then be encapsulated but the host needs to know where to send it. This creates another callout from
//   the kernel vxlan code to the flannel daemon to get the public IP that should be used for that VTEP (this gets called
//   an L3 miss). The L2/L3 miss hooks are registered when the vxlan device is created. At the same time a device route
//   is created to the whole flannel network so that non-local traffic is sent over the vxlan device.
//
// In this scheme the scaling of table entries (per host) is:
//  - 1 route (for the configured network out the vxlan device)
//  - One arp entry for each remote container that this host has recently contacted
//  - One FDB entry for each remote host
//
// The second version of flannel vxlan removed the need for the L3MISS callout. When a new remote host is found (either
// during startup or when it's created), flannel simply adds the required entries so that no further lookup/callout is required.
//
//
// The latest version of the vxlan backend  removes the need for the L2MISS too, which means that the flannel daemon is not
// listening for any netlink messages anymore. This improves reliability (no problems with timeouts if
// flannel crashes or restarts) and simplifies upgrades.
//
// How it works:
// Create the vxlan device but don't register for any L2MISS or L3MISS messages
// Then, as each remote host is discovered (either on startup or when they are added), do the following
// 1) Create routing table entry for the remote subnet. It goes via the vxlan device but also specifies a next hop (of the remote flannel host).
// 2) Create a static ARP entry for the remote flannel host IP address (and the VTEP MAC)
// 3) Create an FDB entry with the VTEP MAC and the public IP of the remote flannel daemon.
//
// In this scheme the scaling of table entries is linear to the number of remote hosts - 1 route, 1 arp entry and 1 FDB entry per host
//
// In this newest scheme, there is also the option of skipping the use of vxlan for hosts that are on the same subnet,
// this is called "directRouting"

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sync"

	"github.com/flannel-io/flannel/pkg/backend"
	"github.com/flannel-io/flannel/pkg/ip"
	"github.com/flannel-io/flannel/pkg/lease"
	"github.com/flannel-io/flannel/pkg/subnet"
	log "k8s.io/klog/v2"
)

func init() {
	backend.Register("vxlan", New)
}

const (
	defaultVNI = 1
)

type VXLANBackend struct {
	subnetMgr subnet.Manager
	extIface  *backend.ExternalInterface
}

func New(sm subnet.Manager, extIface *backend.ExternalInterface) (backend.Backend, error) {
	backend := &VXLANBackend{
		subnetMgr: sm,
		extIface:  extIface,
	}

	return backend, nil
}

func newSubnetAttrs(publicIP net.IP, publicIPv6 net.IP, vnid uint32, dev, v6Dev *vxlanDevice) (*lease.LeaseAttrs, error) {
	leaseAttrs := &lease.LeaseAttrs{
		BackendType: "vxlan",
	}
	if publicIP != nil && dev != nil {
		data, err := json.Marshal(&vxlanLeaseAttrs{
			VNI:     vnid,
			VtepMAC: hardwareAddr(dev.MACAddr()),
		})
		if err != nil {
			return nil, err
		}
		leaseAttrs.PublicIP = ip.FromIP(publicIP)
		leaseAttrs.BackendData = json.RawMessage(data)
	}

	if publicIPv6 != nil && v6Dev != nil {
		data, err := json.Marshal(&vxlanLeaseAttrs{
			VNI:     vnid,
			VtepMAC: hardwareAddr(v6Dev.MACAddr()),
		})
		if err != nil {
			return nil, err
		}
		leaseAttrs.PublicIPv6 = ip.FromIP6(publicIPv6)
		leaseAttrs.BackendV6Data = json.RawMessage(data)
	}
	return leaseAttrs, nil
}

func (be *VXLANBackend) RegisterNetwork(ctx context.Context, wg *sync.WaitGroup, config *subnet.Config) (backend.Network, error) {
	// Parse our configuration
	cfg, err := parseVXLANConfig(config.Backend, be.extIface.Iface.MTU)
	if err != nil {
		return nil, fmt.Errorf("error decoding VXLAN backend config: %w", err)
	}
	log.Infof("VXLAN config: VNI=%d Port=%d GBP=%v Learning=%v DirectRouting=%v", cfg.VNI, cfg.Port, cfg.GBP, cfg.Learning, cfg.DirectRouting)

	dev, v6Dev, err := createVXLANDevice(ctx, config, cfg, be.subnetMgr, be.extIface.Iface.Index, be.extIface.ExtAddr, be.extIface.ExtV6Addr, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create vxlan device: %w", err)
	}

	subnetAttrs, err := newSubnetAttrs(be.extIface.ExtAddr, be.extIface.ExtV6Addr, uint32(cfg.VNI), dev, v6Dev)
	if err != nil {
		return nil, err
	}

	lease, err := be.subnetMgr.AcquireLease(ctx, subnetAttrs)
	switch err {
	case nil:
	case context.Canceled, context.DeadlineExceeded:
		return nil, err
	default:
		return nil, fmt.Errorf("failed to acquire lease: %v", err)
	}

	// Ensure that the device has a /32 address so that no broadcast routes are created.
	// This IP is just used as a source address for host to workload traffic (so
	// the return path for the traffic has an address on the flannel network to use as the destination)
	if err := configureDeviceIPv4IPv6(dev, v6Dev, lease, config); err != nil {
		return nil, err
	}

	nw, err := newNetwork(be.subnetMgr, be.extIface, dev, v6Dev, ip.IP4Net{}, lease, cfg.MTU)
	if err != nil {
		return nil, err
	}
	if config.EnableIPv4 {
		nw.network = config.Network.ToIPNet()
	}
	if config.EnableIPv6 {
		nw.v6Network = config.IPv6Network.ToIPNet()
	}
	return nw, nil
}

type VXLANConfig struct {
	VNI           int  `json:"vni"`
	Port          int  `json:"port"`
	MTU           int  `json:"mtu"`
	GBP           bool `json:"gbp"`
	Learning      bool `json:"learning"`
	DirectRouting bool `json:"directRouting"`
}

func parseVXLANConfig(config json.RawMessage, defaultMTU int) (VXLANConfig, error) {
	cfg := VXLANConfig{
		VNI: defaultVNI,
		MTU: defaultMTU,
	}

	if len(config) > 0 {
		if err := json.Unmarshal(config, &cfg); err != nil {
			return VXLANConfig{}, err
		}
	}

	// The VNI is a 24-bit field in the VXLAN header. Catch values the
	// kernel cannot represent here instead of letting them wrap through
	// the uint32 conversion or fail later with a netlink error.
	if cfg.VNI < 1 || cfg.VNI > 16777215 {
		return VXLANConfig{}, fmt.Errorf("invalid VXLAN backend config: VNI %d must be between 1 and 16777215", cfg.VNI)
	}
	// A zero port leaves the kernel default in place.
	if cfg.Port < 0 || cfg.Port > 65535 {
		return VXLANConfig{}, fmt.Errorf("invalid VXLAN backend config: Port %d must be between 0 and 65535", cfg.Port)
	}
	if cfg.MTU <= 0 {
		return VXLANConfig{}, fmt.Errorf("invalid VXLAN backend config: MTU %d must be positive", cfg.MTU)
	}
	return cfg, nil
}

func createVXLANDevice(ctx context.Context,
	config *subnet.Config,
	cfg VXLANConfig,
	subnetMgr subnet.Manager,
	extIfaceID int,
	extIfaceIP net.IP,
	extIfaceV6IP net.IP,
	prevMAC net.HardwareAddr,
	prevV6MAC net.HardwareAddr,
) (dev, v6Dev *vxlanDevice, err error) {
	// When flannel is restarted, it will get the MAC address from the node annotations to set flannel.1 MAC address.
	// When the device is recreated, prevMAC and prevV6MAC are the MAC addresses of the devices it replaces, used
	// when no stored MAC address is returned, for example because the API server cannot be reached.
	var hwAddr, hwAddrv6 net.HardwareAddr

	macStr, macStrv6 := subnetMgr.GetStoredMacAddresses(ctx)
	if macStr != "" {
		hwAddr, err = net.ParseMAC(macStr)
		if err != nil {
			log.Errorf("Failed to parse mac addr(%s): %v", macStr, err)
		}
		log.Infof("Interface flannel.%d mac address set to: %s", cfg.VNI, macStr)
	}
	if hwAddr == nil && prevMAC != nil {
		hwAddr = prevMAC
		log.Infof("Interface flannel.%d keeps its previous mac address: %s", cfg.VNI, prevMAC)
	}

	if config.EnableIPv4 {
		devAttrs := vxlanDeviceAttrs{
			vni:       uint32(cfg.VNI),
			name:      fmt.Sprintf("flannel.%d", cfg.VNI),
			MTU:       cfg.MTU,
			vtepIndex: extIfaceID,
			vtepAddr:  extIfaceIP,
			vtepPort:  cfg.Port,
			gbp:       cfg.GBP,
			learning:  cfg.Learning,
			hwAddr:    hwAddr,
		}

		dev, err = newVXLANDevice(&devAttrs)
		if err != nil {
			return nil, nil, err
		}
		dev.directRouting = cfg.DirectRouting
	}

	if macStrv6 != "" {
		hwAddrv6, err = net.ParseMAC(macStrv6)
		if err != nil {
			log.Errorf("Failed to parse mac addr(%s): %v", macStrv6, err)
		}
		log.Infof("Interface flannel-v6.%d mac address set to: %s", cfg.VNI, macStrv6)
	}
	if hwAddrv6 == nil && prevV6MAC != nil {
		hwAddrv6 = prevV6MAC
		log.Infof("Interface flannel-v6.%d keeps its previous mac address: %s", cfg.VNI, prevV6MAC)
	}

	if config.EnableIPv6 {
		v6DevAttrs := vxlanDeviceAttrs{
			vni:       uint32(cfg.VNI),
			name:      fmt.Sprintf("flannel-v6.%d", cfg.VNI),
			MTU:       cfg.MTU,
			vtepIndex: extIfaceID,
			vtepAddr:  extIfaceV6IP,
			vtepPort:  cfg.Port,
			gbp:       cfg.GBP,
			learning:  cfg.Learning,
			hwAddr:    hwAddrv6,
		}
		v6Dev, err = newVXLANDevice(&v6DevAttrs)
		if err != nil {
			return nil, nil, err
		}
		v6Dev.directRouting = cfg.DirectRouting
	}

	return dev, v6Dev, nil
}

func configureDeviceIPv4IPv6(dev *vxlanDevice, v6Dev *vxlanDevice, lease *lease.Lease, config *subnet.Config) error {
	// Configure IPv4 if enabled
	if config.EnableIPv4 {
		if lease.Subnet.Empty() {
			return fmt.Errorf("failed to configure interface %s: IPv4 is enabled but the lease has no IPv4", dev.link.Attrs().Name)
		}
		if err := dev.Configure(ip.IP4Net{IP: lease.Subnet.IP, PrefixLen: 32}, config.Network); err != nil {
			return fmt.Errorf("failed to configure interface %s: %w", dev.link.Attrs().Name, err)
		}
	}

	// Configure IPv6 if enabled
	if config.EnableIPv6 {
		if lease.IPv6Subnet.Empty() {
			return fmt.Errorf("failed to configure interface %s: IPv6 is enabled but the lease has no IPv6", v6Dev.link.Attrs().Name)
		}
		if err := v6Dev.ConfigureIPv6(ip.IP6Net{IP: lease.IPv6Subnet.IP, PrefixLen: 128}, config.IPv6Network); err != nil {
			return fmt.Errorf("failed to configure interface %s: %w", v6Dev.link.Attrs().Name, err)
		}
	}

	return nil
}

// So we can make it JSON (un)marshalable
type hardwareAddr net.HardwareAddr

func (hw hardwareAddr) MarshalJSON() ([]byte, error) {
	return []byte(fmt.Sprintf("%q", net.HardwareAddr(hw))), nil
}

func (hw *hardwareAddr) UnmarshalJSON(bytes []byte) error {
	if len(bytes) < 2 || bytes[0] != '"' || bytes[len(bytes)-1] != '"' {
		return fmt.Errorf("error parsing hardware addr")
	}

	bytes = bytes[1 : len(bytes)-1]

	mac, err := net.ParseMAC(string(bytes))
	if err != nil {
		return err
	}

	*hw = hardwareAddr(mac)
	return nil
}
