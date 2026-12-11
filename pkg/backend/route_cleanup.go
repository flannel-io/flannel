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

package backend

import (
	"net"

	"github.com/vishvananda/netlink"
	log "k8s.io/klog/v2"
)

// RouteProtocol is the routing protocol identifier set on the routes that
// flannel installs, so that they can be told apart from routes added by the
// administrator or other software.
const RouteProtocol netlink.RouteProtocol = 77

// Tagged returns a copy of r marked with RouteProtocol. Routes are only tagged
// when they are added: deletions must also match untagged routes created by
// older flannel versions.
func Tagged(r netlink.Route) *netlink.Route {
	r.Protocol = RouteProtocol
	return &r
}

// StaleRouteScope describes which routes DeleteStaleRoutes may delete.
type StaleRouteScope struct {
	// Network is the flannel network. Only routes to subnets inside it are deleted.
	Network *net.IPNet
	// PrefixLen is the prefix length of the node subnets. Routes to subnets of
	// another size are not flannel routes and are kept.
	PrefixLen int
	// TunnelLinks are the indexes of the devices owned by flannel (e.g.
	// flannel.1). Untagged routes are only deleted on these devices; on any
	// other link, such as the external interface, only routes tagged with
	// RouteProtocol are deleted.
	TunnelLinks []int
}

// DeleteStaleRoutes removes the routes that a previous flannel run left behind
// for subnets that no longer belong to any remote node. Lease removals that
// happen while flannel is down are never delivered as events, so these routes
// would otherwise stay forever and may even shadow the local pod subnet.
//
// It must only be called with the complete set of remote subnets, i.e. after
// the initial lease snapshot has been received.
func DeleteStaleRoutes(family int, scope StaleRouteScope, expected []*net.IPNet) {
	if scope.Network == nil {
		return
	}
	routes, err := netlink.RouteList(nil, family)
	if err != nil {
		log.Errorf("Unable to list routes to clean up stale flannel routes: %v", err)
		return
	}
	for _, r := range routes {
		if !isStaleRoute(r, scope, expected) {
			continue
		}
		log.Infof("Deleting stale route to %v via %v", r.Dst, r.Gw)
		if err := netlink.RouteDel(&r); err != nil {
			log.Errorf("Error deleting stale route to %v via %v: %v", r.Dst, r.Gw, err)
		}
	}
}

func isStaleRoute(r netlink.Route, scope StaleRouteScope, expected []*net.IPNet) bool {
	if r.Dst == nil || r.Gw == nil || !containsNet(scope.Network, r.Dst) {
		return false
	}
	if ones, _ := r.Dst.Mask.Size(); ones != scope.PrefixLen {
		return false
	}
	if r.Protocol != RouteProtocol {
		onTunnel := false
		for _, idx := range scope.TunnelLinks {
			if idx != 0 && r.LinkIndex == idx {
				onTunnel = true
				break
			}
		}
		if !onTunnel {
			return false
		}
	}
	for _, e := range expected {
		if e != nil && sameNet(e, r.Dst) {
			return false
		}
	}
	return true
}

func containsNet(outer, inner *net.IPNet) bool {
	outerOnes, outerBits := outer.Mask.Size()
	innerOnes, innerBits := inner.Mask.Size()
	return outerBits == innerBits && innerOnes >= outerOnes && outer.Contains(inner.IP)
}

func sameNet(a, b *net.IPNet) bool {
	aOnes, aBits := a.Mask.Size()
	bOnes, bBits := b.Mask.Size()
	return aOnes == bOnes && aBits == bBits && a.IP.Equal(b.IP)
}
