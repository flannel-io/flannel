//go:build e2e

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

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
)

// The tailscale e2e wiring runs Headscale as a container attached to the kind
// Docker network and a dedicated tailscale DaemonSet on the nodes. Flannel then
// consumes the node-local tailscaled socket and CLI via hostPath mounts.
const (
	headscaleContainer = "flannel-e2e-headscale"
	tailscaleDSName    = "flannel-e2e-tailscale"
	tailscaleNamespace = "kube-system"
	// kindNetwork is the Docker network kind attaches all node containers to.
	kindNetwork = "kind"
)

// headscaleConfigDir is kept so the config bind-mount can be removed on teardown.
var headscaleConfigDir string

// dockerRun executes the docker CLI and returns combined output.
func dockerRun(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("docker %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func dockerExec(ctx context.Context, container string, args ...string) (string, error) {
	return dockerRun(ctx, append([]string{"exec", container}, args...)...)
}

// pullImage ensures an image is present in the host Docker daemon.
func pullImage(ctx context.Context, image string) error {
	_, err := dockerRun(ctx, "pull", "-q", image)
	return err
}

// writeHeadscaleConfig renders the Headscale config and a placeholder local DERP
// map into dir.
func writeHeadscaleConfig(dir, controlURL string) error {
	cfg := fmt.Sprintf(`server_url: %s
listen_addr: 0.0.0.0:8080
metrics_listen_addr: ""
grpc_listen_addr: 127.0.0.1:50443
grpc_allow_insecure: false
noise:
  private_key_path: /var/lib/headscale/noise_private.key
prefixes:
  v4: 100.64.0.0/10
  v6: fd7a:115c:a1e0::/48
  allocation: sequential
derp:
  server:
    enabled: false
  urls: []
  paths:
    - /etc/headscale/derp.yaml
  auto_update_enabled: false
disable_check_updates: true
database:
  type: sqlite
  sqlite:
    path: /var/lib/headscale/db.sqlite
policy:
  mode: file
  path: ""
dns:
  magic_dns: false
  override_local_dns: false
log:
  level: info
  format: text
unix_socket: /tmp/headscale.sock
unix_socket_permission: "0770"
taildrop:
  enabled: false
auto_update:
  enabled: false
`, controlURL)
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfg), 0o644); err != nil {
		return fmt.Errorf("writing headscale config: %w", err)
	}

	// Headscale refuses to start with an empty DERP map. Kind nodes reach each
	// other directly over the Docker bridge, so a placeholder local DERP entry is
	// enough to satisfy that requirement without any external dependency.
	derp := `regions:
  999:
    regionID: 999
    regionCode: e2e
    regionName: e2e
    nodes:
      - name: e2e-1
        regionID: 999
        hostName: 127.0.0.1
        derpPort: 1
        stunPort: 0
        ipv4: 127.0.0.1
`
	if err := os.WriteFile(filepath.Join(dir, "derp.yaml"), []byte(derp), 0o644); err != nil {
		return fmt.Errorf("writing headscale DERP map: %w", err)
	}
	return nil
}

// headscaleIP returns the Headscale container's IPv4 address on the kind network.
func headscaleIP(ctx context.Context) (string, error) {
	out, err := dockerRun(ctx, "inspect", "-f",
		"{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}", headscaleContainer)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(out)
	if len(fields) == 0 || fields[0] == "" {
		return "", fmt.Errorf("headscale container has no IP on the %q network (docker inspect output: %q)", kindNetwork, out)
	}
	return fields[0], nil
}

