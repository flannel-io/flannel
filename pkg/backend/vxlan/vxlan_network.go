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

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sync"
	"syscall"
	"time"

	"github.com/flannel-io/flannel/pkg/backend"
	"github.com/flannel-io/flannel/pkg/ip"
	"github.com/flannel-io/flannel/pkg/lease"
	"github.com/flannel-io/flannel/pkg/retry"
	"github.com/flannel-io/flannel/pkg/subnet"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	log "k8s.io/klog/v2"
)

type network struct {
	backend.SimpleNetwork
	dev       *vxlanDevice
	v6Dev     *vxlanDevice
	subnetMgr subnet.Manager
	mtu       int

	// knownLeases holds the remote leases that have been handed to
	// handleSubnetEvents, so that their ARP, FDB and route entries can be
	// written again after the VXLAN device is recreated. It is only used
	// from the Run loop.
	knownLeases lease.LeaseWatcher

	// network and v6Network are the flannel networks. Routes to subnets
	// inside them that no remote lease owns are removed at startup.
	network   *net.IPNet
	v6Network *net.IPNet
}

// recreatedDevices carries the devices built by reCreateVxlan back to the
// Run loop, which owns nw.dev, nw.v6Dev and the lease handling.
type recreatedDevices struct {
	dev   *vxlanDevice
	v6Dev *vxlanDevice
}

const (
	encapOverhead = 50
)

func newNetwork(subnetMgr subnet.Manager, extIface *backend.ExternalInterface, dev *vxlanDevice, v6Dev *vxlanDevice, _ ip.IP4Net, lease *lease.Lease, mtu int) (*network, error) {
	nw := &network{
		SimpleNetwork: backend.SimpleNetwork{
			SubnetLease: lease,
			ExtIface:    extIface,
		},
		subnetMgr: subnetMgr,
		dev:       dev,
		v6Dev:     v6Dev,
		mtu:       mtu,
	}

	return nw, nil
}

func (nw *network) Run(ctx context.Context) {
	var wg sync.WaitGroup

	log.V(0).Info("watching for new subnet leases")
	leaseEvents := make(chan []lease.Event)
	vxlanMissingChan := make(chan bool, 1) // buffered to avoid blocking
	vxlanRecreatedChan := make(chan recreatedDevices, 1)
	nw.knownLeases.OwnLease = nw.SubnetLease

	wg.Add(1)
	// Set before the first batch is sent on leaseEvents.
	var initialComplete bool
	go func() {
		subnet.WatchLeasesWithInitialStatus(ctx, nw.subnetMgr, nw.SubnetLease, leaseEvents, func(complete bool) {
			initialComplete = complete
		})
		log.V(1).Info("WatchLeases exited")
		wg.Done()
	}()

	wg.Add(1)
	go func() {
		nw.watchVXLANDevice(ctx, vxlanMissingChan)
		log.V(1).Info("WatchVXLANDevice exited")
		wg.Done()
	}()

	defer wg.Wait()

	initial := true
	for {
		select {
		case evtBatch, ok := <-leaseEvents:
			if !ok {
				log.Infof("leaseEvents chan closed")
				return
			}
			nw.knownLeases.Update(evtBatch)
			nw.handleSubnetEvents(evtBatch)
			if initial {
				if initialComplete {
					nw.deleteStaleRoutes()
				} else {
					log.Warning("Initial set of leases is incomplete, not removing stale routes")
				}
				initial = false
			}

		case _, ok := <-vxlanMissingChan:
			if !ok {
				log.Infof("vxlanMissingChan closed")
				return
			}
			log.Info("vxlan device missing, attempting to recreate...")

			// Offload recreate so this loop doesn’t block handleSubnetEvents.
			// The new devices are handed back through vxlanRecreatedChan so
			// that this loop installs them and re-applies the known leases.
			// The MAC addresses are read here, where nw.dev is written.
			prevMAC, prevV6MAC := nw.deviceMACs()
			go func() {
				dev, v6Dev, err := nw.reCreateVxlan(ctx, prevMAC, prevV6MAC)
				if err != nil {
					log.Errorf("failed to recreate vxlan: %v", err)
					return
				}
				select {
				case vxlanRecreatedChan <- recreatedDevices{dev: dev, v6Dev: v6Dev}:
				case <-ctx.Done():
				}
			}()

		case recreated := <-vxlanRecreatedChan:
			nw.useRecreatedDevices(recreated)
		}
	}
}

