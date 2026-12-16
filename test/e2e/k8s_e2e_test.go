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
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func envOrDefault(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func kubectl(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.String(), err
}

func mustKubectl(t *testing.T, stdin string, args ...string) string {
	t.Helper()
	out, err := kubectl(t, stdin, args...)
	if err != nil {
		t.Fatalf("kubectl %v failed: %v\n%s", args, err, out)
	}
	return out
}

func createPVC(t *testing.T, ns, name, storageClass string) {
	t.Helper()
	manifest := fmt.Sprintf(`apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: %s
  namespace: %s
spec:
  accessModes: ["ReadWriteOnce"]
  storageClassName: %s
  resources:
    requests:
      storage: 1Gi
`, name, ns, storageClass)
	mustKubectl(t, manifest, "apply", "-f", "-")
	waitUntil(t, 90*time.Second, fmt.Sprintf("PVC %s/%s Bound", ns, name), func() bool {
		out, err := kubectl(t, "", "get", "pvc", name, "-n", ns, "-o", "jsonpath={.status.phase}")
		return err == nil && strings.TrimSpace(out) == "Bound"
	})
}

func deletePodWait(t *testing.T, ns, name string) {
	t.Helper()
	_, _ = kubectl(t, "", "delete", "pod", name, "-n", ns, "--ignore-not-found", "--grace-period=0", "--force", "--wait=true")
	waitUntil(t, 60*time.Second, fmt.Sprintf("Pod %s/%s deleted", ns, name), func() bool {
		_, err := kubectl(t, "", "get", "pod", name, "-n", ns)
		return err != nil
	})
}

func waitForPodSucceeded(t *testing.T, ns, name string) string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	for {
		out, err := kubectl(t, "", "get", "pod", name, "-n", ns, "-o", "jsonpath={.status.phase}")
		if err == nil {
			phase := strings.TrimSpace(out)
			if phase == "Succeeded" {
				logs, _ := kubectl(t, "", "logs", name, "-n", ns, "--all-containers=true")
				return logs
			}
			if phase == "Failed" {
				logs, _ := kubectl(t, "", "logs", name, "-n", ns, "--all-containers=true")
				desc, _ := kubectl(t, "", "describe", "pod", name, "-n", ns)
				t.Fatalf("Pod %s/%s failed!\nLOGS:\n%s\nDESCRIBE:\n%s", ns, name, logs, desc)
			}
		}
		if time.Now().After(deadline) {
			desc, _ := kubectl(t, "", "describe", "pod", name, "-n", ns)
			t.Fatalf("timed out waiting for Pod %s/%s to succeed;\nDESCRIBE:\n%s", ns, name, desc)
		}
		time.Sleep(1 * time.Second)
	}
}

func waitForPodRejectionMessage(t *testing.T, ns, name string, wantSubstrings ...string) string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		var combined strings.Builder
		if ev, err := kubectl(t, "", "get", "events", "-n", ns, "--field-selector", "involvedObject.name="+name, "-o", "jsonpath={range .items[*]}{.reason}: {.message}{\"\\n\"}{end}"); err == nil {
			combined.WriteString(ev)
		}
		if st, err := kubectl(t, "", "get", "pod", name, "-n", ns, "-o", "jsonpath={range .status.containerStatuses[*]}{.state.waiting.reason}: {.state.waiting.message}{\"\\n\"}{end}"); err == nil {
			combined.WriteString(st)
		}
		text := combined.String()
		lower := strings.ToLower(text)
		matched := true
		for _, sub := range wantSubstrings {
			if !strings.Contains(lower, strings.ToLower(sub)) {
				matched = false
				break
			}
		}
		if matched && len(wantSubstrings) > 0 {
			return text
		}
		if phase, err := kubectl(t, "", "get", "pod", name, "-n", ns, "-o", "jsonpath={.status.phase}"); err == nil && strings.TrimSpace(phase) == "Succeeded" {
			t.Fatalf("Pod %s/%s unexpectedly succeeded instead of being rejected for %v", ns, name, wantSubstrings)
		}
		if time.Now().After(deadline) {
			desc, _ := kubectl(t, "", "describe", "pod", name, "-n", ns)
			t.Fatalf("timed out waiting for Pod %s/%s rejection containing %v;\ngot:\n%s\nDESCRIBE:\n%s", ns, name, wantSubstrings, text, desc)
		}
		time.Sleep(1 * time.Second)
	}
}

// reclaimNamespacePVs deletes the ephemeral namespace and ensures any Released
// PVs belonging to it (even on clusters with a Retain/voltrash controller) are
// patched back to Delete so CSI cleans up the backing volumes cleanly.
func reclaimNamespacePVs(t *testing.T, ns string) {
	t.Helper()
	_, _ = kubectl(t, "", "delete", "namespace", ns, "--ignore-not-found", "--wait=true", "--timeout=180s")
	raw, err := kubectl(t, "", "get", "pv", "-o", "json")
	if err != nil {
		return
	}
	var pvList struct {
		Items []struct {
			Metadata struct{ Name string } `json:"metadata"`
			Spec     struct {
				PersistentVolumeReclaimPolicy string `json:"persistentVolumeReclaimPolicy"`
				ClaimRef                      *struct {
					Namespace string `json:"namespace"`
				} `json:"claimRef"`
			} `json:"spec"`
		} `json:"items"`
	}
	if json.Unmarshal([]byte(raw), &pvList) != nil {
		return
	}
	for _, pv := range pvList.Items {
		if pv.Spec.ClaimRef != nil && pv.Spec.ClaimRef.Namespace == ns && pv.Spec.PersistentVolumeReclaimPolicy != "Delete" {
			_, _ = kubectl(t, "", "patch", "pv", pv.Metadata.Name, "-p", `{"spec":{"persistentVolumeReclaimPolicy":"Delete"}}`)
		}
	}
	waitUntil(t, 90*time.Second, "all test PVs reclaimed for "+ns, func() bool {
		curRaw, err := kubectl(t, "", "get", "pv", "-o", "json")
		if err != nil {
			return false
		}
		var cur struct {
			Items []struct {
				Spec struct {
					ClaimRef *struct {
						Namespace string `json:"namespace"`
					} `json:"claimRef"`
				} `json:"spec"`
			} `json:"items"`
		}
		if json.Unmarshal([]byte(curRaw), &cur) != nil {
			return false
		}
		for _, item := range cur.Items {
			if item.Spec.ClaimRef != nil && item.Spec.ClaimRef.Namespace == ns {
				return false
			}
		}
		return true
	})
}

