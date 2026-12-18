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
	"net"
	"reflect"
	"testing"

	"github.com/flannel-io/flannel/pkg/ip"
	"github.com/flannel-io/flannel/pkg/lease"
	"github.com/flannel-io/flannel/pkg/subnet"
)

func mustIP4Net(t *testing.T, s string) ip.IP4Net {
	t.Helper()
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		t.Fatalf("parse %s: %v", s, err)
	}
	return ip.FromIPNet(n)
}

func mustIP6Net(t *testing.T, s string) ip.IP6Net {
	t.Helper()
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		t.Fatalf("parse %s: %v", s, err)
	}
	return ip.FromIP6Net(n)
}

func TestParseConfigDefaults(t *testing.T) {
	cfg, err := parseConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AdvertiseRoutes || !cfg.AcceptRoutes {
		t.Fatalf("expected advertise/accept to default to true, got %+v", cfg)
	}
}

func TestParseConfigOverrides(t *testing.T) {
	raw := json.RawMessage(`{"AdvertiseRoutes":false,"AcceptRoutes":false,"MTU":1400,"TailscaleBin":"/opt/tailscale"}`)
	cfg, err := parseConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AdvertiseRoutes || cfg.AcceptRoutes {
		t.Fatalf("expected advertise/accept false, got %+v", cfg)
	}
	if cfg.MTU != 1400 {
		t.Fatalf("MTU = %d, want 1400", cfg.MTU)
	}
	if cfg.TailscaleBin != "/opt/tailscale" {
		t.Fatalf("TailscaleBin = %q, want /opt/tailscale", cfg.TailscaleBin)
	}
}

func TestParseConfigInvalid(t *testing.T) {
	if _, err := parseConfig(json.RawMessage(`{`)); err == nil {
		t.Fatal("expected error for invalid JSON")
	}
}

