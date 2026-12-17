package __performance_ppc

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gexec"
	performancev2 "github.com/openshift/cluster-node-tuning-operator/pkg/apis/performanceprofile/v2"
	"github.com/openshift/cluster-node-tuning-operator/pkg/performanceprofile/profilecreator"
	ppchypershift "github.com/openshift/cluster-node-tuning-operator/pkg/performanceprofile/profilecreator/cmd/hypershift"
	testutils "github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/client"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/hypershift"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/label"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/nodepools"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/cpuset"
	"sigs.k8s.io/yaml"
)

type PPCTest struct {
	PodmanMakeOptions func(args []string) []string
	PodmanBinary      string
}

type PPCSession struct {
	*gexec.Session
}

func (p *PPCTest) MakeOptions(args []string) []string {
	return p.PodmanMakeOptions(args)
}

func (p *PPCTest) PodmanAsUserBase(args []string, noEvents, noCache bool) (*PPCSession, error) {
	var command *exec.Cmd
	podmanOptions := p.MakeOptions(args)
	podmanBinary := p.PodmanBinary
	fmt.Printf("Running: %s %s\n", podmanBinary, strings.Join(podmanOptions, " "))
	command = exec.Command(podmanBinary, podmanOptions...)
	session, err := gexec.Start(command, GinkgoWriter, GinkgoWriter)
	if err != nil {
		return nil, err
	}

	return &PPCSession{session}, nil
}

type PPCTestIntegration struct {
	PPCTest
}

func (p *PPCTestIntegration) MakeOptions(args []string) []string {
	return args
}
func PPCTestCreateUtil() *PPCTestIntegration {
	p := &PPCTestIntegration{
		PPCTest: PPCTest{
			PodmanBinary: DefaultPodmanBinaryPath,
		},
	}
	p.PodmanMakeOptions = p.MakeOptions
	return p
}