func requireK8sE2E(t *testing.T) {
	t.Helper()
	if os.Getenv("OVERLAY_NRI_K8S_E2E") != "1" {
		t.Skip("set OVERLAY_NRI_K8S_E2E=1 to run live Kubernetes cluster E2E tests")
	}
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl not found in PATH")
	}
	out := mustKubectl(t, "", "get", "ds", "overlay-nri", "-n", "kube-system", "-o", "jsonpath={.status.numberReady}/{.status.desiredNumberScheduled}")
	parts := strings.Split(strings.TrimSpace(out), "/")
	if len(parts) != 2 || parts[0] == "0" || parts[0] != parts[1] {
		t.Fatalf("overlay-nri DaemonSet not fully ready in kube-system: %q", out)
	}
}

// TestK8sE2E_DaemonSetProbesAndPreflight verifies the live overlay-nri
// DaemonSet rollout, installed hook binary version parity, liveness/readiness
// CLI probes, and host kernel/runtime preflight checks across cluster nodes.
func TestK8sE2E_DaemonSetProbesAndPreflight(t *testing.T) {
	requireK8sE2E(t)

	podsRaw := mustKubectl(t, "", "get", "pods", "-n", "kube-system",
		"-l", "app.kubernetes.io/name=overlay-nri",
		"-o", "jsonpath={range .items[*]}{.metadata.name}{\" \"}{.status.phase}{\" \"}{.status.containerStatuses[0].ready}{\"\\n\"}{end}")
	var podNames []string
	for line := range strings.SplitSeq(strings.TrimSpace(podsRaw), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		if fields[1] != "Running" || fields[2] != "true" {
			t.Fatalf("DaemonSet pod %s not healthy: phase=%s ready=%s", fields[0], fields[1], fields[2])
		}
		podNames = append(podNames, fields[0])
	}
	if len(podNames) == 0 {
		t.Fatal("no overlay-nri DaemonSet pods found in kube-system")
	}

	expectVer := strings.TrimSpace(os.Getenv("OVERLAY_NRI_E2E_EXPECT_VERSION"))
	for _, podName := range podNames {
		t.Run(podName, func(t *testing.T) {
			binVer := strings.TrimSpace(mustKubectl(t, "", "exec", "-n", "kube-system", podName, "--", "/overlay-nri", "--version"))
			hookVer := strings.TrimSpace(mustKubectl(t, "", "exec", "-n", "kube-system", podName, "--", "/opt/overlay-nri/bin/overlay-nri", "--version"))
			if binVer == "" || binVer != hookVer {
				t.Fatalf("version mismatch between daemon (%q) and installed hook (%q)", binVer, hookVer)
			}
			if expectVer != "" && binVer != expectVer {
				t.Fatalf("pod %s version = %q, want %q", podName, binVer, expectVer)
			}

			mustKubectl(t, "", "exec", "-n", "kube-system", podName, "--",
				"/overlay-nri", "--liveness", "--live-file=/tmp/overlay-nri.live", "--hook-path=/opt/overlay-nri/bin/overlay-nri")
			mustKubectl(t, "", "exec", "-n", "kube-system", podName, "--",
				"/overlay-nri", "--health-check", "--socket-path=/var/run/nri/nri.sock", "--hook-path=/opt/overlay-nri/bin/overlay-nri")

			preflightOut := mustKubectl(t, "", "exec", "-n", "kube-system", podName, "--",
				"/overlay-nri", "--preflight", "--socket-path=/var/run/nri/nri.sock", "--hook-path=/opt/overlay-nri/bin/overlay-nri", "--log-format=json")
			var rep struct {
				OK     bool   `json:"ok"`
				Kernel string `json:"kernel"`
				Checks []struct {
					Name   string `json:"name"`
					Status string `json:"status"`
					Detail string `json:"detail"`
				} `json:"checks"`
			}
			if err := json.Unmarshal([]byte(preflightOut), &rep); err != nil {
				t.Fatalf("decode --preflight JSON: %v\n%s", err, preflightOut)
			}
			if !rep.OK || len(rep.Checks) != 6 {
				t.Fatalf("pod %s preflight not OK: %+v", podName, rep)
			}
		})
	}
}

