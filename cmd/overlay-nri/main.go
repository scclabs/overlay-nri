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

// Command overlay-nri is a stateless, zero-port-by-default containerd NRI plugin
// that assembles persistent userxattr OverlayFS root filesystems on the host
// before runc executes pivot_root and applies RuntimeDefault Seccomp.
//
// The same static binary serves multiple modes:
//   - default daemon: atomically installs itself to --hook-path, holds a
//     kernel flock on --live-file for liveness, optionally serves metrics and
//     health endpoints on --metrics-addr, and handles NRI CreateContainer
//     requests on --socket-path.
//   - --oci-hook: invoked by runc as an OCI CreateContainer hook inside the
//     container's mount namespace before pivot_root.
//   - --liveness: verifies the daemon holds the liveness lock and the hook binary.
//   - --health-check: verifies the NRI socket, readiness file, and hook binary.
//   - --preflight: runs host kernel, openat2, OverlayFS, and runtime checks.
//   - --inspect: performs a read-only inspection of a persistent rootdisk.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/containerd/nri/pkg/stub"

	"github.com/scclabs/overlay-nri/internal/overlay"
)

var version = "dev"

const (
	defaultSocketPath = "/var/run/nri/nri.sock"
	defaultReadyFile  = "/tmp/overlay-nri.ready"
	defaultLiveFile   = "/tmp/overlay-nri.live"
	defaultPluginName = "overlay-nri"
	defaultPluginIdx  = "10"
)

type stringSliceFlag []string

func (s *stringSliceFlag) String() string {
	if s == nil {
		return ""
	}
	return strings.Join(*s, ",")
}

func (s *stringSliceFlag) Set(val string) error {
	if strings.TrimSpace(val) == "" {
		return fmt.Errorf("value must not be empty")
	}
	*s = append(*s, val)
	return nil
}

// options holds every command-line flag; daemon-only fields are validated by
// validateDaemonArgs, which also compiles policy.
type options struct {
	ociHook     bool
	healthCheck bool
	liveness    bool
	preflight   bool
	inspect     bool
	showVersion bool

	socketPath              string
	hookPath                string
	readyFile               string
	liveFile                string
	pluginName              string
	pluginIdx               string
	annotationPrefix        string
	hookTimeout             time.Duration
	injectStatusEnv         bool
	logLevel                string
	logFormat               string
	allowedRootdiskPrefixes string
	allowedNamespaces       string
	excludedNamespaces      string
	kubeletDir              string
	allowEmptyDir           bool
	metricsAddr             string
	policy                  overlay.Policy

	rootDisk         string
	subDir           string
	lowerDirs        stringSliceFlag
	imageRef         string
	imageDigest      string
	reset            bool
	resetGeneration  string
	onDigestMismatch string
	shmBytes         int64
	volatile         bool
	cleanupBudget    time.Duration
}

func (o *options) hookOptions() overlay.HookOptions {
	return overlay.HookOptions{
		RootDisk:         o.rootDisk,
		SubDir:           o.subDir,
		LowerDirs:        append([]string(nil), o.lowerDirs...),
		ImageRef:         o.imageRef,
		ImageDigest:      o.imageDigest,
		Reset:            o.reset,
		ResetGeneration:  o.resetGeneration,
		OnDigestMismatch: o.onDigestMismatch,
		ShmBytes:         o.shmBytes,
		Volatile:         o.volatile,
		AllowEmptyDir:    o.allowEmptyDir,
		CleanupBudget:    o.cleanupBudget,
	}
}

