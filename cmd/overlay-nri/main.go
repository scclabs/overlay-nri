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

// Command overlay-nri is a stateless, zero-port containerd NRI plugin that
// assembles persistent userxattr OverlayFS root filesystems on the host before
// runc executes pivot_root and applies RuntimeDefault Seccomp.
//
// The same static binary serves three modes:
//   - default daemon: atomically installs itself to --hook-path and serves NRI
//     CreateContainer requests on --socket-path.
//   - --oci-hook: invoked by runc as an OCI CreateContainer hook inside the
//     container's mount namespace before pivot_root.
//   - --health-check: verifies the NRI socket and daemon readiness file.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/containerd/nri/pkg/stub"

	"github.com/scclabs/overlay-nri/internal/overlay"
)

var version = "dev"

const (
	defaultSocketPath = "/var/run/nri/nri.sock"
	defaultReadyFile  = "/tmp/overlay-nri.ready"
	defaultPluginName = "overlay-nri"
	defaultPluginIdx  = "10"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	fs := flag.NewFlagSet("overlay-nri", flag.ContinueOnError)
	var (
		ociHook     bool
		healthCheck bool
		showVersion bool
		socketPath  string
		hookPath    string
		readyFile   string
		pluginName  string
		pluginIdx   string
		rootDisk    string
		imageRef    string
		imageDigest string
		reset       bool
		shmBytes    int64
	)
	fs.BoolVar(&ociHook, "oci-hook", false, "Run as OCI CreateContainer hook (invoked by runc).")
	fs.BoolVar(&healthCheck, "health-check", false, "Check daemon readiness and exit 0 when healthy.")
	fs.BoolVar(&showVersion, "version", false, "Print version and exit.")
	fs.StringVar(&socketPath, "socket-path", defaultSocketPath, "Path to containerd NRI socket.")
	fs.StringVar(&hookPath, "hook-path", overlay.DefaultHookPath, "Host path where the static binary is installed for OCI hooks.")
	fs.StringVar(&readyFile, "ready-file", defaultReadyFile, "Local readiness file written while connected to NRI.")
	fs.StringVar(&pluginName, "plugin-name", defaultPluginName, "NRI plugin name.")
	fs.StringVar(&pluginIdx, "plugin-idx", defaultPluginIdx, "NRI plugin index (two digits, e.g. 10).")
	fs.StringVar(&rootDisk, "rootdisk", "", "Host path of the persistent rootdisk volume (--oci-hook mode).")
	fs.StringVar(&imageRef, "image", "", "Base image reference (--oci-hook mode).")
	fs.StringVar(&imageDigest, "digest", "", "Base image digest (--oci-hook mode).")
	fs.BoolVar(&reset, "reset", false, "Clear upper/ and work/ before mounting (--oci-hook mode).")
	fs.Int64Var(&shmBytes, "shm-bytes", 0, "Target /dev/shm size in bytes (--oci-hook mode).")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if showVersion {
		fmt.Println(version)
		return 0
	}
	if healthCheck {
		return runHealthCheck(socketPath, readyFile)
	}
	if ociHook {
		if err := overlay.RunOCIHook(os.Stdin, overlay.HookOptions{
			RootDisk:    rootDisk,
			ImageRef:    imageRef,
			ImageDigest: imageDigest,
			Reset:       reset,
			ShmBytes:    shmBytes,
		}); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "overlay-nri --oci-hook: %v\n", err)
			return 1
		}
		return 0
	}
	return runDaemon(socketPath, hookPath, readyFile, pluginName, pluginIdx)
}

