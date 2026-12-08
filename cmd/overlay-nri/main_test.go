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
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/overlay-nri/internal/overlay"
)

func validTestOptions(t *testing.T) *options {
	t.Helper()
	o, err := parseFlags(nil, io.Discard)
	if err != nil {
		t.Fatalf("parseFlags defaults: %v", err)
	}
	return o
}

func createTempUnixSocket(t *testing.T) string {
	t.Helper()
	shortDir, err := os.MkdirTemp("/tmp", "onri-sock-*")
	if err != nil {
		t.Fatalf("create short socket temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortDir) })
	sockPath := filepath.Join(shortDir, "s")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix socket %s: %v", sockPath, err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return sockPath
}

func writeExec(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestDefaults(t *testing.T) {
	o := validTestOptions(t)
	if o.annotationPrefix != overlay.DefaultAnnotationPrefix || o.hookPath != overlay.DefaultHookPath ||
		o.hookTimeout != overlay.DefaultHookTimeout || o.cleanupBudget != overlay.DefaultCleanupBudget ||
		o.onDigestMismatch != overlay.DigestMismatchFail || !o.injectStatusEnv {
		t.Fatalf("unexpected defaults: %+v", o)
	}
	if err := validateDaemonArgs(o); err != nil {
		t.Fatalf("default daemon args rejected: %v", err)
	}
}

func TestValidateDaemonArgs(t *testing.T) {
	validCases := []struct {
		name string
		edit func(*options)
	}{
		{"zero hook timeout and empty hook path", func(c *options) { c.hookPath = ""; c.hookTimeout = 0 }},
		{"max hook timeout", func(c *options) { c.hookTimeout = overlay.MaxHookTimeout }},
		{"case-insensitive log level and json format", func(c *options) { c.logLevel = "DEBUG"; c.logFormat = "JSON" }},
		{"warn log level and text format", func(c *options) { c.logLevel = "Warn"; c.logFormat = "Text" }},
		{"error log level", func(c *options) { c.logLevel = "ERROR" }},
		{"metrics empty host port", func(c *options) { c.metricsAddr = ":9090" }},
		{"metrics ipv4 min port", func(c *options) { c.metricsAddr = "0.0.0.0:1" }},
		{"metrics ipv6 max port", func(c *options) { c.metricsAddr = "[::1]:65535" }},
		{"custom annotation prefix", func(c *options) { c.annotationPrefix = "example.com/" }},
		{"allowed prefixes and namespaces csv", func(c *options) {
			c.allowedRootdiskPrefixes = "/var/lib/kubelet/pods/, /mnt/disks, /var/lib/kubelet/pods/"
			c.allowedNamespaces = "default, team-a, default"
			c.excludedNamespaces = "kube-system, kube-public"
		}},
	}
	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			o := validTestOptions(t)
			tc.edit(o)
			if err := validateDaemonArgs(o); err != nil {
				t.Fatalf("expected valid config, got: %v", err)
			}
		})
	}

	cases := []struct {
		name string
		edit func(*options)
	}{
		{"empty socket", func(c *options) { c.socketPath = "" }},
		{"relative socket", func(c *options) { c.socketPath = "nri.sock" }},
		{"traversal hook", func(c *options) { c.hookPath = "/opt/../etc/hook" }},
		{"newline hook", func(c *options) { c.hookPath = "/opt/hook\nevil" }},
		{"root ready file", func(c *options) { c.readyFile = "/" }},
		{"empty live file", func(c *options) { c.liveFile = "" }},
		{"relative live file", func(c *options) { c.liveFile = "overlay.live" }},
		{"traversal live file", func(c *options) { c.liveFile = "/tmp/../overlay.live" }},
		{"ready equals live", func(c *options) { c.liveFile = c.readyFile }},
		{"slash plugin name", func(c *options) { c.pluginName = "bad/name" }},
		{"bad plugin idx 1 digit", func(c *options) { c.pluginIdx = "1" }},
		{"bad plugin idx alpha", func(c *options) { c.pluginIdx = "ab" }},
		{"negative hook timeout", func(c *options) { c.hookTimeout = -time.Second }},
		{"huge hook timeout", func(c *options) { c.hookTimeout = overlay.MaxHookTimeout + time.Second }},
		{"empty annotation prefix", func(c *options) { c.annotationPrefix = "" }},
		{"annotation prefix no slash", func(c *options) { c.annotationPrefix = "example.com" }},
		{"annotation prefix uppercase", func(c *options) { c.annotationPrefix = "Example.com/" }},
		{"invalid log level", func(c *options) { c.logLevel = "trace" }},
		{"empty log level", func(c *options) { c.logLevel = "" }},
		{"invalid log format", func(c *options) { c.logFormat = "yaml" }},
		{"metrics missing port", func(c *options) { c.metricsAddr = "127.0.0.1" }},
		{"metrics bare port", func(c *options) { c.metricsAddr = "9090" }},
		{"metrics port zero", func(c *options) { c.metricsAddr = ":0" }},
		{"metrics port overflow", func(c *options) { c.metricsAddr = ":65536" }},
		{"metrics port negative", func(c *options) { c.metricsAddr = ":-1" }},
		{"metrics port named", func(c *options) { c.metricsAddr = ":http" }},
		{"metrics port plus", func(c *options) { c.metricsAddr = ":+9090" }},
		{"metrics empty port", func(c *options) { c.metricsAddr = "127.0.0.1:" }},
		{"metrics host space", func(c *options) { c.metricsAddr = " :9090" }},
		{"prefixes empty item", func(c *options) { c.allowedRootdiskPrefixes = "/a,,/b" }},
		{"prefixes trailing comma", func(c *options) { c.allowedRootdiskPrefixes = "/a," }},
		{"prefixes relative", func(c *options) { c.allowedRootdiskPrefixes = "var/lib/pods" }},
		{"prefixes traversal", func(c *options) { c.allowedRootdiskPrefixes = "/var/../etc" }},
		{"allowed ns empty item", func(c *options) { c.allowedNamespaces = "default,,prod" }},
		{"allowed ns space inside", func(c *options) { c.allowedNamespaces = "bad ns" }},
		{"excluded ns control char", func(c *options) { c.excludedNamespaces = "kube\nsystem" }},
		{"excluded ns leading comma", func(c *options) { c.excludedNamespaces = ",kube-system" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := validTestOptions(t)
			tc.edit(o)
			if err := validateDaemonArgs(o); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}

	o := validTestOptions(t)
	o.allowedRootdiskPrefixes = " /var/lib/kubelet/pods/ , /mnt/disks , /var/lib/kubelet/pods/ "
	o.allowedNamespaces = "ns1, ns2, ns1"
	o.excludedNamespaces = "kube-system, kube-node-lease"
	if err := validateDaemonArgs(o); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := []string{"/var/lib/kubelet/pods/", "/mnt/disks"}; !reflect.DeepEqual(o.policy.AllowedRootdiskPrefixes, want) {
		t.Fatalf("AllowedRootdiskPrefixes = %v, want %v", o.policy.AllowedRootdiskPrefixes, want)
	}
	if want := []string{"ns1", "ns2"}; !reflect.DeepEqual(o.policy.AllowedNamespaces, want) {
		t.Fatalf("AllowedNamespaces = %v, want %v", o.policy.AllowedNamespaces, want)
	}
	if want := []string{"kube-system", "kube-node-lease"}; !reflect.DeepEqual(o.policy.ExcludedNamespaces, want) {
		t.Fatalf("ExcludedNamespaces = %v, want %v", o.policy.ExcludedNamespaces, want)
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
	if want := []string{"/a", "/b", "/c"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("parseCSVFlag = %v, want %v", got, want)
	}
	for _, bad := range []string{",", "/a,", ",/a", "/a,,/b", "/a, ,/b", "/a\n/b", "/a\x00,/b"} {
		if _, err := parseCSVFlag(bad); err == nil {
			t.Fatalf("expected parseCSVFlag(%q) to fail", bad)
		}
	}
}

func TestParseFlagsHookMode(t *testing.T) {
	var stderr bytes.Buffer
	o, err := parseFlags([]string{
		"--oci-hook",
		"--rootdisk=/mnt/rd",
		"--subdir=team-a/app",
		"--lower-dir=/mnt/lower1",
		"--lower-dir=/mnt/lower2",
		"--image=ubuntu:24.04",
		"--digest=sha256:0123456789abcdef",
		"--reset",
		"--reset-generation=gen-2",
		"--on-digest-mismatch=reset",
		"--shm-bytes=4096",
		"--volatile",
		"--cleanup-budget=2s",
	}, &stderr)
	if err != nil {
		t.Fatalf("parseFlags failed: %v (stderr=%s)", err, stderr.String())
	}
	want := overlay.HookOptions{
		RootDisk:         "/mnt/rd",
		SubDir:           "team-a/app",
		LowerDirs:        []string{"/mnt/lower1", "/mnt/lower2"},
		ImageRef:         "ubuntu:24.04",
		ImageDigest:      "sha256:0123456789abcdef",
		Reset:            true,
		ResetGeneration:  "gen-2",
		OnDigestMismatch: "reset",
		ShmBytes:         4096,
		Volatile:         true,
		CleanupBudget:    2 * time.Second,
	}
	if got := o.hookOptions(); !reflect.DeepEqual(got, want) {
		t.Fatalf("hookOptions = %+v, want %+v", got, want)
	}
	if o.lowerDirs.String() != "/mnt/lower1,/mnt/lower2" {
		t.Fatalf("lowerDirs.String() = %q", o.lowerDirs.String())
	}
	var nilSlice *stringSliceFlag
	if nilSlice.String() != "" {
		t.Fatalf("nil stringSliceFlag.String() = %q, want empty", nilSlice.String())
	}

	var out, errBuf bytes.Buffer
	for _, args := range [][]string{
		{"--oci-hook", "--lower-dir="},
		{"--oci-hook", "--cleanup-budget=-1s"},
		{"--version", "extra-positional"},
	} {
		if code := runWithIO(args, strings.NewReader(""), &out, &errBuf); code != 2 {
			t.Fatalf("%v exited %d, want 2", args, code)
		}
	}
}

func TestParseFlagsDaemonMode(t *testing.T) {
	o, err := parseFlags([]string{
		"--live-file=/tmp/custom.live",
		"--hook-timeout=45s",
		"--inject-status-env=false",
		"--log-level=warn",
		"--log-format=json",
		"--annotation-prefix=example.com/",
		"--allowed-rootdisk-prefixes=/var/lib/kubelet/pods/",
		"--allowed-namespaces=ns-a",
		"--excluded-namespaces=kube-system",
		"--metrics-addr=127.0.0.1:9090",
	}, io.Discard)
	if err != nil {
		t.Fatalf("parseFlags daemon failed: %v", err)
	}
	if err := validateDaemonArgs(o); err != nil {
		t.Fatalf("validateDaemonArgs failed: %v", err)
	}
	if o.liveFile != "/tmp/custom.live" || o.hookTimeout != 45*time.Second || o.injectStatusEnv ||
		o.logLevel != "warn" || o.logFormat != "json" || o.metricsAddr != "127.0.0.1:9090" ||
		o.annotationPrefix != "example.com/" {
		t.Fatalf("unexpected options: %+v", o)
	}
}

func TestRunVersionFlag(t *testing.T) {
	var out bytes.Buffer
	if code := runWithIO([]string{"--version"}, nil, &out, io.Discard); code != 0 || strings.TrimSpace(out.String()) != version {
		t.Fatalf("--version = (%d, %q)", code, out.String())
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
	if _, err := newLogger("info", "yaml", io.Discard); err == nil {
		t.Fatal("expected invalid format error")
	}
}

func TestLivenessLock(t *testing.T) {
	dir := t.TempDir()
	liveFile := filepath.Join(dir, "overlay-nri.live")
	hookPath := filepath.Join(dir, "overlay-nri")
	writeExec(t, hookPath)
	args := []string{"--liveness", "--live-file=" + liveFile, "--hook-path=" + hookPath}
	var out, errBuf bytes.Buffer

	// No daemon -> 1.
	if code := runWithIO(args, nil, &out, &errBuf); code != 1 {
		t.Fatalf("liveness without daemon exited %d, want 1", code)
	}
	// A stale file without a lock holder (crashed daemon) -> 1.
	if err := os.WriteFile(liveFile, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := runWithIO(args, nil, &out, &errBuf); code != 1 {
		t.Fatalf("liveness with unlocked file exited %d, want 1", code)
	}

	lock, err := acquireLivenessLock(liveFile)
	if err != nil {
		t.Fatalf("acquireLivenessLock: %v", err)
	}
	if data, _ := os.ReadFile(liveFile); string(data) != version+"\n" {
		t.Fatalf("live file content = %q", data)
	}
	// Second daemon must not acquire the lock.
	if _, err := acquireLivenessLock(liveFile); err == nil {
		t.Fatal("second acquireLivenessLock succeeded while lock held")
	}
	errBuf.Reset()
	if code := runWithIO(args, nil, &out, &errBuf); code != 0 {
		t.Fatalf("liveness with lock held exited %d (stderr=%s)", code, errBuf.String())
	}
	// Probes must not steal or block the lock.
	if code := runWithIO(args, nil, &out, &errBuf); code != 0 {
		t.Fatalf("repeated liveness exited %d", code)
	}

	// Hook binary problems fail liveness even when the lock is held.
	if err := os.Chmod(hookPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if code := runWithIO(args, nil, &out, &errBuf); code != 1 {
		t.Fatalf("non-exec hook liveness exited %d, want 1", code)
	}
	if code := runWithIO([]string{"--liveness", "--live-file=" + liveFile, "--hook-path=" + filepath.Join(dir, "absent")}, nil, &out, &errBuf); code != 1 {
		t.Fatalf("missing hook liveness exited %d, want 1", code)
	}
	if err := os.Chmod(hookPath, 0o755); err != nil {
		t.Fatal(err)
	}

	lock.release(liveFile)
	if _, err := os.Lstat(liveFile); !os.IsNotExist(err) {
		t.Fatalf("live file not removed on release: %v", err)
	}
	if code := runWithIO(args, nil, &out, &errBuf); code != 1 {
		t.Fatalf("liveness after release exited %d, want 1", code)
	}

	// A symlinked live file is rejected by both the daemon and the probe.
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, liveFile); err != nil {
		t.Fatal(err)
	}
	if _, err := acquireLivenessLock(liveFile); err == nil {
		t.Fatal("acquireLivenessLock followed a symlink")
	}
	if code := runWithIO(args, nil, &out, &errBuf); code != 1 {
		t.Fatalf("liveness on symlink exited %d, want 1", code)
	}
}

func TestRunHealthCheck(t *testing.T) {
	dir := t.TempDir()
	readyFile := filepath.Join(dir, "overlay-nri.ready")
	hookPath := filepath.Join(dir, "overlay-nri")
	sockPath := createTempUnixSocket(t)
	if err := writeFileAtomic(readyFile, []byte("dev\n")); err != nil {
		t.Fatal(err)
	}
	writeExec(t, hookPath)
	if fi, err := os.Stat(readyFile); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("ready file mode: %v %v", fi, err)
	}

	hc := func(sock, ready, hook string) int {
		return runWithIO([]string{"--health-check", "--socket-path=" + sock, "--ready-file=" + ready, "--hook-path=" + hook}, nil, io.Discard, io.Discard)
	}
	if code := hc(sockPath, readyFile, hookPath); code != 0 {
		t.Fatalf("healthy --health-check exited %d", code)
	}
	if err := os.Chmod(hookPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if code := hc(sockPath, readyFile, hookPath); code != 1 {
		t.Fatalf("non-exec hook exited %d, want 1", code)
	}
	if err := os.Chmod(hookPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if code := hc(sockPath, readyFile, filepath.Join(dir, "absent")); code != 1 {
		t.Fatalf("missing hook exited %d, want 1", code)
	}
	nonSock := filepath.Join(dir, "not-a-sock")
	if err := os.WriteFile(nonSock, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := hc(nonSock, readyFile, hookPath); code != 1 {
		t.Fatalf("non-socket exited %d, want 1", code)
	}
	// A symlink to the socket is not accepted.
	sockLink := filepath.Join(dir, "sock-link")
	if err := os.Symlink(sockPath, sockLink); err != nil {
		t.Fatal(err)
	}
	if code := hc(sockLink, readyFile, hookPath); code != 1 {
		t.Fatalf("symlinked socket exited %d, want 1", code)
	}
	// A symlinked hook binary is not accepted.
	hookLink := filepath.Join(dir, "hook-link")
	if err := os.Symlink(hookPath, hookLink); err != nil {
		t.Fatal(err)
	}
	if code := hc(sockPath, readyFile, hookLink); code != 1 {
		t.Fatalf("symlinked hook exited %d, want 1", code)
	}
	removeFileNoFollow(readyFile)
	if code := hc(sockPath, readyFile, hookPath); code != 1 {
		t.Fatalf("missing readyFile exited %d, want 1", code)
	}
}

func TestWriteFileAtomicRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "ready")
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	// Replacing the symlink must never write through it.
	if err := writeFileAtomic(link, []byte("new")); err != nil {
		t.Fatalf("writeFileAtomic: %v", err)
	}
	if data, _ := os.ReadFile(victim); string(data) != "keep" {
		t.Fatalf("victim modified through symlink: %q", data)
	}
	if fi, err := os.Lstat(link); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("ready not replaced by regular file: %v %v", fi, err)
	}
	// removeFileNoFollow removes a symlink itself, not its target.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	removeFileNoFollow(link)
	if _, err := os.Lstat(victim); err != nil {
		t.Fatalf("victim removed: %v", err)
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("symlink not removed: %v", err)
	}
}

func TestInstallSelf(t *testing.T) {
	binDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stale1 := filepath.Join(binDir, ".overlay-nri-1.overlay-nri.tmp")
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
	if err != nil || !fi1.Mode().IsRegular() || fi1.Mode().Perm() != 0o755 {
		t.Fatalf("installed binary mode=%v err=%v, want regular 0755", fi1, err)
	}

	// Identical binary: no replacement.
	if err := installSelf(dst); err != nil {
		t.Fatalf("second installSelf failed: %v", err)
	}
	fi2, err := os.Lstat(dst)
	if err != nil || !os.SameFile(fi1, fi2) {
		t.Fatalf("second installSelf replaced identical binary (err=%v)", err)
	}

	// Wrong mode -> reinstall.
	if err := os.Chmod(dst, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := installSelf(dst); err != nil {
		t.Fatalf("reinstall on wrong mode failed: %v", err)
	}
	if fi, _ := os.Lstat(dst); fi.Mode().Perm() != 0o755 {
		t.Fatalf("reinstalled mode=%#o, want 0755", fi.Mode().Perm())
	}

	// Same-size different content -> reinstall.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	corrupt := append([]byte(nil), want...)
	corrupt[len(corrupt)/2] ^= 0xff
	if err := os.WriteFile(dst, corrupt, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := installSelf(dst); err != nil {
		t.Fatalf("reinstall on content mismatch failed: %v", err)
	}
	if got, _ := os.ReadFile(dst); !bytes.Equal(got, want) {
		t.Fatal("reinstalled binary content mismatch")
	}

	// A symlink planted at dst is replaced, never written through.
	victim := filepath.Join(binDir, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(dst); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, dst); err != nil {
		t.Fatal(err)
	}
	if err := installSelf(dst); err != nil {
		t.Fatalf("installSelf over symlink: %v", err)
	}
	if data, _ := os.ReadFile(victim); string(data) != "keep" {
		t.Fatal("installSelf wrote through a symlink")
	}
	if fi, _ := os.Lstat(dst); !fi.Mode().IsRegular() {
		t.Fatalf("dst is %v, want regular file", fi.Mode())
	}
}

// httpDo sends a raw request to addr and returns the status line, headers, and body.
func httpDo(t *testing.T, addr, raw string) (status string, headers map[string]string, body string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, raw); err != nil {
		t.Fatalf("write: %v", err)
	}
	r := bufio.NewReader(conn)
	line, err := r.ReadString('\n')
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	headers = map[string]string{}
	for {
		h, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("read header: %v", err)
		}
		h = strings.TrimRight(h, "\r\n")
		if h == "" {
			break
		}
		k, v, _ := strings.Cut(h, ": ")
		headers[k] = v
	}
	rest, _ := io.ReadAll(r)
	return strings.TrimRight(line, "\r\n"), headers, string(rest)
}

func TestHTTPEndpoints(t *testing.T) {
	dir := t.TempDir()
	readyFile := filepath.Join(dir, "overlay-nri.ready")
	hookPath := filepath.Join(dir, "overlay-nri")
	sockPath := createTempUnixSocket(t)
	if err := os.WriteFile(readyFile, []byte("0.3.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeExec(t, hookPath)

	m := overlay.NewMetrics("0.3.0")
	m.SetConnected(true)
	m.IncReconnect()
	m.ObserveCreateContainer(overlay.MetricResultInjected, 2*time.Millisecond)

	o := validTestOptions(t)
	o.socketPath, o.readyFile, o.hookPath = sockPath, readyFile, hookPath
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := newHTTPServer(ln, endpointHandler(m, o))
	done := make(chan error, 1)
	go func() { done <- srv.serve() }()
	addr := ln.Addr().String()
	get := func(path string) (string, map[string]string, string) {
		return httpDo(t, addr, "GET "+path+" HTTP/1.1\r\nHost: x\r\n\r\n")
	}

	st, hdr, body := get("/metrics?x=1")
	if st != "HTTP/1.1 200 OK" || hdr["Content-Type"] != overlay.PrometheusContentType || hdr["Connection"] != "close" {
		t.Fatalf("/metrics = %q %v", st, hdr)
	}
	if hdr["Content-Length"] != itoa(len(body)) {
		t.Fatalf("Content-Length %s != body %d", hdr["Content-Length"], len(body))
	}
	for _, want := range []string{
		`overlay_nri_build_info{version="0.3.0"} 1`,
		`overlay_nri_connected 1`,
		`overlay_nri_reconnects_total 1`,
		`overlay_nri_create_container_total{result="injected"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("/metrics missing %q in:\n%s", want, body)
		}
	}
	if st, _, body := get("/healthz"); st != "HTTP/1.1 200 OK" || body != "ok\n" {
		t.Fatalf("/healthz = %q %q", st, body)
	}
	if st, _, body := get("/readyz"); st != "HTTP/1.1 200 OK" || body != "ok\n" {
		t.Fatalf("/readyz = %q %q", st, body)
	}
	if st, hdr, body := httpDo(t, addr, "HEAD /healthz HTTP/1.1\r\n\r\n"); st != "HTTP/1.1 200 OK" || body != "" || hdr["Content-Length"] != "3" {
		t.Fatalf("HEAD /healthz = %q %v %q", st, hdr, body)
	}

	if err := os.Remove(readyFile); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := get("/healthz"); st != "HTTP/1.1 200 OK" {
		t.Fatalf("/healthz without readyFile = %q", st)
	}
	if st, _, body := get("/readyz"); st != "HTTP/1.1 503 Service Unavailable" || strings.TrimSpace(body) == "" {
		t.Fatalf("/readyz without readyFile = %q %q", st, body)
	}
	if err := os.Chmod(hookPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := get("/healthz"); st != "HTTP/1.1 503 Service Unavailable" {
		t.Fatalf("/healthz with non-exec hook = %q", st)
	}

	if st, hdr, _ := httpDo(t, addr, "POST /healthz HTTP/1.1\r\n\r\n"); st != "HTTP/1.1 405 Method Not Allowed" || hdr["Allow"] != "GET, HEAD" {
		t.Fatalf("POST /healthz = %q %v", st, hdr)
	}
	if st, _, _ := get("/nope"); st != "HTTP/1.1 404 Not Found" {
		t.Fatalf("/nope = %q", st)
	}
	if st, _, _ := httpDo(t, addr, "garbage\r\n\r\n"); st != "HTTP/1.1 400 Bad Request" {
		t.Fatalf("garbage = %q", st)
	}
	big := "GET /metrics HTTP/1.1\r\nX: " + strings.Repeat("a", maxHTTPRequest) + "\r\n\r\n"
	if st, _, _ := httpDo(t, addr, big); st != "HTTP/1.1 431 Request Header Fields Too Large" {
		t.Fatalf("oversized = %q", st)
	}

	_ = srv.close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not stop")
	}
}

func TestHTTPServerConnectionLimit(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := newHTTPServer(ln, func(string, string, []byte) httpResponse { return httpResponse{status: 200} })
	go func() { _ = srv.serve() }()
	defer func() { _ = srv.close() }()

	// Hold maxHTTPConns idle connections; the next one is closed immediately.
	var held []net.Conn
	for range maxHTTPConns {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	defer func() {
		for _, c := range held {
			_ = c.Close()
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		_, rerr := c.Read(make([]byte, 1))
		_ = c.Close()
		if rerr == io.EOF {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("excess connection was not closed: %v", rerr)
		}
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

func TestRunPreflightAndInspect(t *testing.T) {
	wantReport := overlay.RunPreflight("", "")
	wantCode := 1
	if wantReport.OK {
		wantCode = 0
	}
	var out, errBuf bytes.Buffer
	if code := runWithIO([]string{"--preflight", "--socket-path=", "--hook-path="}, nil, &out, &errBuf); code != wantCode {
		t.Fatalf("--preflight text exited %d, want %d", code, wantCode)
	}
	if !strings.Contains(out.String(), "kernel=") || !strings.Contains(out.String(), "ok=") {
		t.Fatalf("unexpected --preflight text output: %q", out.String())
	}
	out.Reset()
	if code := runWithIO([]string{"--preflight", "--log-format=JSON", "--socket-path=", "--hook-path="}, nil, &out, &errBuf); code != wantCode {
		t.Fatalf("--preflight json exited %d, want %d", code, wantCode)
	}
	var gotReport overlay.PreflightReport
	if err := json.Unmarshal(out.Bytes(), &gotReport); err != nil {
		t.Fatalf("invalid --preflight json %q: %v", out.String(), err)
	}
	if gotReport.OK != wantReport.OK || gotReport.Kernel != wantReport.Kernel || len(gotReport.Checks) != len(wantReport.Checks) {
		t.Fatalf("decoded preflight report = %+v, want %+v", gotReport, wantReport)
	}

	for _, tc := range []struct {
		args []string
		code int
	}{
		{[]string{"--inspect"}, 2},
		{[]string{"--inspect", "--rootdisk=/tmp/x", "--subdir=../escape"}, 2},
		{[]string{"--inspect", "--rootdisk=/tmp/x", "--subdir= a"}, 2},
		{[]string{"--inspect", "--rootdisk=/tmp/overlay-nri-does-not-exist-xyz"}, 1},
		{[]string{"--log-level=bogus"}, 2},
		{[]string{"--annotation-prefix=bad"}, 2},
	} {
		if code := runWithIO(tc.args, nil, io.Discard, io.Discard); code != tc.code {
			t.Fatalf("%v exited %d, want %d", tc.args, code, tc.code)
		}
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
}