func main() {
	os.Exit(runWithIO(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func parseFlags(args []string, stderr io.Writer) (*options, error) {
	fs := flag.NewFlagSet("overlay-nri", flag.ContinueOnError)
	if stderr != nil {
		fs.SetOutput(stderr)
	}
	o := &options{}

	fs.BoolVar(&o.ociHook, "oci-hook", false, "Run as OCI CreateContainer hook (invoked by runc).")
	fs.BoolVar(&o.healthCheck, "health-check", false, "Check daemon readiness and exit 0 when healthy.")
	fs.BoolVar(&o.liveness, "liveness", false, "Check that the daemon holds the liveness lock and the hook binary is installed.")
	fs.BoolVar(&o.preflight, "preflight", false, "Run host kernel and runtime preflight checks.")
	fs.BoolVar(&o.inspect, "inspect", false, "Inspect a persistent rootdisk volume read-only and print JSON.")
	fs.BoolVar(&o.showVersion, "version", false, "Print version and exit.")

	fs.StringVar(&o.socketPath, "socket-path", defaultSocketPath, "Path to containerd NRI socket.")
	fs.StringVar(&o.hookPath, "hook-path", overlay.DefaultHookPath, "Host path where the static binary is installed for OCI hooks.")
	fs.StringVar(&o.readyFile, "ready-file", defaultReadyFile, "Local readiness file present while connected to NRI.")
	fs.StringVar(&o.liveFile, "live-file", defaultLiveFile, "Local file the daemon holds an exclusive flock on while running.")
	fs.StringVar(&o.pluginName, "plugin-name", defaultPluginName, "NRI plugin name.")
	fs.StringVar(&o.pluginIdx, "plugin-idx", defaultPluginIdx, "NRI plugin index (two digits, e.g. 10).")
	fs.StringVar(&o.annotationPrefix, "annotation-prefix", overlay.DefaultAnnotationPrefix, "Pod annotation key prefix (DNS subdomain ending with '/').")
	fs.DurationVar(&o.hookTimeout, "hook-timeout", overlay.DefaultHookTimeout, "Timeout of injected OCI hooks, rounded up to whole seconds (0 = none, max 1h).")
	fs.BoolVar(&o.injectStatusEnv, "inject-status-env", true, "Inject OVERLAY_NRI_ACTIVE=1 into opted-in containers.")
	fs.StringVar(&o.logLevel, "log-level", "info", "Structured log level: debug, info, warn, or error.")
	fs.StringVar(&o.logFormat, "log-format", "text", "Output/log format: text or json.")
	fs.StringVar(&o.allowedRootdiskPrefixes, "allowed-rootdisk-prefixes", "", "Comma-separated host path prefixes allowed for rootdisk and lower-mounts sources.")
	fs.StringVar(&o.allowedNamespaces, "allowed-namespaces", "", "Comma-separated allowlist of Pod namespaces permitted to opt in.")
	fs.StringVar(&o.excludedNamespaces, "excluded-namespaces", "", "Comma-separated denylist of Pod namespaces blocked from opting in.")
	fs.StringVar(&o.kubeletDir, "kubelet-dir", overlay.DefaultKubeletDir, "Host kubelet root directory used to constrain volume sources under <kubelet-dir> (or all sources when --allowed-rootdisk-prefixes is unset) to <kubelet-dir>/pods/<podUID>/volumes/.")
	fs.BoolVar(&o.allowEmptyDir, "allow-emptydir", false, "Allow Kubernetes emptyDir volumes and host-root / non-mountpoint rootdisks; intended for testing only.")
	fs.StringVar(&o.metricsAddr, "metrics-addr", "", "Optional listen address for /metrics, /healthz, and /readyz (disabled when empty).")

	fs.StringVar(&o.rootDisk, "rootdisk", "", "Host path of the persistent rootdisk volume (--oci-hook / --inspect).")
	fs.StringVar(&o.subDir, "subdir", "", "Relative subdirectory within rootdisk (--oci-hook / --inspect).")
	fs.Var(&o.lowerDirs, "lower-dir", "Additional read-only lower directory (--oci-hook; repeatable).")
	fs.StringVar(&o.imageRef, "image", "", "Base image reference (--oci-hook).")
	fs.StringVar(&o.imageDigest, "digest", "", "Base image digest (--oci-hook).")
	fs.BoolVar(&o.reset, "reset", false, "Clear upper/ and work/ before mounting (--oci-hook).")
	fs.StringVar(&o.resetGeneration, "reset-generation", "", "Reset generation tag recorded in base-image.json (--oci-hook).")
	fs.StringVar(&o.onDigestMismatch, "on-digest-mismatch", overlay.DigestMismatchFail, "Action on base image digest mismatch: fail, reset, or allow (--oci-hook).")
	fs.Int64Var(&o.shmBytes, "shm-bytes", 0, "Target /dev/shm size in bytes (--oci-hook).")
	fs.BoolVar(&o.volatile, "volatile", false, "Enable the OverlayFS volatile mount option (--oci-hook).")
	fs.DurationVar(&o.cleanupBudget, "cleanup-budget", overlay.DefaultCleanupBudget, "Maximum time spent deleting reset trash before starting the container (--oci-hook).")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(fs.Output(), "unexpected arguments: %q\n", fs.Args())
		return nil, fmt.Errorf("unexpected arguments")
	}
	return o, nil
}

func runWithIO(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	o, err := parseFlags(args, stderr)
	if err != nil {
		return 2
	}
	switch {
	case o.showVersion:
		_, _ = fmt.Fprintln(stdout, version)
		return 0
	case o.liveness:
		return report(stderr, checkLiveness(o.liveFile, o.hookPath))
	case o.healthCheck:
		return report(stderr, checkHealth(o.socketPath, o.readyFile, o.hookPath))
	case o.preflight:
		return runPreflight(o.socketPath, o.hookPath, o.logFormat, stdout, stderr)
	case o.inspect:
		return runInspect(o.rootDisk, o.subDir, stdout, stderr)
	case o.ociHook:
		if o.cleanupBudget < 0 {
			_, _ = fmt.Fprintln(stderr, "overlay-nri --oci-hook: --cleanup-budget must be >= 0")
			return 2
		}
		if err := overlay.RunOCIHook(stdin, o.hookOptions()); err != nil {
			_, _ = fmt.Fprintf(stderr, "overlay-nri --oci-hook: %v\n", err)
			return 1
		}
		return 0
	}
	return runDaemon(o, stderr)
}

func report(stderr io.Writer, err error) int {
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func parseCSVFlag(s string) ([]string, error) {
	if overlay.HasControlChars(s) {
		return nil, fmt.Errorf("must not contain control characters")
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil, nil
	}
	parts := strings.Split(trimmed, ",")
	out := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		item := strings.TrimSpace(part)
		if item == "" {
			return nil, fmt.Errorf("CSV must not contain empty items")
		}
		if _, dup := seen[item]; dup {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	return out, nil
}

func parseLogLevel(level string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, fmt.Errorf("invalid --log-level %q: must be debug, info, warn, or error", level)
	}
}

func normalizeLogFormat(format string) (string, error) {
	switch f := strings.ToLower(strings.TrimSpace(format)); f {
	case "text", "json":
		return f, nil
	default:
		return "", fmt.Errorf("invalid --log-format %q: must be text or json", format)
	}
}

func newLogger(levelStr, formatStr string, out io.Writer) (*slog.Logger, error) {
	lvl, err := parseLogLevel(levelStr)
	if err != nil {
		return nil, err
	}
	fmtName, err := normalizeLogFormat(formatStr)
	if err != nil {
		return nil, err
	}
	opts := &slog.HandlerOptions{Level: lvl}
	if fmtName == "json" {
		return slog.New(slog.NewJSONHandler(out, opts)), nil
	}
	return slog.New(slog.NewTextHandler(out, opts)), nil
}

func validateNamespaceName(ns string) error {
	if ns == "" {
		return fmt.Errorf("namespace must not be empty")
	}
	if overlay.HasControlChars(ns) || strings.ContainsFunc(ns, unicode.IsSpace) {
		return fmt.Errorf("%q must not contain whitespace or control characters", ns)
	}
	return nil
}

func validateMetricsAddr(addr string) error {
	if overlay.HasControlChars(addr) || strings.ContainsFunc(addr, unicode.IsSpace) {
		return fmt.Errorf("must not contain whitespace or control characters")
	}
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	for i := 0; i < len(portStr); i++ {
		if portStr[i] < '0' || portStr[i] > '9' {
			return fmt.Errorf("invalid port %q: must be numeric 1..65535", portStr)
		}
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("port %q must be between 1 and 65535", portStr)
	}
	return nil
}

func validateDaemonArgs(o *options) error {
	if o == nil {
		return fmt.Errorf("nil daemon configuration")
	}
	if err := validateDaemonPath(o.socketPath); err != nil {
		return fmt.Errorf("invalid --socket-path %q: %w", o.socketPath, err)
	}
	if o.hookPath != "" {
		if err := validateDaemonPath(o.hookPath); err != nil {
			return fmt.Errorf("invalid --hook-path %q: %w", o.hookPath, err)
		}
	}
	if err := validateDaemonPath(o.readyFile); err != nil {
		return fmt.Errorf("invalid --ready-file %q: %w", o.readyFile, err)
	}
	if err := validateDaemonPath(o.liveFile); err != nil {
		return fmt.Errorf("invalid --live-file %q: %w", o.liveFile, err)
	}
	if o.readyFile == o.liveFile {
		return fmt.Errorf("--ready-file and --live-file must differ")
	}
	if o.pluginName == "" || overlay.HasControlChars(o.pluginName) || strings.ContainsAny(o.pluginName, " \t\r\n/") {
		return fmt.Errorf("invalid --plugin-name %q", o.pluginName)
	}
	if len(o.pluginIdx) != 2 || o.pluginIdx[0] < '0' || o.pluginIdx[0] > '9' || o.pluginIdx[1] < '0' || o.pluginIdx[1] > '9' {
		return fmt.Errorf("invalid --plugin-idx %q: must be two digits (e.g. 10)", o.pluginIdx)
	}
	if err := overlay.ValidateAnnotationPrefix(o.annotationPrefix); err != nil {
		return fmt.Errorf("invalid --annotation-prefix: %w", err)
	}
	if o.hookTimeout < 0 || o.hookTimeout > overlay.MaxHookTimeout {
		return fmt.Errorf("invalid --hook-timeout %s: must be between 0 and %s", o.hookTimeout, overlay.MaxHookTimeout)
	}
	if _, err := parseLogLevel(o.logLevel); err != nil {
		return err
	}
	if _, err := normalizeLogFormat(o.logFormat); err != nil {
		return err
	}

	var err error
	if o.policy.AllowedRootdiskPrefixes, err = parseCSVFlag(o.allowedRootdiskPrefixes); err != nil {
		return fmt.Errorf("invalid --allowed-rootdisk-prefixes: %w", err)
	}
	for _, prefix := range o.policy.AllowedRootdiskPrefixes {
		if err := overlay.ValidateAllowedPrefix(prefix); err != nil {
			return fmt.Errorf("invalid --allowed-rootdisk-prefixes entry %q: %w", prefix, err)
		}
	}
	if o.policy.AllowedNamespaces, err = parseCSVFlag(o.allowedNamespaces); err != nil {
		return fmt.Errorf("invalid --allowed-namespaces: %w", err)
	}
	for _, ns := range o.policy.AllowedNamespaces {
		if err := validateNamespaceName(ns); err != nil {
			return fmt.Errorf("invalid --allowed-namespaces entry: %w", err)
		}
	}
	if o.policy.ExcludedNamespaces, err = parseCSVFlag(o.excludedNamespaces); err != nil {
		return fmt.Errorf("invalid --excluded-namespaces: %w", err)
	}
	for _, ns := range o.policy.ExcludedNamespaces {
		if err := validateNamespaceName(ns); err != nil {
			return fmt.Errorf("invalid --excluded-namespaces entry: %w", err)
		}
	}
	if o.kubeletDir != "" {
		if err := validateDaemonPath(o.kubeletDir); err != nil {
			return fmt.Errorf("invalid --kubelet-dir %q: %w", o.kubeletDir, err)
		}
	}
	o.policy.KubeletDir = o.kubeletDir
	o.policy.AllowEmptyDir = o.allowEmptyDir
	if o.metricsAddr != "" {
		if err := validateMetricsAddr(o.metricsAddr); err != nil {
			return fmt.Errorf("invalid --metrics-addr %q: %w", o.metricsAddr, err)
		}
	}
	return nil
}

func validateDaemonPath(p string) error {
	if p == "" || !filepath.IsAbs(p) || p == "/" {
		return fmt.Errorf("must be a non-root absolute path")
	}
	if filepath.Clean(p) != p || overlay.HasControlChars(p) {
		return fmt.Errorf("must be a clean path without control characters")
	}
	return nil
}

func checkHookBinary(hookPath string) error {
	if hookPath == "" {
		return nil
	}
	fi, err := lstatRegular(hookPath, "overlay-nri hook binary")
	if err != nil {
		return err
	}
	if fi.Mode()&0o111 == 0 {
		return fmt.Errorf("overlay-nri hook binary is not executable: %s (mode=%#o)", hookPath, fi.Mode().Perm())
	}
	return nil
}

func checkLiveness(liveFile, hookPath string) error {
	if err := probeLiveness(liveFile); err != nil {
		return err
	}
	return checkHookBinary(hookPath)
}

func checkHealth(socketPath, readyFile, hookPath string) error {
	if _, err := lstatRegular(readyFile, "overlay-nri ready file"); err != nil {
		return fmt.Errorf("overlay-nri not ready: %w", err)
	}
	sfi, err := os.Lstat(socketPath)
	if err != nil {
		return fmt.Errorf("overlay-nri socket missing: %w", err)
	}
	if sfi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("overlay-nri path is not a unix socket: %s", socketPath)
	}
	return checkHookBinary(hookPath)
}

func runPreflight(socketPath, hookPath, logFormat string, stdout, stderr io.Writer) int {
	rep := overlay.RunPreflight(socketPath, hookPath)
	if strings.EqualFold(strings.TrimSpace(logFormat), "json") {
		raw, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "overlay-nri --preflight: encode JSON: %v\n", err)
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "%s\n", raw)
	} else {
		for _, c := range rep.Checks {
			_, _ = fmt.Fprintf(stdout, "[%s] %s: %s\n", strings.ToUpper(c.Status), c.Name, c.Detail)
		}
		_, _ = fmt.Fprintf(stdout, "kernel=%s ok=%t\n", rep.Kernel, rep.OK)
	}
	if rep.OK {
		return 0
	}
	return 1
}