// TestK8sE2E_DevBoxManagedWorkload verifies real containerd NRI + OCI hook +
// CSI RWO block PVC persistence, whiteouts, /dev/shm sizing, stop/start restart
// persistence, and Rebase atomic reset through the cluster's sanctioned DevBox
// controller when devboxes.devbox.scclabs.dev is installed.
func TestK8sE2E_DevBoxManagedWorkload(t *testing.T) {
	requireK8sE2E(t)
	if _, err := kubectl(t, "", "get", "crd", "devboxes.devbox.scclabs.dev"); err != nil {
		t.Skip("devboxes.devbox.scclabs.dev CRD not installed on this cluster")
	}

	storageClass := envOrDefault("OVERLAY_NRI_E2E_STORAGE_CLASS", "block-nvme")
	imageA := envOrDefault("OVERLAY_NRI_E2E_IMAGE_A", "alpine:3.21")
	runID := randomHex(4)
	ns := "overlay-nri-e2e-devbox-" + runID
	dbName := "e2e-box-" + runID

	nsManifest := fmt.Sprintf(`apiVersion: v1
kind: Namespace
metadata:
  name: %s
  labels:
    overlay-nri-e2e: %s
`, ns, runID)
	mustKubectl(t, nsManifest, "apply", "-f", "-")
	t.Cleanup(func() {
		_, _ = kubectl(t, "", "delete", "devbox", dbName, "-n", ns, "--ignore-not-found", "--wait=true", "--timeout=90s")
		reclaimNamespacePVs(t, ns)
	})

	dbManifest := fmt.Sprintf(`apiVersion: devbox.scclabs.dev/v1alpha1
kind: DevBox
metadata:
  name: %s
  namespace: %s
spec:
  image: %s
  command: ["sleep", "infinity"]
  desiredState: Running
  shmSizePercent: 50
  rootDisk:
    size: 1Gi
    storageClassName: %s
  resources:
    requests:
      cpu: 100m
      memory: 128Mi
    limits:
      cpu: 500m
      memory: 256Mi
`, dbName, ns, imageA, storageClass)
	mustKubectl(t, dbManifest, "apply", "-f", "-")

	findDevBoxPod := func(prevUID string) (podName, podUID, ctrName string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Minute)
		for {
			raw, err := kubectl(t, "", "get", "pods", "-n", ns, "-o", "json")
			if err == nil {
				var list struct {
					Items []struct {
						Metadata struct {
							Name        string            `json:"name"`
							UID         string            `json:"uid"`
							Annotations map[string]string `json:"annotations"`
						} `json:"metadata"`
						Spec struct {
							Containers []struct {
								Name string `json:"name"`
							} `json:"containers"`
						} `json:"spec"`
						Status struct {
							Phase             string `json:"phase"`
							ContainerStatuses []struct {
								Name  string `json:"name"`
								Ready bool   `json:"ready"`
							} `json:"containerStatuses"`
						} `json:"status"`
					} `json:"items"`
				}
				if json.Unmarshal([]byte(raw), &list) == nil {
					for _, p := range list.Items {
						if p.Metadata.UID == prevUID || p.Status.Phase != "Running" {
							continue
						}
						if len(p.Status.ContainerStatuses) == 0 {
							continue
						}
						allReady := true
						for _, cs := range p.Status.ContainerStatuses {
							if !cs.Ready {
								allReady = false
							}
						}
						if allReady {
							cName := p.Spec.Containers[0].Name
							for k := range p.Metadata.Annotations {
								if after, ok := strings.CutPrefix(k, "overlay.nri.scclabs.dev/mount."); ok {
									cName = after
									break
								}
							}
							return p.Metadata.Name, p.Metadata.UID, cName
						}
					}
				}
			}
			if time.Now().After(deadline) {
				desc, _ := kubectl(t, "", "describe", "devbox", dbName, "-n", ns)
				pods, _ := kubectl(t, "", "get", "pods", "-n", ns, "-o", "wide")
				t.Fatalf("timed out waiting for DevBox %s/%s Pod Running+Ready (prevUID=%q)\nPODS:\n%s\nDEVBOX:\n%s", ns, dbName, prevUID, pods, desc)
			}
			time.Sleep(1 * time.Second)
		}
	}

	var pod1Name, pod1UID, ctrName, mountPath string
	var hasTmpEphemeral bool

	t.Run("1_OverlayMountShmFailOpenAndWrites", func(t *testing.T) {
		pod1Name, pod1UID, ctrName = findDevBoxPod("")
		annRaw := mustKubectl(t, "", "get", "pod", pod1Name, "-n", ns, "-o", "jsonpath={.metadata.annotations}")
		var anns map[string]string
		if err := json.Unmarshal([]byte(annRaw), &anns); err != nil {
			t.Fatalf("decode pod annotations: %v (%s)", err, annRaw)
		}
		mountPath = anns["overlay.nri.scclabs.dev/mount."+ctrName]
		if mountPath == "" {
			t.Fatalf("DevBox pod %s missing overlay.nri.scclabs.dev/mount.%s annotation: %v", pod1Name, ctrName, anns)
		}
		eph := anns["overlay.nri.scclabs.dev/ephemeral-paths."+ctrName]
		hasTmpEphemeral = strings.Contains(","+eph+",", ",/tmp,")

		script := fmt.Sprintf(`set -eux
test "$OVERLAY_NRI_ACTIVE" = "1"
! mountpoint -q %q
grep -qE ' / .* - overlay .*userxattr' /proc/self/mountinfo
SHM_KB=$(df -k /dev/shm | awk 'NR==2 {print $2}')
test "$SHM_KB" = "131072"
mkdir -p /root/e2e-dir
echo "persisted-across-restart" > /root/e2e-dir/data.txt
rm -f /etc/motd
echo "ephemeral-check" > /tmp/e2e-tmp.txt
echo "DEVBOX_STEP1_OK"
`, mountPath)
		out := mustKubectl(t, "", "exec", "-n", ns, pod1Name, "-c", ctrName, "--", "sh", "-c", script)
		if !strings.Contains(out, "DEVBOX_STEP1_OK") {
			t.Fatalf("step 1 output missing marker:\n%s", out)
		}
	})

	var pod2Name, pod2UID string
	t.Run("2_StopStartRestartPersistenceAndWhiteout", func(t *testing.T) {
		mustKubectl(t, "", "patch", "devbox", dbName, "-n", ns, "--type=merge", "-p", `{"spec":{"desiredState":"Stopped"}}`)
		waitUntil(t, 2*time.Minute, "DevBox pod stopped and removed", func() bool {
			out, err := kubectl(t, "", "get", "pods", "-n", ns, "-o", "jsonpath={.items[*].metadata.name}")
			return err == nil && strings.TrimSpace(out) == ""
		})

		mustKubectl(t, "", "patch", "devbox", dbName, "-n", ns, "--type=merge", "-p", `{"spec":{"desiredState":"Running"}}`)
		pod2Name, pod2UID, ctrName = findDevBoxPod(pod1UID)

		tmpCheck := "true"
		if hasTmpEphemeral {
			tmpCheck = "test ! -e /tmp/e2e-tmp.txt"
		}
		script := fmt.Sprintf(`set -eux
test "$OVERLAY_NRI_ACTIVE" = "1"
test "$(cat /root/e2e-dir/data.txt)" = "persisted-across-restart"
test ! -e /etc/motd
%s
echo "DEVBOX_PERSIST_OK"
`, tmpCheck)
		out := mustKubectl(t, "", "exec", "-n", ns, pod2Name, "-c", ctrName, "--", "sh", "-c", script)
		if !strings.Contains(out, "DEVBOX_PERSIST_OK") {
			t.Fatalf("step 2 output missing marker:\n%s", out)
		}
	})

	t.Run("3_RebaseAtomicReset", func(t *testing.T) {
		opName := "rebase-" + runID
		opManifest := fmt.Sprintf(`apiVersion: devbox.scclabs.dev/v1alpha1
kind: DevBoxOperation
metadata:
  name: %s
  namespace: %s
spec:
  devBoxName: %s
  type: Rebase
`, opName, ns, dbName)
		mustKubectl(t, opManifest, "apply", "-f", "-")
		waitUntil(t, 3*time.Minute, "DevBoxOperation Rebase Succeeded", func() bool {
			out, err := kubectl(t, "", "get", "devboxoperation", opName, "-n", ns, "-o", "jsonpath={.status.phase}")
			phase := strings.TrimSpace(out)
			if phase == "Failed" {
				desc, _ := kubectl(t, "", "describe", "devboxoperation", opName, "-n", ns)
				t.Fatalf("DevBoxOperation %s failed:\n%s", opName, desc)
			}
			return err == nil && phase == "Succeeded"
		})

		pod3Name, _, ctr3Name := findDevBoxPod(pod2UID)
		script := `set -eux
test "$OVERLAY_NRI_ACTIVE" = "1"
grep -qE ' / .* - overlay .*userxattr' /proc/self/mountinfo
test ! -e /root/e2e-dir/data.txt
test -f /etc/motd
echo "DEVBOX_REBASE_RESET_OK"
`
		out := mustKubectl(t, "", "exec", "-n", ns, pod3Name, "-c", ctr3Name, "--", "sh", "-c", script)
		if !strings.Contains(out, "DEVBOX_REBASE_RESET_OK") {
			t.Fatalf("step 3 output missing marker:\n%s", out)
		}
	})

	t.Run("4_CleanupAndZeroOrphans", func(t *testing.T) {
		mustKubectl(t, "", "delete", "devbox", dbName, "-n", ns, "--wait=true", "--timeout=120s")
		reclaimNamespacePVs(t, ns)
		if _, err := kubectl(t, "", "get", "namespace", ns); err == nil {
			t.Fatalf("ephemeral namespace %s still exists after cleanup", ns)
		}
	})
}