// useRecreatedDevices installs the devices built by reCreateVxlan and writes
// the ARP, FDB and route entries of every known remote lease again. The kernel
// removes those entries together with the old device, and lease events are
// only delivered when a lease changes, so without this replay the node stays
// cut off from the other nodes' pod subnets until flannel restarts.
func (nw *network) useRecreatedDevices(recreated recreatedDevices) {
	nw.dev = recreated.dev
	nw.v6Dev = recreated.v6Dev
	if nw.dev != nil {
		nw.mtu = nw.dev.link.Attrs().MTU
	} else if nw.v6Dev != nil {
		nw.mtu = nw.v6Dev.link.Attrs().MTU
	}

	batch := nw.knownLeaseEvents()
	if len(batch) == 0 {
		return
	}
	log.Infof("re-applying %d known subnet lease(s) to the recreated vxlan device", len(batch))
	nw.handleSubnetEvents(batch)
}

// deviceMACs returns the MAC addresses of the current VXLAN devices. The
// other nodes reach this node through them: their ARP and FDB entries for
// this node hold these addresses, and recreating a device publishes no new
// lease, so a recreated device has to keep them.
func (nw *network) deviceMACs() (mac, v6MAC net.HardwareAddr) {
	if nw.dev != nil {
		mac = nw.dev.MACAddr()
	}
	if nw.v6Dev != nil {
		v6MAC = nw.v6Dev.MACAddr()
	}
	return mac, v6MAC
}

// deleteStaleRoutes removes the routes left behind by a previous run for
// subnets that are not owned by any known remote lease.
func (nw *network) deleteStaleRoutes() {
	var expected, v6Expected []*net.IPNet
	for _, l := range nw.knownLeases.Leases {
		if l.EnableIPv4 {
			expected = append(expected, l.Subnet.ToIPNet())
		}
		if l.EnableIPv6 && l.IPv6Subnet.IP != nil {
			v6Expected = append(v6Expected, l.IPv6Subnet.ToIPNet())
		}
	}
	if nw.dev != nil && nw.SubnetLease != nil {
		backend.DeleteStaleRoutes(netlink.FAMILY_V4, backend.StaleRouteScope{
			Network:     nw.network,
			PrefixLen:   int(nw.SubnetLease.Subnet.PrefixLen),
			TunnelLinks: []int{nw.dev.link.Attrs().Index},
		}, expected)
	}
	if nw.v6Dev != nil && nw.SubnetLease != nil {
		backend.DeleteStaleRoutes(netlink.FAMILY_V6, backend.StaleRouteScope{
			Network:     nw.v6Network,
			PrefixLen:   int(nw.SubnetLease.IPv6Subnet.PrefixLen),
			TunnelLinks: []int{nw.v6Dev.link.Attrs().Index},
		}, v6Expected)
	}
}

// knownLeaseEvents returns an EventAdded for every known remote lease.
func (nw *network) knownLeaseEvents() []lease.Event {
	batch := make([]lease.Event, 0, len(nw.knownLeases.Leases))
	for _, l := range nw.knownLeases.Leases {
		batch = append(batch, lease.Event{Type: lease.EventAdded, Lease: l})
	}
	return batch
}

// linkSubscribeFunc matches the signature of netlink.LinkSubscribe. It exists
// so tests can substitute a fake subscription instead of a real netlink socket.
type linkSubscribeFunc func(ch chan<- netlink.LinkUpdate, done <-chan struct{}) error

