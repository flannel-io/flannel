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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// backendSpec describes a flannel backend under test.
type backendSpec struct {
	name         string
	backend      string // flannel backend type (name without the -nftables suffix)
	cniDelegate  string // CNI plugin flannel delegates to; empty means the default bridge
	enableNFT    bool
	amd64Only    bool
	hasPerf      bool
	supportsIPv6 bool // included in the dual-stack matrix
}

var backendSpecs = []backendSpec{
	{name: "vxlan", backend: "vxlan", hasPerf: true, supportsIPv6: true},
	{name: "vxlan-nftables", backend: "vxlan", enableNFT: true, supportsIPv6: true},
	{name: "vxlan-ptp", backend: "vxlan", cniDelegate: "ptp"},
	{name: "wireguard", backend: "wireguard", hasPerf: true, supportsIPv6: true},
	{name: "host-gw", backend: "host-gw", hasPerf: true, supportsIPv6: true},
	{name: "ipip", backend: "ipip", hasPerf: true},
	{name: "udp", backend: "udp", amd64Only: true, hasPerf: true},
}

var _ = Describe("flannel backends", func() {
	if tailscaleEnabled() {
		// The tailscale spec runs in isolation; mixing it with other backends
		// would leave tailscale0 routes installed in the shared cluster.
		return
	}

	for i := range backendSpecs {
		spec := backendSpecs[i]

		Context(spec.name, Ordered, func() {
			BeforeAll(func() {
				if enableIPv6 {
					Skip("IPv4-only matrix is skipped when IP_FAMILY=dual (covered by the dual-stack matrix)")
				}
				if spec.amd64Only && arch != "amd64" {
					Skip("backend " + spec.backend + " is only tested on amd64")
				}
			})

			AfterEach(func(ctx SpecContext) {
				if CurrentSpecReport().Failed() {
					sharedCluster.dumpDebugInfo(ctx)
				}
			})

			It("provides pod-to-pod connectivity", func(ctx SpecContext) {
				prepareTest(ctx, sharedCluster, spec.backend, spec.cniDelegate, spec.enableNFT, false)
				pings(ctx, sharedCluster)
				sharedCluster.checkRules(ctx, spec.enableNFT)
				Expect(sharedCluster.deleteFlannel(ctx)).To(Succeed())
			})

			if spec.cniDelegate != "" {
				It("reaches a ClusterIP service backed by a pod on the same node", func(ctx SpecContext) {
					prepareTest(ctx, sharedCluster, spec.backend, spec.cniDelegate, spec.enableNFT, false)
					sameNodeService(ctx, sharedCluster)
					Expect(sharedCluster.deleteFlannel(ctx)).To(Succeed())
				})
			}

			if spec.hasPerf {
				It("passes iperf3 throughput test", func(ctx SpecContext) {
					prepareTest(ctx, sharedCluster, spec.backend, spec.cniDelegate, spec.enableNFT, false)
					perf(ctx, sharedCluster)
					Expect(sharedCluster.deleteFlannel(ctx)).To(Succeed())
				})
			}
		})
	}
})

var _ = Describe("flannel dual-stack backends", func() {
	if tailscaleEnabled() {
		return
	}

	for i := range backendSpecs {
		spec := backendSpecs[i]
		if !spec.supportsIPv6 {
			continue
		}

		Context(spec.name, Ordered, func() {
			BeforeAll(func() {
				if !enableIPv6 {
					Skip("dual-stack matrix is disabled; set IP_FAMILY=dual (requires Docker IPv6)")
				}
			})

			AfterEach(func(ctx SpecContext) {
				if CurrentSpecReport().Failed() {
					sharedCluster.dumpDebugInfo(ctx)
				}
			})

			It("provides dual-stack pod-to-pod connectivity", func(ctx SpecContext) {
				prepareTest(ctx, sharedCluster, spec.backend, spec.cniDelegate, spec.enableNFT, true)
				pings(ctx, sharedCluster)
				pingsV6(ctx, sharedCluster)
				sharedCluster.checkRules(ctx, spec.enableNFT)
				sharedCluster.checkRulesV6(ctx, spec.enableNFT)
				Expect(sharedCluster.deleteFlannel(ctx)).To(Succeed())
			})
		})
	}
})

