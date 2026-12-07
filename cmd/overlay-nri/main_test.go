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

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/overlay-nri/internal/overlay"
)

func validTestDaemonConfig() daemonConfig {
	return daemonConfig{
		socketPath:      defaultSocketPath,
		hookPath:        "/opt/overlay-nri/bin/overlay-nri",
		readyFile:       defaultReadyFile,
		liveFile:        defaultLiveFile,
		pluginName:      defaultPluginName,
		pluginIdx:       defaultPluginIdx,
		hookTimeout:     defaultHookTimeout,
		injectStatusEnv: true,
		logLevel:        defaultLogLevel,
		logFormat:       defaultLogFormat,
	}
}

func createTempUnixSocket(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "nri.sock")
	if len(sockPath) >= 95 {
		shortDir, err := os.MkdirTemp("/tmp", "onri-sock-*")
		if err != nil {
			t.Fatalf("create short socket temp dir: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(shortDir) })
		sockPath = filepath.Join(shortDir, "s")
	}
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix socket %s: %v", sockPath, err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return sockPath
}

func TestValidateDaemonArgs(t *testing.T) {
	base := validTestDaemonConfig()
	if err := validateDaemonArgs(&base); err != nil {
		t.Fatalf("valid daemon args rejected: %v", err)
	}

	validCases := []struct {
		name string
		edit func(*daemonConfig)
	}{
		{
			name: "zero hook timeout and empty hook path",
			edit: func(c *daemonConfig) {
				c.hookPath = ""
				c.hookTimeout = 0
			},
		},
		{
			name: "case-insensitive log level and json format",
			edit: func(c *daemonConfig) {
				c.logLevel = "DEBUG"
				c.logFormat = "JSON"
			},
		},
		{
			name: "warn log level and text format",
			edit: func(c *daemonConfig) {
				c.logLevel = "Warn"
				c.logFormat = "Text"
			},
		},
		{
			name: "error log level",
			edit: func(c *daemonConfig) {
				c.logLevel = "ERROR"
			},
		},
		{
			name: "metrics empty host port",
			edit: func(c *daemonConfig) {
				c.metricsAddr = ":9090"
			},
		},
		{
			name: "metrics ipv4 and ipv6 and bounds",
			edit: func(c *daemonConfig) {
				c.metricsAddr = "0.0.0.0:1"
			},
		},
		{
			name: "metrics ipv6 max port",
			edit: func(c *daemonConfig) {
				c.metricsAddr = "[::1]:65535"
			},
		},
		{
			name: "allowed prefixes and namespaces csv",
			edit: func(c *daemonConfig) {
				c.allowedRootdiskPrefixesRaw = "/var/lib/kubelet/pods/, /mnt/disks, /var/lib/kubelet/pods/"
				c.allowedNamespacesRaw = "default, team-a, default"
				c.excludedNamespacesRaw = "kube-system, kube-public"
			},
		},
	}
	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			cfg := validTestDaemonConfig()
			tc.edit(&cfg)
			if err := validateDaemonArgs(&cfg); err != nil {
				t.Fatalf("expected valid config for %s, got: %v", tc.name, err)
			}
		})
	}

	cases := []struct {
		name string
		edit func(*daemonConfig)
	}{
		{"empty socket", func(c *daemonConfig) { c.socketPath = "" }},
		{"relative socket", func(c *daemonConfig) { c.socketPath = "nri.sock" }},
		{"traversal hook", func(c *daemonConfig) { c.hookPath = "/opt/../etc/hook" }},
		{"newline hook", func(c *daemonConfig) { c.hookPath = "/opt/hook\nevil" }},
		{"root ready file", func(c *daemonConfig) { c.readyFile = "/" }},
		{"empty live file", func(c *daemonConfig) { c.liveFile = "" }},
		{"relative live file", func(c *daemonConfig) { c.liveFile = "overlay.live" }},
		{"traversal live file", func(c *daemonConfig) { c.liveFile = "/tmp/../overlay.live" }},
		{"slash plugin name", func(c *daemonConfig) { c.pluginName = "bad/name" }},
		{"bad plugin idx 1 digit", func(c *daemonConfig) { c.pluginIdx = "1" }},
		{"bad plugin idx alpha", func(c *daemonConfig) { c.pluginIdx = "ab" }},
		{"negative hook timeout", func(c *daemonConfig) { c.hookTimeout = -time.Second }},
		{"invalid log level", func(c *daemonConfig) { c.logLevel = "trace" }},
		{"empty log level", func(c *daemonConfig) { c.logLevel = "" }},
		{"invalid log format", func(c *daemonConfig) { c.logFormat = "yaml" }},
		{"empty log format", func(c *daemonConfig) { c.logFormat = "" }},
		{"metrics missing port", func(c *daemonConfig) { c.metricsAddr = "127.0.0.1" }},
		{"metrics bare port", func(c *daemonConfig) { c.metricsAddr = "9090" }},
		{"metrics port zero", func(c *daemonConfig) { c.metricsAddr = ":0" }},
		{"metrics port overflow", func(c *daemonConfig) { c.metricsAddr = ":65536" }},
		{"metrics port negative", func(c *daemonConfig) { c.metricsAddr = ":-1" }},
		{"metrics port named", func(c *daemonConfig) { c.metricsAddr = ":http" }},
		{"metrics port plus", func(c *daemonConfig) { c.metricsAddr = ":+9090" }},
		{"metrics empty port", func(c *daemonConfig) { c.metricsAddr = "127.0.0.1:" }},
		{"metrics host space", func(c *daemonConfig) { c.metricsAddr = " :9090" }},
		{"prefixes empty item", func(c *daemonConfig) { c.allowedRootdiskPrefixesRaw = "/a,,/b" }},
		{"prefixes trailing comma", func(c *daemonConfig) { c.allowedRootdiskPrefixesRaw = "/a," }},
		{"prefixes relative", func(c *daemonConfig) { c.allowedRootdiskPrefixesRaw = "var/lib/pods" }},
		{"prefixes traversal", func(c *daemonConfig) { c.allowedRootdiskPrefixesRaw = "/var/../etc" }},
		{"allowed ns empty item", func(c *daemonConfig) { c.allowedNamespacesRaw = "default,,prod" }},
		{"allowed ns trailing comma", func(c *daemonConfig) { c.allowedNamespacesRaw = "default," }},
		{"allowed ns space inside", func(c *daemonConfig) { c.allowedNamespacesRaw = "bad ns" }},
		{"excluded ns control char", func(c *daemonConfig) { c.excludedNamespacesRaw = "kube\nsystem" }},
		{"excluded ns leading comma", func(c *daemonConfig) { c.excludedNamespacesRaw = ",kube-system" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validTestDaemonConfig()
			tc.edit(&cfg)
			if err := validateDaemonArgs(&cfg); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}

	// Verify parsed policy deduplication from CSV.
	cfg := validTestDaemonConfig()
	cfg.allowedRootdiskPrefixesRaw = " /var/lib/kubelet/pods/ , /mnt/disks , /var/lib/kubelet/pods/ "
	cfg.allowedNamespacesRaw = "ns1, ns2, ns1"
	cfg.excludedNamespacesRaw = "kube-system, kube-node-lease"
	if err := validateDaemonArgs(&cfg); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	wantPrefixes := []string{"/var/lib/kubelet/pods/", "/mnt/disks"}
	if !reflect.DeepEqual(cfg.policy.AllowedRootdiskPrefixes, wantPrefixes) {
		t.Fatalf("AllowedRootdiskPrefixes = %v, want %v", cfg.policy.AllowedRootdiskPrefixes, wantPrefixes)
	}
	wantAllowedNS := []string{"ns1", "ns2"}
	if !reflect.DeepEqual(cfg.policy.AllowedNamespaces, wantAllowedNS) {
		t.Fatalf("AllowedNamespaces = %v, want %v", cfg.policy.AllowedNamespaces, wantAllowedNS)
	}
	wantExcludedNS := []string{"kube-system", "kube-node-lease"}
	if !reflect.DeepEqual(cfg.policy.ExcludedNamespaces, wantExcludedNS) {
		t.Fatalf("ExcludedNamespaces = %v, want %v", cfg.policy.ExcludedNamespaces, wantExcludedNS)
	}
}

func TestParseCSVFlag(t *testing.T) {
	if got, err := parseCSVFlag(""); err != nil || got != nil {
		t.Fatalf("parseCSVFlag(\"\") = (%v, %v), want (nil, nil)", got, err)
	}
	if got, err := parseCSVFlag("   "); err != nil || got != nil {
		t.Fatalf("parseCSVFlag(\"   \") = (%v, %v), want (nil, nil)", got, err)
	}
	got, err := parseCSVFlag(" /a , /b , /a , /c ")
	if err != nil {
		t.Fatalf("parseCSVFlag valid failed: %v", err)
	}
	want := []string{"/a", "/b", "/c"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseCSVFlag = %v, want %v", got, want)
	}

	for _, bad := range []string{",", "/a,", ",/a", "/a,,/b", "/a, ,/b", "/a\n/b", "/a\x00,/b"} {
		if _, err := parseCSVFlag(bad); err == nil {
			t.Fatalf("expected parseCSVFlag(%q) to fail", bad)
		}
	}
}

func TestParseFlagsRepeatableLowerDirAndModes(t *testing.T) {
	var stderr bytes.Buffer
	opts, err := parseFlags([]string{
		"--oci-hook",
		"--rootdisk=/mnt/rd",
		"--subdir=team-a/devbox",
		"--lower-dir=/mnt/lower1",
		"--lower-dir=/mnt/lower2",
		"--image=ubuntu:24.04",
		"--digest=sha256:0123456789abcdef",
		"--reset",
		"--reset-generation=gen-2",
		"--on-digest-mismatch=reset",
		"--shm-bytes=4096",
		"--volatile",
	}, &stderr)
	if err != nil {
		t.Fatalf("parseFlags failed: %v (stderr=%s)", err, stderr.String())
	}
	hookOpts := opts.hookOptions()
	wantHook := overlay.HookOptions{
		RootDisk:         "/mnt/rd",
		SubDir:           "team-a/devbox",
		LowerDirs:        []string{"/mnt/lower1", "/mnt/lower2"},
		ImageRef:         "ubuntu:24.04",
		ImageDigest:      "sha256:0123456789abcdef",
		Reset:            true,
		ResetGeneration:  "gen-2",
		OnDigestMismatch: "reset",
		ShmBytes:         4096,
		Volatile:         true,
	}
	if !reflect.DeepEqual(hookOpts, wantHook) {
		t.Fatalf("hookOptions = %+v, want %+v", hookOpts, wantHook)
	}
	if opts.lowerDirs.String() != "/mnt/lower1,/mnt/lower2" {
		t.Fatalf("lowerDirs.String() = %q, want %q", opts.lowerDirs.String(), "/mnt/lower1,/mnt/lower2")
	}
	var nilSlice *stringSliceFlag
	if nilSlice.String() != "" {
		t.Fatalf("nil stringSliceFlag.String() = %q, want empty", nilSlice.String())
	}

	// Empty --lower-dir value must fail flag parsing with exit code 2.
	var out, errBuf bytes.Buffer
	if code := runWithIO([]string{"--oci-hook", "--lower-dir="}, strings.NewReader(""), &out, &errBuf); code != 2 {
		t.Fatalf("empty --lower-dir exited %d, want 2", code)
	}

	// Daemon flag defaults and overrides.
	dOpts, err := parseFlags([]string{
		"--live-file=/tmp/custom.live",
		"--hook-timeout=45s",
		"--inject-status-env=false",
		"--log-level=warn",
		"--log-format=json",
		"--allowed-rootdisk-prefixes=/var/lib/kubelet/pods/",
		"--allowed-namespaces=ns-a",
		"--excluded-namespaces=kube-system",
		"--metrics-addr=127.0.0.1:9090",
	}, &stderr)
	if err != nil {
		t.Fatalf("parseFlags daemon failed: %v", err)
	}
	dcfg := dOpts.daemonConfig()
	if err := validateDaemonArgs(&dcfg); err != nil {
		t.Fatalf("validateDaemonArgs failed: %v", err)
	}
	if dcfg.liveFile != "/tmp/custom.live" || dcfg.hookTimeout != 45*time.Second ||
		dcfg.injectStatusEnv || dcfg.logLevel != "warn" || dcfg.logFormat != "json" ||
		dcfg.metricsAddr != "127.0.0.1:9090" {
		t.Fatalf("unexpected daemonConfig: %+v", dcfg)
	}
}

func TestRunVersionFlag(t *testing.T) {
	if code := run([]string{"--version"}); code != 0 {
		t.Fatalf("--version exited %d, want 0", code)
	}
}

func TestNewLogger(t *testing.T) {
	var textBuf bytes.Buffer
	textLog, err := newLogger("warn", "text", &textBuf)
	if err != nil {
		t.Fatalf("newLogger text failed: %v", err)
	}
	textLog.Info("suppressed")
	textLog.Warn("visible", "key", "val")
	if strings.Contains(textBuf.String(), "suppressed") || !strings.Contains(textBuf.String(), "visible") {
		t.Fatalf("unexpected text log output: %q", textBuf.String())
	}

	var jsonBuf bytes.Buffer
	jsonLog, err := newLogger("DEBUG", "JSON", &jsonBuf)
	if err != nil {
		t.Fatalf("newLogger json failed: %v", err)
	}
	jsonLog.Debug("hello", "n", 1)
	var rec map[string]any
	if err := json.Unmarshal(jsonBuf.Bytes(), &rec); err != nil {
		t.Fatalf("invalid json log %q: %v", jsonBuf.String(), err)
	}
	if rec["msg"] != "hello" || rec["level"] != slog.LevelDebug.String() {
		t.Fatalf("unexpected json log record: %v", rec)
	}
}

func TestRunLiveness(t *testing.T) {
	dir := t.TempDir()
	liveFile := filepath.Join(dir, "overlay-nri.live")
	hookPath := filepath.Join(dir, "overlay-nri")

	if err := os.WriteFile(liveFile, []byte("dev\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hookPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(hookPath, 0o755); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	// Fresh heartbeat + executable hook (no readyFile or NRI socket required) -> 0.
	if code := runWithIO([]string{
		"--liveness",
		"--live-file=" + liveFile,
		"--hook-path=" + hookPath,
		"--ready-file=" + filepath.Join(dir, "missing.ready"),
		"--socket-path=" + filepath.Join(dir, "missing.sock"),
	}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("fresh liveness exited %d, want 0 (stderr=%s)", code, errBuf.String())
	}

	// Non-executable hook -> 1.
	if err := os.Chmod(hookPath, 0o644); err != nil {
		t.Fatal(err)
	}
	errBuf.Reset()
	if code := runWithIO([]string{"--liveness", "--live-file=" + liveFile, "--hook-path=" + hookPath}, nil, &out, &errBuf); code != 1 {
		t.Fatalf("non-exec hook liveness exited %d, want 1", code)
	}

	// Missing hook -> 1.
	errBuf.Reset()
	if code := runWithIO([]string{"--liveness", "--live-file=" + liveFile, "--hook-path=" + filepath.Join(dir, "absent")}, nil, &out, &errBuf); code != 1 {
		t.Fatalf("missing hook liveness exited %d, want 1", code)
	}

	// Restore exec hook, make liveFile stale (> 45s) -> 1.
	if err := os.Chmod(hookPath, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := time.Now().Add(-46 * time.Second)
	if err := os.Chtimes(liveFile, stale, stale); err != nil {
		t.Fatal(err)
	}
	errBuf.Reset()
	if code := runWithIO([]string{"--liveness", "--live-file=" + liveFile, "--hook-path=" + hookPath}, nil, &out, &errBuf); code != 1 {
		t.Fatalf("stale liveness exited %d, want 1", code)
	}

	// Missing liveFile -> 1.
	if err := os.Remove(liveFile); err != nil {
		t.Fatal(err)
	}
	errBuf.Reset()
	if code := runWithIO([]string{"--liveness", "--live-file=" + liveFile, "--hook-path=" + hookPath}, nil, &out, &errBuf); code != 1 {
		t.Fatalf("missing liveFile liveness exited %d, want 1", code)
	}
}

func TestRunHealthCheck(t *testing.T) {
	dir := t.TempDir()
	readyFile := filepath.Join(dir, "overlay-nri.ready")
	hookPath := filepath.Join(dir, "overlay-nri")
	sockPath := createTempUnixSocket(t)

	if err := os.WriteFile(readyFile, []byte("dev\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hookPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(hookPath, 0o755); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if code := runWithIO([]string{
		"--health-check",
		"--socket-path=" + sockPath,
		"--ready-file=" + readyFile,
		"--hook-path=" + hookPath,
	}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("healthy --health-check exited %d, want 0 (stderr=%s)", code, errBuf.String())
	}

	// Non-exec hook -> 1.
	if err := os.Chmod(hookPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if code := runWithIO([]string{
		"--health-check",
		"--socket-path=" + sockPath,
		"--ready-file=" + readyFile,
		"--hook-path=" + hookPath,
	}, nil, &out, &errBuf); code != 1 {
		t.Fatalf("non-exec hook --health-check exited %d, want 1", code)
	}

	// Missing hook -> 1.
	if code := runWithIO([]string{
		"--health-check",
		"--socket-path=" + sockPath,
		"--ready-file=" + readyFile,
		"--hook-path=" + filepath.Join(dir, "absent"),
	}, nil, &out, &errBuf); code != 1 {
		t.Fatalf("missing hook --health-check exited %d, want 1", code)
	}

	// Restore exec hook, test non-socket path -> 1.
	if err := os.Chmod(hookPath, 0o755); err != nil {
		t.Fatal(err)
	}
	nonSock := filepath.Join(dir, "not-a-sock")
	if err := os.WriteFile(nonSock, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := runWithIO([]string{
		"--health-check",
		"--socket-path=" + nonSock,
		"--ready-file=" + readyFile,
		"--hook-path=" + hookPath,
	}, nil, &out, &errBuf); code != 1 {
		t.Fatalf("non-socket --health-check exited %d, want 1", code)
	}

	// Missing readyFile -> 1.
	if err := os.Remove(readyFile); err != nil {
		t.Fatal(err)
	}
	if code := runWithIO([]string{
		"--health-check",
		"--socket-path=" + sockPath,
		"--ready-file=" + readyFile,
		"--hook-path=" + hookPath,
	}, nil, &out, &errBuf); code != 1 {
		t.Fatalf("missing readyFile --health-check exited %d, want 1", code)
	}
}

func TestInstallSelf(t *testing.T) {
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stale1 := filepath.Join(binDir, ".overlay-nri-stale1.tmp")
	stale2 := filepath.Join(binDir, ".overlay-nri-stale2.tmp")
	keep := filepath.Join(binDir, "keep.txt")
	for _, p := range []string{stale1, stale2, keep} {
		if err := os.WriteFile(p, []byte("tmp"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	dst := filepath.Join(binDir, "overlay-nri")
	if err := installSelf(dst); err != nil {
		t.Fatalf("first installSelf failed: %v", err)
	}
	for _, p := range []string{stale1, stale2} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("expected stale tmp %s to be cleaned up, stat err=%v", p, err)
		}
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("expected unrelated file %s to remain: %v", keep, err)
	}

	fi1, err := os.Lstat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !fi1.Mode().IsRegular() || fi1.Mode().Perm() != 0o755 {
		t.Fatalf("installed binary mode=%v, want regular 0755", fi1.Mode())
	}

	past := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	if err := os.Chtimes(dst, past, past); err != nil {
		t.Fatal(err)
	}
	fiBefore, err := os.Lstat(dst)
	if err != nil {
		t.Fatal(err)
	}

	// Plant another orphaned temp file and verify second call cleans it and skips copy/rename.
	stale3 := filepath.Join(binDir, ".overlay-nri-stale3.tmp")
	if err := os.WriteFile(stale3, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := installSelf(dst); err != nil {
		t.Fatalf("second installSelf failed: %v", err)
	}
	if _, err := os.Stat(stale3); !os.IsNotExist(err) {
		t.Fatalf("expected stale3 tmp to be cleaned up on second installSelf, err=%v", err)
	}

	fi2, err := os.Lstat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(fiBefore, fi2) {
		t.Fatalf("second installSelf replaced file instead of skipping identical binary")
	}
	if !fi2.ModTime().Equal(fiBefore.ModTime()) {
		t.Fatalf("second installSelf changed modtime %v -> %v", fiBefore.ModTime(), fi2.ModTime())
	}

	// Wrong permissions or stale contents should trigger reinstall to 0755.
	if err := os.Chmod(dst, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := installSelf(dst); err != nil {
		t.Fatalf("reinstall on wrong mode failed: %v", err)
	}
	fi3, err := os.Lstat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if fi3.Mode().Perm() != 0o755 {
		t.Fatalf("reinstalled mode=%#o, want 0755", fi3.Mode().Perm())
	}

	if err := os.WriteFile(dst, []byte("outdated-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := installSelf(dst); err != nil {
		t.Fatalf("reinstall on content mismatch failed: %v", err)
	}
	exePath, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	srcSum, err := fileSHA256(exePath)
	if err != nil {
		t.Fatal(err)
	}
	dstSum, err := fileSHA256(dst)
	if err != nil {
		t.Fatal(err)
	}
	if dstSum != srcSum {
		t.Fatalf("reinstalled binary sha256 mismatch after content overwrite")
	}
}

func TestMetricsHTTPHandler(t *testing.T) {
	dir := t.TempDir()
	liveFile := filepath.Join(dir, "overlay-nri.live")
	readyFile := filepath.Join(dir, "overlay-nri.ready")
	hookPath := filepath.Join(dir, "overlay-nri")
	sockPath := createTempUnixSocket(t)

	if err := os.WriteFile(liveFile, []byte("0.2.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(readyFile, []byte("0.2.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hookPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(hookPath, 0o755); err != nil {
		t.Fatal(err)
	}

	m := overlay.NewMetrics("0.2.0")
	m.SetConnected(true)
	m.IncReconnect()
	m.ObserveCreateContainer(overlay.MetricResultInjected, 2*time.Millisecond)

	h := newHTTPMux(m, sockPath, readyFile, liveFile, hookPath)

	// /metrics
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`overlay_nri_build_info{version="0.2.0"} 1`,
		`overlay_nri_connected 1`,
		`overlay_nri_reconnects_total 1`,
		`overlay_nri_create_container_total{result="injected"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("/metrics missing %q in:\n%s", want, body)
		}
	}

	// /healthz -> 200 ok\n
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "ok\n" {
		t.Fatalf("GET /healthz = (%d, %q), want (200, \"ok\\n\")", rec.Code, rec.Body.String())
	}

	// /readyz -> 200 ok\n
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "ok\n" {
		t.Fatalf("GET /readyz = (%d, %q), want (200, \"ok\\n\")", rec.Code, rec.Body.String())
	}

	// Removing readyFile keeps /healthz 200 and flips /readyz to 503.
	if err := os.Remove(readyFile); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz without readyFile = %d, want 200", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec.Body.String()) == "" {
		t.Fatalf("GET /readyz without readyFile = (%d, %q), want 503 with error text", rec.Code, rec.Body.String())
	}

	// Removing liveFile flips /healthz to 503.
	if err := os.Remove(liveFile); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec.Body.String()) == "" {
		t.Fatalf("GET /healthz without liveFile = (%d, %q), want 503 with error text", rec.Code, rec.Body.String())
	}

	// Unsupported HTTP method on /healthz and /readyz -> 405.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/healthz", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /healthz = %d, want 405", rec.Code)
	}
}

func TestRunPreflightAndInspect(t *testing.T) {
	wantReport := overlay.RunPreflight("", "")
	wantCode := 1
	if wantReport.OK {
		wantCode = 0
	}

	// --preflight human-readable text output
	var out, errBuf bytes.Buffer
	code := runWithIO([]string{"--preflight", "--socket-path=", "--hook-path="}, nil, &out, &errBuf)
	if code != wantCode {
		t.Fatalf("--preflight text exited %d, want %d (out=%s err=%s)", code, wantCode, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "kernel=") || !strings.Contains(out.String(), "ok=") {
		t.Fatalf("unexpected --preflight text output: %q", out.String())
	}

	// --preflight JSON output
	out.Reset()
	errBuf.Reset()
	code = runWithIO([]string{"--preflight", "--log-format=JSON", "--socket-path=", "--hook-path="}, nil, &out, &errBuf)
	if code != wantCode {
		t.Fatalf("--preflight json exited %d, want %d", code, wantCode)
	}
	var gotReport overlay.PreflightReport
	if err := json.Unmarshal(out.Bytes(), &gotReport); err != nil {
		t.Fatalf("invalid --preflight json %q: %v", out.String(), err)
	}
	if gotReport.OK != wantReport.OK || gotReport.Kernel != wantReport.Kernel || len(gotReport.Checks) != len(wantReport.Checks) {
		t.Fatalf("decoded preflight report = %+v, want %+v", gotReport, wantReport)
	}

	// --inspect without --rootdisk must exit 2
	out.Reset()
	errBuf.Reset()
	if code := runWithIO([]string{"--inspect"}, nil, &out, &errBuf); code != 2 {
		t.Fatalf("--inspect without --rootdisk exited %d, want 2", code)
	}

	// --inspect with invalid --subdir must exit 2
	out.Reset()
	errBuf.Reset()
	if code := runWithIO([]string{"--inspect", "--rootdisk=/tmp/some-rootdisk", "--subdir=../escape"}, nil, &out, &errBuf); code != 2 {
		t.Fatalf("--inspect invalid --subdir exited %d, want 2", code)
	}

	// --inspect with nonexistent rootdisk must exit 1
	out.Reset()
	errBuf.Reset()
	if code := runWithIO([]string{"--inspect", "--rootdisk=/tmp/overlay-nri-does-not-exist-xyz"}, nil, &out, &errBuf); code != 1 {
		t.Fatalf("--inspect missing rootdisk exited %d, want 1", code)
	}

	if runtime.GOOS == "linux" {
		rd := t.TempDir()
		out.Reset()
		errBuf.Reset()
		if code := runWithIO([]string{"--inspect", "--rootdisk=" + rd}, nil, &out, &errBuf); code != 0 {
			t.Fatalf("--inspect on valid linux dir exited %d, want 0 (stderr=%s)", code, errBuf.String())
		}
		var rep overlay.InspectReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("invalid --inspect json %q: %v", out.String(), err)
		}
		if rep.RootDisk != rd {
			t.Fatalf("inspect report RootDisk = %q, want %q", rep.RootDisk, rd)
		}
	}

	// Invalid daemon flag config returns exit 2 cleanly without blocking.
	out.Reset()
	errBuf.Reset()
	if code := runWithIO([]string{"--log-level=bogus"}, io.NopCloser(strings.NewReader("")), &out, &errBuf); code != 2 {
		t.Fatalf("invalid daemon --log-level exited %d, want 2", code)
	}
}
