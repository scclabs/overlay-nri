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
//   - default daemon: atomically installs itself to --hook-path, maintains a
//     local liveness heartbeat at --live-file, optionally serves Prometheus
//     metrics and health endpoints on --metrics-addr, and handles NRI
//     CreateContainer requests on --socket-path.
//   - --oci-hook: invoked by runc as an OCI CreateContainer hook inside the
//     container's mount namespace before pivot_root.
//   - --liveness: verifies the daemon liveness heartbeat file and hook binary.
//   - --health-check: verifies the NRI socket, readiness file, and hook binary.
//   - --preflight: runs host kernel, openat2, OverlayFS, and runtime checks.
//   - --inspect: performs a read-only inspection of a persistent rootdisk.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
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
	defaultSocketPath     = "/var/run/nri/nri.sock"
	defaultReadyFile      = "/tmp/overlay-nri.ready"
	defaultLiveFile       = "/tmp/overlay-nri.live"
	defaultPluginName     = "overlay-nri"
	defaultPluginIdx      = "10"
	defaultHookTimeout    = 30 * time.Second
	defaultLogLevel       = "info"
	defaultLogFormat      = "text"
	liveHeartbeatInterval = 5 * time.Second
	maxLiveAge            = 45 * time.Second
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

type cliOptions struct {
	ociHook                 bool
	healthCheck             bool
	liveness                bool
	preflight               bool
	inspect                 bool
	showVersion             bool
	socketPath              string
	hookPath                string
	readyFile               string
	liveFile                string
	pluginName              string
	pluginIdx               string
	hookTimeout             time.Duration
	injectStatusEnv         bool
	logLevel                string
	logFormat               string
	allowedRootdiskPrefixes string
	allowedNamespaces       string
	excludedNamespaces      string
	metricsAddr             string
	rootDisk                string
	subDir                  string
	lowerDirs               stringSliceFlag
	imageRef                string
	imageDigest             string
	reset                   bool
	resetGeneration         string
	onDigestMismatch        string
	shmBytes                int64
	volatile                bool
}

type daemonConfig struct {
	socketPath                 string
	hookPath                   string
	readyFile                  string
	liveFile                   string
	pluginName                 string
	pluginIdx                  string
	hookTimeout                time.Duration
	injectStatusEnv            bool
	logLevel                   string
	logFormat                  string
	allowedRootdiskPrefixesRaw string
	allowedNamespacesRaw       string
	excludedNamespacesRaw      string
	metricsAddr                string
	policy                     overlay.Policy
}

func (o cliOptions) hookOptions() overlay.HookOptions {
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
	}
}

func (o cliOptions) daemonConfig() daemonConfig {
	return daemonConfig{
		socketPath:                 o.socketPath,
		hookPath:                   o.hookPath,
		readyFile:                  o.readyFile,
		liveFile:                   o.liveFile,
		pluginName:                 o.pluginName,
		pluginIdx:                  o.pluginIdx,
		hookTimeout:                o.hookTimeout,
		injectStatusEnv:            o.injectStatusEnv,
		logLevel:                   o.logLevel,
		logFormat:                  o.logFormat,
		allowedRootdiskPrefixesRaw: o.allowedRootdiskPrefixes,
		allowedNamespacesRaw:       o.allowedNamespaces,
		excludedNamespacesRaw:      o.excludedNamespaces,
		metricsAddr:                o.metricsAddr,
	}
}

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	return runWithIO(args, os.Stdin, os.Stdout, os.Stderr)
}

