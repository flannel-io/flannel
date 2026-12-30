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
	"errors"
	"net"
	"reflect"
	"testing"
	"time"

	"github.com/flannel-io/flannel/pkg/ip"
	"github.com/flannel-io/flannel/pkg/lease"
	"sigs.k8s.io/knftables"
)

func runTx(t *testing.T, nft knftables.Interface, build func(tx *knftables.Transaction)) {
	t.Helper()
	tx := nft.NewTransaction()
	build(tx)
	if err := nft.Run(context.Background(), tx); err != nil {
		t.Fatalf("failed to run transaction: %v", err)
	}
}

func mustParseCIDR(t *testing.T, s string) *net.IPNet {
	t.Helper()
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// listRules returns the rules of a chain, or nil if the chain doesn't exist
func listRules(t *testing.T, nft knftables.Interface, chain string) []string {
	t.Helper()
	rules, err := nft.ListRules(context.Background(), chain)
	if knftables.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("failed to list the rules of chain %s: %v", chain, err)
	}
	var res []string
	for _, r := range rules {
		res = append(res, r.Rule)
	}
	return res
}

// All the chains must come back after the tables are removed, e.g. by "nft flush ruleset".
func TestRulesAreRestoredAfterFlush(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fakev4 := knftables.NewFake(knftables.IPv4Family, ipv4Table)
	fakev6 := knftables.NewFake(knftables.IPv6Family, ipv6Table)
	tables := []*knftables.Fake{fakev4, fakev6}
	for _, nft := range tables {
		runTx(t, nft, func(tx *knftables.Transaction) { tx.Add(&knftables.Table{}) })
	}
	nftm := &NFTablesManager{nftv4: fakev4, nftv6: fakev6}

	network := ip.FromIPNet(mustParseCIDR(t, "10.244.0.0/16"))
	ipv6Network := ip.FromIP6Net(mustParseCIDR(t, "fd00:244::/48"))
	currentLease := &lease.Lease{
		Subnet:     ip.FromIPNet(mustParseCIDR(t, "10.244.1.0/24")),
		IPv6Subnet: ip.FromIP6Net(mustParseCIDR(t, "fd00:244:0:1::/64")),
	}
	err := nftm.SetupAndEnsureMasqRules(ctx, network, ip.IP4Net{}, ip.IP4Net{},
		ipv6Network, ip.IP6Net{}, ip.IP6Net{}, currentLease, 1, false)
	if err != nil {
		t.Fatalf("SetupAndEnsureMasqRules failed: %v", err)
	}
	nftm.SetupAndEnsureForwardRules(ctx, network, ipv6Network, 1)

	for _, nft := range tables {
		expected := map[string][]string{}
		for _, chain := range []string{postrtgChain, forwardChain} {
			expected[chain] = listRules(t, nft, chain)
			if len(expected[chain]) == 0 {
				t.Fatalf("chain %s has no rules after setup", chain)
			}
		}

		runTx(t, nft, func(tx *knftables.Transaction) { tx.Delete(&knftables.Table{}) })

		for chain, rules := range expected {
			var got []string
			for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
				if got = listRules(t, nft, chain); got != nil {
					break
				}
			}
			if !reflect.DeepEqual(got, rules) {
				t.Errorf("chain %s was not restored:\n got: %q\nwant: %q", chain, got, rules)
			}
		}
	}
}

type failingList struct {
	*knftables.Fake
}

func (f failingList) ListRules(context.Context, string) ([]*knftables.Rule, error) {
	return nil, errors.New("list failed")
}

func TestRestoreChain(t *testing.T) {
	rules := []string{"ip saddr 10.244.0.0/16 accept", "ip daddr 10.244.0.0/16 accept"}
	setup := func(t *testing.T) (*knftables.Fake, *knftables.Transaction) {
		fake := knftables.NewFake(knftables.IPv4Family, ipv4Table)
		tx := newChainTransaction(fake, ipv4Table, &knftables.Chain{Name: forwardChain})
		for _, r := range rules {
			tx.Add(&knftables.Rule{Chain: forwardChain, Rule: r})
		}
		if err := fake.Run(context.Background(), tx); err != nil {
			t.Fatalf("failed to set up the chain: %v", err)
		}
		return fake, tx
	}

	for name, modify := range map[string]func(fake *knftables.Fake, tx *knftables.Transaction){
		"chain flushed": func(_ *knftables.Fake, tx *knftables.Transaction) {
			tx.Flush(&knftables.Chain{Name: forwardChain})
		},
		"chain deleted": func(_ *knftables.Fake, tx *knftables.Transaction) {
			tx.Flush(&knftables.Chain{Name: forwardChain})
			tx.Delete(&knftables.Chain{Name: forwardChain})
		},
		"one rule deleted": func(fake *knftables.Fake, tx *knftables.Transaction) {
			tx.Delete(fake.Table.Chains[forwardChain].Rules[0])
		},
		"foreign rule added": func(_ *knftables.Fake, tx *knftables.Transaction) {
			tx.Insert(&knftables.Rule{Chain: forwardChain, Rule: "drop"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			fake, tx := setup(t)
			runTx(t, fake, func(tx *knftables.Transaction) { modify(fake, tx) })
			if err := restoreChain(context.Background(), fake, forwardChain, tx); err != nil {
				t.Fatalf("restoreChain failed: %v", err)
			}
			if got := listRules(t, fake, forwardChain); !reflect.DeepEqual(got, rules) {
				t.Errorf("unexpected rules:\n got: %q\nwant: %q", got, rules)
			}
		})
	}

	t.Run("unmodified chain is left alone", func(t *testing.T) {
		fake, tx := setup(t)
		fake.LastTransaction = nil
		if err := restoreChain(context.Background(), fake, forwardChain, tx); err != nil {
			t.Fatalf("restoreChain failed: %v", err)
		}
		if fake.LastTransaction != nil {
			t.Errorf("unexpected transaction:\n%s", fake.LastTransaction)
		}
	})

	t.Run("nothing is changed when the rules can't be listed", func(t *testing.T) {
		fake, tx := setup(t)
		fake.LastTransaction = nil
		if err := restoreChain(context.Background(), failingList{fake}, forwardChain, tx); err == nil {
			t.Error("expected an error")
		}
		if fake.LastTransaction != nil {
			t.Errorf("unexpected transaction:\n%s", fake.LastTransaction)
		}
	})
}

// A missing table must not be mistaken for a kernel without support for fully-random.
func TestCheckRandomfullyWithoutTable(t *testing.T) {
	nftm := &NFTablesManager{nftv4: knftables.NewFake(knftables.IPv4Family, ipv4Table)}
	if !nftm.checkRandomfully(context.Background()) {
		t.Error("fully-random reported as unsupported")
	}
}

func TestEnsureChainWithoutResyncPeriod(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	fake := knftables.NewFake(knftables.IPv4Family, ipv4Table)
	tx := newChainTransaction(fake, ipv4Table, &knftables.Chain{Name: forwardChain})
	ensureChain(ctx, fake, forwardChain, tx, 0)
	if ctx.Err() != nil {
		t.Error("ensureChain didn't return")
	}
	if fake.LastTransaction != nil {
		t.Errorf("unexpected transaction:\n%s", fake.LastTransaction)
	}
}
