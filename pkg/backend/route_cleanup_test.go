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
	"testing"

	"github.com/flannel-io/flannel/pkg/ns"
	"github.com/vishvananda/netlink"
)

func mustCIDR(t *testing.T, s string) *net.IPNet {
	t.Helper()
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestIsStaleRoute(t *testing.T) {
	network := mustCIDR(t, "10.244.0.0/16")
	expected := []*net.IPNet{mustCIDR(t, "10.244.1.0/24")}
	links := []int{5, 7}
	gw := net.ParseIP("192.168.0.2")

	testCases := []struct {
		name  string
		route netlink.Route
		stale bool
	}{
		{"route of a deleted peer", netlink.Route{Dst: mustCIDR(t, "10.244.2.0/24"), Gw: gw, LinkIndex: 5}, true},
		{"route of a deleted peer on second link", netlink.Route{Dst: mustCIDR(t, "10.244.2.0/24"), Gw: gw, LinkIndex: 7}, true},
		{"route of a live peer", netlink.Route{Dst: mustCIDR(t, "10.244.1.0/24"), Gw: gw, LinkIndex: 5}, false},
		{"on-link route without gateway (cni0)", netlink.Route{Dst: mustCIDR(t, "10.244.2.0/24"), LinkIndex: 5}, false},
		{"route on a non-flannel link", netlink.Route{Dst: mustCIDR(t, "10.244.2.0/24"), Gw: gw, LinkIndex: 9}, false},
		{"route outside the flannel network", netlink.Route{Dst: mustCIDR(t, "10.245.2.0/24"), Gw: gw, LinkIndex: 5}, false},
		{"route wider than the flannel network", netlink.Route{Dst: mustCIDR(t, "10.0.0.0/8"), Gw: gw, LinkIndex: 5}, false},
		{"default route", netlink.Route{Gw: gw, LinkIndex: 5}, false},
		{"same address, different prefix", netlink.Route{Dst: mustCIDR(t, "10.244.1.0/25"), Gw: gw, LinkIndex: 5}, true},
	}

	for _, tc := range testCases {
		if actual := isStaleRoute(tc.route, network, expected, links); actual != tc.stale {
			t.Errorf("%s: expected stale=%t, got %t", tc.name, tc.stale, actual)
		}
	}
}

func TestDeleteStaleRoutes(t *testing.T) {
	teardown := ns.SetUpNetlinkTest(t)
	defer teardown()

	la := netlink.NewLinkAttrs()
	la.Name = "br"
	br := &netlink.Bridge{LinkAttrs: la}
	if err := netlink.LinkAdd(br); err != nil {
		t.Fatal(err)
	}
	if err := netlink.AddrAdd(br, &netlink.Addr{IPNet: &net.IPNet{IP: net.ParseIP("192.168.0.1"), Mask: net.CIDRMask(24, 32)}}); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(br); err != nil {
		t.Fatal(err)
	}

	live := mustCIDR(t, "10.244.1.0/24")
	stale := mustCIDR(t, "10.244.2.0/24")
	gw := net.ParseIP("192.168.0.2")
	for _, dst := range []*net.IPNet{live, stale} {
		if err := netlink.RouteAdd(&netlink.Route{Dst: dst, Gw: gw, LinkIndex: br.Attrs().Index}); err != nil {
			t.Fatal(err)
		}
	}

	DeleteStaleRoutes(netlink.FAMILY_V4, mustCIDR(t, "10.244.0.0/16"), []*net.IPNet{live}, []int{br.Attrs().Index})

	routes, err := netlink.RouteList(br, netlink.FAMILY_V4)
	if err != nil {
		t.Fatal(err)
	}
	var foundLive, foundStale bool
	for _, r := range routes {
		if r.Dst == nil {
			continue
		}
		foundLive = foundLive || sameNet(r.Dst, live)
		foundStale = foundStale || sameNet(r.Dst, stale)
	}
	if !foundLive {
		t.Errorf("route to live subnet %v was deleted", live)
	}
	if foundStale {
		t.Errorf("stale route to %v was not deleted", stale)
	}
}
