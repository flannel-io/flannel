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
	scope := StaleRouteScope{
		Network:     mustCIDR(t, "10.244.0.0/16"),
		PrefixLen:   24,
		TunnelLinks: []int{5},
	}
	expected := []*net.IPNet{mustCIDR(t, "10.244.1.0/24")}
	gw := net.ParseIP("192.168.0.2")

	testCases := []struct {
		name  string
		route netlink.Route
		stale bool
	}{
		{"route of a deleted peer on the tunnel", netlink.Route{Dst: mustCIDR(t, "10.244.2.0/24"), Gw: gw, LinkIndex: 5}, true},
		{"tagged route of a deleted peer on the tunnel", netlink.Route{Dst: mustCIDR(t, "10.244.2.0/24"), Gw: gw, LinkIndex: 5, Protocol: RouteProtocol}, true},
		{"tagged route of a deleted peer on another link", netlink.Route{Dst: mustCIDR(t, "10.244.2.0/24"), Gw: gw, LinkIndex: 7, Protocol: RouteProtocol}, true},
		{"untagged route on another link", netlink.Route{Dst: mustCIDR(t, "10.244.2.0/24"), Gw: gw, LinkIndex: 7}, false},
		{"route of a live peer", netlink.Route{Dst: mustCIDR(t, "10.244.1.0/24"), Gw: gw, LinkIndex: 5}, false},
		{"on-link route without gateway (cni0)", netlink.Route{Dst: mustCIDR(t, "10.244.2.0/24"), LinkIndex: 5}, false},
		{"route outside the flannel network", netlink.Route{Dst: mustCIDR(t, "10.245.2.0/24"), Gw: gw, LinkIndex: 5}, false},
		{"route wider than the flannel network", netlink.Route{Dst: mustCIDR(t, "10.0.0.0/8"), Gw: gw, LinkIndex: 5}, false},
		{"default route", netlink.Route{Gw: gw, LinkIndex: 5}, false},
		{"prefix length different from node subnets", netlink.Route{Dst: mustCIDR(t, "10.244.1.0/25"), Gw: gw, LinkIndex: 5, Protocol: RouteProtocol}, false},
		{"route wider than node subnets", netlink.Route{Dst: mustCIDR(t, "10.244.0.0/20"), Gw: gw, LinkIndex: 5}, false},
	}

	for _, tc := range testCases {
		if actual := isStaleRoute(tc.route, scope, expected); actual != tc.stale {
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
	foreign := mustCIDR(t, "10.244.3.0/24")
	gw := net.ParseIP("192.168.0.2")
	for _, r := range []*netlink.Route{
		Tagged(netlink.Route{Dst: live, Gw: gw, LinkIndex: br.Attrs().Index}),
		Tagged(netlink.Route{Dst: stale, Gw: gw, LinkIndex: br.Attrs().Index}),
		{Dst: foreign, Gw: gw, LinkIndex: br.Attrs().Index},
	} {
		if err := netlink.RouteAdd(r); err != nil {
			t.Fatal(err)
		}
	}

	// br stands for the external interface: only tagged routes may be deleted.
	DeleteStaleRoutes(netlink.FAMILY_V4, StaleRouteScope{Network: mustCIDR(t, "10.244.0.0/16"), PrefixLen: 24}, []*net.IPNet{live})

	routes, err := netlink.RouteList(br, netlink.FAMILY_V4)
	if err != nil {
		t.Fatal(err)
	}
	var foundLive, foundStale, foundForeign bool
	for _, r := range routes {
		if r.Dst == nil {
			continue
		}
		foundLive = foundLive || sameNet(r.Dst, live)
		foundStale = foundStale || sameNet(r.Dst, stale)
		foundForeign = foundForeign || sameNet(r.Dst, foreign)
	}
	if !foundForeign {
		t.Errorf("untagged route to %v was deleted", foreign)
	}
	if !foundLive {
		t.Errorf("route to live subnet %v was deleted", live)
	}
	if foundStale {
		t.Errorf("stale route to %v was not deleted", stale)
	}
}

func TestRouteAddTagsLegacyRoute(t *testing.T) {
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

	dst := mustCIDR(t, "10.244.1.0/24")
	route := &netlink.Route{Dst: dst, Gw: net.ParseIP("192.168.0.2"), LinkIndex: br.Attrs().Index}
	// Route created by a flannel version that did not tag its routes.
	if err := netlink.RouteAdd(route); err != nil {
		t.Fatal(err)
	}

	noop := func(netlink.Route) {}
	routeAdd(route, netlink.FAMILY_V4, noop, noop)

	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Dst: dst}, netlink.RT_FILTER_DST)
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 1 || routes[0].Protocol != RouteProtocol {
		t.Errorf("expected a single route tagged with protocol %d, got %v", RouteProtocol, routes)
	}
}