// prepareTest installs flannel and waits for the cluster to be ready, mirroring
// the bash prepare_test function.
func prepareTest(ctx context.Context, kc *kindCluster, backend, cniDelegate string, enableNFT, enableIPv6 bool) {
	GinkgoHelper()

	By("cleaning up test pods from prior spec")
	Expect(kc.deleteTestPods(ctx)).To(Succeed())

	By("installing flannel with backend " + backend)
	Expect(kc.installFlannel(ctx, backend, cniDelegate, enableNFT, enableIPv6)).To(Succeed())

	By("waiting for the flannel DaemonSet to roll out")
	Expect(kc.waitForFlannelRollout(ctx, 5*time.Minute)).To(Succeed())

	By("waiting for /run/flannel/subnet.env on all nodes")
	Expect(kc.waitForSubnetEnv(ctx, 2*time.Minute)).To(Succeed())

	By("waiting for nodes to be ready")
	Expect(kc.waitForNodesReady(ctx, 5*time.Minute)).To(Succeed())

	By("waiting for coredns to be ready")
	Expect(kc.waitForCoreDNS(ctx, 5*time.Minute)).To(Succeed())

	if backend == "tailscale" {
		By("approving tailscale subnet routes")
		Expect(kc.approveTailscaleRoutes(ctx)).To(Succeed())
	}
}

// The tailscale suite is gated behind E2E_TAILSCALE=1 because it requires a
// Headscale control server and a tailscaled daemon on every node. It runs in
// isolation from the standard matrix (see the guards above) so that the
// tailscale0 routes it installs cannot interfere with other backends.
var _ = Describe("flannel tailscale backend", func() {
	if !tailscaleEnabled() {
		return
	}

	// Runs in whichever family the suite was started with: IPv4-only by
	// default, or dual-stack when IP_FAMILY=dual.
	Context("tailscale", Ordered, func() {
		AfterEach(func(ctx SpecContext) {
			if CurrentSpecReport().Failed() {
				sharedCluster.dumpDebugInfo(ctx)
			}
		})

		It("provides pod-to-pod connectivity over the tailnet", func(ctx SpecContext) {
			prepareTest(ctx, sharedCluster, "tailscale", "", false, enableIPv6)
			pings(ctx, sharedCluster)
			if enableIPv6 {
				By("verifying IPv6 pod-to-pod connectivity over the tailnet")
				pingsV6(ctx, sharedCluster)
			}
			By("verifying source IP preservation across the tailnet")
			Expect(sharedCluster.verifyTailscaleSourceIP(ctx)).To(Succeed())
			// Tailscale installs its own FORWARD chains, so assert flannel's
			// rules tolerantly rather than comparing the whole chain.
			sharedCluster.checkFlannelRulesAllowForeign(ctx)
			Expect(sharedCluster.deleteFlannel(ctx)).To(Succeed())
		})
	})
})

// sameNodeService checks that a pod can reach a ClusterIP service whose only
// endpoint runs on the same node. With the bridge delegate and kube-proxy in
// iptables mode this path depends on br_netfilter; other delegates (e.g. ptp)
// must work without it.
func sameNodeService(ctx context.Context, kc *kindCluster) {
	GinkgoHelper()

	const (
		name   = "svc-web"
		client = "svc-client"
		port   = int32(80)
	)
	cleanup := func(ctx context.Context) {
		Expect(kc.deletePod(ctx, "default", client)).To(Succeed())
		Expect(kc.deleteService(ctx, "default", name)).To(Succeed())
		Expect(kc.deleteDeployment(ctx, "default", name)).To(Succeed())
	}
	// Safety net if an assertion below fails; deletes are idempotent.
	DeferCleanup(cleanup)

	By("creating a single-replica backend on the control-plane node")
	Expect(kc.createDeployment(ctx, name, multitoolImage, 1, port, kindControlPlane)).To(Succeed())
	Expect(kc.waitForDeploymentReady(ctx, "default", name, 2*time.Minute)).To(Succeed())

	Expect(kc.createClusterIPService(ctx, name, map[string]string{"app": name}, port, port)).To(Succeed())
	clusterIP, err := kc.serviceClusterIP(ctx, "default", name)
	Expect(err).NotTo(HaveOccurred())
	Expect(clusterIP).NotTo(BeEmpty())

	By("creating the client pod on the same node")
	Expect(kc.createTestPod(ctx, client, kindControlPlane)).To(Succeed())
	Expect(kc.waitForPodReady(ctx, "default", client, time.Minute)).To(Succeed())

	By("curling the service ClusterIP " + clusterIP)
	Expect(kc.waitForHTTPOK(ctx, client, "http://"+clusterIP, time.Minute)).
		To(Succeed(), "same-node service was not reachable via ClusterIP %s", clusterIP)

	cleanup(ctx)
}

