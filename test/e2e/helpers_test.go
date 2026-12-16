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

package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/containerd/nri/pkg/adaptation"
	"github.com/containerd/nri/pkg/api"
)

const testBinaryVersion = "e2e-v0.3.2"

var (
	e2eBinPath        string
	repoRoot          string
	mountNSHelperMain func() (handled bool, exitCode int)
)

func TestMain(m *testing.M) {
	if mountNSHelperMain != nil {
		if handled, code := mountNSHelperMain(); handled {
			os.Exit(code)
		}
	}

	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2e setup: getwd: %v\n", err)
		os.Exit(1)
	}
	repoRoot = filepath.Clean(filepath.Join(wd, "..", ".."))

	tmpDir, err := os.MkdirTemp("", "overlay-nri-e2e-bin-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2e setup: mkdirtemp: %v\n", err)
		os.Exit(1)
	}

	e2eBinPath = filepath.Join(tmpDir, "overlay-nri")
	build := exec.Command("go", "build",
		"-trimpath",
		"-ldflags=-X main.version="+testBinaryVersion,
		"-o", e2eBinPath,
		"./cmd/overlay-nri",
	)
	build.Dir = repoRoot
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "e2e setup: build overlay-nri failed: %v\n%s\n", err, string(out))
		_ = os.RemoveAll(tmpDir)
		os.Exit(1)
	}

	code := m.Run()
	_ = os.RemoveAll(tmpDir)
	os.Exit(code)
}

// syncBuffer is a goroutine-safe bytes.Buffer for capturing subprocess output
// without triggering the Go race detector.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// shortTempDir creates a short directory under /tmp so Unix domain socket paths
// stay well below macOS's 104-byte sun_path limit.
func shortTempDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatalf("mkdirtemp %s: %v", prefix, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func freeTCPAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate free tcp port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if fn() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for: %s", timeout, desc)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func runCLI(t *testing.T, bin string, stdin io.Reader, args ...string) (exitCode int, stdout, stderr string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err == nil {
		return 0, outBuf.String(), errBuf.String()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), outBuf.String(), errBuf.String()
	}
	t.Fatalf("exec %s %v failed unexpectedly: %v (stderr=%q)", bin, args, err, errBuf.String())
	return -1, "", ""
}

// nriHarness runs a real containerd/nri Adaptation runtime server fronted by a
// local Unix socket proxy so Stop() immediately closes every active plugin
// connection just like a real containerd process crash or restart.
type nriHarness struct {
	t            *testing.T
	socketPath   string
	backendPath  string
	pluginDir    string
	configDir    string

	mu      sync.Mutex
	adapt   *adaptation.Adaptation
	proxyLn net.Listener
	conns   map[net.Conn]struct{}
	running bool

	syncMu   sync.Mutex
	syncPods []*api.PodSandbox
	syncCtrs []*api.Container

	syncCalls atomic.Int64
}