// TestK8sE2E_ValidatingAdmissionPolicy verifies the Helm chart's
// ValidatingAdmissionPolicy CEL rules live against the Kubernetes API server
// inside a strictly isolated ephemeral namespace using a dedicated test prefix
// so it never conflicts with cluster-wide policies.
func TestK8sE2E_ValidatingAdmissionPolicy(t *testing.T) {
	requireK8sE2E(t)
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm CLI not installed")
	}

	imageA := envOrDefault("OVERLAY_NRI_E2E_IMAGE_A", "alpine:3.21")
	runID := randomHex(4)
	ns := "overlay-nri-e2e-vap-" + runID
	releaseName := "overlay-nri-e2e-vap-" + runID
	vapName := releaseName + "-annotations"
	const testPrefix = "e2e-vap.example.io/"

	nsManifest := fmt.Sprintf(`apiVersion: v1
kind: Namespace
metadata:
  name: %s
  labels:
    overlay-nri-e2e-vap: %s
`, ns, runID)
	mustKubectl(t, nsManifest, "apply", "-f", "-")

	cleanup := func() {
		_, _ = kubectl(t, "", "delete", "validatingadmissionpolicybinding", vapName, "--ignore-not-found")
		_, _ = kubectl(t, "", "delete", "validatingadmissionpolicy", vapName, "--ignore-not-found")
		_, _ = kubectl(t, "", "delete", "namespace", ns, "--ignore-not-found", "--wait=true", "--timeout=120s")
	}
	t.Cleanup(cleanup)

	exemptUser := fmt.Sprintf("system:serviceaccount:%s:exempt-sa", ns)
	unprivUser := fmt.Sprintf("system:serviceaccount:%s:unpriv-sa", ns)

	rbacManifest := fmt.Sprintf(`apiVersion: v1
kind: ServiceAccount
metadata:
  name: exempt-sa
  namespace: %s
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: unpriv-sa
  namespace: %s
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: pod-manager
  namespace: %s
rules:
  - apiGroups: [""]
    resources: ["pods"]
    verbs: ["get", "list", "create", "update", "patch", "delete"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: pod-manager-binding
  namespace: %s
subjects:
  - kind: ServiceAccount
    name: exempt-sa
    namespace: %s
  - kind: ServiceAccount
    name: unpriv-sa
    namespace: %s
roleRef:
  kind: Role
  name: pod-manager
  apiGroup: rbac.authorization.k8s.io
`, ns, ns, ns, ns, ns, ns)
	mustKubectl(t, rbacManifest, "apply", "-f", "-")

	// Render templates/validatingadmissionpolicy.yaml from our Helm chart and
	// scope the binding strictly to our ephemeral namespace label.
	chartDir := filepath.Join(repoRoot, "charts", "overlay-nri")
	helmCmd := exec.Command("helm", "template", releaseName, chartDir,
		"--show-only", "templates/validatingadmissionpolicy.yaml",
		"--set", "annotationPrefix="+testPrefix,
		"--set", "admissionPolicy.enabled=true",
		"--set-json", "admissionPolicy.exemptGroups=[]",
		"--set", fmt.Sprintf("admissionPolicy.exemptServiceAccounts={%s}", exemptUser),
	)
	renderedBytes, err := helmCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("helm template VAP failed: %v\n%s", err, string(renderedBytes))
	}
	scopedVAP := string(renderedBytes) + fmt.Sprintf(`  matchResources:
    namespaceSelector:
      matchLabels:
        overlay-nri-e2e-vap: %s
`, runID)
	mustKubectl(t, scopedVAP, "apply", "-f", "-")

	// 1. Wait until API server compiles and enforces the VAP for non-exempt CREATE.
	annotatedPod := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: vap-denied-create
  namespace: %s
  annotations:
    %smount.app: /mnt/.overlay-rootdisk
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  containers:
    - name: app
      image: %s
      command: ["sleep", "30"]
