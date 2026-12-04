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
	"fmt"
	"net/netip"
	"os/exec"
	"strings"
)

// status mirrors the subset of `tailscale status --json` that this backend uses.
type status struct {
	BackendState string      `json:"BackendState"`
	TUN          bool        `json:"TUN"`
	Self         *peerStatus `json:"Self"`
}

type peerStatus struct {
	HostName     string   `json:"HostName"`
	TailscaleIPs []string `json:"TailscaleIPs"`
	Online       bool     `json:"Online"`
}

// client abstracts the tailscale CLI so it can be replaced with a fake in tests.
type client interface {
	Status(ctx context.Context) (*status, error)
	// AdvertisedRoutes returns the subnet routes currently advertised by this
	// node, so Flannel can preserve routes it does not own.
	AdvertisedRoutes(ctx context.Context) ([]string, error)
	SetPrefs(ctx context.Context, advertiseRoutes []string, acceptRoutes bool) error
}

type cliClient struct {
	bin string
}

func newCLIClient(bin string) client {
	return &cliClient{bin: bin}
}

func (c *cliClient) Status(ctx context.Context) (*status, error) {
	out, err := exec.CommandContext(ctx, c.bin, "status", "--json").Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("tailscale status: %w: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return nil, fmt.Errorf("tailscale status: %w", err)
	}

	var st status
	if err := json.Unmarshal(out, &st); err != nil {
		return nil, fmt.Errorf("parsing tailscale status: %w", err)
	}
	return &st, nil
}

// AdvertisedRoutes returns the subnet routes currently advertised by this node.
// `tailscale debug prefs` prints the node preferences as JSON, including
// AdvertiseRoutes.
func (c *cliClient) AdvertisedRoutes(ctx context.Context) ([]string, error) {
	out, err := exec.CommandContext(ctx, c.bin, "debug", "prefs").Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("tailscale debug prefs: %w: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return nil, fmt.Errorf("tailscale debug prefs: %w", err)
	}

	var prefs struct {
		AdvertiseRoutes []string `json:"AdvertiseRoutes"`
	}
	if err := json.Unmarshal(out, &prefs); err != nil {
		return nil, fmt.Errorf("parsing tailscale prefs: %w", err)
	}
	return prefs.AdvertiseRoutes, nil
}

// SetPrefs advertises the given subnet routes and (optionally) enables
// accepting routes from other tailnet nodes, using `tailscale set`.
//
// It verifies the result because a CLI without `tailscale set` can print usage
// and exit 0, which would otherwise silently skip route configuration.
func (c *cliClient) SetPrefs(ctx context.Context, advertiseRoutes []string, acceptRoutes bool) error {
	if err := c.run(ctx, setPrefsArgs(advertiseRoutes, acceptRoutes)); err != nil {
		return err
	}

	current, err := c.AdvertisedRoutes(ctx)
	if err != nil {
		return fmt.Errorf("verifying advertised routes: %w", err)
	}
	if missing := missingRoutes(advertiseRoutes, current); len(missing) > 0 {
		return fmt.Errorf("tailscale did not apply advertised routes %v (missing %v); a tailscale CLI supporting 'tailscale set' is required", advertiseRoutes, missing)
	}
	return nil
}

// missingRoutes returns the routes in want that are not present in have,
// comparing canonical CIDR forms.
func missingRoutes(want, have []string) []string {
	haveSet := make(map[string]struct{}, len(have))
	for _, route := range have {
		haveSet[normalizeRoute(route)] = struct{}{}
	}

	var missing []string
	for _, route := range want {
		if _, ok := haveSet[normalizeRoute(route)]; !ok {
			missing = append(missing, route)
		}
	}
	return missing
}

func normalizeRoute(route string) string {
	prefix, err := netip.ParsePrefix(route)
	if err != nil {
		return route
	}
	return prefix.Masked().String()
}

func (c *cliClient) run(ctx context.Context, args []string) error {
	out, err := exec.CommandContext(ctx, c.bin, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("tailscale %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return nil
}

func setPrefsArgs(advertiseRoutes []string, acceptRoutes bool) []string {
	return []string{
		"set",
		"--advertise-routes=" + strings.Join(advertiseRoutes, ","),
		fmt.Sprintf("--accept-routes=%t", acceptRoutes),
		// Preserve the originating pod IP across the subnet router. Without
		// this, Tailscale source-NATs cross-node traffic to the destination
		// node's address, which breaks source-IP-based policies.
		"--snat-subnet-routes=false",
	}
}
