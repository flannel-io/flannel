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
	v4 := net.IPv4(192, 168, 0, 2)
	v6 := net.ParseIP("fc00:f853:ccd:e793::3")

	tests := []struct {
		name     string
		devMTU   int
		vtepAddr net.IP
		want     int
	}{
		{"ipv4 vtep", 1500, v4, 1450},
		{"ipv4 vtep jumbo", 9001, v4, 8951},
		{"no vtep address", 1500, nil, 1450},
		// An IPv6 VTEP reserves 70 bytes; asking for 1450 on a 1500 link
		// fails with EINVAL ("failed to set VXLAN device MTU to 1450").
		{"ipv6 vtep", 1500, v6, 1430},
		{"ipv6 vtep jumbo", 9001, v6, 8931},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := desiredVxlanMTU(tt.devMTU, tt.vtepAddr); got != tt.want {
				t.Fatalf("desiredVxlanMTU(%d, %v) = %d, want %d", tt.devMTU, tt.vtepAddr, got, tt.want)
			}
		})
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
