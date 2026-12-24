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
//go:build !windows
// +build !windows

package nftables

import (
	"context"
	"net"
	"reflect"
	"testing"

	"github.com/flannel-io/flannel/pkg/ip"
	"github.com/flannel-io/flannel/pkg/lease"
	"sigs.k8s.io/knftables"
)

func newFakeTable(t *testing.T, family knftables.Family, name string) *knftables.Fake {
	t.Helper()
	fake := knftables.NewFake(family, name)
	tx := fake.NewTransaction()
	tx.Add(&knftables.Table{})
	if err := fake.Run(context.Background(), tx); err != nil {
		t.Fatalf("failed to create table %s: %v", name, err)
	}
	return fake
}

func chainRules(t *testing.T, fake *knftables.Fake, chain string) []string {
	t.Helper()
	rules, err := fake.ListRules(context.Background(), chain)
	if err != nil {
		t.Fatalf("failed to list the rules of chain %s: %v", chain, err)
	}
	res := make([]string, 0, len(rules))
	for _, r := range rules {
		res = append(res, r.Rule)
	}
	return res
}

func parseCIDR(t *testing.T, s string) *net.IPNet {
	t.Helper()
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// The rules must match, in the same order, the ones that the iptables traffic
// manager installs in FLANNEL-POSTRTG.
func TestSetupAndEnsureMasqRules(t *testing.T) {
	fakev4 := newFakeTable(t, knftables.IPv4Family, ipv4Table)
	fakev6 := newFakeTable(t, knftables.IPv6Family, ipv6Table)
	nftm := &NFTablesManager{nftv4: fakev4, nftv6: fakev6}

	currentLease := &lease.Lease{
		Subnet:     ip.FromIPNet(parseCIDR(t, "10.244.1.0/24")),
		IPv6Subnet: ip.FromIP6Net(parseCIDR(t, "fd00:244:0:1::/64")),
	}
	err := nftm.SetupAndEnsureMasqRules(context.Background(),
		ip.FromIPNet(parseCIDR(t, "10.244.0.0/16")), ip.IP4Net{}, ip.IP4Net{},
		ip.FromIP6Net(parseCIDR(t, "fd00:244::/48")), ip.IP6Net{}, ip.IP6Net{},
		currentLease, 5, false)
	if err != nil {
		t.Fatalf("SetupAndEnsureMasqRules failed: %v", err)
	}

	expected := []string{
		"meta mark & 0x4000 == 0x4000 return",
		"ip saddr 10.244.1.0/24 ip daddr 10.244.0.0/16 return",
		"ip saddr 10.244.0.0/16 ip daddr 10.244.1.0/24 return",
		"ip saddr != 10.244.0.0/16 ip daddr 10.244.1.0/24 return",
		"ip saddr 10.244.0.0/16 ip daddr != 224.0.0.0/4 masquerade fully-random",
		"ip saddr != 10.244.0.0/16 ip daddr 10.244.0.0/16 masquerade fully-random",
	}
	if rules := chainRules(t, fakev4, postrtgChain); !reflect.DeepEqual(rules, expected) {
		t.Errorf("unexpected IPv4 rules:\n got: %q\nwant: %q", rules, expected)
	}

	expectedv6 := []string{
		"meta mark & 0x4000 == 0x4000 return",
		"ip6 saddr fd00:244:0:1::/64 ip6 daddr fd00:244::/48 return",
		"ip6 saddr fd00:244::/48 ip6 daddr fd00:244:0:1::/64 return",
		"ip6 saddr != fd00:244::/48 ip6 daddr fd00:244:0:1::/64 return",
		"ip6 saddr fd00:244::/48 ip6 daddr != ff00::/8 masquerade fully-random",
		"ip6 saddr != fd00:244::/48 ip6 daddr fd00:244::/48 masquerade fully-random",
	}
	if rules := chainRules(t, fakev6, postrtgChain); !reflect.DeepEqual(rules, expectedv6) {
		t.Errorf("unexpected IPv6 rules:\n got: %q\nwant: %q", rules, expectedv6)
	}
}