func parseFlags(args []string, stderr io.Writer) (cliOptions, error) {
	fs := flag.NewFlagSet("overlay-nri", flag.ContinueOnError)
	if stderr != nil {
		fs.SetOutput(stderr)
	}
	var opts cliOptions

	fs.BoolVar(&opts.ociHook, "oci-hook", false, "Run as OCI CreateContainer hook (invoked by runc).")
	fs.BoolVar(&opts.healthCheck, "health-check", false, "Check daemon readiness and exit 0 when healthy.")
	fs.BoolVar(&opts.liveness, "liveness", false, "Check daemon liveness heartbeat and hook binary.")
	fs.BoolVar(&opts.preflight, "preflight", false, "Run host kernel and runtime preflight checks.")
	fs.BoolVar(&opts.inspect, "inspect", false, "Inspect a persistent rootdisk volume read-only and print JSON.")
	fs.BoolVar(&opts.showVersion, "version", false, "Print version and exit.")

	fs.StringVar(&opts.socketPath, "socket-path", defaultSocketPath, "Path to containerd NRI socket.")
	fs.StringVar(&opts.hookPath, "hook-path", overlay.DefaultHookPath, "Host path where the static binary is installed for OCI hooks.")
	fs.StringVar(&opts.readyFile, "ready-file", defaultReadyFile, "Local readiness file written while connected to NRI.")
	fs.StringVar(&opts.liveFile, "live-file", defaultLiveFile, "Local heartbeat file refreshed while the daemon is running.")
	fs.StringVar(&opts.pluginName, "plugin-name", defaultPluginName, "NRI plugin name.")
	fs.StringVar(&opts.pluginIdx, "plugin-idx", defaultPluginIdx, "NRI plugin index (two digits, e.g. 10).")
	fs.DurationVar(&opts.hookTimeout, "hook-timeout", defaultHookTimeout, "Timeout applied to injected OCI CreateContainer hooks.")
	fs.BoolVar(&opts.injectStatusEnv, "inject-status-env", true, "Inject OVERLAY_NRI_ACTIVE=1 into opted-in containers.")
	fs.StringVar(&opts.logLevel, "log-level", defaultLogLevel, "Structured log level: debug, info, warn, or error.")
	fs.StringVar(&opts.logFormat, "log-format", defaultLogFormat, "Output/log format: text or json.")
	fs.StringVar(&opts.allowedRootdiskPrefixes, "allowed-rootdisk-prefixes", "", "Comma-separated host path prefixes allowed for rootdisk and lower-mounts sources.")
	fs.StringVar(&opts.allowedNamespaces, "allowed-namespaces", "", "Comma-separated allowlist of Pod namespaces permitted to opt in.")
	fs.StringVar(&opts.excludedNamespaces, "excluded-namespaces", "", "Comma-separated denylist of Pod namespaces blocked from opting in.")
	fs.StringVar(&opts.metricsAddr, "metrics-addr", "", "Optional HTTP listen address for /metrics, /healthz, and /readyz (disabled when empty).")

	fs.StringVar(&opts.rootDisk, "rootdisk", "", "Host path of the persistent rootdisk volume (--oci-hook / --inspect mode).")
	fs.StringVar(&opts.subDir, "subdir", "", "Relative subdirectory within rootdisk (--oci-hook / --inspect mode).")
	fs.Var(&opts.lowerDirs, "lower-dir", "Additional read-only lower directory (--oci-hook mode; repeatable).")
	fs.StringVar(&opts.imageRef, "image", "", "Base image reference (--oci-hook mode).")
	fs.StringVar(&opts.imageDigest, "digest", "", "Base image digest (--oci-hook mode).")
	fs.BoolVar(&opts.reset, "reset", false, "Clear upper/ and work/ before mounting (--oci-hook mode).")
	fs.StringVar(&opts.resetGeneration, "reset-generation", "", "Reset generation tag recorded in base-image.json (--oci-hook mode).")
	fs.StringVar(&opts.onDigestMismatch, "on-digest-mismatch", overlay.DigestMismatchFail, "Action on base image digest mismatch: fail, reset, or allow (--oci-hook mode).")
	fs.Int64Var(&opts.shmBytes, "shm-bytes", 0, "Target /dev/shm size in bytes (--oci-hook mode).")
	fs.BoolVar(&opts.volatile, "volatile", false, "Enable OverlayFS volatile mount option (--oci-hook mode).")

	if err := fs.Parse(args); err != nil {
		return cliOptions{}, err
	}
	return opts, nil
}