// startHeadscale starts Headscale on the kind network, creates a user and
// returns a reusable preauth key plus the control URL nodes should use. The URL
// is derived from the container IP (not DNS) so hostNetwork DaemonSet pods do
// not depend on the node's resolver configuration. overrideURL, when non-empty,
// takes precedence.
func startHeadscale(ctx context.Context, image, overrideURL string) (string, string, error) {
	// Remove any stale container from a previous aborted run.
	_ = exec.Command("docker", "rm", "-f", headscaleContainer).Run()

	dir, err := os.MkdirTemp("", "flannel-e2e-headscale-")
	if err != nil {
		return "", "", err
	}
	headscaleConfigDir = dir

	if err := writeHeadscaleConfig(dir, "http://headscale:8080"); err != nil {
		return "", "", err
	}

	if _, err := dockerRun(ctx, "run", "-d",
		"--name", headscaleContainer,
		"--network", kindNetwork,
		"-v", dir+":/etc/headscale",
		image, "serve"); err != nil {
		return "", "", fmt.Errorf("starting headscale: %w", err)
	}

	controlURL := overrideURL
	if controlURL == "" {
		ip, err := headscaleIP(ctx)
		if err != nil {
			return "", "", err
		}
		controlURL = "http://" + ip + ":8080"
	}

	// Rewrite the config with the reachable control URL and restart Headscale so
	// server_url and the client's --login-server agree.
	if err := writeHeadscaleConfig(dir, controlURL); err != nil {
		return "", "", err
	}
	if _, err := dockerRun(ctx, "restart", headscaleContainer); err != nil {
		return "", "", fmt.Errorf("restarting headscale: %w", err)
	}

	if err := wait.PollUntilContextTimeout(ctx, 2*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		_, err := dockerExec(ctx, headscaleContainer, "headscale", "health")
		return err == nil, nil
	}); err != nil {
		return "", "", fmt.Errorf("headscale did not become healthy: %w", err)
	}

	if _, err := dockerExec(ctx, headscaleContainer, "headscale", "users", "create", "e2e"); err != nil {
		return "", "", fmt.Errorf("creating headscale user: %w", err)
	}

	userID, err := headscaleUserID(ctx, "e2e")
	if err != nil {
		return "", "", err
	}

	out, err := dockerExec(ctx, headscaleContainer, "headscale", "preauthkeys", "create",
		"--reusable", "--expiration", "1h", "--user", strconv.FormatUint(userID, 10))
	if err != nil {
		return "", "", fmt.Errorf("creating headscale preauth key: %w", err)
	}
	key := lastNonEmptyLine(out)
	if key == "" {
		return "", "", fmt.Errorf("empty headscale preauth key output: %q", out)
	}
	return key, controlURL, nil
}

