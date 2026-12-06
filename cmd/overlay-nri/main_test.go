/*
Copyright 2026 scclabs.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import "testing"

func TestValidateDaemonArgs(t *testing.T) {
	if err := validateDaemonArgs(defaultSocketPath, "/opt/overlay-nri/bin/overlay-nri", defaultReadyFile, defaultPluginName, defaultPluginIdx); err != nil {
		t.Fatalf("valid daemon args rejected: %v", err)
	}

	cases := []struct {
		name       string
		socketPath string
		hookPath   string
		readyFile  string
		pluginName string
		pluginIdx  string
	}{
		{"empty socket", "", "/opt/bin/hook", defaultReadyFile, "overlay-nri", "10"},
		{"relative socket", "nri.sock", "/opt/bin/hook", defaultReadyFile, "overlay-nri", "10"},
		{"traversal hook", defaultSocketPath, "/opt/../etc/hook", defaultReadyFile, "overlay-nri", "10"},
		{"newline hook", defaultSocketPath, "/opt/hook\nevil", defaultReadyFile, "overlay-nri", "10"},
		{"root ready file", defaultSocketPath, "/opt/bin/hook", "/", "overlay-nri", "10"},
		{"slash plugin name", defaultSocketPath, "/opt/bin/hook", defaultReadyFile, "bad/name", "10"},
		{"bad plugin idx 1 digit", defaultSocketPath, "/opt/bin/hook", defaultReadyFile, "overlay-nri", "1"},
		{"bad plugin idx alpha", defaultSocketPath, "/opt/bin/hook", defaultReadyFile, "overlay-nri", "ab"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateDaemonArgs(tc.socketPath, tc.hookPath, tc.readyFile, tc.pluginName, tc.pluginIdx); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestRunVersionFlag(t *testing.T) {
	if code := run([]string{"--version"}); code != 0 {
		t.Fatalf("--version exited %d, want 0", code)
	}
}