func runWithIO(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	opts, err := parseFlags(args, stderr)
	if err != nil {
		return 2
	}
	if opts.showVersion {
		_, _ = fmt.Fprintln(stdout, version)
		return 0
	}
	if opts.liveness {
		return runLiveness(opts.liveFile, opts.hookPath, stderr)
	}
	if opts.healthCheck {
		return runHealthCheck(opts.socketPath, opts.readyFile, opts.hookPath, stderr)
	}
	if opts.preflight {
		return runPreflight(opts.socketPath, opts.hookPath, opts.logFormat, stdout, stderr)
	}
	if opts.inspect {
		return runInspect(opts.rootDisk, opts.subDir, stdout, stderr)
	}
	if opts.ociHook {
		if err := overlay.RunOCIHook(stdin, opts.hookOptions()); err != nil {
			_, _ = fmt.Fprintf(stderr, "overlay-nri --oci-hook: %v\n", err)
			return 1
		}
		return 0
	}
	return runDaemon(opts.daemonConfig())
}

func parseCSVFlag(s string) ([]string, error) {
	if hasControlChars(s) {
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
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "text":
		return "text", nil
	case "json":
		return "json", nil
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
	if hasControlChars(ns) || strings.ContainsFunc(ns, unicode.IsSpace) {
		return fmt.Errorf("%q must not contain whitespace or control characters", ns)
	}
	return nil
}

func validateMetricsAddr(addr string) error {
	if hasControlChars(addr) || strings.ContainsFunc(addr, unicode.IsSpace) {
		return fmt.Errorf("must not contain whitespace or control characters")
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if hasControlChars(host) || strings.ContainsFunc(host, unicode.IsSpace) {
		return fmt.Errorf("host %q contains invalid characters", host)
	}
	if portStr == "" {
		return fmt.Errorf("port must not be empty")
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

func validateDaemonArgs(cfg *daemonConfig) error {
	if cfg == nil {
		return fmt.Errorf("nil daemon configuration")
	}
	if err := validateDaemonPath(cfg.socketPath); err != nil {
		return fmt.Errorf("invalid --socket-path %q: %w", cfg.socketPath, err)
	}
	if cfg.hookPath != "" {
		if err := validateDaemonPath(cfg.hookPath); err != nil {
			return fmt.Errorf("invalid --hook-path %q: %w", cfg.hookPath, err)
		}
	}
	if err := validateDaemonPath(cfg.readyFile); err != nil {
		return fmt.Errorf("invalid --ready-file %q: %w", cfg.readyFile, err)
	}
	if err := validateDaemonPath(cfg.liveFile); err != nil {
		return fmt.Errorf("invalid --live-file %q: %w", cfg.liveFile, err)
	}
	if cfg.pluginName == "" || hasControlChars(cfg.pluginName) || strings.ContainsAny(cfg.pluginName, " \t\r\n/") {
		return fmt.Errorf("invalid --plugin-name %q", cfg.pluginName)
	}
	if len(cfg.pluginIdx) != 2 || cfg.pluginIdx[0] < '0' || cfg.pluginIdx[0] > '9' || cfg.pluginIdx[1] < '0' || cfg.pluginIdx[1] > '9' {
		return fmt.Errorf("invalid --plugin-idx %q: must be two digits (e.g. 10)", cfg.pluginIdx)
	}
	if cfg.hookTimeout < 0 {
		return fmt.Errorf("invalid --hook-timeout %s: must be >= 0", cfg.hookTimeout)
	}
	if _, err := parseLogLevel(cfg.logLevel); err != nil {
		return err
	}
	if _, err := normalizeLogFormat(cfg.logFormat); err != nil {
		return err
	}

	if cfg.allowedRootdiskPrefixesRaw != "" {
		prefixes, err := parseCSVFlag(cfg.allowedRootdiskPrefixesRaw)
		if err != nil {
			return fmt.Errorf("invalid --allowed-rootdisk-prefixes: %w", err)
		}
		cfg.policy.AllowedRootdiskPrefixes = prefixes
	}
	for _, prefix := range cfg.policy.AllowedRootdiskPrefixes {
		if err := overlay.ValidateAllowedPrefix(prefix); err != nil {
			return fmt.Errorf("invalid --allowed-rootdisk-prefixes entry %q: %w", prefix, err)
		}
	}

	if cfg.allowedNamespacesRaw != "" {
		nsList, err := parseCSVFlag(cfg.allowedNamespacesRaw)
		if err != nil {
			return fmt.Errorf("invalid --allowed-namespaces: %w", err)
		}
		cfg.policy.AllowedNamespaces = nsList
	}
	for _, ns := range cfg.policy.AllowedNamespaces {
		if err := validateNamespaceName(ns); err != nil {
			return fmt.Errorf("invalid --allowed-namespaces entry: %w", err)
		}
	}

	if cfg.excludedNamespacesRaw != "" {
		nsList, err := parseCSVFlag(cfg.excludedNamespacesRaw)
		if err != nil {
			return fmt.Errorf("invalid --excluded-namespaces: %w", err)
		}
		cfg.policy.ExcludedNamespaces = nsList
	}
	for _, ns := range cfg.policy.ExcludedNamespaces {
		if err := validateNamespaceName(ns); err != nil {
			return fmt.Errorf("invalid --excluded-namespaces entry: %w", err)
		}
	}

	if cfg.metricsAddr != "" {
		if err := validateMetricsAddr(cfg.metricsAddr); err != nil {
			return fmt.Errorf("invalid --metrics-addr %q: %w", cfg.metricsAddr, err)
		}
	}
	return nil
}

func validateDaemonPath(p string) error {
	if p == "" || !filepath.IsAbs(p) || p == "/" {
		return fmt.Errorf("must be a non-root absolute path")
	}
	if strings.Contains(p, "..") || hasControlChars(p) {
		return fmt.Errorf("contains invalid path characters")
	}
	return nil
}

func hasControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func checkHookBinary(hookPath string) error {
	if hookPath == "" {
		return nil
	}
	fi, err := os.Stat(hookPath)
	if err != nil {
		return fmt.Errorf("overlay-nri hook binary missing: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("overlay-nri hook path is not a regular file: %s", hookPath)
	}
	if fi.Mode()&0o111 == 0 {
		return fmt.Errorf("overlay-nri hook binary is not executable: %s (mode=%#o)", hookPath, fi.Mode().Perm())
	}
	return nil
}

func checkLiveness(liveFile, hookPath string) error {
	fi, err := os.Stat(liveFile)
	if err != nil {
		return fmt.Errorf("overlay-nri not alive: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("overlay-nri live file is not a regular file: %s", liveFile)
	}
	if age := time.Since(fi.ModTime()); age > maxLiveAge {
		return fmt.Errorf("overlay-nri liveness heartbeat stale (%s > %s)", age.Round(time.Millisecond), maxLiveAge)
	}
	return checkHookBinary(hookPath)
}

func checkHealth(socketPath, readyFile, hookPath string) error {
	rfi, err := os.Stat(readyFile)
	if err != nil {
		return fmt.Errorf("overlay-nri not ready: %w", err)
	}
	if !rfi.Mode().IsRegular() {
		return fmt.Errorf("overlay-nri ready file is not a regular file: %s", readyFile)
	}
	sfi, err := os.Stat(socketPath)
	if err != nil {
		return fmt.Errorf("overlay-nri socket missing: %w", err)
	}
	if sfi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("overlay-nri path is not a unix socket: %s", socketPath)
	}
	return checkHookBinary(hookPath)
}

func runLiveness(liveFile, hookPath string, stderr io.Writer) int {
	if err := checkLiveness(liveFile, hookPath); err != nil {
		_, _ = fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	return 0
}

func runHealthCheck(socketPath, readyFile, hookPath string, stderr io.Writer) int {
	if err := checkHealth(socketPath, readyFile, hookPath); err != nil {
		_, _ = fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	return 0
}

func runPreflight(socketPath, hookPath, logFormat string, stdout, stderr io.Writer) int {
	report := overlay.RunPreflight(socketPath, hookPath)
	if strings.EqualFold(strings.TrimSpace(logFormat), "json") {
		raw, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "overlay-nri --preflight: encode JSON: %v\n", err)
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "%s\n", raw)
	} else {
		for _, c := range report.Checks {
			tag := strings.ToUpper(c.Status)
			if tag == "" {
				tag = "UNKNOWN"
			}
			_, _ = fmt.Fprintf(stdout, "[%s] %s: %s\n", tag, c.Name, c.Detail)
		}
		_, _ = fmt.Fprintf(stdout, "kernel=%s ok=%t\n", report.Kernel, report.OK)
	}
	if report.OK {
		return 0
	}
	return 1
}

func runInspect(rootDisk, subDir string, stdout, stderr io.Writer) int {
	if strings.TrimSpace(rootDisk) == "" {
		_, _ = fmt.Fprintln(stderr, "overlay-nri --inspect: --rootdisk is required")
		return 2
	}
	if subDir != "" {
		if err := overlay.ValidateSubDir(subDir); err != nil {
			_, _ = fmt.Fprintf(stderr, "overlay-nri --inspect: invalid --subdir %q: %v\n", subDir, err)
			return 2
		}
		subDir = strings.TrimSpace(subDir)
	}
	report, err := overlay.InspectRootDisk(rootDisk, subDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "overlay-nri --inspect: %v\n", err)
		return 1
	}
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "overlay-nri --inspect: encode JSON: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "%s\n", raw)
	return 0
}

func newHTTPMux(metrics *overlay.Metrics, socketPath, readyFile, liveFile, hookPath string) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", metrics)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := checkLiveness(liveFile, hookPath); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(w, "ok\n")
		}
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := checkHealth(socketPath, readyFile, hookPath); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(w, "ok\n")
		}
	})
	return mux
}