func (nw *network) watchVXLANDevice(ctx context.Context, vxlanMissingChan chan<- bool) {
	nw.watchVXLANDeviceWithSubscriber(ctx, vxlanMissingChan, netlink.LinkSubscribe, time.Second)
}

// watchVXLANDeviceWithSubscriber does the work for watchVXLANDevice. subscribe
// and retryDelay are parameterized so tests can run this without a real
// netlink socket and without waiting on production-sized delays.
func (nw *network) watchVXLANDeviceWithSubscriber(ctx context.Context, vxlanMissingChan chan<- bool, subscribe linkSubscribeFunc, retryDelay time.Duration) {
	log.Info("starting vxlan device watcher")
	if nw.dev == nil {
		log.Error("vxlan device is nil, cannot watch for events")
		return
	}

	updates := make(chan netlink.LinkUpdate)
	done := make(chan struct{})

	// The initial subscription must succeed for the watcher to be of any use,
	// so - as before - a failure here is fatal.
	if err := subscribe(updates, done); err != nil {
		log.Fatalf("failed to subscribe to netlink: %v", err)
	}

	name := nw.dev.link.Attrs().Name
	defer close(vxlanMissingChan)
	for {
		select {
		case <-ctx.Done():
			close(done)
			log.Info("stopping vxlan device watcher")
			return

		case update, ok := <-updates:
			if !ok {
				// The subscription's netlink socket died (e.g. ENOBUFS caused
				// the kernel to drop messages and the receive loop to exit).
				// Release this attempt's done-goroutine/socket and
				// re-establish the subscription; a dead subscription must not
				// silently stop the watcher or close vxlanMissingChan.
				close(done)
				log.Warning("vxlan device watcher: netlink subscription closed, resubscribing")
				updates, done = linkResubscribe(ctx, subscribe, retryDelay)
				if updates == nil {
					log.Info("stopping vxlan device watcher")
					return
				}
				continue
			}

			if update.Link == nil || update.Attrs() == nil {
				continue
			}
			// Detect deletion
			if update.Attrs().Name == name && update.Header.Type == unix.RTM_DELLINK {
				log.Infof("Interface %s deleted", name)
				select {
				case vxlanMissingChan <- true:
				default:
					// Skip if signal already queued
				}
			}
		}
	}
}