`, ns, testPrefix, imageA)

	waitUntil(t, 30*time.Second, "ValidatingAdmissionPolicy active for non-exempt CREATE", func() bool {
		out, err := kubectl(t, annotatedPod, "create", "-f", "-", "--dry-run=server", "--as="+unprivUser)
		return err != nil && strings.Contains(out, "restricted to authorized controllers")
	})

	// 2. Non-exempt CREATE of plain Pod without restricted annotations -> ALLOWED.
	plainPod := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: vap-plain
  namespace: %s
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  containers:
    - name: app
      image: %s
      imagePullPolicy: IfNotPresent
      command: ["sleep", "60"]
`, ns, imageA)
	mustKubectl(t, plainPod, "create", "-f", "-", "--as="+unprivUser)
	defer deletePodWait(t, ns, "vap-plain")

	// 3. Non-exempt UPDATE of plain Pod adding a restricted annotation -> DENIED.
	if out, err := kubectl(t, "", "annotate", "pod", "vap-plain", "-n", ns,
		testPrefix+"mount.app=/mnt/.overlay-rootdisk", "--as="+unprivUser); err == nil {
		t.Fatalf("expected non-exempt addition of restricted annotation to be denied, got: %s", out)
	}

	// 4. Exempt SA CREATE of Pod carrying restricted annotations -> ALLOWED.
	exemptPod := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: vap-exempt
  namespace: %s
  annotations:
    %smount.app: /mnt/.overlay-rootdisk
    %sreset-generation.app: "gen-1"
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  containers:
    - name: app
      image: %s
      imagePullPolicy: IfNotPresent
      command: ["sleep", "60"]
`, ns, testPrefix, testPrefix, imageA)
	mustKubectl(t, exemptPod, "create", "-f", "-", "--as="+exemptUser)
	defer deletePodWait(t, ns, "vap-exempt")

	// 5. Non-exempt UPDATE touching an UNRELATED annotation on exempt-created Pod -> ALLOWED
	// (ensures controllers like Kueue, VPA, kubelet, CNI are never blocked).
	mustKubectl(t, "", "annotate", "pod", "vap-exempt", "-n", ns, "example.com/unrelated=ok", "--as="+unprivUser)

	// 6. Non-exempt UPDATE adding, modifying, or removing restricted annotations -> DENIED.
	if out, err := kubectl(t, "", "annotate", "pod", "vap-exempt", "-n", ns, "--overwrite",
		testPrefix+"reset.app=true", "--as="+unprivUser); err == nil {
		t.Fatalf("expected non-exempt addition on annotated Pod to be denied, got: %s", out)
	}
	if out, err := kubectl(t, "", "annotate", "pod", "vap-exempt", "-n", ns, "--overwrite",
		testPrefix+"reset-generation.app=gen-99", "--as="+unprivUser); err == nil {
		t.Fatalf("expected non-exempt modification of restricted annotation to be denied, got: %s", out)
	}
	if out, err := kubectl(t, "", "annotate", "pod", "vap-exempt", "-n", ns,
		testPrefix+"reset-generation.app-", "--as="+unprivUser); err == nil {
		t.Fatalf("expected non-exempt removal of restricted annotation to be denied, got: %s", out)
	}

	// 7. Exempt SA UPDATE modifying restricted annotation -> ALLOWED.
	mustKubectl(t, "", "annotate", "pod", "vap-exempt", "-n", ns, "--overwrite",
		testPrefix+"reset-generation.app=gen-2", "--as="+exemptUser)

	// 8. Explicit cleanup & zero-orphan verification.
	cleanup()
	if _, err := kubectl(t, "", "get", "namespace", ns); err == nil {
		t.Fatalf("ephemeral namespace %s still exists after cleanup", ns)
	}
	if _, err := kubectl(t, "", "get", "validatingadmissionpolicy", vapName); err == nil {
		t.Fatalf("VAP %s still exists after cleanup", vapName)
	}
	if _, err := kubectl(t, "", "get", "validatingadmissionpolicybinding", vapName); err == nil {
		t.Fatalf("VAPB %s still exists after cleanup", vapName)
	}
}

// TestK8sE2E_WorkloadLifecycle runs full Pod + CSI RWO PVC + containerd NRI +
// OCI hook end-to-end workloads against a live cluster with overlay-nri deployed.
// Requires the caller's kubeconfig identity to be permitted to create Pods with
// the configured annotation prefix (default: overlay.nri.scclabs.dev/).
func TestK8sE2E_WorkloadLifecycle(t *testing.T) {
	requireK8sE2E(t)

	storageClass := envOrDefault("OVERLAY_NRI_E2E_STORAGE_CLASS", "block-nvme")
	imageA := envOrDefault("OVERLAY_NRI_E2E_IMAGE_A", "alpine:3.21")
	imageB := envOrDefault("OVERLAY_NRI_E2E_IMAGE_B", "busybox:1.37")
	prefix := envOrDefault("OVERLAY_NRI_E2E_ANNOTATION_PREFIX", "overlay.nri.scclabs.dev/")

	runID := randomHex(4)
	ns := "overlay-nri-e2e-" + runID
	nsManifest := fmt.Sprintf(`apiVersion: v1
kind: Namespace
metadata:
  name: %s
  labels:
    overlay-nri-e2e: %s