func writeHeartbeat(liveFile string) error {
	if err := os.MkdirAll(filepath.Dir(liveFile), 0o755); err != nil {
		return err
	}
	return os.WriteFile(liveFile, []byte(version+"\n"), 0o600)
}

func runDaemon(cfg daemonConfig) int {
	if err := validateDaemonArgs(&cfg); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "Invalid daemon configuration: %v\n", err)
		return 2
	}
	logger, err := newLogger(cfg.logLevel, cfg.logFormat, os.Stderr)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "Invalid logger configuration: %v\n", err)
		return 2
	}
	slog.SetDefault(logger)

	if err := installSelf(cfg.hookPath); err != nil {
		logger.Error("Failed to install hook binary", "path", cfg.hookPath, "err", err)
		return 1
	}
	logger.Info("Installed hook binary", "path", cfg.hookPath, "version", version)

	var metrics *overlay.Metrics
	var metricsSrv *http.Server
	var metricsLn net.Listener
	if cfg.metricsAddr != "" {
		var listenErr error
		metricsLn, listenErr = net.Listen("tcp", cfg.metricsAddr)
		if listenErr != nil {
			logger.Error("Failed to listen for metrics HTTP server", "addr", cfg.metricsAddr, "err", listenErr)
			return 1
		}
		metrics = overlay.NewMetrics(version)
		mux := newHTTPMux(metrics, cfg.socketPath, cfg.readyFile, cfg.liveFile, cfg.hookPath)
		metricsSrv = &http.Server{
			Handler:           mux,
			ReadHeaderTimeout: 5 * time.Second,
		}
	}

	if err := writeHeartbeat(cfg.liveFile); err != nil {
		logger.Warn("Could not write initial liveness file", "path", cfg.liveFile, "err", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	var bgWG sync.WaitGroup
	if metricsSrv != nil {
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			logger.Info("Serving metrics and health endpoints", "addr", metricsLn.Addr().String())
			if err := metricsSrv.Serve(metricsLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("Metrics HTTP server stopped with error", "err", err)
			}
		}()
	}

	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		ticker := time.NewTicker(liveHeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := writeHeartbeat(cfg.liveFile); err != nil {
					logger.Warn("Could not refresh liveness file", "path", cfg.liveFile, "err", err)
				}
			}
		}
	}()

	defer func() {
		stop()
		if metricsSrv != nil {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := metricsSrv.Shutdown(shutCtx); err != nil {
				logger.Warn("Metrics HTTP server shutdown failed", "err", err)
			}
			cancel()
		}
		bgWG.Wait()
		_ = os.Remove(cfg.liveFile)
		_ = os.Remove(cfg.readyFile)
	}()

	p := &overlay.Plugin{
		HookPath:        cfg.hookPath,
		HookTimeout:     cfg.hookTimeout,
		InjectStatusEnv: cfg.injectStatusEnv,
		Policy:          cfg.policy,
		Metrics:         metrics,
		Logger:          logger,
	}

	// Reconnect loop handles containerd restarts without crashing the DaemonSet.
	for {
		_ = os.Remove(cfg.readyFile)
		metrics.SetConnected(false)
		closed := make(chan struct{})
		var closeOnce sync.Once
		s, err := stub.New(p,
			stub.WithPluginName(cfg.pluginName),
			stub.WithPluginIdx(cfg.pluginIdx),
			stub.WithSocketPath(cfg.socketPath),
			stub.WithOnClose(func() {
				logger.Warn("NRI connection closed; will reconnect")
				closeOnce.Do(func() { close(closed) })
			}),
		)
		if err != nil {
			logger.Error("Failed to create NRI stub", "err", err)
			if !sleepOrDone(ctx, 2*time.Second) {
				return 0
			}
			continue
		}

		if err := s.Start(ctx); err != nil {
			logger.Error("Failed to connect to NRI socket", "socket", cfg.socketPath, "err", err)
			if !sleepOrDone(ctx, 2*time.Second) {
				return 0
			}
			continue
		}

		if err := os.WriteFile(cfg.readyFile, []byte(version+"\n"), 0o600); err != nil {
			logger.Warn("Could not write readiness file", "path", cfg.readyFile, "err", err)
		}
		metrics.SetConnected(true)
		logger.Info("Connected to containerd NRI",
			"socket", cfg.socketPath,
			"plugin", cfg.pluginIdx+"-"+cfg.pluginName)

		select {
		case <-ctx.Done():
			_ = os.Remove(cfg.readyFile)
			metrics.SetConnected(false)
			s.Stop()
			s.Wait()
			logger.Info("Shut down overlay-nri cleanly")
			return 0
		case <-closed:
			_ = os.Remove(cfg.readyFile)
			metrics.SetConnected(false)
			metrics.IncReconnect()
			s.Wait()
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

// installSelf atomically copies the running static binary to dst so runc on the
// host can invoke it as an OCI hook even across DaemonSet upgrades.
func installSelf(dst string) error {
	if dst == "" {
		return nil
	}
	srcPath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate executable: %w", err)
	}
	dstDir := filepath.Dir(dst)
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return fmt.Errorf("create hook dir: %w", err)
	}
	cleanupOrphanedHookTmp(dstDir, filepath.Base(dst))

	srcSum, err := fileSHA256(srcPath)
	if err != nil {
		return fmt.Errorf("hash self: %w", err)
	}
	if fi, statErr := os.Lstat(dst); statErr == nil && fi.Mode().IsRegular() && fi.Mode().Perm() == 0o755 {
		if dstSum, sumErr := fileSHA256(dst); sumErr == nil && dstSum == srcSum {
			return nil
		}
	}

	src, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("open self: %w", err)
	}
	defer func() { _ = src.Close() }()

	tmp, err := os.CreateTemp(dstDir, ".overlay-nri-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp binary: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := io.Copy(tmp, src); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("copy binary: %w", err)
	}
	if err := tmp.Chmod(0o755); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("chmod binary: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("sync binary: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close binary: %w", err)
	}
	if err := os.Rename(tmpName, dst); err != nil {
		cleanup()
		return fmt.Errorf("rename binary: %w", err)
	}
	return nil
}

func cleanupOrphanedHookTmp(dir, dstBase string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if name == dstBase {
			continue
		}
		if strings.HasPrefix(name, ".overlay-nri-") && strings.HasSuffix(name, ".tmp") {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

func fileSHA256(p string) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	f, err := os.Open(p)
	if err != nil {
		return sum, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return sum, err
	}
	copy(sum[:], h.Sum(nil))
	return sum, nil
}