// waitForRetry waits for retryDelay, interruptible by ctx cancellation. It
// returns false if ctx was canceled during the wait, true if the delay
// elapsed normally.
func waitForRetry(ctx context.Context, retryDelay time.Duration) bool {
	timer := time.NewTimer(retryDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// linkResubscribe waits retryDelay and then calls subscribe, repeating
// (wait, attempt) until an attempt succeeds or ctx is canceled. It returns
// (nil, nil) if ctx is canceled before a subscription could be established.
//
// Waiting before every attempt - including the first, which follows an
// established subscription's updates channel closing - matters: without it,
// a subscribe() call that succeeds but whose Receive() goroutine fails again
// immediately (e.g. a persistent ENOBUFS condition) would tear its updates
// channel down right away too, and the caller would loop back into
// linkResubscribe with no delay at all, spinning.
func linkResubscribe(ctx context.Context, subscribe linkSubscribeFunc, retryDelay time.Duration) (chan netlink.LinkUpdate, chan struct{}) {
	for {
		if !waitForRetry(ctx, retryDelay) {
			return nil, nil
		}

		updates := make(chan netlink.LinkUpdate)
		done := make(chan struct{})
		if err := subscribe(updates, done); err != nil {
			close(done)
			log.Errorf("failed to resubscribe to netlink: %v, retrying in %s", err, retryDelay)
			continue
		}
		return updates, done
	}
}

// reCreateVxlan builds new VXLAN devices once the external interface is back.
// It does not modify nw.dev or nw.v6Dev; the caller installs the returned
// devices from the Run loop.
func (nw *network) reCreateVxlan(ctx context.Context, prevMAC, prevV6MAC net.HardwareAddr) (*vxlanDevice, *vxlanDevice, error) {
	backoff := time.Second
	maxBackoff := 30 * time.Second

	for {
		select {
		case <-ctx.Done():
			return nil, nil, fmt.Errorf("context canceled, stopping vxlan recreate")
		default:
		}

		extIface, _ := net.InterfaceByName(nw.ExtIface.IfaceName)
		if extIface == nil {
			log.Infof("external interface %s not found, retrying in %s", nw.ExtIface.IfaceName, backoff)
			retryAfterBackoff(&backoff, maxBackoff)
			continue
		}

		config, err := nw.subnetMgr.GetNetworkConfig(ctx)
		if err != nil {
			log.Errorf("failed to get network config: %v", err)
			retryAfterBackoff(&backoff, maxBackoff)
			continue
		}

		cfg, err := parseVXLANConfig(config.Backend, extIface.MTU)
		if err != nil {
			log.Errorf("failed to parse vxlan config: %v", err)
			retryAfterBackoff(&backoff, maxBackoff)
			continue
		}

		var ifaceAddr, ifaceAddrV6 net.IP

		if config.EnableIPv4 {
			addrs, err := ip.GetInterfaceIP4Addrs(extIface)
			if err != nil {
				log.Errorf("error getting IPv4 addresses for %s: %v", extIface.Name, err)
				retryAfterBackoff(&backoff, maxBackoff)
				continue
			}
			if len(addrs) == 0 {
				log.Warningf("no IPv4 addresses found for interface %s, retrying", extIface.Name)
				retryAfterBackoff(&backoff, maxBackoff)
				continue
			}
			ifaceAddr = addrs[0]
		}

		if config.EnableIPv6 {
			addrs, err := ip.GetInterfaceIP6Addrs(extIface)
			if err != nil {
				log.Errorf("error getting IPv6 addresses for %s: %v", extIface.Name, err)
				retryAfterBackoff(&backoff, maxBackoff)
				continue
			}
			if len(addrs) == 0 {
				log.Warningf("no IPv6 addresses found for interface %s, retrying", extIface.Name)
				retryAfterBackoff(&backoff, maxBackoff)
				continue
			}
			ifaceAddrV6 = addrs[0]
		}

		// Create the VXLAN device. ifaceAddr / ifaceAddrV6 stay nil
		// when their family is disabled, so the v4-only and v6-only
		// paths see the same shape: createVXLANDevice already gates
		// the v4 / v6 code paths on config.EnableIPv4 / EnableIPv6.
		dev, v6Dev, err := createVXLANDevice(ctx, config, cfg, nw.subnetMgr, extIface.Index, ifaceAddr, ifaceAddrV6, prevMAC, prevV6MAC)
		if err != nil {
			log.Errorf("failed to create vxlan device: %v", err)
			retryAfterBackoff(&backoff, maxBackoff)
			continue
		}

		if err := configureDeviceIPv4IPv6(dev, v6Dev, nw.SubnetLease, config); err != nil {
			log.Errorf("failed to configure vxlan device: %v", err)
			retryAfterBackoff(&backoff, maxBackoff)
			continue
		}

		if dev != nil {
			log.Infof("VXLAN device %s recreated successfully", dev.link.Attrs().Name)
		}
		if v6Dev != nil {
			log.Infof("VXLAN device %s recreated successfully", v6Dev.link.Attrs().Name)
		}
		return dev, v6Dev, nil
	}
}

func retryAfterBackoff(backoff *time.Duration, maxBackoff time.Duration) {
	time.Sleep(*backoff)
	*backoff = minDuration(*backoff*2, maxBackoff)
}

// helper to cap exponential backoff
func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func (nw *network) MTU() int {
	return nw.mtu - encapOverhead
}

type vxlanLeaseAttrs struct {
	VNI     uint32
	VtepMAC hardwareAddr
}

func (nw *network) handleSubnetEvents(batch []lease.Event) {
	for _, event := range batch {
		sn := event.Lease.Subnet
		v6Sn := event.Lease.IPv6Subnet
		attrs := event.Lease.Attrs
		log.Infof("Received Subnet Event with VxLan: %s", attrs.String())
		if attrs.BackendType != "vxlan" {
			log.Warningf("ignoring non-vxlan v4Subnet(%s) v6Subnet(%s): type=%v", sn, v6Sn, attrs.BackendType)
			continue
		}

		var (
			vxlanAttrs, v6VxlanAttrs           vxlanLeaseAttrs
			directRoutingOK, v6DirectRoutingOK bool
			directRoute, v6DirectRoute         netlink.Route
			vxlanRoute, v6VxlanRoute           netlink.Route
		)

		if event.Lease.EnableIPv4 && nw.dev != nil {
			if err := json.Unmarshal(attrs.BackendData, &vxlanAttrs); err != nil {
				log.Error("error decoding subnet lease JSON: ", err)
				continue
			}

			// This route is used when traffic should be vxlan encapsulated
			vxlanRoute = netlink.Route{
				LinkIndex: nw.dev.link.Attrs().Index,
				Scope:     netlink.SCOPE_UNIVERSE,
				Dst:       sn.ToIPNet(),
				Gw:        sn.IP.ToIP(),
			}
			vxlanRoute.SetFlag(syscall.RTNH_F_ONLINK)

			// directRouting is where the remote host is on the same subnet so vxlan isn't required.
			directRoute = netlink.Route{
				Dst: sn.ToIPNet(),
				Gw:  attrs.PublicIP.ToIP(),
			}
			if nw.dev.directRouting {
				if dr, err := ip.DirectRouting(attrs.PublicIP.ToIP()); err != nil {
					log.Error(err)
				} else {
					directRoutingOK = dr
				}
			}
		}

		if event.Lease.EnableIPv6 && nw.v6Dev != nil {
			if err := json.Unmarshal(attrs.BackendV6Data, &v6VxlanAttrs); err != nil {
				log.Error("error decoding v6 subnet lease JSON: ", err)
				continue
			}
			if v6Sn.IP != nil && nw.v6Dev != nil {
				v6VxlanRoute = netlink.Route{
					LinkIndex: nw.v6Dev.link.Attrs().Index,
					Scope:     netlink.SCOPE_UNIVERSE,
					Dst:       v6Sn.ToIPNet(),
					Gw:        v6Sn.IP.ToIP(),
				}
				v6VxlanRoute.SetFlag(syscall.RTNH_F_ONLINK)

				// directRouting is where the remote host is on the same subnet so vxlan isn't required.
				v6DirectRoute = netlink.Route{
					Dst: v6Sn.ToIPNet(),
					Gw:  attrs.PublicIPv6.ToIP(),
				}

				if nw.v6Dev.directRouting {
					if v6Dr, err := ip.DirectRouting(attrs.PublicIPv6.ToIP()); err != nil {
						log.Error(err)
					} else {
						v6DirectRoutingOK = v6Dr
					}
				}
			}
		}

		switch event.Type {
		case lease.EventAdded:
			if event.Lease.EnableIPv4 {
				if directRoutingOK {
					log.V(2).Infof("Adding direct route to subnet: %s PublicIP: %s", sn, attrs.PublicIP)

					if err := retry.Do(func() error {
						return netlink.RouteReplace(backend.Tagged(directRoute))
					}); err != nil {
						log.Errorf("Error adding route to %v via %v: %v", sn, attrs.PublicIP, err)
						continue
					}
				} else {
					log.V(2).Infof("adding subnet: %s PublicIP: %s VtepMAC: %s", sn, attrs.PublicIP, net.HardwareAddr(vxlanAttrs.VtepMAC))
					if err := retry.Do(func() error {
						return nw.dev.AddARP(neighbor{IP: sn.IP, MAC: net.HardwareAddr(vxlanAttrs.VtepMAC)})
					}); err != nil {
						log.Error("AddARP failed: ", err)
						continue
					}

					if err := retry.Do(func() error {
						return nw.dev.AddFDB(neighbor{IP: attrs.PublicIP, MAC: net.HardwareAddr(vxlanAttrs.VtepMAC)})
					}); err != nil {
						log.Error("AddFDB failed: ", err)

						// Try to clean up the ARP entry then continue
						if err := retry.Do(func() error {
							return nw.dev.DelARP(neighbor{IP: event.Lease.Subnet.IP, MAC: net.HardwareAddr(vxlanAttrs.VtepMAC)})
						}); err != nil {
							log.Error("DelARP failed: ", err)
						}

						continue
					}

					// Set the route - the kernel would ARP for the Gw IP address if it hadn't already been set above so make sure
					// this is done last.
					if err := retry.Do(func() error {
						return netlink.RouteReplace(backend.Tagged(vxlanRoute))
					}); err != nil {
						log.Errorf("failed to add vxlanRoute (%s -> %s): %v", vxlanRoute.Dst, vxlanRoute.Gw, err)

						// Try to clean up both the ARP and FDB entries then continue
						if err := nw.dev.DelARP(neighbor{IP: event.Lease.Subnet.IP, MAC: net.HardwareAddr(vxlanAttrs.VtepMAC)}); err != nil {
							log.Error("DelARP failed: ", err)
						}

						if err := nw.dev.DelFDB(neighbor{IP: event.Lease.Attrs.PublicIP, MAC: net.HardwareAddr(vxlanAttrs.VtepMAC)}); err != nil {
							log.Error("DelFDB failed: ", err)
						}

						continue
					}
				}
			}
			if event.Lease.EnableIPv6 {
				if v6DirectRoutingOK {
					log.V(2).Infof("Adding v6 direct route to v6 subnet: %s PublicIPv6: %s", v6Sn, attrs.PublicIPv6)

					if err := retry.Do(func() error {
						return netlink.RouteReplace(backend.Tagged(v6DirectRoute))
					}); err != nil {
						log.Errorf("Error adding v6 route to %v via %v: %v", v6Sn, attrs.PublicIPv6, err)
						continue
					}
				} else {
					log.V(2).Infof("adding v6 subnet: %s PublicIPv6: %s VtepMAC: %s", v6Sn, attrs.PublicIPv6, net.HardwareAddr(v6VxlanAttrs.VtepMAC))
					if err := retry.Do(func() error {
						return nw.v6Dev.AddV6ARP(neighbor{IP6: v6Sn.IP, MAC: net.HardwareAddr(v6VxlanAttrs.VtepMAC)})
					}); err != nil {
						log.Error("AddV6ARP failed: ", err)
						continue
					}

					if err := retry.Do(func() error {
						return nw.v6Dev.AddV6FDB(neighbor{IP6: attrs.PublicIPv6, MAC: net.HardwareAddr(v6VxlanAttrs.VtepMAC)})
					}); err != nil {
						log.Error("AddV6FDB failed: ", err)

						// Try to clean up the ARP entry then continue
						if err := nw.v6Dev.DelV6ARP(neighbor{IP6: event.Lease.IPv6Subnet.IP, MAC: net.HardwareAddr(v6VxlanAttrs.VtepMAC)}); err != nil {
							log.Error("DelV6ARP failed: ", err)
						}

						continue
					}

					// Set the route - the kernel would ARP for the Gw IP address if it hadn't already been set above so make sure
					// this is done last.
					if err := retry.Do(func() error {
						return netlink.RouteReplace(backend.Tagged(v6VxlanRoute))
					}); err != nil {
						log.Errorf("failed to add v6 vxlanRoute (%s -> %s): %v", v6VxlanRoute.Dst, v6VxlanRoute.Gw, err)

						// Try to clean up both the ARP and FDB entries then continue
						if err := retry.Do(func() error {
							return nw.v6Dev.DelV6ARP(neighbor{IP6: event.Lease.IPv6Subnet.IP, MAC: net.HardwareAddr(v6VxlanAttrs.VtepMAC)})
						}); err != nil {
							log.Error("DelV6ARP failed: ", err)
						}

						if err := retry.Do(func() error {
							return nw.v6Dev.DelV6FDB(neighbor{IP6: event.Lease.Attrs.PublicIPv6, MAC: net.HardwareAddr(v6VxlanAttrs.VtepMAC)})
						}); err != nil {
							log.Error("DelV6FDB failed: ", err)
						}

						continue
					}
				}
			}
		case lease.EventRemoved:
			if event.Lease.EnableIPv4 {
				if directRoutingOK {
					log.V(2).Infof("Removing direct route to subnet: %s PublicIP: %s", sn, attrs.PublicIP)
					if err := retry.Do(func() error {
						return netlink.RouteDel(&directRoute)
					}); err != nil {
						log.Errorf("Error deleting route to %v via %v: %v", sn, attrs.PublicIP, err)
					}
				} else {
					log.V(2).Infof("removing subnet: %s PublicIP: %s VtepMAC: %s", sn, attrs.PublicIP, net.HardwareAddr(vxlanAttrs.VtepMAC))

					// Try to remove all entries - don't bail out if one of them fails.
					if err := retry.Do(func() error {
						return nw.dev.DelARP(neighbor{IP: sn.IP, MAC: net.HardwareAddr(vxlanAttrs.VtepMAC)})
					}); err != nil {
						log.Error("DelARP failed: ", err)
					}

					if err := retry.Do(func() error {
						return nw.dev.DelFDB(neighbor{IP: attrs.PublicIP, MAC: net.HardwareAddr(vxlanAttrs.VtepMAC)})
					}); err != nil {
						log.Error("DelFDB failed: ", err)
					}

					if err := retry.Do(func() error {
						return netlink.RouteDel(&vxlanRoute)
					}); err != nil {
						log.Errorf("failed to delete vxlanRoute (%s -> %s): %v", vxlanRoute.Dst, vxlanRoute.Gw, err)
					}
				}
			}
			if event.Lease.EnableIPv6 {
				if v6DirectRoutingOK {
					log.V(2).Infof("Removing v6 direct route to subnet: %s PublicIP: %s", sn, attrs.PublicIPv6)
					if err := retry.Do(func() error {
						return netlink.RouteDel(&v6DirectRoute)
					}); err != nil {
						log.Errorf("Error deleting v6 route to %v via %v: %v", v6Sn, attrs.PublicIPv6, err)
					}
				} else {
					log.V(2).Infof("removing v6subnet: %s PublicIPv6: %s VtepMAC: %s", v6Sn, attrs.PublicIPv6, net.HardwareAddr(v6VxlanAttrs.VtepMAC))

					// Try to remove all entries - don't bail out if one of them fails.
					if err := retry.Do(func() error {
						return nw.v6Dev.DelV6ARP(neighbor{IP6: v6Sn.IP, MAC: net.HardwareAddr(v6VxlanAttrs.VtepMAC)})
					}); err != nil {
						log.Error("DelV6ARP failed: ", err)
					}

					if err := retry.Do(func() error {
						return nw.v6Dev.DelV6FDB(neighbor{IP6: attrs.PublicIPv6, MAC: net.HardwareAddr(v6VxlanAttrs.VtepMAC)})
					}); err != nil {
						log.Error("DelV6FDB failed: ", err)
					}

					if err := retry.Do(func() error {
						return netlink.RouteDel(&v6VxlanRoute)
					}); err != nil {
						log.Errorf("failed to delete v6 vxlanRoute (%s -> %s): %v", v6VxlanRoute.Dst, v6VxlanRoute.Gw, err)
					}
				}
			}
		default:
			log.Error("internal error: unknown event type: ", int(event.Type))
		}
	}
}