var _ = Describe("[rfe_id: 38968] PerformanceProfile setup helper and platform awareness", Label(string(label.PerformanceProfileCreator)), func() {
	mustgatherDir := testutils.MustGatherDir
	ntoImage := testutils.NTOImage
	Context("PPC Sanity Tests", Label(string(label.Tier0)), func() {
		ppcIntgTest := PPCTestCreateUtil()
		defaultArgs := []string{
			"run",
			"--entrypoint",
			"performance-profile-creator",
			"-v",
		}
		It("[test_id:40940] Performance Profile regression tests", func() {
			poolArg, _ := ppcPoolArgAndName()
			var reservedCpuCount = 2
			cmdArgs := []string{
				fmt.Sprintf("%s:%s:z", mustgatherDir, mustgatherDir),
				ntoImage,
				poolArg,
				fmt.Sprintf("--reserved-cpu-count=%d", reservedCpuCount),
				"--rt-kernel=true",
				"--power-consumption-mode=low-latency",
				"--split-reserved-cpus-across-numa=false",
				fmt.Sprintf("--must-gather-dir-path=%s", mustgatherDir),
			}
			podmanArgs := append(defaultArgs, cmdArgs...)
			session, err := ppcIntgTest.PodmanAsUserBase(podmanArgs, false, false)
			Expect(err).ToNot(HaveOccurred(), "Podman command failed")

			output := session.Wait(20).Out.Contents()
			Expect(session).Should(gexec.Exit(0))

			pp := performanceProfileFromPPCOutput(output)
			reservedCpus, err := cpuset.Parse(string(*pp.Spec.CPU.Reserved))
			Expect(err).ToNot(HaveOccurred(), "Unable to parse cpus")
			totalReservedCpus := reservedCpus.Size()
			Expect(totalReservedCpus).To(Equal(reservedCpuCount))
			Expect(*pp.Spec.RealTimeKernel.Enabled).To(BeTrue())
			Expect(*pp.Spec.WorkloadHints.RealTime).To(BeTrue())
			Expect(*pp.Spec.NUMA.TopologyPolicy).To(Equal("restricted"))
		})

		It("[test_id:41405] Verify PPC script warns when reserved cpus are not split across numa nodes on a multi-numa host", func() {
			poolArg, poolName := ppcPoolArgAndName()
			if !poolHasMultipleNUMANodes(mustgatherDir, poolName) {
				Skip("the selected pool must have multiple NUMA nodes for this warning")
			}
			cmdArgs := []string{
				fmt.Sprintf("%s:%s:z", mustgatherDir, mustgatherDir),
				ntoImage,
				poolArg,
				"--reserved-cpu-count=2",
				"--rt-kernel=true",
				"--power-consumption-mode=low-latency",
				"--split-reserved-cpus-across-numa=false",
				"--topology-manager-policy=single-numa-node",
				fmt.Sprintf("--must-gather-dir-path=%s", mustgatherDir),
			}
			podmanArgs := append(defaultArgs, cmdArgs...)
			session, err := ppcIntgTest.PodmanAsUserBase(podmanArgs, false, false)
			Expect(err).ToNot(HaveOccurred(), "Podman command failed")
			output := session.Wait(20).Err.Contents()
			Expect(session).Should(gexec.Exit(0))

			warnString := "consider setting --split-reserved-cpus-across-numa=true"
			Expect(string(output)).To(ContainSubstring(warnString), "expected warning:\n%q\ngot:\n%s", warnString, output)
		})

		It("[test_id:41406] Verify PPC script does not warn when reserved cpus are split across numa nodes", func() {
			poolArg, _ := ppcPoolArgAndName()
			cmdArgs := []string{
				fmt.Sprintf("%s:%s:z", mustgatherDir, mustgatherDir),
				ntoImage,
				poolArg,
				"--reserved-cpu-count=4",
				"--rt-kernel=true",
				"--power-consumption-mode=low-latency",
				"--split-reserved-cpus-across-numa=true",
				fmt.Sprintf("--must-gather-dir-path=%s", mustgatherDir),
			}
			podmanArgs := append(defaultArgs, cmdArgs...)
			session, err := ppcIntgTest.PodmanAsUserBase(podmanArgs, false, false)
			Expect(err).ToNot(HaveOccurred(), "Podman command failed")

			output := session.Wait(20).Err.Contents()
			Expect(session).Should(gexec.Exit(0))

			Expect(string(output)).ToNot(ContainSubstring("consider setting --split-reserved-cpus-across-numa=true"),
				"did not expect a NUMA split warning, got:\n%s", output)
		})

		It("[test_id:41419] Verify PPC script splits reserved cpu count of 2 across numa nodes by reserving a whole core", func() {
			poolArg, _ := ppcPoolArgAndName()
			reservedCpuCount := 2
			cmdArgs := []string{
				fmt.Sprintf("%s:%s:z", mustgatherDir, mustgatherDir),
				ntoImage,
				poolArg,
				fmt.Sprintf("--reserved-cpu-count=%d", reservedCpuCount),
				"--rt-kernel=true",
				"--power-consumption-mode=low-latency",
				"--split-reserved-cpus-across-numa=true",
				fmt.Sprintf("--must-gather-dir-path=%s", mustgatherDir),
			}
			podmanArgs := append(defaultArgs, cmdArgs...)
			session, err := ppcIntgTest.PodmanAsUserBase(podmanArgs, false, false)
			Expect(err).ToNot(HaveOccurred(), "Podman command failed")

			output := session.Wait(20).Out.Contents()
			Expect(session).Should(gexec.Exit(0))

			pp := performanceProfileFromPPCOutput(output)
			reservedCpus, err := cpuset.Parse(string(*pp.Spec.CPU.Reserved))
			Expect(err).ToNot(HaveOccurred(), "Unable to parse cpus")
			Expect(reservedCpus.Size()).To(Equal(reservedCpuCount))
		})

		It("[test_id:41420] Verify PPC script fails when reserved cpu count is more than available cpus", func() {
			poolArg, poolName := ppcPoolArgAndName()
			cmdArgs := []string{
				fmt.Sprintf("%s:%s:z", mustgatherDir, mustgatherDir),
				ntoImage,
				poolArg,
				"--reserved-cpu-count=1000",
				"--rt-kernel=true",
				"--power-consumption-mode=low-latency",
				"--split-reserved-cpus-across-numa=true",
				fmt.Sprintf("--rt-kernel=%t", true),
				fmt.Sprintf("--must-gather-dir-path=%s", mustgatherDir),
			}
			podmanArgs := append(defaultArgs, cmdArgs...)
			session, err := ppcIntgTest.PodmanAsUserBase(podmanArgs, false, false)
			Expect(err).ToNot(HaveOccurred(), "Podman command failed")

			output := session.Wait(20).Err.Contents()
			Expect(session).Should(gexec.Exit(1))

			errString := fmt.Sprintf("please specify the reserved CPU count in the range [1,%d]",
				maxReservedCPUCountFromMustGather(mustgatherDir, poolName))
			Expect(string(output)).To(ContainSubstring(errString), "expected error:\n%q\ngot:\n%s", errString, output)
		})

		It("[test_id: 54187] PPC generates profile with PerPodPowerManagement workload hint", func() {
			poolArg, _ := ppcPoolArgAndName()
			cmdArgs := []string{
				fmt.Sprintf("%s:%s:z", mustgatherDir, mustgatherDir),
				ntoImage,
				poolArg,
				"--reserved-cpu-count=4",
				"--rt-kernel=true",
				"--per-pod-power-management",
				"--power-consumption-mode=low-latency",
				"--split-reserved-cpus-across-numa=true",
				fmt.Sprintf("--must-gather-dir-path=%s", mustgatherDir),
			}
			podmanArgs := append(defaultArgs, cmdArgs...)
			session, err := ppcIntgTest.PodmanAsUserBase(podmanArgs, false, false)
			Expect(err).ToNot(HaveOccurred(), "Podman command failed")

			output := session.Wait(20).Out.Contents()
			Expect(session).Should(gexec.Exit(0))

			pp := performanceProfileFromPPCOutput(output)
			Expect(*pp.Spec.WorkloadHints.PerPodPowerManagement).To(BeTrue())
			Expect(*pp.Spec.WorkloadHints.HighPowerConsumption).To(BeFalse())
		})

		It("[test_id: 54188] PPC Fails when per-pod-powermanagement is used with ultra-low-latency", func() {
			poolArg, _ := ppcPoolArgAndName()
			cmdArgs := []string{
				fmt.Sprintf("%s:%s:z", mustgatherDir, mustgatherDir),
				ntoImage,
				poolArg,
				"--reserved-cpu-count=4",
				"--rt-kernel=true",
				"--per-pod-power-management",
				"--power-consumption-mode=ultra-low-latency",
				"--split-reserved-cpus-across-numa=true",
				fmt.Sprintf("--must-gather-dir-path=%s", mustgatherDir),
			}
			podmanArgs := append(defaultArgs, cmdArgs...)
			session, err := ppcIntgTest.PodmanAsUserBase(podmanArgs, false, false)
			Expect(err).ToNot(HaveOccurred(), "Podman command failed")

			output := session.Wait(20).Err.Contents()
			Expect(session).Should(gexec.Exit(1))

			errString := "please use one of [default low-latency] power consumption modes together with the perPodPowerManagement"
			Expect(string(output)).To(ContainSubstring(errString), "expected error:\n%q\ngot:\n%s", errString, output)
		})
	})
})