func validateDaemonArgs(socketPath, hookPath, readyFile, pluginName, pluginIdx string) error {
	if err := validateDaemonPath(socketPath); err != nil {
		return fmt.Errorf("invalid --socket-path %q: %w", socketPath, err)
	}
	if hookPath != "" {
		if err := validateDaemonPath(hookPath); err != nil {
			return fmt.Errorf("invalid --hook-path %q: %w", hookPath, err)
		}
	}
	if err := validateDaemonPath(readyFile); err != nil {
		return fmt.Errorf("invalid --ready-file %q: %w", readyFile, err)
	}
	if pluginName == "" || strings.ContainsAny(pluginName, " \t\r\n/") {
		return fmt.Errorf("invalid --plugin-name %q", pluginName)
	}
	if len(pluginIdx) != 2 || pluginIdx[0] < '0' || pluginIdx[0] > '9' || pluginIdx[1] < '0' || pluginIdx[1] > '9' {
		return fmt.Errorf("invalid --plugin-idx %q: must be two digits (e.g. 10)", pluginIdx)
	}
	return nil
}

func validateDaemonPath(p string) error {
	if p == "" || !filepath.IsAbs(p) || p == "/" {
		return fmt.Errorf("must be a non-root absolute path")
	}
	if strings.Contains(p, "..") || strings.ContainsAny(p, "\x00\n\r") {
		return fmt.Errorf("contains invalid path characters")
	}
	return nil
}

func runHealthCheck(socketPath, readyFile string) int {
	if _, err := os.Stat(readyFile); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "overlay-nri not ready: %v\n", err)
		return 1
	}
	fi, err := os.Stat(socketPath)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "overlay-nri socket missing: %v\n", err)
		return 1
	}
	if fi.Mode()&os.ModeSocket == 0 {
		_, _ = fmt.Fprintf(os.Stderr, "overlay-nri path is not a unix socket: %s\n", socketPath)
		return 1
	}
	return 0
}

func runDaemon(socketPath, hookPath, readyFile, pluginName, pluginIdx string) int {
	log.SetFlags(log.LstdFlags | log.LUTC)
	if err := validateDaemonArgs(socketPath, hookPath, readyFile, pluginName, pluginIdx); err != nil {
		log.Printf("Invalid daemon configuration: %v", err)
		return 2
	}
	if err := installSelf(hookPath); err != nil {
		log.Printf("Failed to install hook binary to %s: %v", hookPath, err)
		return 1
	}
	log.Printf("Installed hook binary path=%s version=%s", hookPath, version)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	defer func() { _ = os.Remove(readyFile) }()

	p := &overlay.Plugin{
		HookPath: hookPath,
		Logf:     log.Printf,
	}

	// Reconnect loop handles containerd restarts without crashing the DaemonSet.
	for {
		_ = os.Remove(readyFile)
		closed := make(chan struct{})
		var closeOnce sync.Once
		s, err := stub.New(p,
			stub.WithPluginName(pluginName),
			stub.WithPluginIdx(pluginIdx),
			stub.WithSocketPath(socketPath),
			stub.WithOnClose(func() {
				log.Printf("NRI connection closed; will reconnect")
				closeOnce.Do(func() { close(closed) })
			}),
		)
		if err != nil {
			log.Printf("Failed to create NRI stub: %v", err)
			if !sleepOrDone(ctx, 2*time.Second) {
				return 0
			}
			continue
		}

		if err := s.Start(ctx); err != nil {
			log.Printf("Failed to connect to NRI socket %s: %v", socketPath, err)
			if !sleepOrDone(ctx, 2*time.Second) {
				return 0
			}
			continue
		}

		if err := os.WriteFile(readyFile, []byte(version+"\n"), 0o600); err != nil {
			log.Printf("Warning: could not write readiness file %s: %v", readyFile, err)
		}
		log.Printf("Connected to containerd NRI socket=%s plugin=%s-%s", socketPath, pluginIdx, pluginName)

		select {
		case <-ctx.Done():
			_ = os.Remove(readyFile)
			s.Stop()
			s.Wait()
			log.Printf("Shut down overlay-nri cleanly")
			return 0
		case <-closed:
			_ = os.Remove(readyFile)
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
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("create hook dir: %w", err)
	}
	src, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("open self: %w", err)
	}
	defer func() { _ = src.Close() }()

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".overlay-nri-*.tmp")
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
