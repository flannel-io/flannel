// Copyright 2017 flannel authors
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

package backend

import (
	"net"
	"sync"
	"testing"

	"github.com/flannel-io/flannel/pkg/ip"
	"github.com/flannel-io/flannel/pkg/lease"
	"github.com/flannel-io/flannel/pkg/ns"
	"github.com/vishvananda/netlink"
)

func TestSyncHostGWLinkIndex(t *testing.T) {
	iface := &net.Interface{Index: 5, Name: "zt0"}
	dst := &net.IPNet{IP: net.ParseIP("10.1.0.0").To4(), Mask: net.CIDRMask(24, 32)}
	nw := RouteNetwork{
		SimpleNetwork: SimpleNetwork{ExtIface: &ExternalInterface{Iface: iface}},
		BackendType:   "host-gw",
		LinkIndex:     5,
		routes:        []netlink.Route{{Dst: dst, LinkIndex: 5}},
		v6Routes:      []netlink.Route{{LinkIndex: 5}},
	}
	nw.syncHostGWLinkIndex(func(name string) (int, error) {
		if name != "zt0" {
			t.Fatalf("lookup name = %q", name)
		}
		return 9, nil
	})
	if nw.LinkIndex != 9 || iface.Index != 9 {
		t.Fatalf("index = %d iface = %d", nw.LinkIndex, iface.Index)
	}
	if nw.routes[0].LinkIndex != 9 || nw.v6Routes[0].LinkIndex != 9 {
		t.Fatalf("routes not updated: %+v %+v", nw.routes[0], nw.v6Routes[0])
	}

	// same index is a no-op
	nw.syncHostGWLinkIndex(func(string) (int, error) { return 9, nil })
	if nw.LinkIndex != 9 {
		t.Fatal(nw.LinkIndex)
	}

	// ipip routes use the tunnel link, not the external iface
	nw.BackendType = "ipip"
	nw.LinkIndex = 5
	nw.routes[0].LinkIndex = 5
	nw.syncHostGWLinkIndex(func(string) (int, error) { return 11, nil })
	if nw.LinkIndex != 5 || nw.routes[0].LinkIndex != 5 {
		t.Fatalf("ipip index changed: %d %d", nw.LinkIndex, nw.routes[0].LinkIndex)
	}
}

func TestSyncHostGWLinkIndexConcurrent(t *testing.T) {
	iface := &net.Interface{Index: 5, Name: "zt0"}
	nw := RouteNetwork{
		SimpleNetwork: SimpleNetwork{ExtIface: &ExternalInterface{Iface: iface}},
		BackendType:   "host-gw",
		LinkIndex:     5,
	}
	nw.GetRoute = func(l *lease.Lease) *netlink.Route {
		return &netlink.Route{
			Dst:       l.Subnet.ToIPNet(),
			Gw:        l.Attrs.PublicIP.ToIP(),
			LinkIndex: nw.LinkIndex,
		}
	}

	gw := ip.FromIP(net.ParseIP("192.0.2.1"))
	sn := ip.IP4Net{IP: ip.FromIP(net.ParseIP("10.1.0.0")), PrefixLen: 24}
	l := lease.Lease{
		Subnet:     sn,
		EnableIPv4: true,
		Attrs:      lease.LeaseAttrs{PublicIP: gw, BackendType: "host-gw"},
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			idx := 5
			if i%2 == 1 {
				idx = 9
			}
			nw.syncHostGWLinkIndex(func(string) (int, error) { return idx, nil })
		}
	}()
	go func() {
		defer wg.Done()
		// run netlink calls in a private namespace so they don't touch the host
		teardown := ns.SetUpNetlinkTest(t)
		defer teardown()
		for i := 0; i < 50; i++ {
			nw.handleSubnetEvents([]lease.Event{{Type: lease.EventAdded, Lease: l}})
			nw.handleSubnetEvents([]lease.Event{{Type: lease.EventRemoved, Lease: l}})
		}
	}()
	wg.Wait()

	if len(nw.routes) != 0 {
		t.Fatalf("expected empty route cache after removals, got %+v", nw.routes)
	}
}

