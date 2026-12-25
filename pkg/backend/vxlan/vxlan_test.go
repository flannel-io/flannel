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

package vxlan

import (
	"encoding/json"
	"testing"
)

func TestParseVXLANConfig(t *testing.T) {
	tests := []struct {
		name    string
		config  string
		wantErr bool
	}{
		{name: "empty uses defaults", config: ``},
		{name: "empty object uses defaults", config: `{}`},
		{name: "valid", config: `{"VNI": 42, "Port": 8472, "MTU": 1400}`},
		{name: "zero port means kernel default", config: `{"Port": 0}`},
		{name: "max VNI", config: `{"VNI": 16777215}`},
		{name: "max port", config: `{"Port": 65535}`},
		{name: "zero VNI", config: `{"VNI": 0}`, wantErr: true},
		{name: "negative VNI", config: `{"VNI": -1}`, wantErr: true},
		{name: "VNI above 24 bits", config: `{"VNI": 16777216}`, wantErr: true},
		{name: "negative port", config: `{"Port": -1}`, wantErr: true},
		{name: "port above 65535", config: `{"Port": 65536}`, wantErr: true},
		{name: "zero MTU", config: `{"MTU": 0}`, wantErr: true},
		{name: "negative MTU", config: `{"MTU": -1}`, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := parseVXLANConfig(json.RawMessage(tc.config), 1500)
			if tc.wantErr {
				if err == nil {
					t.Errorf("parseVXLANConfig(%s) = %+v, want error", tc.config, cfg)
				}
				return
			}
			if err != nil {
				t.Errorf("parseVXLANConfig(%s) returned error: %v", tc.config, err)
			}
		})
	}
}
