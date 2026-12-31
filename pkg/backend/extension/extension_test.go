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

package extension

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/flannel-io/flannel/pkg/backend"
	"github.com/flannel-io/flannel/pkg/lease"
	"github.com/flannel-io/flannel/pkg/subnet"
)

type fakeSubnetManager struct {
	subnet.Manager
}

func (fakeSubnetManager) AcquireLease(ctx context.Context, attrs *lease.LeaseAttrs) (*lease.Lease, error) {
	return &lease.Lease{Attrs: *attrs}, nil
}

// A whitespace-only command is not an empty string, so it used to pass the
// len(...) > 0 guards and then panic on args[0] because strings.Fields
// returns no fields for it. It should be treated like an unset command.
func TestWhitespaceOnlyCommandsAreSkipped(t *testing.T) {
	be := &ExtensionBackend{
		sm:       fakeSubnetManager{},
		extIface: &backend.ExternalInterface{},
		networks: make(map[string]*network),
	}
	cfg := &subnet.Config{
		Backend: json.RawMessage(`{
			"PreStartupCommand": " ",
			"PostStartupCommand": "\t",
			"SubnetAddCommand": "  ",
			"SubnetRemoveCommand": "\n"
		}`),
	}

	nw, err := be.RegisterNetwork(context.Background(), &sync.WaitGroup{}, cfg)
	if err != nil {
		t.Fatalf("RegisterNetwork failed: %v", err)
	}

	n, ok := nw.(*network)
	if !ok {
		t.Fatalf("expected *network, got %T", nw)
	}
	evtLease := lease.Lease{Attrs: lease.LeaseAttrs{BackendType: "extension"}}
	n.handleSubnetEvents([]lease.Event{
		{Type: lease.EventAdded, Lease: evtLease},
		{Type: lease.EventRemoved, Lease: evtLease},
	})
}