func TestAdvertisedRoutes(t *testing.T) {
	l := &lease.Lease{
		Subnet:     mustIP4Net(t, "10.244.1.0/24"),
		IPv6Subnet: mustIP6Net(t, "fd00:10:244:1::/64"),
	}

	t.Run("ipv4 only", func(t *testing.T) {
		got, err := advertisedRoutes(&subnet.Config{EnableIPv4: true}, l, true)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"10.244.1.0/24"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("ipv6 only", func(t *testing.T) {
		got, err := advertisedRoutes(&subnet.Config{EnableIPv6: true}, l, true)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"fd00:10:244:1::/64"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("dual stack", func(t *testing.T) {
		got, err := advertisedRoutes(&subnet.Config{EnableIPv4: true, EnableIPv6: true}, l, true)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"10.244.1.0/24", "fd00:10:244:1::/64"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("disabled", func(t *testing.T) {
		got, err := advertisedRoutes(&subnet.Config{EnableIPv4: true}, l, false)
		if err != nil {
			t.Fatal(err)
		}
		if got != nil {
			t.Fatalf("expected nil routes, got %v", got)
		}
	})

	t.Run("missing ipv4 lease", func(t *testing.T) {
		if _, err := advertisedRoutes(&subnet.Config{EnableIPv4: true}, &lease.Lease{}, true); err == nil {
			t.Fatal("expected error for empty IPv4 subnet")
		}
	})

	t.Run("missing ipv6 lease", func(t *testing.T) {
		if _, err := advertisedRoutes(&subnet.Config{EnableIPv6: true}, &lease.Lease{}, true); err == nil {
			t.Fatal("expected error for empty IPv6 subnet")
		}
	})
}

func TestSelfTailnetIPs(t *testing.T) {
	st := &status{Self: &peerStatus{TailscaleIPs: []string{"100.101.102.103", "fd7a:115c:a1e0::1", "fe80::1"}}}
	v4, v6 := selfTailnetIPs(st)
	if v4 == nil || v4.String() != "100.101.102.103" {
		t.Fatalf("v4 = %v, want 100.101.102.103", v4)
	}
	if v6 == nil || v6.String() != "fd7a:115c:a1e0::1" {
		t.Fatalf("v6 = %v, want fd7a:115c:a1e0::1", v6)
	}
}

func TestLeaseAttrs(t *testing.T) {
	st := &status{Self: &peerStatus{HostName: "n1", TailscaleIPs: []string{"100.101.102.103", "fd7a:115c:a1e0::1"}}}

	for name, cfg := range map[string]*subnet.Config{
		"ipv4":       {EnableIPv4: true},
		"dual":       {EnableIPv4: true, EnableIPv6: true},
		"ipv6 only":  {EnableIPv6: true},
		"neither on": {},
	} {
		t.Run(name, func(t *testing.T) {
			attrs, err := leaseAttrs(st, cfg)
			if err != nil {
				t.Fatal(err)
			}
			// The lease identity must not depend on the pod IP-family flags.
			if got := attrs.PublicIP.String(); got != "100.101.102.103" {
				t.Fatalf("PublicIP = %s, want 100.101.102.103", got)
			}
			if cfg.EnableIPv6 != (attrs.PublicIPv6 != nil) {
				t.Fatalf("PublicIPv6 = %v with EnableIPv6=%t", attrs.PublicIPv6, cfg.EnableIPv6)
			}
		})
	}

	noV4 := &status{Self: &peerStatus{TailscaleIPs: []string{"fd7a:115c:a1e0::1"}}}
	if _, err := leaseAttrs(noV4, &subnet.Config{EnableIPv6: true}); err == nil {
		t.Fatal("expected error when the node has no tailnet IPv4 address")
	}
}

func TestValidateStatus(t *testing.T) {
	if err := validateStatus(&status{BackendState: "Running", TUN: true, Self: &peerStatus{Online: true}}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := validateStatus(&status{BackendState: "Stopped", TUN: true, Self: &peerStatus{Online: true}}); err == nil {
		t.Fatal("expected error for non-running backend")
	}
	if err := validateStatus(&status{BackendState: "Running", TUN: true, Self: &peerStatus{Online: false}}); err == nil {
		t.Fatal("expected error for offline node")
	}
	if err := validateStatus(&status{BackendState: "Running", TUN: true}); err == nil {
		t.Fatal("expected error for missing Self node")
	}
	if err := validateStatus(&status{BackendState: "Running", TUN: false, Self: &peerStatus{Online: true}}); err == nil {
		t.Fatal("expected error for userspace networking")
	}
}

func TestValidateNetworks(t *testing.T) {
	if err := validateNetworks(&subnet.Config{EnableIPv4: true, Network: mustIP4Net(t, "10.244.0.0/16")}); err != nil {
		t.Fatalf("unexpected error for non-overlapping IPv4 network: %v", err)
	}
	if err := validateNetworks(&subnet.Config{EnableIPv4: true, Network: mustIP4Net(t, "100.64.0.0/16")}); err == nil {
		t.Fatal("expected IPv4 overlap error")
	}
	if err := validateNetworks(&subnet.Config{EnableIPv6: true, IPv6Network: mustIP6Net(t, "fd7a:115c:a1e0:1::/64")}); err == nil {
		t.Fatal("expected IPv6 overlap error")
	}
}

func TestSetPrefsArgs(t *testing.T) {
	got := setPrefsArgs([]string{"10.244.1.0/24", "fd00:10:244:1::/64"}, true)
	want := []string{"set", "--advertise-routes=10.244.1.0/24,fd00:10:244:1::/64", "--accept-routes=true", "--snat-subnet-routes=false"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	got = setPrefsArgs(nil, false)
	want = []string{"set", "--advertise-routes=", "--accept-routes=false", "--snat-subnet-routes=false"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestRouteSetDiff(t *testing.T) {
	missing, extra := routeSetDiff(
		[]string{"10.244.1.0/24", "fd00::/64"},
		[]string{"10.244.1.0/24", "2001:db8::/64", "192.168.0.0/24"},
	)
	if !reflect.DeepEqual(missing, []string{"fd00::/64"}) {
		t.Fatalf("missing = %v, want [fd00::/64]", missing)
	}
	if !reflect.DeepEqual(extra, []string{"2001:db8::/64", "192.168.0.0/24"}) {
		t.Fatalf("extra = %v", extra)
	}

	if missing, extra := routeSetDiff([]string{"10.244.1.0/24"}, []string{"10.244.1.0/24"}); len(missing) != 0 || len(extra) != 0 {
		t.Fatalf("expected no diff, got missing=%v extra=%v", missing, extra)
	}

	// A failed withdrawal leaves an extra route behind.
	missing, extra = routeSetDiff(nil, []string{"10.244.1.0/24"})
	if len(missing) != 0 || !reflect.DeepEqual(extra, []string{"10.244.1.0/24"}) {
		t.Fatalf("withdrawal diff: missing=%v extra=%v", missing, extra)
	}
}

func TestValidatePrefs(t *testing.T) {
	cfg := &subnet.Config{EnableIPv4: true, Network: mustIP4Net(t, "10.244.0.0/16")}

	parse := func(t *testing.T, raw string) *prefs {
		t.Helper()
		var p prefs
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			t.Fatalf("unmarshal prefs: %v", err)
		}
		return &p
	}

	tests := []struct {
		name    string
		prefs   string
		wantErr bool
	}{
		{"fresh node", `{"AdvertiseRoutes":null,"NoSNAT":false,"NoStatefulFiltering":"true"}`, false},
		{"unset stateful filtering", `{"AdvertiseRoutes":null,"NoSNAT":false,"NoStatefulFiltering":"unset"}`, false},
		{"stateful filtering omitted", `{"AdvertiseRoutes":["10.244.1.0/24"],"NoSNAT":true}`, false},
		{"previous flannel run", `{"AdvertiseRoutes":["10.244.1.0/24"],"NoSNAT":true,"NoStatefulFiltering":true}`, false},
		{"foreign routes with SNAT already disabled", `{"AdvertiseRoutes":["192.168.0.0/24"],"NoSNAT":true,"NoStatefulFiltering":true}`, false},
		{"exit node", `{"AdvertiseRoutes":["0.0.0.0/0","::/0"],"NoSNAT":true,"NoStatefulFiltering":true}`, true},
		{"stateful filtering enabled", `{"AdvertiseRoutes":null,"NoSNAT":false,"NoStatefulFiltering":false}`, true},
		{"stateful filtering enabled (string)", `{"AdvertiseRoutes":null,"NoSNAT":false,"NoStatefulFiltering":"false"}`, true},
		{"foreign routes with SNAT enabled", `{"AdvertiseRoutes":["192.168.0.0/24"],"NoSNAT":false,"NoStatefulFiltering":true}`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validatePrefs(parse(t, tt.prefs), cfg)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validatePrefs() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestPrefsAdvertisesExitNodeFromJSON(t *testing.T) {
	// Real `tailscale debug prefs` output encodes exit-node advertisement as
	// default routes in AdvertiseRoutes; there is no separate boolean field.
	const exitNodeJSON = `{"AdvertiseRoutes":["10.244.1.0/24","0.0.0.0/0","::/0"],"NoSNAT":true}`
	var exitPrefs prefs
	if err := json.Unmarshal([]byte(exitNodeJSON), &exitPrefs); err != nil {
		t.Fatalf("unmarshal exit-node prefs: %v", err)
	}
	if !exitPrefs.advertisesExitNode() {
		t.Fatal("expected exit-node advertisement to be derived from default routes")
	}

	const subnetRouterJSON = `{"AdvertiseRoutes":["10.244.1.0/24"],"NoSNAT":true}`
	var subnetPrefs prefs
	if err := json.Unmarshal([]byte(subnetRouterJSON), &subnetPrefs); err != nil {
		t.Fatalf("unmarshal subnet-router prefs: %v", err)
	}
	if subnetPrefs.advertisesExitNode() {
		t.Fatal("did not expect a subnet-router node to be treated as an exit node")
	}
}

func TestMergeAdvertisedRoutes(t *testing.T) {
	v4 := &subnet.Config{EnableIPv4: true, Network: mustIP4Net(t, "10.244.0.0/16")}
	current := []string{"10.244.7.0/24", "192.168.0.0/24", "10.244.3.0/24"}
	got := mergeAdvertisedRoutes(current, v4, []string{"10.244.1.0/24"})
	want := []string{"10.244.1.0/24", "192.168.0.0/24"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("merge got %v, want %v", got, want)
	}

	// Withdrawal keeps only routes outside the flannel network.
	got = mergeAdvertisedRoutes(current, v4, nil)
	want = []string{"192.168.0.0/24"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("withdraw got %v, want %v", got, want)
	}

	v6 := &subnet.Config{EnableIPv6: true, IPv6Network: mustIP6Net(t, "fd00::/16")}
	current = []string{"fd00:1::/64", "2001:db8::/64"}
	got = mergeAdvertisedRoutes(current, v6, []string{"fd00:2::/64"})
	want = []string{"2001:db8::/64", "fd00:2::/64"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("merge v6 got %v, want %v", got, want)
	}

	// A route that is broader than the flannel network must be preserved.
	got = mergeAdvertisedRoutes([]string{"10.0.0.0/8"}, v4, nil)
	want = []string{"10.0.0.0/8"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("broader route got %v, want %v", got, want)
	}
}

type fakeClient struct {
	routes      []string
	noSNAT      bool
	lastRoutes  []string
	lastAccept  bool
	setCalls    int
	adOnlyCalls int
	err         error
}

func (f *fakeClient) Status(ctx context.Context) (*status, error) {
	return &status{BackendState: "Running", TUN: true, Self: &peerStatus{Online: true}}, nil
}

func (f *fakeClient) Prefs(ctx context.Context) (*prefs, error) {
	return &prefs{AdvertiseRoutes: f.routes, NoSNAT: f.noSNAT}, nil
}

func (f *fakeClient) SetAdvertisedRoutes(ctx context.Context, advertiseRoutes []string) error {
	f.lastRoutes = advertiseRoutes
	f.adOnlyCalls++
	return f.err
}

func (f *fakeClient) SetPrefs(ctx context.Context, advertiseRoutes []string, acceptRoutes bool) error {
	f.lastRoutes = advertiseRoutes
	f.lastAccept = acceptRoutes
	f.setCalls++
	return f.err
}

func TestReadvertise(t *testing.T) {
	fc := &fakeClient{routes: []string{"10.244.7.0/24", "192.168.0.0/24"}, noSNAT: true}
	n := &network{
		lease:           &lease.Lease{Subnet: mustIP4Net(t, "10.244.1.0/24")},
		client:          fc,
		advertiseRoutes: true,
		acceptRoutes:    true,
		config:          &subnet.Config{EnableIPv4: true, Network: mustIP4Net(t, "10.244.0.0/16")},
	}

	n.readvertise(context.Background())

	// The stale flannel route is replaced and the unrelated route preserved.
	want := []string{"10.244.1.0/24", "192.168.0.0/24"}
	if !reflect.DeepEqual(fc.lastRoutes, want) {
		t.Fatalf("advertised routes = %v, want %v", fc.lastRoutes, want)
	}
	if !fc.lastAccept {
		t.Fatal("expected accept-routes to be true")
	}
}

func TestReadvertiseSkipsExitNode(t *testing.T) {
	fc := &fakeClient{routes: []string{"10.244.7.0/24", "0.0.0.0/0"}}
	n := &network{
		lease:           &lease.Lease{Subnet: mustIP4Net(t, "10.244.1.0/24")},
		client:          fc,
		advertiseRoutes: true,
		acceptRoutes:    true,
		config:          &subnet.Config{EnableIPv4: true, Network: mustIP4Net(t, "10.244.0.0/16")},
	}

	n.readvertise(context.Background())

	if fc.setCalls != 0 {
		t.Fatalf("SetPrefs called %d times, want 0 for a co-hosted exit node", fc.setCalls)
	}
}

func TestReadvertiseSkipsForeignRoutesWithSNAT(t *testing.T) {
	fc := &fakeClient{routes: []string{"192.168.0.0/24"}, noSNAT: false}
	n := &network{
		lease:           &lease.Lease{Subnet: mustIP4Net(t, "10.244.1.0/24")},
		client:          fc,
		advertiseRoutes: true,
		acceptRoutes:    true,
		config:          &subnet.Config{EnableIPv4: true, Network: mustIP4Net(t, "10.244.0.0/16")},
	}

	n.readvertise(context.Background())

	if fc.setCalls != 0 {
		t.Fatalf("SetPrefs called %d times, want 0 when it would disable SNAT for foreign routes", fc.setCalls)
	}
}

func TestWithdrawRoutes(t *testing.T) {
	fc := &fakeClient{routes: []string{"10.244.1.0/24", "192.168.0.0/24"}, noSNAT: true}
	n := &network{
		lease:           &lease.Lease{Subnet: mustIP4Net(t, "10.244.1.0/24")},
		client:          fc,
		advertiseRoutes: true,
		acceptRoutes:    true,
		config:          &subnet.Config{EnableIPv4: true, Network: mustIP4Net(t, "10.244.0.0/16")},
	}

	n.withdrawRoutes()
	// A second withdrawal and a resync after withdrawal must be no-ops.
	n.withdrawRoutes()
	n.readvertise(context.Background())

	// Withdrawal must only change the advertisement, never SNAT or accept-routes.
	if fc.setCalls != 0 {
		t.Fatalf("SetPrefs called %d times during withdrawal, want 0", fc.setCalls)
	}
	if fc.adOnlyCalls != 1 {
		t.Fatalf("SetAdvertisedRoutes called %d times, want 1", fc.adOnlyCalls)
	}
	if !reflect.DeepEqual(fc.lastRoutes, []string{"192.168.0.0/24"}) {
		t.Fatalf("remaining routes = %v, want [192.168.0.0/24]", fc.lastRoutes)
	}
}

func TestWithdrawRoutesWithExitNode(t *testing.T) {
	// An exit node enabled after startup must keep its default routes, and
	// withdrawal must not re-apply SNAT/route preferences.
	fc := &fakeClient{routes: []string{"10.244.1.0/24", "0.0.0.0/0", "::/0"}}
	n := &network{
		lease:           &lease.Lease{Subnet: mustIP4Net(t, "10.244.1.0/24")},
		client:          fc,
		advertiseRoutes: true,
		acceptRoutes:    true,
		config:          &subnet.Config{EnableIPv4: true, Network: mustIP4Net(t, "10.244.0.0/16")},
	}

	n.withdrawRoutes()

	if fc.setCalls != 0 || fc.adOnlyCalls != 1 {
		t.Fatalf("setCalls=%d adOnlyCalls=%d, want 0 and 1", fc.setCalls, fc.adOnlyCalls)
	}
	if !reflect.DeepEqual(fc.lastRoutes, []string{"0.0.0.0/0", "::/0"}) {
		t.Fatalf("remaining routes = %v, want the default routes preserved", fc.lastRoutes)
	}
}