`, ns, runID)
	mustKubectl(t, nsManifest, "apply", "-f", "-")
	t.Cleanup(func() { reclaimNamespacePVs(t, ns) })

	// Pre-flight admission check via server dry-run so we fail fast (before
	// provisioning PVCs) if an external cluster VAP restricts direct annotation use.
	probePod := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: admission-probe
  namespace: %s
  annotations:
    %smount.app: /mnt/.overlay-rootdisk
spec:
  restartPolicy: Never
  containers:
    - name: app
      image: %s
      command: ["true"]
`, ns, prefix, imageA)
	if out, err := kubectl(t, probePod, "create", "-f", "-", "--dry-run=server"); err != nil {
		if strings.Contains(out, "ValidatingAdmissionPolicy") {
			t.Skipf("cluster ValidatingAdmissionPolicy restricts direct %s* Pod creation for current kubeconfig identity: %s", prefix, strings.TrimSpace(out))
		}
		t.Fatalf("admission probe failed unexpectedly: %v\n%s", err, out)
	}

	const rootPVC = "pvc-root-lifecycle"
	createPVC(t, ns, rootPVC, storageClass)

	const digA = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	const digB = "sha256:2222222222222222222222222222222222222222222222222222222222222222"

	// 1. Persistence, ephemeral-paths, /dev/shm, OVERLAY_NRI_ACTIVE=1, hidden rootdisk, userxattr whiteout.
	t.Run("1_PersistenceEphemeralShmAndFailOpenEnv", func(t *testing.T) {
		pod1 := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: lifecycle-1
  namespace: %s
  annotations:
    %smount.app: /mnt/.overlay-rootdisk
    %sreset-generation.app: "gen-1"
    %sshm-size.app: "64Mi"
    %sephemeral-paths.app: "/tmp,/var/cache"
    %sbase-digest.app: %q
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  containers:
    - name: app
      image: %s
      imagePullPolicy: IfNotPresent
      command:
        - sh
        - -euxc
        - |
          test "$OVERLAY_NRI_ACTIVE" = "1"
          ! mountpoint -q /mnt/.overlay-rootdisk
          grep -qE ' / .* - overlay .*userxattr' /proc/self/mountinfo
          grep -qE ' /tmp .* - tmpfs ' /proc/self/mountinfo
          grep -qE ' /var/cache .* - tmpfs ' /proc/self/mountinfo
          SHM_KB=$(df -k /dev/shm | awk 'NR==2 {print $2}')
          test "$SHM_KB" = "65536"
          mkdir -p /root/workspace
          echo "persisted-value-1" > /root/workspace/data.txt
          rm -f /etc/motd
          echo "ephemeral-tmp" > /tmp/ephemeral.txt
          echo "ephemeral-cache" > /var/cache/ephemeral.txt
          echo "POD1_OK"
      volumeMounts:
        - name: rootdisk
          mountPath: /mnt/.overlay-rootdisk
  volumes:
    - name: rootdisk
      persistentVolumeClaim:
        claimName: %s
`, ns, prefix, prefix, prefix, prefix, prefix, digA, imageA, rootPVC)
		mustKubectl(t, pod1, "apply", "-f", "-")
		logs1 := waitForPodSucceeded(t, ns, "lifecycle-1")
		if !strings.Contains(logs1, "POD1_OK") {
			t.Fatalf("pod1 missing POD1_OK:\n%s", logs1)
		}
		deletePodWait(t, ns, "lifecycle-1")

		pod2 := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: lifecycle-2
  namespace: %s
  annotations:
    %smount.app: /mnt/.overlay-rootdisk
    %sreset-generation.app: "gen-1"
    %sephemeral-paths.app: "/tmp,/var/cache"
    %sbase-digest.app: %q
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  containers:
    - name: app
      image: %s
      imagePullPolicy: IfNotPresent
      command:
        - sh
        - -euxc
        - |
          test "$(cat /root/workspace/data.txt)" = "persisted-value-1"
          test ! -e /etc/motd
          test ! -e /tmp/ephemeral.txt
          test ! -e /var/cache/ephemeral.txt
          echo "POD2_PERSIST_OK"
      volumeMounts:
        - name: rootdisk
          mountPath: /mnt/.overlay-rootdisk
  volumes:
    - name: rootdisk
      persistentVolumeClaim:
        claimName: %s
`, ns, prefix, prefix, prefix, prefix, digA, imageA, rootPVC)
		mustKubectl(t, pod2, "apply", "-f", "-")
		logs2 := waitForPodSucceeded(t, ns, "lifecycle-2")
		if !strings.Contains(logs2, "POD2_PERSIST_OK") {
			t.Fatalf("pod2 missing POD2_PERSIST_OK:\n%s", logs2)
		}
		deletePodWait(t, ns, "lifecycle-2")
	})

	// 2. Digest mismatch policies (fail / allow / reset) & reset-generation.
	t.Run("2_DigestMismatchAndResetGeneration", func(t *testing.T) {
		podFail := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: mismatch-fail
  namespace: %s
  annotations:
    %smount.app: /mnt/.overlay-rootdisk
    %sreset-generation.app: "gen-1"
    %son-digest-mismatch.app: "fail"
    %sbase-digest.app: %q
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  containers:
    - name: app
      image: %s
      imagePullPolicy: IfNotPresent
      command: ["sh", "-c", "echo SHOULD_NOT_RUN"]
      volumeMounts:
        - name: rootdisk
          mountPath: /mnt/.overlay-rootdisk
  volumes:
    - name: rootdisk
      persistentVolumeClaim:
        claimName: %s
`, ns, prefix, prefix, prefix, prefix, digB, imageB, rootPVC)
		mustKubectl(t, podFail, "apply", "-f", "-")
		waitForPodRejectionMessage(t, ns, "mismatch-fail", "digest mismatch")
		deletePodWait(t, ns, "mismatch-fail")

		podAllow := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: mismatch-allow
  namespace: %s
  annotations:
    %smount.app: /mnt/.overlay-rootdisk
    %sreset-generation.app: "gen-1"
    %son-digest-mismatch.app: "allow"
    %sbase-digest.app: %q
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  containers:
    - name: app
      image: %s
      imagePullPolicy: IfNotPresent
      command: ["sh", "-euxc", "test \"$(cat /root/workspace/data.txt)\" = 'persisted-value-1' && echo ALLOW_OK"]
      volumeMounts:
        - name: rootdisk
          mountPath: /mnt/.overlay-rootdisk
  volumes:
    - name: rootdisk
      persistentVolumeClaim:
        claimName: %s
`, ns, prefix, prefix, prefix, prefix, digB, imageB, rootPVC)
		mustKubectl(t, podAllow, "apply", "-f", "-")
		if logs := waitForPodSucceeded(t, ns, "mismatch-allow"); !strings.Contains(logs, "ALLOW_OK") {
			t.Fatalf("mismatch-allow missing ALLOW_OK:\n%s", logs)
		}
		deletePodWait(t, ns, "mismatch-allow")

		podReset := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: mismatch-reset
  namespace: %s
  annotations:
    %smount.app: /mnt/.overlay-rootdisk
    %sreset-generation.app: "gen-1"
    %son-digest-mismatch.app: "reset"
    %sbase-digest.app: %q
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  containers:
    - name: app
      image: %s
      imagePullPolicy: IfNotPresent
      command: ["sh", "-euxc", "test ! -e /root/workspace/data.txt && echo gen1 > /root/gen1.txt && echo MISMATCH_RESET_OK"]
      volumeMounts:
        - name: rootdisk
          mountPath: /mnt/.overlay-rootdisk
  volumes:
    - name: rootdisk
      persistentVolumeClaim:
        claimName: %s
`, ns, prefix, prefix, prefix, prefix, digA, imageA, rootPVC)
		mustKubectl(t, podReset, "apply", "-f", "-")
		if logs := waitForPodSucceeded(t, ns, "mismatch-reset"); !strings.Contains(logs, "MISMATCH_RESET_OK") {
			t.Fatalf("mismatch-reset missing MISMATCH_RESET_OK:\n%s", logs)
		}
		deletePodWait(t, ns, "mismatch-reset")

		podGen2 := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: gen2-reset
  namespace: %s
  annotations:
    %smount.app: /mnt/.overlay-rootdisk
    %sreset-generation.app: "gen-2"
    %sbase-digest.app: %q
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  containers:
    - name: app
      image: %s
      imagePullPolicy: IfNotPresent
      command: ["sh", "-euxc", "test ! -e /root/gen1.txt && echo GEN2_OK"]
      volumeMounts:
        - name: rootdisk
          mountPath: /mnt/.overlay-rootdisk
  volumes:
    - name: rootdisk
      persistentVolumeClaim:
        claimName: %s
`, ns, prefix, prefix, prefix, digA, imageA, rootPVC)
		mustKubectl(t, podGen2, "apply", "-f", "-")
		if logs := waitForPodSucceeded(t, ns, "gen2-reset"); !strings.Contains(logs, "GEN2_OK") {
			t.Fatalf("gen2-reset missing GEN2_OK:\n%s", logs)
		}
		deletePodWait(t, ns, "gen2-reset")
	})

	// 3. Multi-container subdir isolation, initContainer handoff, and concurrent conflict rejection.
	const multiPVC = "pvc-multi"
	createPVC(t, ns, multiPVC, storageClass)
	t.Run("3_SubdirMultiContainerInitHandoffAndConflict", func(t *testing.T) {
		podMulti := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: multi-handoff
  namespace: %s
  annotations:
    %smount.init: /mnt/.root
    %ssubdir.init: "containers/main"
    %smount.main: /mnt/.root
    %ssubdir.main: "containers/main"
    %smount.sidecar: /mnt/.root
    %ssubdir.sidecar: "containers/sidecar"
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  initContainers:
    - name: init
      image: %s
      imagePullPolicy: IfNotPresent
      command: ["sh", "-euxc", "echo from-init > /root/init.txt"]
      volumeMounts:
        - name: shared
          mountPath: /mnt/.root
  containers:
    - name: main
      image: %s
      imagePullPolicy: IfNotPresent
      command: ["sh", "-euxc", "test \"$(cat /root/init.txt)\" = from-init && echo m > /root/main.txt && sleep 3 && test ! -e /root/sidecar.txt && echo MAIN_OK"]
      volumeMounts:
        - name: shared
          mountPath: /mnt/.root
    - name: sidecar
      image: %s
      imagePullPolicy: IfNotPresent
      command: ["sh", "-euxc", "test ! -e /root/init.txt && echo s > /root/sidecar.txt && sleep 3 && test ! -e /root/main.txt && echo SIDECAR_OK"]
      volumeMounts:
        - name: shared
          mountPath: /mnt/.root
  volumes:
    - name: shared
      persistentVolumeClaim:
        claimName: %s
`, ns, prefix, prefix, prefix, prefix, prefix, prefix, imageA, imageA, imageA, multiPVC)
		mustKubectl(t, podMulti, "apply", "-f", "-")
		logsMulti := waitForPodSucceeded(t, ns, "multi-handoff")
		if !strings.Contains(logsMulti, "MAIN_OK") || !strings.Contains(logsMulti, "SIDECAR_OK") {
			t.Fatalf("multi-handoff logs:\n%s", logsMulti)
		}
		deletePodWait(t, ns, "multi-handoff")

		podConflict := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: multi-conflict
  namespace: %s
  annotations:
    %smount.c1: /mnt/.root
    %ssubdir.c1: "containers/conflict"
    %smount.c2: /mnt/.root
    %ssubdir.c2: "containers/conflict"
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  containers:
    - name: c1
      image: %s
      imagePullPolicy: IfNotPresent
      command: ["sleep", "300"]
      volumeMounts:
        - name: shared
          mountPath: /mnt/.root
    - name: c2
      image: %s
      imagePullPolicy: IfNotPresent
      command: ["sleep", "300"]
      volumeMounts:
        - name: shared
          mountPath: /mnt/.root
  volumes:
    - name: shared
      persistentVolumeClaim:
        claimName: %s
`, ns, prefix, prefix, prefix, prefix, imageA, imageA, multiPVC)
		mustKubectl(t, podConflict, "apply", "-f", "-")
		waitForPodRejectionMessage(t, ns, "multi-conflict", "already mounted by container")
		deletePodWait(t, ns, "multi-conflict")
	})

	// 4. Lower-mounts (RO PVC), shm-size-percent, and volatile remount guard.
	const volRootPVC = "pvc-vol-root"
	const lowerPVC = "pvc-lower-layer"
	createPVC(t, ns, volRootPVC, storageClass)
	createPVC(t, ns, lowerPVC, storageClass)
	t.Run("4_LowerMountsShmPercentAndVolatile", func(t *testing.T) {
		seedPod := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: seed-lower
  namespace: %s
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  containers:
    - name: seed
      image: %s
      imagePullPolicy: IfNotPresent
      command: ["sh", "-euxc", "mkdir -p /seed/opt/toolchain && echo toolchain-v1 > /seed/opt/toolchain/version.txt"]
      volumeMounts:
        - name: lower
          mountPath: /seed
  volumes:
    - name: lower
      persistentVolumeClaim:
        claimName: %s
`, ns, imageA, lowerPVC)
		mustKubectl(t, seedPod, "apply", "-f", "-")
		waitForPodSucceeded(t, ns, "seed-lower")
		deletePodWait(t, ns, "seed-lower")

		podVol1 := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: lower-vol-1
  namespace: %s
  annotations:
    %smount.app: /mnt/.overlay-rootdisk
    %slower-mounts.app: /mnt/.layers/toolchain
    %sshm-size-percent.app: "50"
    %svolatile.app: "true"
    %sreset-generation.app: "vol-1"
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  containers:
    - name: app
      image: %s
      imagePullPolicy: IfNotPresent
      resources:
        limits:
          memory: 128Mi
      command:
        - sh
        - -euxc
        - |
          ! mountpoint -q /mnt/.layers/toolchain
          test "$(cat /opt/toolchain/version.txt)" = "toolchain-v1"
          echo "mutated-in-upper" > /opt/toolchain/version.txt
          SHM_KB=$(df -k /dev/shm | awk 'NR==2 {print $2}')
          test "$SHM_KB" = "65536"
          grep -qE ' / .* - overlay .*volatile' /proc/self/mountinfo
          echo "LOWER_VOL1_OK"
      volumeMounts:
        - name: rootdisk
          mountPath: /mnt/.overlay-rootdisk
        - name: lower
          mountPath: /mnt/.layers/toolchain
          readOnly: true
  volumes:
    - name: rootdisk
      persistentVolumeClaim:
        claimName: %s
    - name: lower
      persistentVolumeClaim:
        claimName: %s
        readOnly: true
`, ns, prefix, prefix, prefix, prefix, prefix, imageA, volRootPVC, lowerPVC)
		mustKubectl(t, podVol1, "apply", "-f", "-")
		if logs := waitForPodSucceeded(t, ns, "lower-vol-1"); !strings.Contains(logs, "LOWER_VOL1_OK") {
			t.Fatalf("lower-vol-1 logs:\n%s", logs)
		}
		deletePodWait(t, ns, "lower-vol-1")

		verifyLower := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: verify-lower-ro
  namespace: %s
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  containers:
    - name: check
      image: %s
      imagePullPolicy: IfNotPresent
      command: ["sh", "-euxc", "test \"$(cat /check/opt/toolchain/version.txt)\" = toolchain-v1 && echo LOWER_INTACT"]
      volumeMounts:
        - name: lower
          mountPath: /check
          readOnly: true
  volumes:
    - name: lower
      persistentVolumeClaim:
        claimName: %s
        readOnly: true
`, ns, imageA, lowerPVC)
		mustKubectl(t, verifyLower, "apply", "-f", "-")
		if logs := waitForPodSucceeded(t, ns, "verify-lower-ro"); !strings.Contains(logs, "LOWER_INTACT") {
			t.Fatalf("lower PVC mutated:\n%s", logs)
		}
		deletePodWait(t, ns, "verify-lower-ro")

		podVolDirty := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: lower-vol-dirty
  namespace: %s
  annotations:
    %smount.app: /mnt/.overlay-rootdisk
    %svolatile.app: "true"
    %sreset-generation.app: "vol-1"
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  containers:
    - name: app
      image: %s
      imagePullPolicy: IfNotPresent
      command: ["sh", "-c", "echo SHOULD_NOT_RUN"]
      volumeMounts:
        - name: rootdisk
          mountPath: /mnt/.overlay-rootdisk
  volumes:
    - name: rootdisk
      persistentVolumeClaim:
        claimName: %s
`, ns, prefix, prefix, prefix, imageA, volRootPVC)
		mustKubectl(t, podVolDirty, "apply", "-f", "-")
		waitForPodRejectionMessage(t, ns, "lower-vol-dirty", "volatile")
		deletePodWait(t, ns, "lower-vol-dirty")

		podVol2 := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: lower-vol-2
  namespace: %s
  annotations:
    %smount.app: /mnt/.overlay-rootdisk
    %svolatile.app: "true"
    %sreset-generation.app: "vol-2"
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  containers:
    - name: app
      image: %s
      imagePullPolicy: IfNotPresent
      command: ["sh", "-euxc", "echo VOL2_RECOVERED"]
      volumeMounts:
        - name: rootdisk
          mountPath: /mnt/.overlay-rootdisk
  volumes:
    - name: rootdisk
      persistentVolumeClaim:
        claimName: %s
