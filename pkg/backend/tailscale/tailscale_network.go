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
	"sync"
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

	mu      sync.Mutex
	stopped bool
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
			// The leased CIDR must not stay advertised after this process goes
			// away: if the lease is reassigned, Tailscale could keep routing
			// traffic to the former owner. Use a fresh context because ctx is
			// already cancelled.
			n.withdrawRoutes()
			return
		case <-ticker.C:
			n.readvertise(ctx)
		}
	}
}

func (n *network) readvertise(ctx context.Context) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.stopped {
		return
	}

	routes, err := advertisedRoutes(n.config, n.lease, n.advertiseRoutes)
	if err != nil {
		log.Errorf("tailscale: cannot compute advertised routes: %v", err)
		return
	}

	current, err := n.client.Prefs(ctx)
	if err != nil {
		log.Errorf("tailscale: cannot read advertised routes: %v", err)
		return
	}
	if err := validatePrefs(current, n.config); err != nil {
		log.Errorf("tailscale: %v; skipping route reconciliation", err)
		return
	}

	merged := mergeAdvertisedRoutes(current.AdvertiseRoutes, n.config, routes)
	if err := n.client.SetPrefs(ctx, merged, n.acceptRoutes); err != nil {
		log.Errorf("tailscale: failed to re-advertise routes %v: %v", merged, err)
	}
}

// withdrawRoutes removes the flannel-owned routes from the advertisements while
// preserving routes owned by someone else on the same subnet router.
func (n *network) withdrawRoutes() {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.stopped {
		return
	}
	n.stopped = true

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	current, err := n.client.Prefs(ctx)
	if err != nil {
		log.Errorf("tailscale: cannot read advertised routes to withdraw: %v", err)
		return
	}

	remaining := mergeAdvertisedRoutes(current.AdvertiseRoutes, n.config, nil)
	// Only touch the advertisement: SNAT and route acceptance may now be
	// managed by someone else (for example an exit node enabled after startup).
	if err := n.client.SetAdvertisedRoutes(ctx, remaining); err != nil {
		log.Errorf("tailscale: failed to withdraw flannel routes: %v", err)
		return
	}
	log.Infof("tailscale: withdrew flannel routes; remaining advertised routes: %v", remaining)
}
