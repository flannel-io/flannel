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
	"fmt"
	"net"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The resilience suite exercises recovery paths on a single cheap backend
// (vxlan, iptables) against the shared kind cluster. It deliberately avoids full
// node reboots / `docker restart` of a kind node, which are too flaky and slow
// for CI; the pod restart and DaemonSet rolling restart below cover the
// realistic flanneld-recovery paths (pod re-wiring and lease persistence).
var _ = Describe("flannel resilience", Ordered, func() {
	if tailscaleEnabled() {
		return
	}

	BeforeAll(func(ctx SpecContext) {
		if enableIPv6 {
			Skip("resilience suite runs on the IPv4-only matrix")
		}
		// Install flannel with the vxlan backend (iptables) and wait for the
		// cluster to be fully ready, reusing the shared prepareTest helper.
		prepareTest(ctx, sharedCluster, "vxlan", "", false, false)
	})

	AfterEach(func(ctx SpecContext) {
		if CurrentSpecReport().Failed() {
			sharedCluster.dumpDebugInfo(ctx)
		}
	})

	AfterAll(func(ctx SpecContext) {
		// Leave the shared cluster clean for any later specs: remove the test
		// pods this suite created, then uninstall flannel.
		Expect(sharedCluster.deleteTestPods(ctx)).To(Succeed())
		Expect(sharedCluster.deleteFlannel(ctx)).To(Succeed())
	})

	It("recovers pod connectivity after a pod is deleted and recreated", func(ctx SpecContext) {
		By("creating two multitool pods on separate nodes")
		Expect(sharedCluster.createTestPod(ctx, "multitool1", kindWorker)).To(Succeed())
		Expect(sharedCluster.createTestPod(ctx, "multitool2", kindControlPlane)).To(Succeed())
		Expect(sharedCluster.waitForPodReady(ctx, "default", "multitool1", time.Minute)).To(Succeed())
		Expect(sharedCluster.waitForPodReady(ctx, "default", "multitool2", time.Minute)).To(Succeed())

		By("verifying initial cross-node connectivity")
		ip2, err := sharedCluster.podIP(ctx, "multitool2")
		Expect(err).NotTo(HaveOccurred())
		Expect(sharedCluster.waitForPing(ctx, "multitool1", ip2, time.Minute)).To(Succeed())

		By("deleting multitool1 and recreating it on the same node")
		Expect(sharedCluster.deletePod(ctx, "default", "multitool1")).To(Succeed())
		Expect(sharedCluster.createTestPod(ctx, "multitool1", kindWorker)).To(Succeed())
		Expect(sharedCluster.waitForPodReady(ctx, "default", "multitool1", time.Minute)).To(Succeed())

		// Connectivity to the recreated pod proves flannel re-wired a new
		// pod/veth and re-allocated an address within the node subnet. The IP
		// may or may not change (host-local IPAM can legally reuse a freed
		// address), so we assert on connectivity recovery rather than a new IP.
		By("verifying connectivity recovers for the recreated pod")
		newIP1, err := sharedCluster.podIP(ctx, "multitool1")
		Expect(err).NotTo(HaveOccurred())
		By("recreated multitool1=" + newIP1 + " multitool2=" + ip2)

		Expect(sharedCluster.waitForPing(ctx, "multitool1", ip2, time.Minute)).To(Succeed())
		_, err = sharedCluster.execInPod(ctx, "default", "multitool1", "ping", "-c", "5", ip2)
		Expect(err).NotTo(HaveOccurred(), "recreated multitool1 cannot ping multitool2")
		_, err = sharedCluster.execInPod(ctx, "default", "multitool2", "ping", "-c", "5", newIP1)
		Expect(err).NotTo(HaveOccurred(), "multitool2 cannot ping recreated multitool1")
	})

	It("preserves connectivity and subnet leases across a flannel DaemonSet restart", func(ctx SpecContext) {
		By("recreating both test pods on separate nodes")
		Expect(sharedCluster.deletePod(ctx, "default", "multitool1")).To(Succeed())
		Expect(sharedCluster.deletePod(ctx, "default", "multitool2")).To(Succeed())
		Expect(sharedCluster.createTestPod(ctx, "multitool1", kindWorker)).To(Succeed())
		Expect(sharedCluster.createTestPod(ctx, "multitool2", kindControlPlane)).To(Succeed())
		Expect(sharedCluster.waitForPodReady(ctx, "default", "multitool1", time.Minute)).To(Succeed())
		Expect(sharedCluster.waitForPodReady(ctx, "default", "multitool2", time.Minute)).To(Succeed())

		ip1, err := sharedCluster.podIP(ctx, "multitool1")
		Expect(err).NotTo(HaveOccurred())
		ip2, err := sharedCluster.podIP(ctx, "multitool2")
		Expect(err).NotTo(HaveOccurred())
		Expect(sharedCluster.waitForPing(ctx, "multitool1", ip2, time.Minute)).To(Succeed())

		// Capture each node's FLANNEL_SUBNET lease BEFORE the restart so we can
		// assert it is unchanged afterwards (leases must survive a flanneld
		// restart).
		By("capturing subnet.env leases before the restart")
		nodes := []string{kindControlPlane, kindWorker}
		subnetBefore := make(map[string]string, len(nodes))
		for _, node := range nodes {
			env, err := sharedCluster.subnetEnv(ctx, node)
			Expect(err).NotTo(HaveOccurred(), "reading subnet.env on %s", node)
			line := flannelSubnetLine(env)
			Expect(line).NotTo(BeEmpty(), "no FLANNEL_SUBNET on %s:\n%s", node, env)
			subnetBefore[node] = line
		}

		By("triggering a rolling restart of the flannel DaemonSet")
		Expect(sharedCluster.restartFlannelDaemonSet(ctx)).To(Succeed())
		Expect(sharedCluster.waitForFlannelRollout(ctx, 5*time.Minute)).To(Succeed())
		Expect(sharedCluster.waitForSubnetEnv(ctx, 2*time.Minute)).To(Succeed())

		// Leases (and thus the FLANNEL_SUBNET line) must be stable across the
		// restart, proving subnet lease persistence.
		By("verifying subnet.env leases are unchanged after the restart")
		for _, node := range nodes {
			env, err := sharedCluster.subnetEnv(ctx, node)
			Expect(err).NotTo(HaveOccurred(), "reading subnet.env on %s after restart", node)
			Expect(flannelSubnetLine(env)).To(Equal(subnetBefore[node]),
				"FLANNEL_SUBNET changed on %s across restart", node)
		}

		By("verifying pod-to-pod connectivity still works after the restart")
		Expect(sharedCluster.waitForPing(ctx, "multitool1", ip2, time.Minute)).To(Succeed())
		_, err = sharedCluster.execInPod(ctx, "default", "multitool1", "ping", "-c", "5", ip2)
		Expect(err).NotTo(HaveOccurred(), "multitool1 cannot ping multitool2 after restart")
		_, err = sharedCluster.execInPod(ctx, "default", "multitool2", "ping", "-c", "5", ip1)
		Expect(err).NotTo(HaveOccurred(), "multitool2 cannot ping multitool1 after restart")
	})
	// Lease removals that happen while flanneld is down are never delivered as
	// events (issue #2554). flanneld must therefore remove, at startup, the
	// routes it left behind for subnets that no node owns any more. A planted
	// route on flannel.1 stands in for the route of a node deleted during the
	// outage.
	It("removes stale routes on flannel.1 at startup", func(ctx SpecContext) {
		ownCIDR, err := sharedCluster.podCIDR(ctx, kindWorker)
		Expect(err).NotTo(HaveOccurred())
		peerCIDR, err := sharedCluster.podCIDR(ctx, kindControlPlane)
		Expect(err).NotTo(HaveOccurred())
		free, err := unusedSubnets(flannelNet, 2, ownCIDR, peerCIDR)
		Expect(err).NotTo(HaveOccurred())
		staleCIDR, onLinkCIDR := free[0], free[1]
		// TEST-NET-2: outside the flannel network, must not be touched.
		const outsideCIDR = "198.51.100.0/24"

		By("planting a stale route and two routes that must be kept on " + kindWorker)
		addNodeRoute(kindWorker, staleCIDR, "via", dummyGateway, "dev", "flannel.1", "onlink")
		addNodeRoute(kindWorker, outsideCIDR, "via", dummyGateway, "dev", "flannel.1", "onlink")
		addNodeRoute(kindWorker, onLinkCIDR, "dev", "flannel.1")

		restartFlannelAndWait(ctx)

		By("verifying the stale route was removed")
		Eventually(func() (string, error) {
			return nodeRoutes(kindWorker, staleCIDR)
		}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(2 * time.Second).Should(BeEmpty())

		By("verifying the unrelated routes and the peer route were kept")
		Expect(nodeRoutes(kindWorker, outsideCIDR)).To(ContainSubstring("flannel.1"))
		Expect(nodeRoutes(kindWorker, onLinkCIDR)).To(ContainSubstring("flannel.1"))
		Expect(nodeRoutes(kindWorker, peerCIDR)).To(ContainSubstring("flannel.1"))

		expectCrossNodePing(ctx)
	})

	// When a node gets the pod CIDR of a node deleted while flanneld was down,
	// the stale route of that deleted node competes with the cni0 route of the
	// local pod subnet. flanneld must remove it at startup.
	It("removes a stale route to the node's own pod subnet at startup", func(ctx SpecContext) {
		ownCIDR, err := sharedCluster.podCIDR(ctx, kindWorker)
		Expect(err).NotTo(HaveOccurred())

		By("verifying cni0 serves the local pod subnet on " + kindWorker)
		Expect(nodeRoutes(kindWorker, ownCIDR)).To(ContainSubstring("cni0"))

		// A higher metric than the cni0 route keeps local pods reachable
		// until flanneld removes the stale route.
		By("planting a stale route to the local pod subnet via flannel.1")
		addNodeRoute(kindWorker, ownCIDR, "via", dummyGateway, "dev", "flannel.1", "onlink", "metric", "10")

		restartFlannelAndWait(ctx)

		By("verifying only the cni0 route to the local pod subnet remains")
		Eventually(func() (string, error) {
			return nodeRoutes(kindWorker, ownCIDR)
		}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(2 * time.Second).ShouldNot(ContainSubstring("flannel.1"))
		Expect(nodeRoutes(kindWorker, ownCIDR)).To(ContainSubstring("cni0"))

		expectCrossNodePing(ctx)
	})
})

// restartFlannelAndWait rolls the flannel DaemonSet and waits for it to be ready.
func restartFlannelAndWait(ctx context.Context) {
	GinkgoHelper()
	By("triggering a rolling restart of the flannel DaemonSet")
	Expect(sharedCluster.restartFlannelDaemonSet(ctx)).To(Succeed())
	Expect(sharedCluster.waitForFlannelRollout(ctx, 5*time.Minute)).To(Succeed())
	Expect(sharedCluster.waitForSubnetEnv(ctx, 2*time.Minute)).To(Succeed())
}

// expectCrossNodePing checks connectivity between multitool1 and multitool2.
func expectCrossNodePing(ctx context.Context) {
	GinkgoHelper()
	By("verifying pod-to-pod connectivity in both directions")
	ip1, err := sharedCluster.podIP(ctx, "multitool1")
	Expect(err).NotTo(HaveOccurred())
	ip2, err := sharedCluster.podIP(ctx, "multitool2")
	Expect(err).NotTo(HaveOccurred())
	Expect(sharedCluster.waitForPing(ctx, "multitool1", ip2, time.Minute)).To(Succeed())
	Expect(sharedCluster.waitForPing(ctx, "multitool2", ip1, time.Minute)).To(Succeed())
}

// addNodeRoute adds an IPv4 route on a kind node and removes it when the spec
// ends, in case flanneld kept it.
func addNodeRoute(node, cidr string, args ...string) {
	GinkgoHelper()
	route := append([]string{cidr}, args...)
	out, err := sharedCluster.execOnNode(node, append([]string{"ip", "-4", "route", "add"}, route...)...)
	Expect(err).NotTo(HaveOccurred(), "adding route %v on %s: %s", route, node, out)
	DeferCleanup(func() {
		_, _ = sharedCluster.execOnNode(node, append([]string{"ip", "-4", "route", "del"}, route...)...)
	})
}

// nodeRoutes returns the IPv4 routes of a kind node whose destination is exactly cidr.
func nodeRoutes(node, cidr string) (string, error) {
	out, err := sharedCluster.execOnNode(node, "ip", "-4", "route", "show", "exact", cidr)
	return strings.TrimSpace(out), err
}

// dummyGateway is the gateway of the planted routes. It must not be a local
// address (e.g. the flannel.1 or cni0 address), which onlink routes reject.
const dummyGateway = "203.0.113.1"

// unusedSubnets returns count /24 subnets of the IPv4 network that are not in used,
// starting from the end of the network to stay clear of allocated node subnets.
func unusedSubnets(network string, count int, used ...string) ([]string, error) {
	_, n, err := net.ParseCIDR(network)
	if err != nil {
		return nil, err
	}
	ones, bits := n.Mask.Size()
	if bits != 32 || ones > 24 {
		return nil, fmt.Errorf("network %s must be an IPv4 network of /24 or larger", network)
	}
	inUse := map[string]bool{}
	for _, u := range used {
		inUse[u] = true
	}
	base := n.IP.To4()
	start := uint32(base[0])<<24 | uint32(base[1])<<16 | uint32(base[2])<<8 | uint32(base[3])
	var subnets []string
	for i := (uint32(1) << (24 - ones)) - 1; len(subnets) < count; i-- {
		ip := start + i<<8
		cidr := fmt.Sprintf("%d.%d.%d.0/24", byte(ip>>24), byte(ip>>16), byte(ip>>8))
		if !inUse[cidr] {
			subnets = append(subnets, cidr)
		}
		if i == 0 {
			break
		}
	}
	if len(subnets) < count {
		return nil, fmt.Errorf("not enough free /24 subnets in %s", network)
	}
	return subnets, nil
}