`, ns, prefix, prefix, prefix, imageA, volRootPVC)
		mustKubectl(t, podVol2, "apply", "-f", "-")
		if logs := waitForPodSucceeded(t, ns, "lower-vol-2"); !strings.Contains(logs, "VOL2_RECOVERED") {
			t.Fatalf("lower-vol-2 logs:\n%s", logs)
		}
		deletePodWait(t, ns, "lower-vol-2")
	})

	// 5. Invalid inputs & volume confinement rejection.
	t.Run("5_InvalidAnnotationsAndVolumeConfinement", func(t *testing.T) {
		rejectSpecs := []struct {
			name     string
			manifest string
			wantMsg  []string
		}{
			{
				name: "reject-emptydir",
				manifest: fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: reject-emptydir
  namespace: %s
  annotations:
    %smount.app: /mnt/.overlay-rootdisk
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  containers:
    - name: app
      image: %s
      imagePullPolicy: IfNotPresent
      command: ["sh", "-c", "echo nope"]
      volumeMounts:
        - name: ed
          mountPath: /mnt/.overlay-rootdisk
  volumes:
    - name: ed
      emptyDir: {}
`, ns, prefix, imageA),
				wantMsg: []string{"emptydir"},
			},
			{
				name: "reject-ro-rootdisk",
				manifest: fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: reject-ro-rootdisk
  namespace: %s
  annotations:
    %smount.app: /mnt/.overlay-rootdisk
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  containers:
    - name: app
      image: %s
      imagePullPolicy: IfNotPresent
      command: ["sh", "-c", "echo nope"]
      volumeMounts:
        - name: rootdisk
          mountPath: /mnt/.overlay-rootdisk
          readOnly: true
  volumes:
    - name: rootdisk
      persistentVolumeClaim:
        claimName: %s
`, ns, prefix, imageA, rootPVC),
				wantMsg: []string{"read-only"},
			},
			{
				name: "reject-shm-mutual-exclusion",
				manifest: fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: reject-shm-mutual-exclusion
  namespace: %s
  annotations:
    %smount.app: /mnt/.overlay-rootdisk
    %sshm-size.app: "64Mi"
    %sshm-size-percent.app: "50"
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  containers:
    - name: app
      image: %s
      imagePullPolicy: IfNotPresent
      command: ["sh", "-c", "echo nope"]
      volumeMounts:
        - name: rootdisk
          mountPath: /mnt/.overlay-rootdisk
  volumes:
    - name: rootdisk
      persistentVolumeClaim:
        claimName: %s
`, ns, prefix, prefix, prefix, imageA, rootPVC),
				wantMsg: []string{"mutually exclusive"},
			},
		}
		for _, tc := range rejectSpecs {
			t.Run(tc.name, func(t *testing.T) {
				mustKubectl(t, tc.manifest, "apply", "-f", "-")
				defer deletePodWait(t, ns, tc.name)
				waitForPodRejectionMessage(t, ns, tc.name, tc.wantMsg...)
			})
		}
	})
}
