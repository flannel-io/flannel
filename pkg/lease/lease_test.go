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

package lease

import (
	"testing"

	"github.com/flannel-io/flannel/pkg/ip"
)

func newTestLease(subnet string) Lease {
	sn := ip.IP4Net{IP: ip.MustParseIP4(subnet), PrefixLen: 24}
	return Lease{
		EnableIPv4: true,
		Subnet:     sn,
		Attrs:      LeaseAttrs{PublicIP: sn.IP + 1},
	}
}

// TestResetSkipsOwnLease checks that a second snapshot containing the same
// leases, as sent after an etcd watch has been compacted, produces no events,
// and in particular no removal of the local node's own lease.
func TestResetSkipsOwnLease(t *testing.T) {
	own := newTestLease("10.244.0.0")
	remote := newTestLease("10.244.1.0")
	lw := &LeaseWatcher{OwnLease: &own}

	batch := lw.Reset([]Lease{own, remote})
	if len(batch) != 1 || batch[0].Type != EventAdded || !batch[0].Lease.Subnet.Equal(remote.Subnet) {
		t.Fatalf("first Reset: expected a single added event for %v, got %+v", remote.Subnet, batch)
	}

	batch = lw.Reset([]Lease{own, remote})
	if len(batch) != 0 {
		t.Fatalf("second Reset: expected no events, got %+v", batch)
	}

	for _, l := range lw.Leases {
		if l.Subnet.Equal(own.Subnet) {
			t.Fatalf("own lease %v must not be tracked as a remote lease", own.Subnet)
		}
	}
}