func TestRouteCache(t *testing.T) {
	teardown := ns.SetUpNetlinkTest(t)
	defer teardown()

	lo, err := netlink.LinkByName("lo")
	if err != nil {
		t.Fatal(err)
	}
	if err := netlink.AddrAdd(lo, &netlink.Addr{IPNet: &net.IPNet{IP: net.ParseIP("127.0.0.1"), Mask: net.CIDRMask(32, 32)}}); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(lo); err != nil {
		t.Fatal(err)
	}
	nw := RouteNetwork{
		SimpleNetwork: SimpleNetwork{
			ExtIface: &ExternalInterface{Iface: &net.Interface{Index: lo.Attrs().Index}},
		},
		BackendType: "host-gw",
		LinkIndex:   lo.Attrs().Index,
	}
	nw.GetRoute = func(lease *lease.Lease) *netlink.Route {
		return &netlink.Route{
			Dst:       lease.Subnet.ToIPNet(),
			Gw:        lease.Attrs.PublicIP.ToIP(),
			LinkIndex: nw.LinkIndex,
		}
	}
	gw1, gw2 := ip.FromIP(net.ParseIP("127.0.0.1")), ip.FromIP(net.ParseIP("127.0.0.2"))
	subnet1 := ip.IP4Net{IP: ip.FromIP(net.ParseIP("192.168.0.0")), PrefixLen: 24}
	nw.handleSubnetEvents([]lease.Event{
		{Type: lease.EventAdded, Lease: lease.Lease{
			Subnet: subnet1, EnableIPv4: true, Attrs: lease.LeaseAttrs{PublicIP: gw1, BackendType: "host-gw"}}},
	})
	if len(nw.routes) != 1 {
		t.Fatal(nw.routes)
	}
	if !routeEqual(nw.routes[0], netlink.Route{Dst: subnet1.ToIPNet(), Gw: gw1.ToIP(), LinkIndex: lo.Attrs().Index}) {
		t.Fatal(nw.routes[0])
	}
	// change gateway of previous route
	nw.handleSubnetEvents([]lease.Event{
		{Type: lease.EventAdded, Lease: lease.Lease{
			Subnet: subnet1, EnableIPv4: true, Attrs: lease.LeaseAttrs{PublicIP: gw2, BackendType: "host-gw"}}}})
	if len(nw.routes) != 1 {
		t.Fatal(nw.routes)
	}
	if !routeEqual(nw.routes[0], netlink.Route{Dst: subnet1.ToIPNet(), Gw: gw2.ToIP(), LinkIndex: lo.Attrs().Index}) {
		t.Fatal(nw.routes[0])
	}
}

func TestV6RouteCache(t *testing.T) {
	teardown := ns.SetUpNetlinkTest(t)
	defer teardown()

	la := netlink.NewLinkAttrs()
	la.Name = "br"
	br := &netlink.Bridge{LinkAttrs: la}
	if err := netlink.LinkAdd(br); err != nil {
		t.Fatal(err)
	}
	if err := netlink.AddrAdd(br, &netlink.Addr{IPNet: &net.IPNet{IP: net.ParseIP("2001:db8:1::1"), Mask: net.CIDRMask(64, 128)}}); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(br); err != nil {
		t.Fatal(err)
	}

	nw := RouteNetwork{
		SimpleNetwork: SimpleNetwork{
			ExtIface: &ExternalInterface{Iface: &net.Interface{Index: br.Attrs().Index}},
		},
		BackendType: "host-gw",
		LinkIndex:   br.Attrs().Index,
	}
	nw.GetV6Route = func(lease *lease.Lease) *netlink.Route {
		return &netlink.Route{
			Dst:       lease.IPv6Subnet.ToIPNet(),
			Gw:        lease.Attrs.PublicIPv6.ToIP(),
			LinkIndex: nw.LinkIndex,
		}
	}
	gw1, gw2 := ip.FromIP6(net.ParseIP("2001:db8:1::2")), ip.FromIP6(net.ParseIP("2001:db8:1::10"))
	subnet1 := ip.IP6Net{IP: ip.FromIP6(net.ParseIP("2001:db8:ffff::")), PrefixLen: 64}
	nw.handleSubnetEvents([]lease.Event{
		{Type: lease.EventAdded, Lease: lease.Lease{
			IPv6Subnet: subnet1, EnableIPv6: true, Attrs: lease.LeaseAttrs{PublicIPv6: gw1, BackendType: "host-gw"}}},
	})
	if len(nw.v6Routes) != 1 {
		t.Fatal(nw.v6Routes)
	}
	if !routeEqual(nw.v6Routes[0], netlink.Route{Dst: subnet1.ToIPNet(), Gw: gw1.ToIP(), LinkIndex: br.Attrs().Index}) {
		t.Fatal(nw.v6Routes[0])
	}
	// change gateway of previous route
	nw.handleSubnetEvents([]lease.Event{
		{Type: lease.EventAdded, Lease: lease.Lease{
			IPv6Subnet: subnet1, EnableIPv6: true, Attrs: lease.LeaseAttrs{PublicIPv6: gw2, BackendType: "host-gw"}}}})
	linkbr, _ := netlink.LinkByName(la.Name)
	routes, _ := netlink.RouteList(linkbr, netlink.FAMILY_V6)
	IsGw := ""
	for _, route := range routes {
		if len(route.Gw) != 0 {
			IsGw = route.Gw.String()
		}
	}

	if IsGw != gw2.String() {
		t.Fatal("Expected Gateway: ", gw2, " is not the same as the configured gateway: ", IsGw)
	}

	if len(nw.v6Routes) != 1 {
		t.Fatal(nw.v6Routes)
	}
	if !routeEqual(nw.v6Routes[0], netlink.Route{Dst: subnet1.ToIPNet(), Gw: gw2.ToIP(), LinkIndex: br.Attrs().Index}) {
		t.Fatal(nw.v6Routes[0])
	}
}