func newNRIHarness(t *testing.T, startNow bool) *nriHarness {
	t.Helper()
	dir := shortTempDir(t, "onri-sock-*")
	pluginDir := filepath.Join(dir, "plugins")
	configDir := filepath.Join(dir, "conf.d")
	for _, d := range []string{pluginDir, configDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	h := &nriHarness{
		t:           t,
		socketPath:  filepath.Join(dir, "nri.sock"),
		backendPath: filepath.Join(dir, "b.sock"),
		pluginDir:   pluginDir,
		configDir:   configDir,
		conns:       make(map[net.Conn]struct{}),
	}
	t.Cleanup(func() { h.Stop() })
	if startNow {
		h.Start()
	}
	return h
}

func (h *nriHarness) SocketPath() string { return h.socketPath }

func (h *nriHarness) SetSyncState(pods []*api.PodSandbox, ctrs []*api.Container) {
	h.syncMu.Lock()
	defer h.syncMu.Unlock()
	h.syncPods = pods
	h.syncCtrs = ctrs
}

func (h *nriHarness) SyncCount() int64 { return h.syncCalls.Load() }

func (h *nriHarness) Start() {
	h.t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.running {
		return
	}
	_ = os.Remove(h.socketPath)
	_ = os.Remove(h.backendPath)
	syncFn := func(ctx context.Context, cb adaptation.SyncCB) error {
		h.syncMu.Lock()
		pods := append([]*api.PodSandbox(nil), h.syncPods...)
		ctrs := append([]*api.Container(nil), h.syncCtrs...)
		h.syncMu.Unlock()
		_, err := cb(ctx, pods, ctrs)
		h.syncCalls.Add(1)
		return err
	}
	updateFn := func(_ context.Context, _ []*api.ContainerUpdate) ([]*api.ContainerUpdate, error) {
		return nil, nil
	}
	adapt, err := adaptation.New(
		"containerd", "2.1.0-e2e",
		syncFn, updateFn,
		adaptation.WithSocketPath(h.backendPath),
		adaptation.WithPluginPath(h.pluginDir),
		adaptation.WithPluginConfigPath(h.configDir),
	)
	if err != nil {
		h.t.Fatalf("adaptation.New: %v", err)
	}
	if err := adapt.Start(); err != nil {
		h.t.Fatalf("adaptation.Start: %v", err)
	}
	ln, err := net.Listen("unix", h.socketPath)
	if err != nil {
		adapt.Stop()
		h.t.Fatalf("listen proxy socket %s: %v", h.socketPath, err)
	}
	h.adapt = adapt
	h.proxyLn = ln
	h.running = true

	go h.acceptProxyLoop(ln, h.backendPath)
}

func (h *nriHarness) acceptProxyLoop(ln net.Listener, backendPath string) {
	for {
		client, err := ln.Accept()
		if err != nil {
			return
		}
		backend, err := net.Dial("unix", backendPath)
		if err != nil {
			_ = client.Close()
			continue
		}
		h.mu.Lock()
		if !h.running {
			h.mu.Unlock()
			_ = client.Close()
			_ = backend.Close()
			return
		}
		h.conns[client] = struct{}{}
		h.conns[backend] = struct{}{}
		h.mu.Unlock()

		relay := func(dst, src net.Conn) {
			_, _ = io.Copy(dst, src)
			_ = dst.Close()
			_ = src.Close()
			h.mu.Lock()
			delete(h.conns, dst)
			delete(h.conns, src)
			h.mu.Unlock()
		}
		go relay(backend, client)
		go relay(client, backend)
	}
}

func (h *nriHarness) Stop() {
	h.mu.Lock()
	adapt := h.adapt
	ln := h.proxyLn
	running := h.running
	conns := make([]net.Conn, 0, len(h.conns))
	for c := range h.conns {
		conns = append(conns, c)
	}
	clear(h.conns)
	h.adapt = nil
	h.proxyLn = nil
	h.running = false
	h.mu.Unlock()

	if ln != nil {
		_ = ln.Close()
	}
	for _, c := range conns {
		_ = c.Close()
	}
	if running && adapt != nil {
		adapt.Stop()
	}
	_ = os.Remove(h.socketPath)
	_ = os.Remove(h.backendPath)
}

func (h *nriHarness) Adaptation() *adaptation.Adaptation {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.adapt == nil {
		h.t.Fatal("nriHarness is not running")
	}
	return h.adapt
}

func (h *nriHarness) CreateContainer(ctx context.Context, pod *api.PodSandbox, ctr *api.Container) (*api.CreateContainerResponse, error) {
	return h.Adaptation().CreateContainer(ctx, &api.CreateContainerRequest{
		Pod:       pod,
		Container: ctr,
	})
}

func (h *nriHarness) StopContainer(ctx context.Context, pod *api.PodSandbox, ctr *api.Container) (*api.StopContainerResponse, error) {
	return h.Adaptation().StopContainer(ctx, &api.StopContainerRequest{
		Pod:       pod,
		Container: ctr,
	})
}

func (h *nriHarness) RemoveContainer(ctx context.Context, pod *api.PodSandbox, ctr *api.Container) error {
	return h.Adaptation().RemoveContainer(ctx, &api.RemoveContainerRequest{
		Pod:       pod,
		Container: ctr,
	})
}

func (h *nriHarness) RemovePodSandbox(ctx context.Context, pod *api.PodSandbox) error {
	return h.Adaptation().RemovePodSandbox(ctx, &api.RemovePodSandboxRequest{
		Pod: pod,
	})
}

// daemonConfig holds arguments for launching a real overlay-nri daemon subprocess.
type daemonConfig struct {
	SocketPath              string
	HookPath                string
	ReadyFile               string
	LiveFile                string
	MetricsAddr             string
	PluginName              string
	PluginIdx               string
	AnnotationPrefix        string
	HookTimeout             string
	InjectStatusEnv         *bool
	LogLevel                string
	LogFormat               string
	AllowedRootdiskPrefixes string
	AllowedNamespaces       string
	ExcludedNamespaces      string
	KubeletDir              string
	AllowEmptyDir           bool
	ExtraArgs               []string
}

type daemonProcess struct {
	t      *testing.T
	cfg    daemonConfig
	cmd    *exec.Cmd
	stdout *syncBuffer
	stderr *syncBuffer
	done   chan error

	waitOnce sync.Once
	waitErr  error
}

func startDaemon(t *testing.T, cfg daemonConfig) *daemonProcess {
	t.Helper()
	var args []string
	if cfg.SocketPath != "" {
		args = append(args, "--socket-path="+cfg.SocketPath)
	}
	if cfg.HookPath != "" {
		args = append(args, "--hook-path="+cfg.HookPath)
	}
	if cfg.ReadyFile != "" {
		args = append(args, "--ready-file="+cfg.ReadyFile)
	}
	if cfg.LiveFile != "" {
		args = append(args, "--live-file="+cfg.LiveFile)
	}
	if cfg.MetricsAddr != "" {
		args = append(args, "--metrics-addr="+cfg.MetricsAddr)
	}
	if cfg.PluginName != "" {
		args = append(args, "--plugin-name="+cfg.PluginName)
	}
	if cfg.PluginIdx != "" {
		args = append(args, "--plugin-idx="+cfg.PluginIdx)
	}
	if cfg.AnnotationPrefix != "" {
		args = append(args, "--annotation-prefix="+cfg.AnnotationPrefix)
	}
	if cfg.HookTimeout != "" {
		args = append(args, "--hook-timeout="+cfg.HookTimeout)
	}
	if cfg.InjectStatusEnv != nil {
		args = append(args, fmt.Sprintf("--inject-status-env=%t", *cfg.InjectStatusEnv))
	}
	if cfg.LogLevel != "" {
		args = append(args, "--log-level="+cfg.LogLevel)
	}
	if cfg.LogFormat != "" {
		args = append(args, "--log-format="+cfg.LogFormat)
	}
	if cfg.AllowedRootdiskPrefixes != "" {
		args = append(args, "--allowed-rootdisk-prefixes="+cfg.AllowedRootdiskPrefixes)
	}
	if cfg.AllowedNamespaces != "" {
		args = append(args, "--allowed-namespaces="+cfg.AllowedNamespaces)
	}
	if cfg.ExcludedNamespaces != "" {
		args = append(args, "--excluded-namespaces="+cfg.ExcludedNamespaces)
	}
	args = append(args, "--kubelet-dir="+cfg.KubeletDir)
	if cfg.AllowEmptyDir {
		args = append(args, "--allow-emptydir")
	}
	args = append(args, cfg.ExtraArgs...)

	cmd := exec.Command(e2eBinPath, args...)
	dp := &daemonProcess{
		t:      t,
		cfg:    cfg,
		cmd:    cmd,
		stdout: &syncBuffer{},
		stderr: &syncBuffer{},
		done:   make(chan error, 1),
	}
	cmd.Stdout = dp.stdout
	cmd.Stderr = dp.stderr

	if err := cmd.Start(); err != nil {
		t.Fatalf("start overlay-nri daemon: %v", err)
	}
	go func() {
		dp.done <- cmd.Wait()
		close(dp.done)
	}()

	t.Cleanup(func() {
		if dp.IsRunning() {
			_ = dp.Signal(syscall.SIGTERM)
			select {
			case <-dp.done:
			case <-time.After(5 * time.Second):
				_ = dp.Kill()
				<-dp.done
			}
		}
	})
	return dp
}

func (d *daemonProcess) IsRunning() bool {
	select {
	case <-d.done:
		return false
	default:
		return true
	}
}

func (d *daemonProcess) Signal(sig os.Signal) error {
	if d.cmd.Process == nil {
		return nil
	}
	return d.cmd.Process.Signal(sig)
}

func (d *daemonProcess) Kill() error {
	if d.cmd.Process == nil {
		return nil
	}
	return d.cmd.Process.Kill()
}

func (d *daemonProcess) Wait(timeout time.Duration) (int, error) {
	d.t.Helper()
	select {
	case err, ok := <-d.done:
		if ok {
			d.waitOnce.Do(func() { d.waitErr = err })
		}
	case <-time.After(timeout):
		d.t.Fatalf("daemon did not exit within %s; stderr:\n%s", timeout, d.stderr.String())
	}
	if d.waitErr == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(d.waitErr, &exitErr) {
		return exitErr.ExitCode(), d.waitErr
	}
	return -1, d.waitErr
}

func (d *daemonProcess) StopGracefully(sig os.Signal) {
	d.t.Helper()
	if err := d.Signal(sig); err != nil {
		d.t.Fatalf("signal %v to daemon: %v", sig, err)
	}
	code, err := d.Wait(10 * time.Second)
	if code != 0 || err != nil {
		d.t.Fatalf("daemon exited with code=%d err=%v after %v; stderr:\n%s", code, err, sig, d.stderr.String())
	}
}

func (d *daemonProcess) WaitForAlive(timeout time.Duration) {
	d.t.Helper()
	waitUntil(d.t, timeout, "daemon liveness probe green (stderr: "+d.stderr.String()+")", func() bool {
		if !d.IsRunning() {
			d.t.Fatalf("daemon exited unexpectedly while waiting for liveness; stderr:\n%s", d.stderr.String())
		}
		code, _, _ := runCLI(d.t, e2eBinPath, nil, "--liveness", "--live-file="+d.cfg.LiveFile, "--hook-path="+d.cfg.HookPath)
		return code == 0
	})
}

func (d *daemonProcess) WaitForReady(timeout time.Duration) {
	d.t.Helper()
	waitUntil(d.t, timeout, "daemon readiness probe green", func() bool {
		if !d.IsRunning() {
			d.t.Fatalf("daemon exited unexpectedly while waiting for readiness; stderr:\n%s", d.stderr.String())
		}
		code, _, _ := runCLI(d.t, e2eBinPath, nil, "--health-check",
			"--socket-path="+d.cfg.SocketPath,
			"--ready-file="+d.cfg.ReadyFile,
			"--hook-path="+d.cfg.HookPath)
		return code == 0
	})
}

func (d *daemonProcess) WaitForNotReady(timeout time.Duration) {
	d.t.Helper()
	waitUntil(d.t, timeout, "daemon readiness probe failing", func() bool {
		code, _, _ := runCLI(d.t, e2eBinPath, nil, "--health-check",
			"--socket-path="+d.cfg.SocketPath,
			"--ready-file="+d.cfg.ReadyFile,
			"--hook-path="+d.cfg.HookPath)
		return code != 0
	})
}

func (d *daemonProcess) Stderr() string { return d.stderr.String() }

// httpDoRaw sends a raw HTTP/1.x request over TCP and parses status, headers, and body.
func httpDoRaw(t *testing.T, addr, raw string) (statusLine string, headers map[string]string, body string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, raw); err != nil {
		t.Fatalf("write request: %v", err)
	}
	r := bufio.NewReader(conn)
	line, err := r.ReadString('\n')
	if err != nil {
		t.Fatalf("read status line: %v", err)
	}
	headers = make(map[string]string)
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

func httpGet(t *testing.T, addr, path string) (statusLine string, headers map[string]string, body string) {
	t.Helper()
	return httpDoRaw(t, addr, "GET "+path+" HTTP/1.1\r\nHost: localhost\r\n\r\n")
}

// parsePromMetricValue returns the float64 value for an exact metric line prefix
// (e.g. `overlay_nri_create_container_total{result="injected"}`).
func parsePromMetricValue(t *testing.T, body, metricKey string) float64 {
	t.Helper()
	prefix := metricKey + " "
	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(line, prefix) {
			v, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(line, prefix)), 64)
			if err != nil {
				t.Fatalf("parse metric %q from line %q: %v", metricKey, line, err)
			}
			return v
		}
	}
	t.Fatalf("metric %q not found in /metrics output:\n%s", metricKey, body)
	return 0
}

func assertNoMatchingEntries(t *testing.T, dir string, match func(name string) bool) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		t.Fatalf("readdir %s: %v", dir, err)
	}
	var found []string
	for _, e := range entries {
		if match(e.Name()) {
			found = append(found, e.Name())
		}
	}
	if len(found) > 0 {
		t.Fatalf("found orphan entries in %s: %v", dir, found)
	}
}

func boolPtr(b bool) *bool { return &b }