// pings creates two multitool pods on separate nodes and verifies bidirectional
// connectivity, mirroring the bash pings function.
func pings(ctx context.Context, kc *kindCluster) {
	GinkgoHelper()

	Expect(kc.createTestPod(ctx, "multitool1", kindWorker)).To(Succeed())
	Expect(kc.createTestPod(ctx, "multitool2", kindControlPlane)).To(Succeed())

	By("waiting for test pods to be ready")
	// The multitool image is not preloaded into the kind nodes, so the first
	// spec to run may spend a while pulling it. Allow extra time here so a slow
	// pull (e.g. under a constrained or proxied network) does not look like a
	// connectivity failure.
	Expect(kc.waitForPodReady(ctx, "default", "multitool1", 5*time.Minute)).To(Succeed())
	Expect(kc.waitForPodReady(ctx, "default", "multitool2", 5*time.Minute)).To(Succeed())

	ip1, err := kc.podIP(ctx, "multitool1")
	Expect(err).NotTo(HaveOccurred())
	ip2, err := kc.podIP(ctx, "multitool2")
	Expect(err).NotTo(HaveOccurred())
	By("multitool1=" + ip1 + " multitool2=" + ip2)

	Expect(kc.waitForPing(ctx, "multitool1", ip2, time.Minute)).To(Succeed())

	_, err = kc.execInPod(ctx, "default", "multitool1", "ping", "-c", "5", ip2)
	Expect(err).NotTo(HaveOccurred(), "multitool1 cannot ping multitool2")
	_, err = kc.execInPod(ctx, "default", "multitool2", "ping", "-c", "5", ip1)
	Expect(err).NotTo(HaveOccurred(), "multitool2 cannot ping multitool1")
}

// pingsV6 verifies bidirectional IPv6 connectivity between the two test pods
// created by pings. It assumes pings has already created multitool1/multitool2.
func pingsV6(ctx context.Context, kc *kindCluster) {
	GinkgoHelper()

	ip1, err := kc.podIPv6(ctx, "multitool1")
	Expect(err).NotTo(HaveOccurred())
	ip2, err := kc.podIPv6(ctx, "multitool2")
	Expect(err).NotTo(HaveOccurred())
	By("multitool1(v6)=" + ip1 + " multitool2(v6)=" + ip2)

	Expect(kc.waitForPing6(ctx, "multitool1", ip2, time.Minute)).To(Succeed())

	_, err = kc.execInPod(ctx, "default", "multitool1", "ping", "-6", "-c", "5", ip2)
	Expect(err).NotTo(HaveOccurred(), "multitool1 cannot ping6 multitool2")
	_, err = kc.execInPod(ctx, "default", "multitool2", "ping", "-6", "-c", "5", ip1)
	Expect(err).NotTo(HaveOccurred(), "multitool2 cannot ping6 multitool1")
}

// perf runs an iperf3 throughput test between two pods, mirroring the bash perf
// function.
func perf(ctx context.Context, kc *kindCluster) {
	GinkgoHelper()

	Expect(kc.createIperfServerPod(ctx, "iperf3-server", kindWorker)).To(Succeed())
	Expect(kc.createIperfClientPod(ctx, "iperf3-client", kindControlPlane)).To(Succeed())

	By("waiting for iperf3 pods to be ready")
	Expect(kc.waitForPodReady(ctx, "default", "iperf3-server", time.Minute)).To(Succeed())
	Expect(kc.waitForPodReady(ctx, "default", "iperf3-client", time.Minute)).To(Succeed())

	serverIP, err := kc.podIP(ctx, "iperf3-server")
	Expect(err).NotTo(HaveOccurred())

	// Give the server a moment to start listening.
	time.Sleep(5 * time.Second)

	By("running iperf3 client against " + serverIP)
	out, err := kc.execInPod(ctx, "default", "iperf3-client", "iperf3", "-c", serverIP, "-t", "10")
	Expect(err).NotTo(HaveOccurred(), "iperf3 client failed: %s", out)
}
