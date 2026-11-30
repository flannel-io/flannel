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
	"time"

	"github.com/flannel-io/flannel/pkg/lease"
	"github.com/flannel-io/flannel/pkg/subnet"
	log "k8s.io/klog/v2"
)

const resyncPeriod = 5 * time.Minute

type network struct {
	lease           *lease.Lease
	client          client
	mtu             int
	advertiseRoutes bool
	acceptRoutes    bool
	config          *subnet.Config
}

func (n *network) Lease() *lease.Lease {
	return n.lease
}

func (n *network) MTU() int {
	return n.mtu
}

// Run keeps the node's advertised subnet routes in place. Tailscale (not
// flannel) installs the routes to peers' advertised CIDRs, so there are no
// per-peer routes to program here; we only periodically re-assert our own
// advertisement to recover from tailscaled restarts or external changes.
func (n *network) Run(ctx context.Context) {
	if !n.advertiseRoutes {
		log.Info("tailscale backend running without managing route advertisement")
		<-ctx.Done()
		return
	}

	log.Infof("tailscale backend running; re-advertising flannel routes every %s", resyncPeriod)
	ticker := time.NewTicker(resyncPeriod)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n.readvertise(ctx)
		}
	}
}

func (n *network) readvertise(ctx context.Context) {
	routes, err := advertisedRoutes(n.config, n.lease, n.advertiseRoutes)
	if err != nil {
		log.Errorf("tailscale: cannot compute advertised routes: %v", err)
		return
	}

	if err := n.client.SetPrefs(ctx, routes, n.acceptRoutes); err != nil {
		log.Errorf("tailscale: failed to re-advertise routes %v: %v", routes, err)
	}
}
