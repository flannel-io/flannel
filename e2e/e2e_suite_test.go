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
// Package e2e contains the kind-based end-to-end test suite for flannel.
//
// It replaces the former bash_unit suite (run-e2e-tests.sh) with a native
// Ginkgo v2 + Gomega suite that drives Kubernetes through client-go and manages
// the kind cluster through the sigs.k8s.io/kind library.
//
// Run with:
//
//	go test -tags e2e ./e2e/... -v
//
// The following environment variables tune the run (defaults in parentheses):
//
//	ARCH             target architecture, gates udp/amd64-only tests (amd64)
//	TAG              image tag used to build FLANNEL_IMAGE               (git describe)
//	FLANNEL_IMAGE    full flannel image ref (quay.io/coreos/flannel:$TAG-$ARCH)
//	FLANNEL_NET      IPv4 pod network                                    (10.42.0.0/16)
//	FLANNEL_IPV6_NET IPv6 pod network (dual-stack runs)                  (fd00:10:244::/56)
//	IP_FAMILY        set to "dual" to run the dual-stack backend matrix  (ipv4)
//	IPERF3_IMAGE     iperf3 image reference                              (iperf3:latest)
//	MULTITOOL_IMAGE  connectivity test image           (wbitt/network-multitool:alpine-extra)
//
// The tailscale backend is tested with a Headscale control server and is gated
// behind E2E_TAILSCALE=1, which runs only the tailscale specs (the standard
// backend matrix is skipped to avoid tailscale0 route conflicts):
//
//	E2E_TAILSCALE    set to "1"/"true" to run the Headscale-backed tailscale spec
//	HEADSCALE_IMAGE  Headscale server image                (headscale/headscale:v0.29.8)
//	TAILSCALE_IMAGE  tailscale/tailscale image, must be >= v1.80 (tailscale/tailscale:v1.80.3)
//	HEADSCALE_URL    override control URL reachable from kind nodes (derived from the container IP)
//
// The dual-stack matrix (IP_FAMILY=dual) requires the Docker daemon on the host
// to have IPv6 enabled (ipv6 + fixed-cidr-v6 + ip6tables in daemon.json). All
// flannel IPv6 traffic stays inside the kind Docker network, so the host does
// not need routable/internet IPv6 connectivity; GitHub-hosted runners work once
// the daemon is configured. When IP_FAMILY=dual the IPv4-only matrix is skipped
// (its IPv4 assertions are covered by the dual-stack specs).
package e2e

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// sharedCluster is created once for the entire suite and shared across all
// backend tests, matching the bash suite's single setup()/teardown() lifecycle.
var sharedCluster *kindCluster

const (
	kindClusterName  = "e2e"
	kindControlPlane = kindClusterName + "-control-plane"
	kindWorker       = kindClusterName + "-worker"

	flannelNamespace = "kube-flannel"
)

// suite-wide configuration derived from the environment.
var (
	arch           string
	flannelImage   string
	iperf3Image    string
	multitoolImage string
	flannelNet     string
	flannelIPv6Net string
	enableIPv6     bool

	headscaleImage string
	tailscaleImage string
	headscaleURL   string
)

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// isTruthy reports whether an environment variable is set to an affirmative
// value.
func isTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// tailscaleEnabled reports whether the Headscale-backed tailscale suite should
// run. It is a function (not a package variable) so it can be called while
// Ginkgo builds the spec tree during package initialization.
func tailscaleEnabled() bool {
	return isTruthy(os.Getenv("E2E_TAILSCALE"))
}

func TestE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "flannel kind e2e suite")
}

var _ = BeforeSuite(func() {
	arch = env("ARCH", "amd64")
	flannelNet = env("FLANNEL_NET", "10.42.0.0/16")
	flannelIPv6Net = env("FLANNEL_IPV6_NET", "fd00:10:244::/56")
	enableIPv6 = strings.EqualFold(os.Getenv("IP_FAMILY"), "dual")
	iperf3Image = env("IPERF3_IMAGE", "iperf3:latest")
	multitoolImage = env("MULTITOOL_IMAGE", "wbitt/network-multitool:alpine-extra")
	headscaleImage = env("HEADSCALE_IMAGE", "headscale/headscale:v0.29.8")
	tailscaleImage = env("TAILSCALE_IMAGE", "tailscale/tailscale:v1.80.3")
	headscaleURL = env("HEADSCALE_URL", "")

	flannelImage = os.Getenv("FLANNEL_IMAGE")
	if flannelImage == "" {
		tag := os.Getenv("TAG")
		Expect(tag).NotTo(BeEmpty(),
			"either FLANNEL_IMAGE or TAG must be set so the flannel image can be resolved")
		flannelImage = fmt.Sprintf("quay.io/coreos/flannel:%s-%s", tag, arch)
	}

	By(fmt.Sprintf("using flannel image %s (arch %s, dual-stack %t)", flannelImage, arch, enableIPv6))

	// CNI plugins must be present on the host so the kind nodes can wire pods.
	Expect(installCNIPlugins(arch)).To(Succeed(), "installing CNI plugins")

	var err error
	sharedCluster, err = createCluster()
	Expect(err).NotTo(HaveOccurred(), "creating kind cluster")

	if tailscaleEnabled() {
		ctx := context.Background()
		By("pulling headscale image")
		Expect(pullImage(ctx, headscaleImage)).To(Succeed(), "pulling headscale image")
		// Do not preload the tailscale image: it is multi-arch and kind's
		// `ctr images import --all-platforms` rejects a docker-save archive that
		// lacks the other platforms' blobs. The tailscale DaemonSet lets each
		// node pull it instead; the readiness wait below covers startup.

		By("starting Headscale")
		authKey, controlURL, err := startHeadscale(ctx, headscaleImage, headscaleURL)
		Expect(err).NotTo(HaveOccurred(), "starting headscale")

		By("installing the tailscale DaemonSet")
		Expect(sharedCluster.installTailscaleDaemonSet(ctx, tailscaleDaemonSet(authKey, tailscaleImage, controlURL))).
			To(Succeed(), "installing tailscale DaemonSet")
	}
})

var _ = AfterSuite(func() {
	// Headscale shares the kind Docker network, so it must be removed before
	// the cluster (and its network) is deleted.
	if tailscaleEnabled() {
		stopHeadscale()
	}
	if sharedCluster != nil {
		Expect(sharedCluster.delete()).To(Succeed())
	}
})
