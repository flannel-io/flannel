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

// DeleteStaleRoutes removes the routes that a previous flannel run left behind
// for subnets that no longer belong to any remote node. Lease removals that
// happen while flannel is down are never delivered as events, so these routes
// would otherwise stay forever and may even shadow the local pod subnet.
//
// It must only be called with the complete set of remote subnets, i.e. after
// the initial lease snapshot has been received. Only routes that look like
// they were created by flannel are deleted: they must have a gateway, use one
// of linkIndexes and point to a subnet inside network.
func DeleteStaleRoutes(family int, network *net.IPNet, expected []*net.IPNet, linkIndexes []int) {
	if network == nil {
		return
	}
	routes, err := netlink.RouteList(nil, family)
	if err != nil {
		log.Errorf("Unable to list routes to clean up stale flannel routes: %v", err)
		return
	}
	for _, r := range routes {
		if !isStaleRoute(r, network, expected, linkIndexes) {
			continue
		}
		log.Infof("Deleting stale route to %v via %v", r.Dst, r.Gw)
		if err := netlink.RouteDel(&r); err != nil {
			log.Errorf("Error deleting stale route to %v via %v: %v", r.Dst, r.Gw, err)
		}
	}
}

func isStaleRoute(r netlink.Route, network *net.IPNet, expected []*net.IPNet, linkIndexes []int) bool {
	if r.Dst == nil || r.Gw == nil || !containsNet(network, r.Dst) {
		return false
	}
	onFlannelLink := false
	for _, idx := range linkIndexes {
		if idx != 0 && r.LinkIndex == idx {
			onFlannelLink = true
			break
		}
	}
	if !onFlannelLink {
		return false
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
