//go:build !windows
// +build !windows

// Copyright 2026 flannel authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package wireguard

import (
	"encoding/json"
	"testing"
)

func TestParseWireguardConfigRejectsInvalidValues(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config string
	}{
		{"zero listen port", `{"ListenPort":0}`},
		{"negative listen port", `{"ListenPort":-1}`},
		{"listen port too large", `{"ListenPort":70000}`},
		{"zero listen port v6", `{"ListenPortV6":0}`},
		{"negative listen port v6", `{"ListenPortV6":-1}`},
		{"listen port v6 too large", `{"ListenPortV6":70000}`},
		{"zero mtu", `{"MTU":0}`},
		{"mtu not above overhead", `{"MTU":80}`},
		{"negative keepalive", `{"PersistentKeepaliveInterval":-5}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseWireguardConfig(json.RawMessage(tc.config), 1500); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.config)
			}
		})
	}
}

func TestParseWireguardConfigDefaultsAndValidValues(t *testing.T) {
	cfg, err := parseWireguardConfig(nil, 1500)
	if err != nil {
		t.Fatalf("defaults: %v", err)
	}
	if cfg.ListenPort != 51820 || cfg.ListenPortV6 != 51821 || cfg.MTU != 1500 || cfg.PersistentKeepaliveInterval != 0 || cfg.Mode != Separate {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}

	cfg, err = parseWireguardConfig(json.RawMessage(`{"ListenPort":51820,"ListenPortV6":51821,"MTU":1420,"PersistentKeepaliveInterval":25}`), 1500)
	if err != nil {
		t.Fatalf("valid config: %v", err)
	}
	if cfg.MTU != 1420 || cfg.PersistentKeepaliveInterval != 25 {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}
