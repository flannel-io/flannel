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

	"github.com/flannel-io/flannel/pkg/subnet"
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

// prefs mirrors the subset of `tailscale debug prefs` that this backend uses.
// Exit-node advertisement is not a separate field: it is encoded as the default
// routes 0.0.0.0/0 and ::/0 inside AdvertiseRoutes.
type prefs struct {
	AdvertiseRoutes []string `json:"AdvertiseRoutes"`
	// NoSNAT is true when source NAT of subnet-route traffic is disabled.
	NoSNAT bool `json:"NoSNAT"`
	// NoStatefulFiltering is a tri-state (opt.Bool upstream): true, false or
	// unset. It is kept raw because it is encoded as a bare boolean when set and
	// as the string "unset" otherwise.
	NoStatefulFiltering json.RawMessage `json:"NoStatefulFiltering"`
}

// statefulFilteringEnabled reports whether stateful filtering has been
// explicitly enabled (--stateful-filtering=true). Tailscale defaults to no
// stateful filtering, so an unset value is not enabled.
func (p *prefs) statefulFilteringEnabled() bool {
	if p == nil {
		return false
	}
	switch strings.Trim(strings.TrimSpace(string(p.NoStatefulFiltering)), `"`) {
	case "false":
		return true
	default:
		return false
	}
}

// advertisesExitNode reports whether the node advertises itself as a Tailscale
// exit node, which is represented by default routes in AdvertiseRoutes.
func (p *prefs) advertisesExitNode() bool {
	if p == nil {
		return false
	}
	for _, route := range p.AdvertiseRoutes {
		if isDefaultRoute(route) {
			return true
		}
	}
	return false
}

func isDefaultRoute(route string) bool {
	prefix, err := netip.ParsePrefix(route)
	if err != nil {
		return false
	}
	return prefix.Masked().Bits() == 0
}

// client abstracts the tailscale CLI so it can be replaced with a fake in tests.
type client interface {
	Status(ctx context.Context) (*status, error)
	// Prefs returns the node's current preferences, so Flannel can preserve
	// routes it does not own and detect co-hosted exit nodes.
	Prefs(ctx context.Context) (*prefs, error)
	SetPrefs(ctx context.Context, advertiseRoutes []string, acceptRoutes bool) error
	// SetAdvertisedRoutes changes only the advertised routes and leaves every
	// other preference untouched. It is used to withdraw Flannel's routes.
	SetAdvertisedRoutes(ctx context.Context, advertiseRoutes []string) error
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

// Prefs returns the node's current preferences. `tailscale debug prefs` prints
// them as JSON.
func (c *cliClient) Prefs(ctx context.Context) (*prefs, error) {
	out, err := exec.CommandContext(ctx, c.bin, "debug", "prefs").Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("tailscale debug prefs: %w: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return nil, fmt.Errorf("tailscale debug prefs: %w", err)
	}

	var p prefs
	if err := json.Unmarshal(out, &p); err != nil {
		return nil, fmt.Errorf("parsing tailscale prefs: %w", err)
	}
	return &p, nil
}

// SetPrefs advertises the given subnet routes and (optionally) enables
// accepting routes from other tailnet nodes, using `tailscale set`.
//
// It verifies the result because a CLI without `tailscale set` (or without
// --snat-subnet-routes) can fail silently or leave the old routes in place.
// The comparison is bidirectional so failed withdrawals are detected too.
func (c *cliClient) SetPrefs(ctx context.Context, advertiseRoutes []string, acceptRoutes bool) error {
	if err := c.run(ctx, setPrefsArgs(advertiseRoutes, acceptRoutes)); err != nil {
		return err
	}
	return c.verifyAdvertisedRoutes(ctx, advertiseRoutes)
}

// SetAdvertisedRoutes replaces the advertised routes without touching SNAT or
// route-acceptance preferences, so it is safe to use on a node whose other
// preferences (for example an exit node) are managed by someone else.
func (c *cliClient) SetAdvertisedRoutes(ctx context.Context, advertiseRoutes []string) error {
	if err := c.run(ctx, []string{"set", "--advertise-routes=" + strings.Join(advertiseRoutes, ",")}); err != nil {
		return err
	}
	return c.verifyAdvertisedRoutes(ctx, advertiseRoutes)
}

func (c *cliClient) verifyAdvertisedRoutes(ctx context.Context, advertiseRoutes []string) error {
	current, err := c.Prefs(ctx)
	if err != nil {
		return fmt.Errorf("verifying advertised routes: %w", err)
	}
	missing, extra := routeSetDiff(advertiseRoutes, current.AdvertiseRoutes)
	if len(missing) > 0 || len(extra) > 0 {
		return fmt.Errorf("tailscale did not apply the requested routes (missing %v, unexpected %v); a tailscale CLI supporting 'tailscale set' and '--snat-subnet-routes' is required", missing, extra)
	}
	return nil
}

// routeSetDiff compares two route lists using canonical CIDR forms and reports
// routes in want that are absent from have, and routes in have that are absent
// from want.
func routeSetDiff(want, have []string) (missing, extra []string) {
	wantSet := make(map[string]struct{}, len(want))
	haveSet := make(map[string]struct{}, len(have))
	for _, route := range want {
		wantSet[normalizeRoute(route)] = struct{}{}
	}
	for _, route := range have {
		haveSet[normalizeRoute(route)] = struct{}{}
	}

	for _, route := range want {
		if _, ok := haveSet[normalizeRoute(route)]; !ok {
			missing = append(missing, route)
		}
	}
	for _, route := range have {
		if _, ok := wantSet[normalizeRoute(route)]; !ok {
			extra = append(extra, route)
		}
	}
	return missing, extra
}

// validatePrefs rejects node configurations that Flannel's route management
// would break. It runs before Flannel changes any preference.
func validatePrefs(p *prefs, config *subnet.Config) error {
	if p.advertisesExitNode() {
		return fmt.Errorf("this node advertises a Tailscale exit node; refusing to disable subnet-route SNAT (--snat-subnet-routes=false), which would break exit-node clients")
	}
	if p.statefulFilteringEnabled() {
		return fmt.Errorf("tailscale stateful filtering is enabled and drops new pod connections forwarded out of the tailnet interface; run 'tailscale set --stateful-filtering=false' on this node")
	}
	// --snat-subnet-routes=false applies to every advertised subnet, not only
	// pod CIDRs. Subnets Flannel does not own would silently lose SNAT.
	if foreign := mergeAdvertisedRoutes(p.AdvertiseRoutes, config, nil); !p.NoSNAT && len(foreign) > 0 {
		return fmt.Errorf("this node already advertises subnet routes %v with SNAT enabled; refusing to disable subnet-route SNAT (--snat-subnet-routes=false), which would break connectivity to those subnets", foreign)
	}
	return nil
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