// headscaleUserID looks up a user ID by name from the Headscale CLI JSON output.
func headscaleUserID(ctx context.Context, name string) (uint64, error) {
	out, err := dockerExec(ctx, headscaleContainer, "headscale", "users", "list", "-o", "json")
	if err != nil {
		return 0, fmt.Errorf("listing headscale users: %w", err)
	}
	var users []struct {
		ID   uint64 `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(out), &users); err != nil {
		return 0, fmt.Errorf("parsing headscale users: %w: %s", err, out)
	}
	for _, u := range users {
		if u.Name == name {
			return u.ID, nil
		}
	}
	return 0, fmt.Errorf("headscale user %q not found in %s", name, out)
}

func lastNonEmptyLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return ""
}

// stopHeadscale removes the Headscale container and its config directory. It
// must run before the kind cluster is deleted because the container shares the
// "kind" Docker network.
func stopHeadscale() {
	_ = exec.Command("docker", "rm", "-f", headscaleContainer).Run()
	if headscaleConfigDir != "" {
		_ = os.RemoveAll(headscaleConfigDir)
		headscaleConfigDir = ""
	}
}

// prepareTailscaleNode makes sure the node has a TUN device and the
// directories the tailscale DaemonSet and flannel bind-mount.
func (kc *kindCluster) prepareTailscaleNode(node string) error {
	_, err := kc.execOnNode(node, "sh", "-c",
		"mkdir -p /dev/net /opt/tailscale /var/run/tailscale /var/lib/tailscale; "+
			"if [ ! -c /dev/net/tun ]; then mknod /dev/net/tun c 10 200; fi; chmod 666 /dev/net/tun; "+
			"test -c /dev/net/tun")
	if err != nil {
		return fmt.Errorf("preparing tailscale node %s: %w", node, err)
	}
	return nil
}

// tailscaleDaemonSet builds the node-local tailscaled DaemonSet. containerboot
// joins the node to Headscale and keeps tailscaled running in the host network
// namespace so tailscale0 is visible to flannel pods.
func tailscaleDaemonSet(authKey, image, loginServer string) *appsv1.DaemonSet {
	privileged := true
	dirOrCreate := func(path string) *corev1.HostPathVolumeSource {
		t := corev1.HostPathDirectoryOrCreate
		return &corev1.HostPathVolumeSource{Path: path, Type: &t}
	}
	labels := map[string]string{"app": tailscaleDSName}

	return &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: tailscaleDSName, Namespace: tailscaleNamespace, Labels: labels},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					HostNetwork: true,
					DNSPolicy:   corev1.DNSDefault,
					Tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
					InitContainers: []corev1.Container{{
						Name:            "copy-tailscale",
						Image:           image,
						Command:         []string{"/bin/sh", "-c", "cp /usr/local/bin/tailscale /opt/tailscale/tailscale && chmod 0755 /opt/tailscale/tailscale"},
						SecurityContext: &corev1.SecurityContext{Privileged: &privileged},
						VolumeMounts: []corev1.VolumeMount{
							{Name: "bin", MountPath: "/opt/tailscale"},
						},
					}},
					Containers: []corev1.Container{{
						Name:  "tailscaled",
						Image: image,
						// The image sets CMD=/usr/local/bin/containerboot with no
						// ENTRYPOINT; leave command/args unset so it runs as-is.
						SecurityContext: &corev1.SecurityContext{Privileged: &privileged},
						Env: []corev1.EnvVar{
							{Name: "TS_AUTHKEY", Value: authKey},
							{Name: "TS_AUTH_ONCE", Value: "true"},
							{Name: "TS_STATE_DIR", Value: "/var/lib/tailscale"},
							{Name: "TS_SOCKET", Value: "/var/run/tailscale/tailscaled.sock"},
							{Name: "TS_USERSPACE", Value: "false"},
							{Name: "TS_ACCEPT_DNS", Value: "false"},
							// Explicitly disable Kubernetes Secret state storage; we use
							// TS_STATE_DIR on the node instead.
							{Name: "TS_KUBE_SECRET", Value: ""},
							{Name: "TS_EXTRA_ARGS", Value: fmt.Sprintf("--login-server=%s --accept-routes --reset", loginServer)},
							{Name: "TS_HOSTNAME", ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"},
							}},
						},
						VolumeMounts: []corev1.VolumeMount{
							{Name: "tun", MountPath: "/dev/net/tun"},
							{Name: "run", MountPath: "/var/run/tailscale"},
							{Name: "state", MountPath: "/var/lib/tailscale"},
						},
					}},
					Volumes: []corev1.Volume{
						{Name: "tun", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{
							Path: "/dev/net/tun",
							Type: func() *corev1.HostPathType { t := corev1.HostPathCharDev; return &t }(),
						}}},
						{Name: "run", VolumeSource: corev1.VolumeSource{HostPath: dirOrCreate("/var/run/tailscale")}},
						{Name: "state", VolumeSource: corev1.VolumeSource{HostPath: dirOrCreate("/var/lib/tailscale")}},
						{Name: "bin", VolumeSource: corev1.VolumeSource{HostPath: dirOrCreate("/opt/tailscale")}},
					},
				},
			},
		},
	}
}

// installTailscaleDaemonSet creates (or replaces) the tailscale DaemonSet and
// waits for every node's tailscaled to be up and connected.
func (kc *kindCluster) installTailscaleDaemonSet(ctx context.Context, ds *appsv1.DaemonSet) error {
	for _, node := range []string{kindControlPlane, kindWorker} {
		if err := kc.prepareTailscaleNode(node); err != nil {
			return err
		}
	}

	if _, err := kc.client.AppsV1().DaemonSets(ds.Namespace).Create(ctx, ds, metav1.CreateOptions{}); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("creating tailscale DaemonSet: %w", err)
		}
		_ = kc.client.AppsV1().DaemonSets(ds.Namespace).Delete(ctx, ds.Name, metav1.DeleteOptions{})
		_ = wait.PollUntilContextTimeout(ctx, 2*time.Second, time.Minute, true, func(ctx context.Context) (bool, error) {
			_, getErr := kc.client.AppsV1().DaemonSets(ds.Namespace).Get(ctx, ds.Name, metav1.GetOptions{})
			return apierrors.IsNotFound(getErr), nil
		})
		if _, err := kc.client.AppsV1().DaemonSets(ds.Namespace).Create(ctx, ds, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("recreating tailscale DaemonSet: %w", err)
		}
	}

	if err := wait.PollUntilContextTimeout(ctx, 3*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		got, err := kc.client.AppsV1().DaemonSets(ds.Namespace).Get(ctx, ds.Name, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		return daemonSetRolledOut(got), nil
	}); err != nil {
		kc.logTailscaleDebug(ctx)
		return fmt.Errorf("waiting for tailscale DaemonSet rollout: %w", err)
	}

	if err := kc.waitTailscaleReady(ctx, 5*time.Minute); err != nil {
		kc.logTailscaleDebug(ctx)
		return fmt.Errorf("waiting for tailscale nodes to connect: %w", err)
	}
	return nil
}

// logTailscaleDebug prints the tailscale DaemonSet and pod state to the Ginkgo
// writer so BeforeSuite failures are diagnosable.
func (kc *kindCluster) logTailscaleDebug(ctx context.Context) {
	if ds, err := kc.client.AppsV1().DaemonSets(tailscaleNamespace).Get(ctx, tailscaleDSName, metav1.GetOptions{}); err == nil {
		logf("tailscale DaemonSet: desired=%d current=%d ready=%d available=%d updated=%d\n",
			ds.Status.DesiredNumberScheduled, ds.Status.CurrentNumberScheduled, ds.Status.NumberReady,
			ds.Status.NumberAvailable, ds.Status.UpdatedNumberScheduled)
	}
	pods, err := kc.client.CoreV1().Pods(tailscaleNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + tailscaleDSName})
	if err != nil {
		logf("listing tailscale pods: %v\n", err)
		return
	}
	for _, p := range pods.Items {
		logf("tailscale pod %s phase=%s node=%s reason=%s message=%s\n",
			p.Name, p.Status.Phase, p.Spec.NodeName, p.Status.Reason, p.Status.Message)
		for _, cs := range p.Status.InitContainerStatuses {
			logf("  init %s ready=%v restarts=%d state=%+v last=%+v\n", cs.Name, cs.Ready, cs.RestartCount, cs.State, cs.LastTerminationState)
			if logs, lerr := kc.client.CoreV1().Pods(tailscaleNamespace).GetLogs(p.Name, &corev1.PodLogOptions{Container: cs.Name}).DoRaw(ctx); lerr == nil {
				logf("  init %s logs:\n%s\n", cs.Name, logs)
			}
		}
		for _, cs := range p.Status.ContainerStatuses {
			logf("  container %s ready=%v restarts=%d state=%+v last=%+v\n", cs.Name, cs.Ready, cs.RestartCount, cs.State, cs.LastTerminationState)
			if logs, lerr := kc.client.CoreV1().Pods(tailscaleNamespace).GetLogs(p.Name, &corev1.PodLogOptions{Container: cs.Name}).DoRaw(ctx); lerr == nil {
				logf("  container %s logs:\n%s\n", cs.Name, logs)
			}
		}
	}
}

// waitTailscaleReady polls each node's tailscaled until it is running, online
// and has an IPv4 tailnet address.
func (kc *kindCluster) waitTailscaleReady(ctx context.Context, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(ctx, 3*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		for _, node := range []string{kindControlPlane, kindWorker} {
			out, err := kc.execOnNode(node, "/opt/tailscale/tailscale",
				"--socket=/var/run/tailscale/tailscaled.sock", "status", "--json")
			if err != nil {
				return false, nil
			}
			var st struct {
				BackendState string `json:"BackendState"`
				Self         *struct {
					Online       bool     `json:"Online"`
					TailscaleIPs []string `json:"TailscaleIPs"`
				} `json:"Self"`
			}
			if err := json.Unmarshal([]byte(out), &st); err != nil {
				return false, nil
			}
			if st.BackendState != "Running" || st.Self == nil || !st.Self.Online {
				return false, nil
			}
			hasV4 := false
			for _, ip := range st.Self.TailscaleIPs {
				if strings.HasPrefix(ip, "100.") {
					hasV4 = true
				}
			}
			if !hasV4 {
				return false, nil
			}
		}
		return true, nil
	})
}

// approveTailscaleRoutes approves the subnet routes that flannel advertises on
// each node. Routes are advertised asynchronously, so this polls until both
// nodes have advertised a route and all available routes are approved.
func (kc *kindCluster) approveTailscaleRoutes(ctx context.Context) error {
	var lastOut string
	err := wait.PollUntilContextTimeout(ctx, 3*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		out, err := dockerExec(ctx, headscaleContainer, "headscale", "nodes", "list-routes", "-o", "json")
		if err != nil {
			lastOut = out
			return false, nil
		}
		lastOut = out

		// Headscale renders this as JSON from protobuf structs, whose json tags
		// are snake_case; accept both snake_case and lowerCamelCase.
		var nodes []map[string]json.RawMessage
		if err := json.Unmarshal([]byte(out), &nodes); err != nil {
			return false, nil
		}

		nodesWithRoutes := 0
		pending := 0
		for _, n := range nodes {
			available := jsonStrings(n, "available_routes", "availableRoutes")
			if len(available) == 0 {
				continue
			}
			approved := jsonStrings(n, "approved_routes", "approvedRoutes")
			nodesWithRoutes++

			var toApprove []string
			for _, r := range available {
				if !containsString(approved, r) {
					toApprove = append(toApprove, r)
				}
			}
			if len(toApprove) == 0 {
				continue
			}
			pending += len(toApprove)
			if _, err := dockerExec(ctx, headscaleContainer, "headscale", "nodes", "approve-routes",
				"--identifier", strconv.FormatUint(jsonUint(n, "id"), 10),
				"--routes", strings.Join(toApprove, ",")); err != nil {
				return false, nil
			}
		}
		// Both kind nodes must be advertising their pod CIDR.
		return nodesWithRoutes >= 2 && pending == 0, nil
	})
	if err != nil {
		return fmt.Errorf("timed out approving tailscale subnet routes (last `headscale nodes list-routes` output: %s): %w", lastOut, err)
	}
	return nil
}

func jsonStrings(m map[string]json.RawMessage, keys ...string) []string {
	for _, k := range keys {
		if raw, ok := m[k]; ok {
			var v []string
			if json.Unmarshal(raw, &v) == nil {
				return v
			}
		}
	}
	return nil
}

func jsonUint(m map[string]json.RawMessage, key string) uint64 {
	raw, ok := m[key]
	if !ok {
		return 0
	}
	var n uint64
	_ = json.Unmarshal(raw, &n)
	return n
}

// verifyTailscaleSourceIP checks that cross-node pod traffic keeps the
// originating pod IP. Tailscale's default subnet-route SNAT would rewrite the
// source to the destination node's address (breaking source-IP policies), so
// the backend passes --snat-subnet-routes=false.
func (kc *kindCluster) verifyTailscaleSourceIP(ctx context.Context) error {
	clientIP, err := kc.podIP(ctx, "multitool1")
	if err != nil {
		return err
	}
	serverIP, err := kc.podIP(ctx, "multitool2")
	if err != nil {
		return err
	}

	const port = 19000

	serverCtx, cancelServer := context.WithCancel(ctx)
	defer cancelServer()
	go func() {
		_, _ = kc.execInPod(serverCtx, "default", "multitool2",
			"socat", fmt.Sprintf("TCP-LISTEN:%d,reuseaddr,fork", port), "EXEC:/bin/cat")
	}()

	if err := wait.PollUntilContextTimeout(ctx, time.Second, 15*time.Second, true, func(ctx context.Context) (bool, error) {
		_, err := kc.execInPod(ctx, "default", "multitool2", "sh", "-c",
			fmt.Sprintf("ss -ltn | grep -q ':%d '", port))
		return err == nil, nil
	}); err != nil {
		return fmt.Errorf("waiting for test listener on port %d: %w", port, err)
	}

	clientCtx, cancelClient := context.WithCancel(ctx)
	defer cancelClient()
	go func() {
		_, _ = kc.execInPod(clientCtx, "default", "multitool1", "bash", "-c",
			fmt.Sprintf("exec 3<>/dev/tcp/%s/%d; sleep 20", serverIP, port))
	}()

	var observed string
	err = wait.PollUntilContextTimeout(ctx, time.Second, 20*time.Second, true, func(ctx context.Context) (bool, error) {
		out, err := kc.execInPod(ctx, "default", "multitool2", "sh", "-c",
			fmt.Sprintf(`ss -tn | awk '$1=="ESTAB" && $4 ~ /:%d$/ {split($5,a,":"); print a[1]}'`, port))
		if err != nil {
			return false, nil
		}
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			if line = strings.TrimSpace(line); line != "" {
				observed = line
				return line == clientIP, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("cross-node connection did not preserve the source pod IP (observed %q, want %q): %w", observed, clientIP, err)
	}
	return nil
}

func containsString(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}