func runInspect(rootDisk, subDir string, stdout, stderr io.Writer) int {
	if rootDisk == "" {
		_, _ = fmt.Fprintln(stderr, "overlay-nri --inspect: --rootdisk is required")
		return 2
	}
	if subDir != "" {
		if err := overlay.ValidateSubDir(subDir); err != nil {
			_, _ = fmt.Fprintf(stderr, "overlay-nri --inspect: invalid --subdir %q: %v\n", subDir, err)
			return 2
		}
	}
	rep, err := overlay.InspectRootDisk(rootDisk, subDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "overlay-nri --inspect: %v\n", err)
		return 1
	}
	raw, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "overlay-nri --inspect: encode JSON: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "%s\n", raw)
	return 0
}

// endpointHandler serves /metrics, /healthz (process alive and hook binary
// installed), and /readyz (connected to NRI).
func endpointHandler(metrics *overlay.Metrics, o *options) httpHandler {
	return func(method, path string, buf []byte) httpResponse {
		var check func() error
		switch path {
		case "/metrics":
		case "/healthz":
			check = func() error { return checkHookBinary(o.hookPath) }
		case "/readyz":
			check = func() error { return checkHealth(o.socketPath, o.readyFile, o.hookPath) }
		default:
			return httpResponse{status: 404, body: []byte("not found\n")}
		}
		if method != "GET" && method != "HEAD" {
			return httpResponse{status: 405, allow: true, body: []byte("method not allowed\n")}
		}
		if check == nil {
			return httpResponse{status: 200, contentType: overlay.PrometheusContentType, body: metrics.AppendPrometheus(buf)}
		}
		if err := check(); err != nil {
			return httpResponse{status: 503, body: append(append(buf, err.Error()...), '\n')}
		}
		return httpResponse{status: 200, body: append(buf, "ok\n"...)}
	}
}