// ppcPoolArgAndName returns the pool-selection flag and name for this platform.
func ppcPoolArgAndName() (string, string) {
	if !hypershift.IsHypershiftCluster() {
		return fmt.Sprintf("--mcp-name=%s", testutils.RoleWorker), testutils.RoleWorker
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	np, err := nodepools.GetNodePool(ctx, client.ControlPlaneClient)
	Expect(err).ToNot(HaveOccurred(), "failed to find the NodePool for the hosted cluster")
	return fmt.Sprintf("--node-pool-name=%s", np.Name), np.Name
}

// performanceProfileFromPPCOutput extracts the profile directly on OpenShift and
// from the tuning ConfigMap generated for HyperShift.
func performanceProfileFromPPCOutput(output []byte) *performancev2.PerformanceProfile {
	if hypershift.IsHypershiftCluster() {
		configMap := &corev1.ConfigMap{}
		err := yaml.Unmarshal(output, configMap)
		Expect(err).ToNot(HaveOccurred(), "Unable to unmarshal the ppc ConfigMap output")
		tuning, ok := configMap.Data[ppchypershift.ConfigMapTuningKey]
		Expect(ok).To(BeTrue(), "PPC ConfigMap output is missing the %q data entry", ppchypershift.ConfigMapTuningKey)
		output = []byte(tuning)
	}

	profile := &performancev2.PerformanceProfile{}
	err := yaml.Unmarshal(output, profile)
	Expect(err).ToNot(HaveOccurred(), "Unable to unmarshal the ppc profile output")
	return profile
}

// maxReservedCPUCountFromMustGather returns TotalThreads-1 from one node in poolName
// (the upper bound in PPC's "reserved CPU count in the range [1,%d]" error).
func maxReservedCPUCountFromMustGather(mustGatherDir, poolName string) int {
	GinkgoHelper()
	dir, poolNodes := nodesForPoolFromMustGather(mustGatherDir, poolName)
	h, err := profilecreator.NewGHWHandler(dir, poolNodes[0])
	Expect(err).ToNot(HaveOccurred())
	DeferCleanup(h.Cleanup)
	cpu, err := h.CPU()
	Expect(err).ToNot(HaveOccurred())
	return int(cpu.TotalThreads) - 1
}

func poolHasMultipleNUMANodes(mustGatherDir, poolName string) bool {
	GinkgoHelper()
	dir, poolNodes := nodesForPoolFromMustGather(mustGatherDir, poolName)
	h, err := profilecreator.NewGHWHandler(dir, poolNodes[0])
	Expect(err).ToNot(HaveOccurred())
	DeferCleanup(h.Cleanup)
	topology, err := h.SortedTopology()
	Expect(err).ToNot(HaveOccurred())
	numaNodesWithCPUs := 0
	for _, node := range topology.Nodes {
		if len(node.Cores) > 0 {
			numaNodesWithCPUs++
		}
	}
	return numaNodesWithCPUs > 1
}

func nodesForPoolFromMustGather(mustGatherDir, poolName string) (string, []*corev1.Node) {
	GinkgoHelper()
	dir, err := filepath.Abs(mustGatherDir)
	Expect(err).ToNot(HaveOccurred())
	nodes, err := profilecreator.GetNodeList(dir)
	Expect(err).ToNot(HaveOccurred())
	var poolNodes []*corev1.Node
	if hypershift.IsHypershiftCluster() {
		for _, node := range nodes {
			if node.Labels[ppchypershift.NodePoolLabel] == poolName {
				poolNodes = append(poolNodes, node)
			}
		}
	} else {
		mcps, err := profilecreator.GetMCPList(dir)
		Expect(err).ToNot(HaveOccurred())
		mcp, err := profilecreator.GetMCP(dir, poolName)
		Expect(err).ToNot(HaveOccurred())
		poolNodes, err = profilecreator.GetNodesForPool(mcp, mcps, nodes)
		Expect(err).ToNot(HaveOccurred())
	}
	Expect(poolNodes).ToNot(BeEmpty())
	return dir, poolNodes
}
