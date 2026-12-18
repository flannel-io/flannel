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

package vxlan

import (
	"net"
	"testing"
)

func TestDesiredVxlanMTU(t *testing.T) {
	if got, want := desiredVxlanMTU(1500), 1450; got != want {
		t.Fatalf("desiredVxlanMTU(1500) = %d, want %d", got, want)
	}
	if got, want := desiredVxlanMTU(9001), 8951; got != want {
		t.Fatalf("desiredVxlanMTU(9001) = %d, want %d", got, want)
	}
}

func TestNewVxlanLinkOmitsMTUAtCreate(t *testing.T) {
	// newVXLANDevice passes this link to LinkAdd. Its MTU must stay unset so
	// LinkAdd does not fail on kernels that cap vxlan max_mtu at 1500, even
	// when the host MTU is jumbo.
	hw := net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}
	link := newVxlanLink(&vxlanDeviceAttrs{name: "flannel.1", vni: 1, MTU: 9001}, hw)
	if link.MTU != 0 {
		t.Fatalf("create-time VXLAN LinkAttrs.MTU = %d, want 0 so the kernel can derive a default", link.MTU)
	}
	if link.Name != "flannel.1" || link.VxlanId != 1 || link.HardwareAddr.String() != hw.String() {
		t.Fatalf("unexpected link attributes: %+v", link)
	}
}