func runDaemon(o *options, stderr io.Writer) int {
	if err := validateDaemonArgs(o); err != nil {
		_, _ = fmt.Fprintf(stderr, "Invalid daemon configuration: %v\n", err)
		return 2
	}
	logger, err := newLogger(o.logLevel, o.logFormat, stderr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Invalid logger configuration: %v\n", err)
		return 2
	}
	slog.SetDefault(logger)

	if err := installSelf(o.hookPath); err != nil {
		logger.Error("Failed to install hook binary", "path", o.hookPath, "err", err)
		return 1
	}
	logger.Info("Installed hook binary", "path", o.hookPath, "version", version)

	live, err := acquireLivenessLock(o.liveFile)
	if err != nil {
		logger.Error("Failed to acquire liveness lock", "path", o.liveFile, "err", err)
		return 1
	}
	defer live.release(o.liveFile)

	var metrics *overlay.Metrics
	var srv *httpServer
	var bg sync.WaitGroup
	if o.metricsAddr != "" {
		ln, err := net.Listen("tcp", o.metricsAddr)
		if err != nil {
			logger.Error("Failed to listen for metrics endpoint", "addr", o.metricsAddr, "err", err)
			return 1
		}
		metrics = overlay.NewMetrics(version)
		srv = newHTTPServer(ln, endpointHandler(metrics, o))
		bg.Add(1)
		go func() {
			defer bg.Done()
			logger.Info("Serving metrics and health endpoints", "addr", ln.Addr().String())
			if err := srv.serve(); err != nil {
				logger.Error("Metrics endpoint stopped with error", "err", err)
			}
		}()
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer func() {
		stop()
		if srv != nil {
			_ = srv.close()
		}
		bg.Wait()
		removeFileNoFollow(o.readyFile)
	}()

	p := &overlay.Plugin{
		AnnotationPrefix: o.annotationPrefix,
		HookPath:         o.hookPath,
		HookTimeout:      o.hookTimeout,
		InjectStatusEnv:  o.injectStatusEnv,
		Policy:           o.policy,
		Metrics:          metrics,
		Logger:           logger,
	}
	return runNRILoop(ctx, p, o, metrics, logger)
}

// runNRILoop connects to containerd and reconnects after restarts without
// crashing the DaemonSet.
func runNRILoop(ctx context.Context, p *overlay.Plugin, o *options, metrics *overlay.Metrics, logger *slog.Logger) int {
	for {
		removeFileNoFollow(o.readyFile)
		metrics.SetConnected(false)
		closed := make(chan struct{})
		var closeOnce sync.Once
		s, err := stub.New(p,
			stub.WithPluginName(o.pluginName),
			stub.WithPluginIdx(o.pluginIdx),
			stub.WithSocketPath(o.socketPath),
			stub.WithOnClose(func() {
				logger.Warn("NRI connection closed; will reconnect")
				closeOnce.Do(func() { close(closed) })
			}),
		)
		if err == nil {
			if err = s.Start(ctx); err != nil {
				logger.Error("Failed to connect to NRI socket", "socket", o.socketPath, "err", err)
			}
		} else {
			logger.Error("Failed to create NRI stub", "err", err)
		}
		if err != nil {
			if !sleepOrDone(ctx, 2*time.Second) {
				return 0
			}
			continue
		}

		if err := writeFileAtomic(o.readyFile, []byte(version+"\n")); err != nil {
			logger.Warn("Could not write readiness file", "path", o.readyFile, "err", err)
		}
		metrics.SetConnected(true)
		logger.Info("Connected to containerd NRI", "socket", o.socketPath, "plugin", o.pluginIdx+"-"+o.pluginName)

		select {
		case <-ctx.Done():
			removeFileNoFollow(o.readyFile)
			metrics.SetConnected(false)
			s.Stop()
			s.Wait()
			logger.Info("Shut down overlay-nri cleanly")
			return 0
		case <-closed:
			removeFileNoFollow(o.readyFile)
			metrics.SetConnected(false)
			metrics.IncReconnect()
			s.Wait()
			_, _ = p.Synchronize(ctx, nil, nil)
			if !sleepOrDone(ctx, time.Second) {
				return 0
			}
		}
	}
}

func sleepOrDone(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
