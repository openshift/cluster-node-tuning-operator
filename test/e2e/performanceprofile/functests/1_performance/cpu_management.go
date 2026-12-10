package __performance

import (
	"context"
	"fmt"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	kubeletconfigv1beta1 "k8s.io/kubelet/config/v1beta1"
	"k8s.io/utils/cpuset"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	performancev2 "github.com/openshift/cluster-node-tuning-operator/pkg/apis/performanceprofile/v2"
	"github.com/openshift/cluster-node-tuning-operator/pkg/performanceprofile/controller/performanceprofile/components"
	"github.com/openshift/cluster-node-tuning-operator/pkg/performanceprofile/controller/performanceprofile/components/tuned"
	"github.com/openshift/cluster-node-tuning-operator/pkg/performanceprofile/utils/schedstat"
	manifestsutil "github.com/openshift/cluster-node-tuning-operator/pkg/util"
	testutils "github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/cgroup"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/cgroup/controller"
	testclient "github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/client"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/cluster"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/deployments"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/discovery"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/events"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/images"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/label"
	testlog "github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/log"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/nodes"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/pods"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/profiles"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/resources"
)

var workerRTNode *corev1.Node
var profile *performancev2.PerformanceProfile

const restartCooldownTime = 1 * time.Minute
const cgroupRoot string = "/sys/fs/cgroup"

// cpuManagerReconcileTimeout is how long the CPU manager and the CRI-O
// high-performance hooks may take to publish or restore scheduling domains
// and default_smp_affinity after a pod starts or stops
const cpuManagerReconcileTimeout = 5 * time.Minute

// cpuManagerReconcilePoll is the interval for those reconcile checks
const cpuManagerReconcilePoll = 5 * time.Second

// cpuManagerCommandGracePeriod lets the final node command finish after the
// reconcile polling window expires.
const cpuManagerCommandGracePeriod = time.Minute

// guaranteedMemoryRequest keeps the pod in Guaranteed QoS class.
// The per-container tests do not measure memory
const guaranteedMemoryRequest = "100Mi"

// fractionalCPURequest, CPU Manager does not grant exclusive cpuset for it, and CRI-O
// skips high-performance hooks for partial cpu request, so a per-container annotation on that  container
// is ignored
const fractionalCPURequest = "500m"

type containerConfig struct {
	name string
	cpus string
}

var _ = Describe("[rfe_id:27363][performance] CPU Management", Ordered, func() {
	var (
		balanceIsolated          bool
		reservedCPU, isolatedCPU string
		listReservedCPU          []int
		reservedCPUSet           cpuset.CPUSet
		onlineCPUSet             cpuset.CPUSet
		isolatedCPUSet           cpuset.CPUSet
		err                      error
		smtLevel                 int
		ctx                      context.Context = context.Background()
		getter                   cgroup.ControllersGetter
		cgroupV2                 bool
		workerRTNodes            []corev1.Node
	)

	testutils.CustomBeforeAll(func() {
		isSNO, err := cluster.IsSingleNode()
		Expect(err).ToNot(HaveOccurred())
		RunningOnSingleNode = isSNO
		workerRTNodes, err = nodes.GetByLabels(testutils.NodeSelectorLabels)
		Expect(err).ToNot(HaveOccurred())
		workerRTNodes, err = nodes.MatchingOptionalSelector(workerRTNodes)
		Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("error looking for the optional selector: %v", err))
		Expect(workerRTNodes).ToNot(BeEmpty())
		workerRTNode = &workerRTNodes[0]

		onlineCPUSet, err = nodes.GetOnlineCPUsSet(ctx, workerRTNode)
		Expect(err).ToNot(HaveOccurred())
		cpuID := onlineCPUSet.UnsortedList()[0]
		smtLevel, err = nodes.GetSMTLevel(ctx, cpuID, workerRTNode)
		Expect(err).ToNot(HaveOccurred(), "Unable to fetch SMT level on node %s, Error: %v", workerRTNode.Name, err)
		getter, err = cgroup.BuildGetter(ctx, testclient.DataPlaneClient, testclient.K8sClient)
		Expect(err).ToNot(HaveOccurred())
		cgroupV2, err = cgroup.IsVersion2(ctx, testclient.DataPlaneClient)
		Expect(err).ToNot(HaveOccurred())

	})

	BeforeEach(func() {
		if discovery.Enabled() && testutils.ProfileNotFound {
			Skip("Discovery mode enabled, performance profile not found")
		}
		profile, err = profiles.GetByNodeLabels(testutils.NodeSelectorLabels)
		Expect(err).ToNot(HaveOccurred())

		cpus, err := cpuSpecToString(profile.Spec.CPU)
		Expect(err).ToNot(HaveOccurred(), "failed to parse cpu %v spec to string", cpus)
		By(fmt.Sprintf("Checking the profile %s with cpus %s", profile.Name, cpus))
		balanceIsolated = true
		if profile.Spec.CPU.BalanceIsolated != nil {
			balanceIsolated = *profile.Spec.CPU.BalanceIsolated
		}

		Expect(profile.Spec.CPU.Isolated).NotTo(BeNil())
		isolatedCPU = string(*profile.Spec.CPU.Isolated)
		isolatedCPUSet, err = cpuset.Parse(isolatedCPU)
		Expect(err).ToNot(HaveOccurred())

		Expect(profile.Spec.CPU.Reserved).NotTo(BeNil())
		reservedCPU = string(*profile.Spec.CPU.Reserved)
		reservedCPUSet, err = cpuset.Parse(reservedCPU)
		Expect(err).ToNot(HaveOccurred())
		listReservedCPU = reservedCPUSet.List()

		onlineCPUSet, err = nodes.GetOnlineCPUsSet(context.TODO(), workerRTNode)
		Expect(err).ToNot(HaveOccurred())
	})

	Describe("Verification of configuration on the worker node", Label(string(label.Tier0)), func() {
		It("[test_id:28528][crit:high][vendor:cnf-qe@redhat.com][level:acceptance] Verify CPU reservation on the node", func() {
			By(fmt.Sprintf("Allocatable CPU should be less than capacity by %d", len(listReservedCPU)))
			capacityCPU, _ := workerRTNode.Status.Capacity.Cpu().AsInt64()
			allocatableCPU, _ := workerRTNode.Status.Allocatable.Cpu().AsInt64()
			differenceCPUGot := capacityCPU - allocatableCPU
			differenceCPUExpected := int64(len(listReservedCPU))
			// TODO: adjust the test to consider having shared CPUs
			Expect(differenceCPUGot).To(Equal(differenceCPUExpected), "Allocatable CPU %d should be less than capacity %d by %d; got %d instead", allocatableCPU, capacityCPU, differenceCPUExpected, differenceCPUGot)
		})

		It("[test_id:37862][crit:high][vendor:cnf-qe@redhat.com][level:acceptance] Verify CPU affinity mask, CPU reservation and CPU isolation on worker node", func() {
			By("checking isolated CPU")
			cmd := []string{"cat", "/sys/devices/system/cpu/isolated"}
			out, err := nodes.ExecCommand(context.TODO(), workerRTNode, cmd)
			Expect(err).ToNot(HaveOccurred())
			sysIsolatedCpus := testutils.ToString(out)
			if balanceIsolated {
				Expect(sysIsolatedCpus).To(BeEmpty())
			} else {
				Expect(sysIsolatedCpus).To(Equal(isolatedCPU))
			}

			By("checking reserved CPU in kubelet config file")
			cmd = []string{"cat", "/rootfs/etc/kubernetes/kubelet.conf"}
			out, err = nodes.ExecCommand(context.TODO(), workerRTNode, cmd)
			Expect(err).ToNot(HaveOccurred(), "failed to cat kubelet.conf")
			conf := testutils.ToString(out)
			obj, err := manifestsutil.DeserializeObjectFromData([]byte(conf), kubeletconfigv1beta1.AddToScheme)
			Expect(err).ToNot(HaveOccurred())
			kc, ok := obj.(*kubeletconfigv1beta1.KubeletConfiguration)
			Expect(ok).To(BeTrue(), "wrong type %T", obj)
			Expect(kc.ReservedSystemCPUs).To(Equal(reservedCPU))

			By("checking CPU affinity mask for kernel scheduler")
			cmd = []string{"/bin/bash", "-c", "taskset -pc 1"}
			out, err = nodes.ExecCommand(context.TODO(), workerRTNode, cmd)
			Expect(err).ToNot(HaveOccurred(), "failed to execute taskset")
			sched := testutils.ToString(out)
			mask := strings.SplitAfter(sched, " ")
			maskSet, err := cpuset.Parse(mask[len(mask)-1])
			Expect(err).ToNot(HaveOccurred())

			Expect(reservedCPUSet.IsSubsetOf(maskSet)).To(Equal(true), fmt.Sprintf("The init process (pid 1) should have cpu affinity: %s", reservedCPU))
		})

		It("[test_id:87722][crit:high][level:acceptance] verify Infrastructure pods have cpu affinity of reserved plus isolated cpuset", func() {
			// we use tuned pod as an example for Infrastructure pods,
			// when workload partitioning is enabled or strict cpu reservation is enabled
			// infrastructure pods have cpu affinity matching reserved cpu otherwise
			// it should have affinity of reserved plus available isolated cpus
			By("Checking CPU Affinity of Infrastructure pods like tuned")
			Eventually(func() error {
				// 1. Fetch fresh tuned container PID and taskset affinity
				tunedCtnCpuset, err := getTunedPodAffinity(ctx, workerRTNode)
				if err != nil {
					return fmt.Errorf("Unable to fetch tunedPod cpus: %v", err)
				}
				testlog.Infof("Tuned Pod affinity: %s", tunedCtnCpuset.String())
				availableCPUSet, err := expectedInfraPodAffinity(ctx, workerRTNode, reservedCPUSet)
				if err != nil {
					return fmt.Errorf("Unable to fetch available cpuset from cpumanager: %v", err)
				}
				if !tunedCtnCpuset.Equals(availableCPUSet) {
					return fmt.Errorf("container CPU affinity (%s) does not match CPU manager available CPUs (%s) yet",
						tunedCtnCpuset.String(), availableCPUSet.String())
				}
				return nil
			}).WithTimeout(5*time.Minute).WithPolling(10*time.Second).Should(Succeed(), "Infrastructure pod CPU affinity should match available CPUs from CPU manager state")
		})

		It("[test_id:34358] Verify rcu_nocbs kernel argument on the node", func() {
			By("checking that cmdline contains rcu_nocbs with right value")
			cmd := []string{"cat", "/proc/cmdline"}
			out, err := nodes.ExecCommand(context.TODO(), workerRTNode, cmd)
			Expect(err).ToNot(HaveOccurred())
			cmdline := testutils.ToString(out)
			re := regexp.MustCompile(`rcu_nocbs=\S+`)
			rcuNocbsArgument := re.FindString(cmdline)
			Expect(rcuNocbsArgument).To(ContainSubstring("rcu_nocbs="))
			rcuNocbsCpu := strings.Split(rcuNocbsArgument, "=")[1]
			rcuNocbsCPUSet, err := cpuset.Parse(rcuNocbsCpu)
			Expect(err).ToNot(HaveOccurred())
			Expect(rcuNocbsCPUSet.Equals(isolatedCPUSet)).To(BeTrue(), "rcu_nocbs CPUs do not match isolated CPUs")

			By("checking that new rcuo processes are running on non_isolated cpu")
			cmd = []string{"pgrep", "rcuo"}
			out, err = nodes.ExecCommand(context.TODO(), workerRTNode, cmd)
			Expect(err).ToNot(HaveOccurred())
			rcuoList := testutils.ToString(out)
			for _, rcuo := range strings.Split(rcuoList, "\n") {
				// check cpu affinity mask
				cmd = []string{"/bin/bash", "-c", fmt.Sprintf("taskset -pc %s", rcuo)}
				out, err := nodes.ExecCommand(context.TODO(), workerRTNode, cmd)
				Expect(err).ToNot(HaveOccurred())
				taskset := testutils.ToString(out)
				mask := strings.SplitAfter(taskset, " ")
				maskSet, err := cpuset.Parse(mask[len(mask)-1])
				Expect(err).ToNot(HaveOccurred())
				Expect(reservedCPUSet.IsSubsetOf(maskSet)).To(Equal(true), "The process should have cpu affinity: %s", reservedCPU)
			}
		})

	})

	Describe("Verification of cpu manager functionality", Label(string(label.Tier0)), func() {
		var testpod *corev1.Pod
		var discoveryFailed bool

		testutils.CustomBeforeAll(func() {
			discoveryFailed = false
			if discovery.Enabled() {
				profile, err := profiles.GetByNodeLabels(testutils.NodeSelectorLabels)
				Expect(err).ToNot(HaveOccurred())
				isolatedCPU = string(*profile.Spec.CPU.Isolated)
			}
		})

		BeforeEach(func() {
			if discoveryFailed {
				Skip("Skipping tests since there are insufficant isolated cores to create a stress pod")
			}
		})

		AfterEach(func() {
			Expect(pods.DeleteAndSync(context.TODO(), testclient.DataPlaneClient, testpod)).To(Succeed())
		})

		DescribeTable("Verify CPU usage by stress PODs", func(ctx context.Context, guaranteed bool) {
			cpuID := onlineCPUSet.UnsortedList()[0]
			smtLevel, err := nodes.GetSMTLevel(ctx, cpuID, workerRTNode)
			Expect(err).ToNot(HaveOccurred(), "Unable to fetch SMT level on node %s, Error: %v", workerRTNode.Name, err)
			if smtLevel < 2 {
				Skip(fmt.Sprintf("designated worker node %q has SMT level %d - minimum required 2", workerRTNode.Name, smtLevel))
			}

			// note must be a multiple of the smtLevel. Pick the minimum to maximize the chances to run on CI
			cpuRequest := smtLevel
			testpod = getStressPod(workerRTNode.Name, cpuRequest)
			testpod.Namespace = testutils.NamespaceTesting

			// the worker node on which the pod will be scheduled has other pods already scheduled on it, and these also use a
			// portion of the node's isolated cpus, and scheduling a pod requesting all the isolated cpus on the node (hence =)
			// would fail because there is already a base cpu load on the node
			if cpuRequest >= isolatedCPUSet.Size() {
				Skip(fmt.Sprintf("cpus request %d is greater than the available on the node as the isolated cpus are %d", cpuRequest, isolatedCPUSet.Size()))
			}

			listCPU := onlineCPUSet.List()
			expectedQos := corev1.PodQOSBurstable

			if guaranteed {
				listCPU = onlineCPUSet.Difference(reservedCPUSet).List()
				expectedQos = corev1.PodQOSGuaranteed
				promotePodToGuaranteed(testpod)
			} else if !balanceIsolated {
				// when balanceIsolated is False - non-guaranteed pod should run on reserved cpu
				listCPU = listReservedCPU
			}

			By(fmt.Sprintf("create a %s QoS stress pod requesting %d cpus", expectedQos, cpuRequest))
			err = testclient.DataPlaneClient.Create(ctx, testpod)
			Expect(err).ToNot(HaveOccurred())

			testpod, err = pods.WaitForCondition(ctx, client.ObjectKeyFromObject(testpod), corev1.PodReady, corev1.ConditionTrue, 10*time.Minute)
			logEventsForPod(testpod)
			Expect(err).ToNot(HaveOccurred())

			updatedPod := &corev1.Pod{}
			err = testclient.DataPlaneClient.Get(ctx, client.ObjectKeyFromObject(testpod), updatedPod)
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedPod.Status.QOSClass).To(Equal(expectedQos),
				"unexpected QoS Class for %s/%s: %s (looking for %s)",
				updatedPod.Namespace, updatedPod.Name, updatedPod.Status.QOSClass, expectedQos)

			out, err := nodes.ExecCommand(ctx,
				workerRTNode,
				[]string{"/bin/bash", "-c", "ps -o psr $(pgrep -n stress) | tail -1"},
			)
			Expect(err).ToNot(HaveOccurred(), "failed to get cpu of stress process")
			output := testutils.ToString(out)
			cpu, err := strconv.Atoi(strings.Trim(output, " "))
			Expect(err).ToNot(HaveOccurred())

			Expect(cpu).To(BeElementOf(listCPU))
		},
			Entry("[test_id:37860] Non-guaranteed POD can work on any CPU", context.TODO(), false),
			Entry("[test_id:27492] Guaranteed POD should work on isolated cpu", context.TODO(), true),
		)
	})

	Describe("Verification of cpu_manager_state file", Label(string(label.Tier0)), func() {
		var testpod *corev1.Pod
		BeforeEach(func() {
			testpod = pods.GetTestPod()
			cpuRequest := 2
			testpod.Namespace = testutils.NamespaceTesting
			testpod.Spec.NodeSelector = map[string]string{testutils.LabelHostname: workerRTNode.Name}
			testpod.Spec.Containers[0].Resources = corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("200Mi"),
					corev1.ResourceCPU:    resource.MustParse(fmt.Sprintf("%d", cpuRequest)),
				},
			}

			if cpuRequest >= isolatedCPUSet.Size() {
				Skip(fmt.Sprintf("cpus request %d is greater than the available on the node as the isolated cpus are %d", cpuRequest, isolatedCPUSet.Size()))
			}

			err := testclient.DataPlaneClient.Create(context.TODO(), testpod)
			Expect(err).ToNot(HaveOccurred())
			testpod, err = pods.WaitForCondition(context.TODO(), client.ObjectKeyFromObject(testpod), corev1.PodReady, corev1.ConditionTrue, 10*time.Minute)
			logEventsForPod(testpod)
			Expect(err).ToNot(HaveOccurred())
		})
		AfterEach(func() {
			Expect(pods.DeleteAndSync(context.TODO(), testclient.DataPlaneClient, testpod)).To(Succeed())
		})
		When("kubelet is restart", func() {
			It("[test_id: 73501] defaultCpuset should not change", func() {
				By("fetch Default cpu set from cpu manager state file before restart")
				cpuManagerCpusetBeforeRestart, err := nodes.CpuManagerCpuSet(ctx, workerRTNode)
				Expect(err).ToNot(HaveOccurred())
				testlog.Infof("pre kubelet restart default cpuset: %v", cpuManagerCpusetBeforeRestart.String())

				By("capturing test pod state before restart")
				originalPodUID := testpod.UID
				testlog.Infof("pre kubelet restart pod UID: %v", originalPodUID)

				kubeletRestartCmd := []string{
					"chroot",
					"/rootfs",
					"/bin/bash",
					"-c",
					"systemctl restart kubelet",
				}

				_, _ = nodes.ExecCommand(ctx, workerRTNode, kubeletRestartCmd)
				nodes.WaitForReadyOrFail("post kubele restart", workerRTNode.Name, 20*time.Minute, 3*time.Second)
				// giving kubelet more time to stabilize and initialize itself before
				testlog.Infof("post restart: entering cooldown time: %v", restartCooldownTime)
				time.Sleep(restartCooldownTime)

				testlog.Infof("post restart: finished cooldown time: %v", restartCooldownTime)

				By("verify test pod comes back after kubelet restart")
				Eventually(func() error {
					var updatedPod corev1.Pod
					err := testclient.DataPlaneClient.Get(ctx, client.ObjectKeyFromObject(testpod), &updatedPod)
					if err != nil {
						return fmt.Errorf("failed to get pod after restart: %v", err)
					}

					// Verify it's the same pod (same UID)
					if updatedPod.UID != originalPodUID {
						return fmt.Errorf("pod UID changed after restart: original=%v, current=%v", originalPodUID, updatedPod.UID)
					}

					// Verify pod is ready
					if updatedPod.Status.Phase != corev1.PodRunning {
						return fmt.Errorf("pod is not running after restart: phase=%v", updatedPod.Status.Phase)
					}
					// Check pod ready condition
					for _, condition := range updatedPod.Status.Conditions {
						if condition.Type == corev1.PodReady && condition.Status != corev1.ConditionTrue {
							return fmt.Errorf("Pod condition is not in Ready state after kubelet restart: reason: %v, message: %v", condition.Reason, condition.Message)

						}
					}
					return nil
				}).WithTimeout(5*time.Minute).WithPolling(10*time.Second).Should(Succeed(), "test pod should come back after kubelet restart")

				By("fetch Default cpuset from cpu manager state after restart")
				cpuManagerCpusetAfterRestart, err := nodes.CpuManagerCpuSet(ctx, workerRTNode)
				Expect(err).ToNot(HaveOccurred())
				Expect(cpuManagerCpusetBeforeRestart).To(Equal(cpuManagerCpusetAfterRestart))
			})
		})
	})

	When("reserved CPUs specified", Label(string(label.Tier0)), func() {
		var testpod *corev1.Pod

		BeforeEach(func() {
			testpod = pods.GetTestPod()
			testpod.Namespace = testutils.NamespaceTesting
			testpod.Spec.NodeSelector = map[string]string{testutils.LabelHostname: workerRTNode.Name}
			testpod.Spec.ShareProcessNamespace = ptr.To(true)

			err := testclient.DataPlaneClient.Create(context.TODO(), testpod)
			Expect(err).ToNot(HaveOccurred())

			testpod, err = pods.WaitForCondition(context.TODO(), client.ObjectKeyFromObject(testpod), corev1.PodReady, corev1.ConditionTrue, 10*time.Minute)
			logEventsForPod(testpod)
			Expect(err).ToNot(HaveOccurred())
		})

		It("[test_id:49147] should run infra containers on reserved CPUs", func() {
			var cpusetPath string
			// find used because that crictl does not show infra containers, `runc list` shows them
			// but you will need somehow to find infra containers ID's
			podUID := strings.Replace(string(testpod.UID), "-", "_", -1)
			podCgroup := ""
			if cgroupV2 {
				cpusetPath = "/rootfs/sys/fs/cgroup/kubepods.slice"
			} else {
				cpusetPath = "/rootfs/sys/fs/cgroup/cpuset"
			}

			Eventually(func() string {
				cmd := []string{"/bin/bash", "-c", fmt.Sprintf("find %s -name *%s*", cpusetPath, podUID)}
				out, err := nodes.ExecCommand(context.TODO(), workerRTNode, cmd)
				Expect(err).ToNot(HaveOccurred())
				podCgroup = testutils.ToString(out)
				return podCgroup
			}, cluster.ComputeTestTimeout(30*time.Second, RunningOnSingleNode), 5*time.Second).ShouldNot(BeEmpty(),
				fmt.Sprintf("cannot find cgroup for pod %q", podUID))

			containersCgroups := ""
			Eventually(func() string {
				cmd := []string{"/bin/bash", "-c", fmt.Sprintf("find %s -name crio-*", podCgroup)}
				out, err := nodes.ExecCommand(context.TODO(), workerRTNode, cmd)
				Expect(err).ToNot(HaveOccurred())
				containersCgroups = testutils.ToString(out)
				return containersCgroups
			}, cluster.ComputeTestTimeout(30*time.Second, RunningOnSingleNode), 5*time.Second).ShouldNot(BeEmpty(),
				fmt.Sprintf("cannot find containers cgroups from pod cgroup %q", podCgroup))

			containerID, err := pods.GetContainerIDByName(testpod, "test")
			Expect(err).ToNot(HaveOccurred())

			containersCgroups = strings.Trim(containersCgroups, "\n")
			containersCgroupsDirs := strings.Split(containersCgroups, "\n")

			for _, dir := range containersCgroupsDirs {
				// skip application container cgroup
				// skip conmon containers
				if strings.Contains(dir, containerID) || strings.Contains(dir, "conmon") {
					continue
				}

				By("Checking what CPU the infra container is using")
				cmd := []string{"/bin/bash", "-c", fmt.Sprintf("cat %s/cpuset.cpus", dir)}
				out, err := nodes.ExecCommand(context.TODO(), workerRTNode, cmd)
				Expect(err).ToNot(HaveOccurred())
				output := testutils.ToString(out)
				cpus, err := cpuset.Parse(output)
				Expect(err).ToNot(HaveOccurred())

				Expect(cpus.List()).To(Equal(reservedCPUSet.List()))
			}
		})
	})

	When("strict NUMA aligment is requested", Label(string(label.Tier0)), func() {
		var testpod *corev1.Pod

		BeforeEach(func() {
			if profile.Spec.NUMA == nil || profile.Spec.NUMA.TopologyPolicy == nil {
				Skip("Topology Manager Policy is not configured")
			}
			tmPolicy := *profile.Spec.NUMA.TopologyPolicy
			if tmPolicy != "single-numa-node" {
				Skip("Topology Manager Policy is not Single NUMA Node")
			}
		})

		AfterEach(func() {
			if testpod == nil {
				return
			}
			Expect(pods.DeleteAndSync(context.TODO(), testclient.DataPlaneClient, testpod)).To(Succeed())
		})

		It("[test_id:49149] should reject pods which request integral CPUs not aligned with machine SMT level", func() {
			// also covers Hyper-thread aware sheduling [test_id:46545] Odd number of isolated CPU threads
			// any random existing cpu is fine
			cpuID := onlineCPUSet.UnsortedList()[0]
			smtLevel, err := nodes.GetSMTLevel(context.TODO(), cpuID, workerRTNode)
			Expect(err).ToNot(HaveOccurred(), "Unable to fetch SMT level on node %s, Error: %v", workerRTNode.Name, err)
			if smtLevel < 2 {
				Skip(fmt.Sprintf("designated worker node %q has SMT level %d - minimum required 2", workerRTNode.Name, smtLevel))
			}

			cpuCount := 1 // must be intentionally < than the smtLevel to trigger the kubelet validation
			testpod = promotePodToGuaranteed(getStressPod(workerRTNode.Name, cpuCount))
			testpod.Namespace = testutils.NamespaceTesting

			err = testclient.DataPlaneClient.Create(context.TODO(), testpod)
			Expect(err).ToNot(HaveOccurred())

			currentPod, err := pods.WaitForPredicate(context.TODO(), client.ObjectKeyFromObject(testpod), 10*time.Minute, func(pod *corev1.Pod) (bool, error) {
				if pod.Status.Phase != corev1.PodPending {
					return true, nil
				}
				return false, nil
			})
			Expect(err).ToNot(HaveOccurred(), "expected the pod to keep pending, but its current phase is %s", currentPod.Status.Phase)

			updatedPod := &corev1.Pod{}
			err = testclient.DataPlaneClient.Get(context.TODO(), client.ObjectKeyFromObject(testpod), updatedPod)
			Expect(err).ToNot(HaveOccurred())

			Expect(updatedPod.Status.Phase).To(Equal(corev1.PodFailed), "pod %s not failed: %v", updatedPod.Name, updatedPod.Status)
			Expect(isSMTAlignmentError(updatedPod)).To(BeTrue(), "pod %s failed for wrong reason: %q", updatedPod.Name, updatedPod.Status.Reason)
		})
	})
	Describe("Hyper-thread aware scheduling for guaranteed pods", Label(string(label.Tier1)), func() {
		var testpod *corev1.Pod

		BeforeEach(func() {
			if profile.Spec.NUMA == nil || profile.Spec.NUMA.TopologyPolicy == nil {
				Skip("Topology Manager Policy is not configured")
			}
			tmPolicy := *profile.Spec.NUMA.TopologyPolicy
			if tmPolicy != "single-numa-node" {
				Skip("Topology Manager Policy is not Single NUMA Node")
			}
		})

		AfterEach(func() {
			if testpod == nil {
				return
			}
			Expect(pods.DeleteAndSync(context.TODO(), testclient.DataPlaneClient, testpod)).To(Succeed())
		})

		DescribeTable("Verify Hyper-Thread aware scheduling for guaranteed pods",
			func(ctx context.Context, htDisabled bool, snoCluster bool, snoWP bool) {
				// Check for SMT enabled
				// any random existing cpu is fine
				cpuCounts := make([]int, 0, 2)
				//var testpod *corev1.Pod
				//var err error

				// Check for SMT enabled
				// any random existing cpu is fine
				cpuID := onlineCPUSet.UnsortedList()[0]
				smtLevel, err := nodes.GetSMTLevel(ctx, cpuID, workerRTNode)
				Expect(err).ToNot(HaveOccurred(), "Unable to fetch SMT level on node %s, Error: %v", workerRTNode.Name, err)
				hasWP := checkForWorkloadPartitioning(ctx)

				// Following checks are required to map test_id scenario correctly to the type of node under test
				if snoCluster && !RunningOnSingleNode {
					Skip("Requires SNO cluster")
				}
				if !snoCluster && RunningOnSingleNode {
					Skip("Requires Non-SNO cluster")
				}
				if (smtLevel < 2) && !htDisabled {
					Skip(fmt.Sprintf("designated worker node %q has SMT level %d - minimum required 2", workerRTNode.Name, smtLevel))
				}
				if (smtLevel > 1) && htDisabled {
					Skip(fmt.Sprintf("designated worker node %q has SMT level %d - requires exactly 1", workerRTNode.Name, smtLevel))
				}

				if (snoCluster && snoWP) && !hasWP {
					Skip("Requires SNO cluster with Workload Partitioning enabled")
				}
				if (snoCluster && !snoWP) && hasWP {
					Skip("Requires SNO cluster without Workload Partitioning enabled")
				}
				cpuCounts = append(cpuCounts, 2)
				if htDisabled {
					cpuCounts = append(cpuCounts, 1)
				}

				for _, cpuCount := range cpuCounts {
					testpod = startHTtestPod(ctx, cpuCount)
					Expect(checkPodHTSiblings(ctx, testpod)).To(BeTrue(), "Pod cpu set does not map to host cpu sibling pairs")
					By("Deleting test pod...")
					Expect(pods.DeleteAndSync(ctx, testclient.DataPlaneClient, testpod)).To(Succeed())
				}
			},

			Entry("[test_id:46959] Number of CPU requests as multiple of SMT count allowed when HT enabled", context.TODO(), false, false, false),
			Entry("[test_id:46544] Odd number of CPU requests allowed when HT disabled", context.TODO(), true, false, false),
			Entry("[test_id:46538] HT aware scheduling on SNO cluster", context.TODO(), false, true, false),
			Entry("[test_id:46539] HT aware scheduling on SNO cluster and Workload Partitioning enabled", context.TODO(), false, true, true),
		)

	})
	// Automates OCPBUGS-34812: cgroupsv2: failed to write on cpuset.cpus.exclusive
	Context("Cgroupsv2", func() {
		It("[test_id:75327] cpus from deleted cgroup can be reassigned to new cgroup", Label(string(label.Tier0)), func() {

			// we need system with more than 10 cpus to execute this test
			if len(onlineCPUSet.List()) < 10 {
				Skip("Requires system with  more than 10 cpus")
			}
			if !cgroupV2 {
				Skip("Requires CgroupV2")
			}
			// create deployment with 2 replicas and each pod having cpu load balancing disabled
			// and runtime class. This is required as the cpu id's used by the container are
			// written to cpuset.cpus.exclusive
			const DeploymentName = "test-deployment"
			var numberofReplicas int32 = 2
			var dp *appsv1.Deployment
			annotations := map[string]string{
				"cpu-load-balancing.crio.io": "disable",
			}
			p := pods.GetTestPod()
			p.Spec.NodeSelector = testutils.NodeSelectorLabels
			p.ObjectMeta = metav1.ObjectMeta{
				Labels: map[string]string{
					"app": DeploymentName,
				},
			}
			runtimeClass := components.GetComponentName(profile.Name, components.ComponentNamePrefix)
			p.Spec.RuntimeClassName = &runtimeClass
			p.Spec.Containers[0].Image = images.Test()
			p.Spec.Containers[0].Resources = corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("200Mi"),
					corev1.ResourceCPU:    resource.MustParse("2"),
				},
			}

			// Adding a unique label to the deployment
			deploymentLabels := map[string]string{
				"app": DeploymentName,
			}
			// we delete the deployment either way
			defer func() {
				err := testclient.DataPlaneClient.Get(ctx, client.ObjectKey{Name: dp.Name, Namespace: testutils.NamespaceTesting}, dp)
				if err == nil {
					// deployment exists, delete it
					testlog.Infof("Deleting Deployment %v", dp.Name)
					err := testclient.Client.Delete(ctx, dp)
					Expect(err).ToNot(HaveOccurred())
				}
				testlog.Infof("Deployment %v is deleted %v", dp.Name)
			}()
			// we create and delete deployment in loop to create deployments in
			// quick succession to verify pre-start hook is able to write to
			// cpuset.cpus.exclusive
			for i := 0; i < 5; i++ {
				testlog.Infof("%d Create deployment %s with 2 Guaranteed pods requesting 2 cpus", i, DeploymentName)
				dp = deployments.Make(DeploymentName, testutils.NamespaceTesting,
					deployments.WithPodTemplate(p),
					deployments.WithNodeSelector(testutils.NodeSelectorLabels))
				dp.Spec.Template.Annotations = annotations
				dp.Spec.Template.Labels = deploymentLabels // Add labels to the pod template
				dp.Spec.Replicas = &numberofReplicas

				Expect(testclient.DataPlaneClient.Create(ctx, dp)).ToNot(HaveOccurred())
				podList := &corev1.PodList{}
				listOptions := &client.ListOptions{Namespace: testutils.NamespaceTesting, LabelSelector: labels.SelectorFromSet(deploymentLabels)}
				Eventually(func() bool {
					if err := testclient.DataPlaneClient.List(context.TODO(), podList, listOptions); err != nil {
						return false
					}
					for _, pod := range podList.Items {
						Expect(pod.Status.QOSClass).To(Equal(corev1.PodQOSGuaranteed))
						if isPodReady(&pod) || pod.Status.Phase == corev1.PodRunning {
							continue
						}
						for _, containerStatus := range pod.Status.ContainerStatuses {
							if containerStatus.State.Waiting == nil {
								continue
							}
							// we want to test container Pending state first so that we do not skip the condition
							// since we are creating and deleting the deployments, it's possible for this condition
							// to be skipped if one of the pods is not in pending state
							if containerStatus.State.Waiting.Reason == "RunContainerError" && strings.Contains(containerStatus.State.Waiting.Message, "failed to run pre-start hook for container") {
								testlog.Warningf("container %s failed to start with error: %s", pod.Spec.Containers[0].Name, containerStatus.State.Waiting.Message)
								return false
							}
						}
					}
					if len(podList.Items) < int(numberofReplicas) {
						testlog.Warningf("Required number of pods is %d", numberofReplicas)
						return false
					}
					for _, s := range podList.Items[0].Status.ContainerStatuses {
						if !s.Ready {
							testlog.Warningf("container status is %q", s.Name)
							return false
						}
					}
					// if we are here all the pods in the deployment are in ready state
					return true
				}, 10*time.Second, 5*time.Second).Should(BeTrue())
				// delete deployment
				// since the deployment is called in loop, all the pods are given some time
				// before we delete them because we want to preserve the current pod state
				// for some time to allow us to capture the container status messages before
				// we start deleting the pod
				testlog.Info("we wait for 5 seconds before deployment is deleted")
				time.Sleep(5 * time.Second)
				testlog.Infof("Deleting Deployment %v", dp.Name)
				err := testclient.Client.Delete(ctx, dp)
				Expect(err).ToNot(HaveOccurred())
			}
		})
	})
	Context("Per-Container CRI-O annotations", Label(string(label.Tier0)), func() {
		var (
			workerRTNode        *corev1.Node
			perContainerProfile *performancev2.PerformanceProfile
			runtimeClass        string
			cpusPerContainer    string
		)
		BeforeAll(func() {
			workerRTNodes, err := nodes.GetByLabels(testutils.NodeSelectorLabels)
			Expect(err).ToNot(HaveOccurred(), "failed to list worker RT nodes")
			workerRTNodes, err = nodes.MatchingOptionalSelector(workerRTNodes)
			Expect(err).ToNot(HaveOccurred(), "failed to filter worker RT nodes by the optional selector")
			Expect(workerRTNodes).ToNot(BeEmpty(), "no worker RT nodes found")
			workerRTNode = &workerRTNodes[0]

			perContainerProfile, err = profiles.GetByNodeLabels(testutils.NodeSelectorLabels)
			Expect(err).ToNot(HaveOccurred(), "unable to fetch the latest performance profile: %v", err)
			if perContainerProfile.Spec.CPU.BalanceIsolated != nil && !*perContainerProfile.Spec.CPU.BalanceIsolated {
				Skip("Per-container load-balancing tests require BalanceIsolated=true; statically isolated CPUs do not rejoin scheduling domains after pod deletion")
			}
			isolated, err := cpuset.Parse(string(*perContainerProfile.Spec.CPU.Isolated))
			Expect(err).ToNot(HaveOccurred(), "failed to parse isolated CPUs %q", *perContainerProfile.Spec.CPU.Isolated)

			online, err := nodes.GetOnlineCPUsSet(context.Background(), workerRTNode)
			Expect(err).ToNot(HaveOccurred(), "failed to fetch online CPUs on node %s: %v", workerRTNode.Name, err)
			Expect(online.IsEmpty()).To(BeFalse(), "node %s has no online CPUs", workerRTNode.Name)
			onlineCPU := online.List()[0]
			testlog.Infof("reading SMT level from online cpu %d on node %s", onlineCPU, workerRTNode.Name)

			containerSMT, err := nodes.GetSMTLevel(context.TODO(), onlineCPU, workerRTNode)
			Expect(err).ToNot(HaveOccurred(), "failed to fetch SMT level for CPU %d on node %s: %v", onlineCPU, workerRTNode.Name, err)
			Expect(containerSMT).To(BeNumerically(">", 0), "SMT level for CPU %d on node %s must be positive", onlineCPU, workerRTNode.Name)

			// One core per container. The request has to be a whole multiple of
			// the SMT width so the CPU manager grants exclusive CPUs and CRI-O
			// runs the high-performance hooks. Both containers must fit.
			perContainer := containerSMT
			testlog.Infof("per-container annotation setup: node=%s isolated=%s size=%d smt=%d perContainer=%d globalIRQDisable=%t",
				workerRTNode.Name, isolated.String(), isolated.Size(), containerSMT, perContainer, tuned.IsIRQBalancingGloballyDisabled(perContainerProfile))

			if isolated.Size() < perContainer*2 {
				testlog.Infof("skipping per-container annotation tests: isolated CPUs %d, need %d", isolated.Size(), perContainer*2)
				Skip(fmt.Sprintf("Insufficient isolated CPUs (%d) for two %d-CPU containers", isolated.Size(), perContainer))
			}
			runtimeClass = components.GetComponentName(perContainerProfile.Name, components.ComponentNamePrefix)
			cpusPerContainer = fmt.Sprintf("%d", perContainer)
			testlog.Infof("using runtime class %s and per-container CPU request %s", runtimeClass, cpusPerContainer)
		})

		It("disables CPU load balancing for targeted container only [apigroup:performance.openshift.io]", func(ctx context.Context) {
			annotations := map[string]string{
				"cpu-load-balancing.crio.io/container-a": "disable",
			}
			cpusA, cpusB := deployAndGetCPUs(ctx, runtimeClass, workerRTNode, annotations, getter,
				containerConfig{name: "container-a", cpus: cpusPerContainer},
				containerConfig{name: "container-b", cpus: cpusPerContainer},
			)
			assertLoadBalancingDisabled(ctx, workerRTNode, cpusA, cpusB)
		})

		It("disables IRQ load balancing for targeted container only [apigroup:performance.openshift.io]", func(ctx context.Context) {
			if tuned.IsIRQBalancingGloballyDisabled(perContainerProfile) {
				testlog.Infof("skipping IRQ per-container test on %s: GloballyDisableIrqLoadBalancing is set", workerRTNode.Name)
				Skip("per-container IRQ load balancing cannot be observed when GloballyDisableIrqLoadBalancing removes every isolated CPU from default_smp_affinity")
			}
			annotations := map[string]string{
				"irq-load-balancing.crio.io/container-a": "disable",
			}
			cpusA, cpusB := deployAndGetCPUs(ctx, runtimeClass, workerRTNode, annotations, getter,
				containerConfig{name: "container-a", cpus: cpusPerContainer},
				containerConfig{name: "container-b", cpus: cpusPerContainer},
			)
			assertIRQBalancingDisabled(ctx, workerRTNode, cpusA, cpusB)
		})
		It("container-level annotation overrides pod-level annotation [apigroup:performance.openshift.io]", func(ctx context.Context) {
			annotations := map[string]string{
				"cpu-load-balancing.crio.io":             "disable",
				"cpu-load-balancing.crio.io/container-b": "enable",
			}
			cpusA, cpusB := deployAndGetCPUs(ctx, runtimeClass, workerRTNode, annotations, getter,
				containerConfig{name: "container-a", cpus: cpusPerContainer},
				containerConfig{name: "container-b", cpus: cpusPerContainer},
			)
			assertLoadBalancingDisabled(ctx, workerRTNode, cpusA, cpusB)
		})
		It("ignores a per-container CPU load-balancing annotation on a fractional-CPU container [apigroup:performance.openshift.io]", func(ctx context.Context) {
			annotations := map[string]string{
				"cpu-load-balancing.crio.io/container-b": "disable",
			}
			cpusA, cpusB := deployAndGetCPUs(ctx, runtimeClass, workerRTNode, annotations, getter,
				containerConfig{name: "container-a", cpus: cpusPerContainer},
				containerConfig{name: "container-b", cpus: fractionalCPURequest},
			)
			// container-b's cpuset is the shared pool, not a private CPU list
			overlap := cpusA.Intersection(cpusB)
			testlog.Infof("exclusive cpus %s, shared cpus %s, overlap %s", cpusA.String(), cpusB.String(), overlap.String())
			Expect(overlap.IsEmpty()).To(BeTrue(), "exclusive CPUs %s overlap the shared cpuset %s", cpusA.String(), cpusB.String())
			// Fractional-CPU container is not exclusive; annotation must be ignored.
			// Nothing should be disabled; both containers stay load-balanced.
			assertLoadBalancingDisabled(ctx, workerRTNode, cpuset.New(), cpusA.Union(cpusB))
		})

		It("applies multiple distinct per-container annotations in the same pod [apigroup:performance.openshift.io]", func(ctx context.Context) {
			annotations := map[string]string{
				"cpu-load-balancing.crio.io/container-a": "disable",
				"irq-load-balancing.crio.io/container-b": "disable",
			}
			cpusA, cpusB := deployAndGetCPUs(ctx, runtimeClass, workerRTNode, annotations, getter,
				containerConfig{name: "container-a", cpus: cpusPerContainer},
				containerConfig{name: "container-b", cpus: cpusPerContainer},
			)

			assertLoadBalancingDisabled(ctx, workerRTNode, cpusA, cpusB)
			if tuned.IsIRQBalancingGloballyDisabled(perContainerProfile) {
				testlog.Infof("skipping IRQ affinity check on %s: GloballyDisableIrqLoadBalancing already removes isolated CPUs from default_smp_affinity", workerRTNode.Name)
				return
			}
			assertIRQBalancingDisabled(ctx, workerRTNode, cpusB, cpusA)
		})
	})

	Context("Crio Annotations", Label(string(label.Tier0)), func() {
		var testpod *corev1.Pod
		var allTestpods map[types.UID]*corev1.Pod
		var busyCpusImage string
		var targetNode = &corev1.Node{}
		annotations := map[string]string{
			"cpu-load-balancing.crio.io": "disable",
			"cpu-quota.crio.io":          "disable",
		}
		BeforeAll(func() {
			var err error
			allTestpods = make(map[types.UID]*corev1.Pod)
			busyCpusImage = busyCpuImageEnv()
			cpuRequest := 2
			testpod = getTestPodWithAnnotations(annotations, smtLevel)
			// workaround for https://github.com/kubernetes/kubernetes/issues/107074
			// until https://github.com/kubernetes/kubernetes/pull/120661 lands
			unblockerPod := pods.GetTestPod() // any non-GU pod will suffice ...
			unblockerPod.Namespace = testutils.NamespaceTesting
			unblockerPod.Spec.NodeSelector = map[string]string{testutils.LabelHostname: workerRTNode.Name}
			err = testclient.DataPlaneClient.Create(context.TODO(), unblockerPod)
			Expect(err).ToNot(HaveOccurred())
			allTestpods[unblockerPod.UID] = unblockerPod
			time.Sleep(30 * time.Second) // let cpumanager reconcile loop catch up

			// It's possible that when this test runs the value of
			// defaultCpuNotInSchedulingDomains is empty if no gu pods are running
			defaultCpuNotInSchedulingDomains, err := getCPUswithLoadBalanceDisabled(ctx, workerRTNode)
			Expect(err).ToNot(HaveOccurred(), "Unable to fetch scheduling domains")
			if len(defaultCpuNotInSchedulingDomains) > 0 {
				pods, err := pods.GetPodsOnNode(context.TODO(), workerRTNode.Name)
				if err != nil {
					testlog.Warningf("Warning cannot list pods on %q: %v", workerRTNode.Name, err)
				} else {
					testlog.Infof("pods on %q BEGIN", workerRTNode.Name)
					for _, pod := range pods {
						testlog.Infof("- %s/%s %s", pod.Namespace, pod.Name, pod.UID)
					}
					testlog.Infof("pods on %q END", workerRTNode.Name)
				}
				Expect(defaultCpuNotInSchedulingDomains).To(BeEmpty(), "the test expects all CPUs within a scheduling domain when starting")
			}

			By("Starting the pod")
			testpod.Spec.NodeSelector = testutils.NodeSelectorLabels
			runtimeClass := components.GetComponentName(profile.Name, components.ComponentNamePrefix)
			testpod.Spec.RuntimeClassName = &runtimeClass
			testpod.Spec.Containers[0].Image = busyCpusImage
			testpod.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU] = resource.MustParse(fmt.Sprintf("%d", cpuRequest))

			if cpuRequest >= isolatedCPUSet.Size() {
				Skip(fmt.Sprintf("cpus request %d is greater than the available on the node as the isolated cpus are %d", cpuRequest, isolatedCPUSet.Size()))
			}

			err = testclient.DataPlaneClient.Create(context.TODO(), testpod)
			Expect(err).ToNot(HaveOccurred())
			testpod, err = pods.WaitForCondition(ctx, client.ObjectKeyFromObject(testpod), corev1.PodReady, corev1.ConditionTrue, 10*time.Minute)
			logEventsForPod(testpod)
			Expect(err).ToNot(HaveOccurred(), "failed to create guaranteed pod %v", testpod)
			allTestpods[testpod.UID] = testpod
			err = testclient.DataPlaneClient.Get(ctx, client.ObjectKey{Name: testpod.Spec.NodeName}, targetNode)
			Expect(err).ToNot(HaveOccurred(), "failed to fetch the node on which pod %v is running", testpod)
		})

		AfterAll(func() {
			for podUID, testpod := range allTestpods {
				testlog.Infof("deleting test pod %s/%s UID=%q", testpod.Namespace, testpod.Name, podUID)
				Expect(pods.DeleteAndSync(ctx, testclient.DataPlaneClient, testpod)).To(Succeed())
			}
		})

		Describe("cpuset controller", func() {
			It("[test_id:72080] Verify cpu affinity of container process matches with cpuset controller interface file cpuset.cpus", func() {
				cpusetCfg := &controller.CpuSet{}
				err := getter.Container(ctx, testpod, testpod.Spec.Containers[0].Name, cpusetCfg)
				Expect(err).ToNot(HaveOccurred())
				// Get cpus used by the container
				tasksetcmd := []string{"/bin/taskset", "-pc", "1"}
				testpodAffinity, err := pods.ExecCommandOnPod(testclient.K8sClient, testpod, testpod.Spec.Containers[0].Name, tasksetcmd)
				Expect(err).ToNot(HaveOccurred())
				podCpusStr := string(testpodAffinity)
				parts := strings.Split(strings.TrimSpace(podCpusStr), ":")
				testpodCpus := strings.TrimSpace(parts[1])
				testlog.Infof("%v pod is using %v cpus", testpod.Name, testpodCpus)
				podAffinityCpuset, err := cpuset.Parse(testpodCpus)
				Expect(err).ToNot(HaveOccurred(), "Unable to parse cpus %s used by %s pod", testpodCpus, testpod.Name)
				cgroupCpuset, err := cpuset.Parse(cpusetCfg.Cpus)
				Expect(err).ToNot(HaveOccurred(), "Unable to parse cpus from cgroups.cpuset")
				Expect(cgroupCpuset).To(Equal(podAffinityCpuset), "cpuset.cpus not matching the process affinity")
			})
		})
		Describe("Load Balancing Annotation", func() {
			It("[test_id:32646] cpus used by container should not be load balanced", func(ctx context.Context) {
				output, err := getPodCpus(testpod)
				Expect(err).ToNot(HaveOccurred(), "unable to fetch cpus used by testpod")
				podCpus, err := cpuset.Parse(output)
				Expect(err).ToNot(HaveOccurred(), "unable to parse cpuset used by pod")

				// Wait for kubelet's CPU Manager to reconcile cpusets before checking
				// scheduling domains (since on cgroupv1 all overlapping cgroups must be
				// updated). Without this sleep the check can flake.
				time.Sleep(1 * time.Minute)

				By("Getting the CPU scheduling flags")
				// After the testpod is started get the schedstat and check for cpus
				// not participating in scheduling domains.
				checkSchedulingDomains(ctx, targetNode, func(cpuIDs cpuset.CPUSet) error {
					if !podCpus.IsSubsetOf(cpuIDs) {
						return fmt.Errorf("pod CPUs NOT entirely part of cpus with load balance disabled: %v vs %v", podCpus, cpuIDs)
					}
					return nil
				}, 5*time.Minute, 5*time.Second, "checking scheduling domains with pod running")
			})

			It("[test_id:73382]cpuset.cpus.exclusive of kubepods.slice should be updated", func() {
				if !cgroupV2 {
					Skip("cpuset.cpus.exclusive is part of cgroupv2 interfaces")
				}
				cpusetCfg := &controller.CpuSet{}
				err := getter.Container(ctx, testpod, testpod.Spec.Containers[0].Name, cpusetCfg)
				Expect(err).ToNot(HaveOccurred())
				podCpuset, err := cpuset.Parse(cpusetCfg.Cpus)
				Expect(err).ToNot(HaveOccurred(), "Unable to parse pod cpus")
				kubepodsExclusiveCpus := fmt.Sprintf("%s/kubepods.slice/cpuset.cpus.exclusive", cgroupRoot)
				cmd := []string{"cat", kubepodsExclusiveCpus}
				out, err := nodes.ExecCommand(ctx, targetNode, cmd)
				Expect(err).ToNot(HaveOccurred())
				exclusiveCpus := testutils.ToString(out)
				exclusiveCpuset, err := cpuset.Parse(exclusiveCpus)
				Expect(err).ToNot(HaveOccurred(), "unable to parse cpuset.cpus.exclusive")
				Expect(podCpuset.Equals(exclusiveCpuset)).To(BeTrue())
			})
		})

		Describe("CPU Quota annotation", func() {
			It("[test_id:72079] CPU Quota interface files have correct values", func() {
				cpuCfg := &controller.Cpu{}
				err := getter.Container(ctx, testpod, testpod.Spec.Containers[0].Name, cpuCfg)
				Expect(err).ToNot(HaveOccurred())
				if cgroupV2 {
					Expect(cpuCfg.Quota).To(Equal("max"), "pod=%q, container=%q does not have quota set", client.ObjectKeyFromObject(testpod), testpod.Spec.Containers[0].Name)
				} else {
					Expect(cpuCfg.Quota).To(Equal("-1"), "pod=%q, container=%q does not have quota set", client.ObjectKeyFromObject(testpod), testpod.Spec.Containers[0].Name)
				}
			})

			It("[test_id: 72081] Verify cpu assigned to pod with quota disabled is not throttled", func() {
				cpuCfg := &controller.Cpu{}
				err := getter.Container(ctx, testpod, testpod.Spec.Containers[0].Name, cpuCfg)
				Expect(err).ToNot(HaveOccurred())
				Expect(cpuCfg.Stat["nr_throttled"]).To(Equal("0"), "cpu throttling not disabled on pod=%q, container=%q", client.ObjectKeyFromObject(testpod), testpod.Spec.Containers[0].Name)
			})
		})
	})

	Context("With Control plane schedule enabled", Label(string(label.CtrlPlaneSchedulable), string(label.OpenShift)), func() {
		var (
			profile          *performancev2.PerformanceProfile
			reservedCpus     string
			expectedCpuset   cpuset.CPUSet
			platformServices []string
		)

		BeforeAll(func() {
			By("Checking if control plane is schedulable")
			ok, err := cluster.IsControlPlaneSchedulable(context.TODO())
			Expect(err).ToNot(HaveOccurred(), "Unable to check if control plane is schedulable")
			if !ok {
				Skip("Skipping tests: Control planes are not schedulable")
			}

			By("Fetching performance profile")
			profile, err = profiles.GetByNodeLabels(testutils.NodeSelectorLabels)
			Expect(err).ToNot(HaveOccurred(), "Unable to fetch profile")
			Expect(profile.Spec.CPU.Reserved).ToNot(BeNil(), "Profile CPU Reserved field is nil")
			reservedCpus = string(*profile.Spec.CPU.Reserved)

			expectedCpuset, err = cpuset.Parse(reservedCpus)
			Expect(err).ToNot(HaveOccurred(), "Unable to parse reserved CPU set %s", reservedCpus)

			platformServices = []string{"systemd", "crio", "kubelet"}
		})

		It("[test_id: 83851] verify platform services are restricted to reserved cpus", Label(string(label.Tier0)), func() {
			By("Verifying platform services are restricted to reserved CPUs")
			for _, service := range platformServices {
				By(fmt.Sprintf("Checking CPU affinity for service: %s", service))
				verifyServiceCPUAffinity(service, expectedCpuset, workerRTNodes)
			}
		})

		It("[test_id: 83856] Verify cpu affinity of burstable pods are adjusted when guaranteed pods are created and removed on control plane node", Label(string(label.Tier0)), func() {
			var guPod, buPod *corev1.Pod

			By("Creating and starting guaranteed pod")
			guPod = makePod(ctx, &workerRTNodes[0], true)
			err = testclient.DataPlaneClient.Create(ctx, guPod)
			Expect(err).ToNot(HaveOccurred(), "Unable to create guaranteed pod")
			guPod, err = pods.WaitForCondition(ctx, client.ObjectKeyFromObject(guPod), corev1.PodReady, corev1.ConditionTrue, 10*time.Minute)
			Expect(err).ToNot(HaveOccurred())

			By("Getting cpuset configuration for guaranteed pod")
			guaranteedPodCpuset, err := getPodCpusetConfiguration(ctx, guPod, guPod.Spec.Containers[0].Name, getter)
			Expect(err).ToNot(HaveOccurred())

			By("Creating and starting burstable pod on the same node")
			buPod = makePod(ctx, &workerRTNodes[0], false)
			buPod.Spec.NodeSelector = map[string]string{testutils.LabelHostname: guPod.Spec.NodeName}
			buPod.Spec.Containers[0].Resources = corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("200Mi"),
					corev1.ResourceCPU:    resource.MustParse("500m"),
				},
			}
			err = testclient.DataPlaneClient.Create(ctx, buPod)
			Expect(err).ToNot(HaveOccurred(), "Unable to create burstable pod")
			buPod, err = pods.WaitForCondition(ctx, client.ObjectKeyFromObject(buPod), corev1.PodReady, corev1.ConditionTrue, 10*time.Minute)
			Expect(err).ToNot(HaveOccurred())

			By("Getting cpuset configuration for burstable pod")
			burstablePodCpuset, err := getPodCpusetConfiguration(ctx, buPod, buPod.Spec.Containers[0].Name, getter)
			Expect(err).ToNot(HaveOccurred())

			By("Verifying that guaranteed pod cpuset is not a subset of burstable pod cpuset")
			Expect(guaranteedPodCpuset.IsSubsetOf(burstablePodCpuset)).ToNot(BeTrue())

			defer func() {
				if guPod != nil {
					testlog.Infof("deleting pod %q", guPod.Name)
					Expect(pods.DeleteAndSync(ctx, testclient.DataPlaneClient, guPod)).To(Succeed())
				}
				if buPod != nil {
					testlog.Infof("deleting pod %q", buPod.Name)
					Expect(pods.DeleteAndSync(ctx, testclient.DataPlaneClient, buPod)).To(Succeed())
				}
			}()
		})
	})

	Context("Check exec-cpu-affinity feature", func() {
		When("exec-cpu-affinity is enabled (default in PP)", func() {
			BeforeEach(func() {
				By("Checking if exec-cpu-affinity is enabled by default in the profile")
				profile, err := profiles.GetByNodeLabels(testutils.NodeSelectorLabels)
				Expect(err).ToNot(HaveOccurred(), "Failed to get performance profile")
				Expect(profile).ToNot(BeNil(), "Failed to get performance profile")
				val, ok := profile.Annotations[performancev2.PerformanceProfileExecCPUAffinityAnnotation]
				if ok {
					Expect(val).NotTo(Equal(performancev2.PerformanceProfileExecCPUAffinityDisable), "exec-cpu-affinity is disabled in the profile")
				}
			})

			DescribeTable(
				"should pin exec process to specific CPU dedicated to the container", func(qos corev1.PodQOSClass, containersResources []corev1.ResourceList) {
					By("Creating the test pod")
					isolatedCpus, err := cpuset.Parse(string(*profile.Spec.CPU.Isolated))
					Expect(err).ToNot(HaveOccurred(), "Failed to parse isolated CPUs")
					switch qos {
					case corev1.PodQOSGuaranteed:
						totalPodCpus := resources.TotalCPUsRoundedUp(containersResources)
						if isolatedCpus.Size() < totalPodCpus {
							Skip("Skipping test: Insufficient isolated CPUs")
						}
					case corev1.PodQOSBurstable:
						maxPodCpus := resources.MaxCPURequestsRoundedUp(containersResources)
						if isolatedCpus.Size() < maxPodCpus {
							Skip("Skipping test: Insufficient isolated CPUs")
						}
					case corev1.PodQOSBestEffort:
						testlog.Info("test best-effort pod")
					default:
						Fail("Invalid QoS class")
					}

					testPod, err := pods.MakePodWithResources(workerRTNode.Name, qos, containersResources)
					Expect(err).ToNot(HaveOccurred(), "Failed to make test pod")
					Expect(testclient.DataPlaneClient.Create(ctx, testPod)).To(Succeed(), "Failed to create test pod")
					DeferCleanup(func() {
						Expect(pods.DeleteAndSync(ctx, testclient.DataPlaneClient, testPod)).To(Succeed())
					})

					testPod, err = pods.WaitForCondition(ctx, client.ObjectKeyFromObject(testPod), corev1.PodReady, corev1.ConditionTrue, 5*time.Minute)
					Expect(err).ToNot(HaveOccurred())

					cpusetCfg := &controller.CpuSet{}
					for _, container := range testPod.Spec.Containers {
						/*
							we need to verify the below scenarios:
							1. non gu pod -> exec process will be pinned to any CPU
							2. gu pods:
								2.1 containers requesting whole CPUs -> exec process is pinned to the FIRST ISOLATED CPU
								2.2 containers requesting fractional CPUs -> exec process is pinned to ANY CPU
						*/

						isExclusiveCPURequest := false
						retries := 1

						if qos == corev1.PodQOSGuaranteed {
							milliCPU := container.Resources.Requests.Cpu().MilliValue()
							isExclusiveCPURequest = (milliCPU % 1000) == 0
						}

						if !isExclusiveCPURequest {
							testlog.Infof("exec process should be pinned to any CPU of the isolated set")
						}

						By(fmt.Sprintf("Collect comparable data for container %s", container.Name))
						Expect(getter.Container(ctx, testPod, container.Name, cpusetCfg)).To(Succeed(), "Failed to get cpuset config for test pod container %s", container.Name)

						cpusList, err := cpuset.Parse(cpusetCfg.Cpus)
						Expect(err).ToNot(HaveOccurred(), "Failed to parse cpuset config for test pod container %s", container.Name)
						Expect(cpusList.Size()).ToNot(BeZero())
						// assumes no shared configured in this suite
						firstExclusiveCPU := cpusList.List()[0]
						testlog.Infof("first exclusive CPU: %d, all exclusive CPUs: %s", firstExclusiveCPU, cpusList.String())

						// try high enough times to ensure that even with low cpus count, the functionality is preserved
						if isExclusiveCPURequest {
							cpuRequest := container.Resources.Requests.Name(corev1.ResourceCPU, resource.DecimalSI).Value()
							// The concept of retries is to avoid false positives on first check.
							// especially when the number of allowed cpus is low, the possibility to
							// choose the correct (first) CPU is anyway high; with retries we ensure
							// that even with this high possibility, retrying many times still gives
							// us the correct result.
							// the formula is to start with 5 retries (`oc exec` entries to the container)
							// for CPUset of size 2, and reduce that when the number is higher, down
							// to 1 retry minimum.
							retries = int(math.Ceil(float64(10) / float64(cpuRequest)))
						}

						testlog.Infof("expected CPU affinity: pinToFirstCPU: %t, retries: %d", isExclusiveCPURequest, retries)

						// Sample the pinned CPU multiple times per run to ensure the process stays pinned (not a single racy snapshot).
						// Field 39 in /proc/<pid>/stat is the processor number.
						// See proc_pid_stat(5): https://man7.org/linux/man-pages/man5/proc_pid_stat.5.html
						const samplesPerRun = 5
						const sampleIntervalSec = 1
						cmd := []string{"/bin/bash", "-c", fmt.Sprintf(
							"sleep 15 & SLPID=$!; sleep 0.5; for ((i=1;i<=%d;i++)); do awk '{print $39}' /proc/$SLPID/stat; sleep %d; done",
							samplesPerRun, sampleIntervalSec)}
						execProcessCPUSamples := make([][]int, retries)
						g, _ := errgroup.WithContext(ctx)
						for i := 0; i < retries; i++ {
							idx := i
							g.Go(func() error {
								output, err := pods.ExecCommandOnPod(testclient.K8sClient, testPod, container.Name, cmd)
								if err != nil {
									return fmt.Errorf("exec command failed for run %d: %w", idx, err)
								}
								strout := strings.TrimSpace(string(output))
								testlog.Infof("entry %d: exec command output (samples): \n%s", idx, strout)
								var samples []int
								for _, line := range strings.Split(strout, "\n") {
									line = strings.TrimSpace(line)
									if line == "" {
										continue
									}
									cpu, err := strconv.Atoi(line)
									if err != nil {
										return fmt.Errorf("entry %d: failed to parse processor number from %q: %w", idx, line, err)
									}
									samples = append(samples, cpu)
								}
								if len(samples) == 0 {
									return fmt.Errorf("entry %d: no valid samples", idx)
								}
								if len(samples) < samplesPerRun {
									testlog.Warningf("entry %d: got %d/%d samples (process may have exited early)", idx, len(samples), samplesPerRun)
								}
								execProcessCPUSamples[idx] = samples
								return nil
							})
						}
						Expect(g.Wait()).ToNot(HaveOccurred(), "One or more exec commands failed")
						for i := 0; i < retries; i++ {
							testlog.Infof("process samples of entry %d: %v", i, execProcessCPUSamples[i])
							for _, cpu := range execProcessCPUSamples[i] {
								if isExclusiveCPURequest {
									Expect(cpu).To(Equal(firstExclusiveCPU), "Exec process CPU is not the first exclusive CPU")
								} else {
									Expect(cpusList.Contains(cpu)).To(BeTrue(), "Exec process CPU %d is not part of the cpuset: %s", cpu, cpusList.String())
								}
							}
						}
					}
				},
				Entry("guaranteed pod with mixed containers, exec process can be pinned to any CPU for container requesting fractional CPUs, and to the first CPU for container requesting exclusive CPUs",
					corev1.PodQOSGuaranteed,
					[]corev1.ResourceList{
						{ // cnt1 resources
							corev1.ResourceCPU:    resource.MustParse("2"),
							corev1.ResourceMemory: resource.MustParse("200Mi"),
						},
						{ // cnt2 resources
							corev1.ResourceCPU:    resource.MustParse("1300m"),
							corev1.ResourceMemory: resource.MustParse("200Mi"),
						},
					}),
				Entry("best-effort pod with shared CPU request, exec process can be pinned to any CPU ",
					corev1.PodQOSBestEffort,
					[]corev1.ResourceList{
						//cnt1 resources
						{},
					}),
				Entry("burstable pod with shared CPU request, exec process can be pinned to any CPU ",
					corev1.PodQOSBurstable,
					[]corev1.ResourceList{
						{
							corev1.ResourceCPU:    resource.MustParse("2"),
							corev1.ResourceMemory: resource.MustParse("100Mi"),
						},
					}),
			)
		})
	})
})

func makePod(ctx context.Context, workerRTNode *corev1.Node, guaranteed bool) *corev1.Pod {
	testPod := pods.GetTestPod()
	testPod.Namespace = testutils.NamespaceTesting
	testPod.Spec.NodeSelector = map[string]string{testutils.LabelHostname: workerRTNode.Name}
	if guaranteed {
		testPod.Spec.Containers[0].Resources = corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: resource.MustParse("200Mi"),
			},
		}
	}
	profile, _ := profiles.GetByNodeLabels(testutils.NodeSelectorLabels)
	runtimeClass := components.GetComponentName(profile.Name, components.ComponentNamePrefix)
	testPod.Spec.RuntimeClassName = &runtimeClass
	return testPod
}

func checkForWorkloadPartitioning(ctx context.Context) bool {
	// Look for the correct Workload Partition annotation in
	// a crio configuration file on the target node
	By("Check for Workload Partitioning enabled")
	cmd := []string{
		"chroot",
		"/rootfs",
		"/bin/bash",
		"-c",
		"echo CHECK ; /bin/grep -rEo 'activation_annotation.*target\\.workload\\.openshift\\.io/management.*' /etc/crio/crio.conf.d/ || true",
	}
	out, err := nodes.ExecCommand(ctx, workerRTNode, cmd)
	Expect(err).ToNot(HaveOccurred(), "Unable to check cluster for Workload Partitioning enabled")
	output := testutils.ToString(out)
	re := regexp.MustCompile(`activation_annotation.*target\.workload\.openshift\.io/management.*`)
	return re.MatchString(fmt.Sprint(output))
}

func checkPodHTSiblings(ctx context.Context, testpod *corev1.Pod) bool {
	By("Get test pod CPU list")
	containerID, err := pods.GetContainerIDByName(testpod, "test")
	Expect(err).ToNot(HaveOccurred(), "Unable to get pod containerID")

	cmd := []string{
		"chroot",
		"/rootfs",
		"/bin/bash",
		"-c",
		fmt.Sprintf("/bin/crictl inspect %s | /bin/jq -r '.info.runtimeSpec.linux.resources.cpu.cpus'", containerID),
	}
	node, err := nodes.GetByName(testpod.Spec.NodeName)
	Expect(err).ToNot(HaveOccurred(), "failed to get node %q", testpod.Spec.NodeName)
	Expect(testpod.Spec.NodeName).ToNot(BeEmpty(), "testpod %s/%s still pending - no nodeName set", testpod.Namespace, testpod.Name)
	out, err := nodes.ExecCommand(ctx, node, cmd)
	Expect(err).ToNot(HaveOccurred(), "Unable to crictl inspect containerID %q", containerID)
	output := testutils.ToString(out)
	podcpus, err := cpuset.Parse(strings.Trim(output, "\n"))
	Expect(err).ToNot(
		HaveOccurred(), "Unable to cpuset.Parse pod allocated cpu set from output %s", output)
	testlog.Infof("Test pod CPU list: %s", podcpus.String())

	// aggregate cpu sibling paris from the host based on the cpus allocated to the pod
	By("Get host cpu siblings for pod cpuset")
	hostHTSiblingPaths := strings.Builder{}
	for _, cpuNum := range podcpus.List() {
		_, err = fmt.Fprintf(
			&hostHTSiblingPaths,
			" /sys/devices/system/cpu/cpu%d/topology/thread_siblings_list", cpuNum,
		)
		Expect(err).ToNot(HaveOccurred(), "Build.Write failed to add dir path string?")
	}
	cmd = []string{
		"chroot",
		"/rootfs",
		"/bin/bash",
		"-c",
		fmt.Sprintf("/bin/cat %s | /bin/sort -u", hostHTSiblingPaths.String()),
	}
	out, err = nodes.ExecCommand(ctx, workerRTNode, cmd)
	Expect(err).ToNot(
		HaveOccurred(),
		"Unable to read host thread_siblings_list files",
	)
	output = testutils.ToString(out)

	// output is newline separated. Convert to cpulist format by replacing internal "\n" chars with ","
	hostHTSiblings := strings.ReplaceAll(
		strings.Trim(fmt.Sprint(output), "\n"), "\n", ",",
	)

	hostcpus, err := cpuset.Parse(hostHTSiblings)
	Expect(err).ToNot(HaveOccurred(), "Unable to parse host cpu HT siblings: %s", hostHTSiblings)
	By(fmt.Sprintf("Host CPU sibling set from querying for pod cpus: %s", hostcpus.String()))

	// pod cpu list should have the same siblings as the host for the same cpus
	return hostcpus.Equals(podcpus)
}

func startHTtestPod(ctx context.Context, cpuCount int) *corev1.Pod {
	var testpod *corev1.Pod

	annotations := map[string]string{}
	testpod = getTestPodWithAnnotations(annotations, cpuCount)
	testpod.Namespace = testutils.NamespaceTesting

	By(fmt.Sprintf("Creating test pod with %d cpus", cpuCount))
	testlog.Info(pods.DumpResourceRequirements(testpod))
	err := testclient.DataPlaneClient.Create(ctx, testpod)
	Expect(err).ToNot(HaveOccurred())
	testpod, err = pods.WaitForCondition(ctx, client.ObjectKeyFromObject(testpod), corev1.PodReady, corev1.ConditionTrue, 10*time.Minute)
	logEventsForPod(testpod)
	Expect(err).ToNot(HaveOccurred(), "Start pod failed")
	// Sanity check for QoS Class == Guaranteed
	Expect(testpod.Status.QOSClass).To(Equal(corev1.PodQOSGuaranteed),
		"Test pod does not have QoS class of Guaranteed")
	return testpod
}

func isSMTAlignmentError(pod *corev1.Pod) bool {
	re := regexp.MustCompile(`SMT.*Alignment.*Error`)
	return re.MatchString(pod.Status.Reason)
}

func getStressPod(nodeName string, cpus int) *corev1.Pod {
	cpuCount := fmt.Sprintf("%d", cpus)
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "test-cpu-",
			Labels: map[string]string{
				"test": "",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:  "stress-test",
					Image: images.Test(),
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse(cpuCount),
							corev1.ResourceMemory: resource.MustParse("1Gi"),
						},
					},
					Command: []string{"/usr/bin/stresser"},
					Args:    []string{"-cpus", cpuCount},
				},
			},
			NodeSelector: map[string]string{
				testutils.LabelHostname: nodeName,
			},
		},
	}
}

func promotePodToGuaranteed(pod *corev1.Pod) *corev1.Pod {
	for idx := 0; idx < len(pod.Spec.Containers); idx++ {
		cnt := &pod.Spec.Containers[idx] // shortcut
		if cnt.Resources.Limits == nil {
			cnt.Resources.Limits = make(corev1.ResourceList)
		}
		for resName, resQty := range cnt.Resources.Requests {
			cnt.Resources.Limits[resName] = resQty
		}
	}
	return pod
}

func getTestPodWithProfileAndAnnotations(perfProf *performancev2.PerformanceProfile, annotations map[string]string, cpus int) *corev1.Pod {
	testpod := pods.GetTestPod()
	if len(annotations) > 0 {
		testpod.Annotations = annotations
	}
	testpod.Namespace = testutils.NamespaceTesting

	cpuCount := fmt.Sprintf("%d", cpus)

	resCpu := resource.MustParse(cpuCount)
	resMem := resource.MustParse("256Mi")

	// change pod resource requirements, to change the pod QoS class to guaranteed
	testpod.Spec.Containers[0].Resources = corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resCpu,
			corev1.ResourceMemory: resMem,
		},
	}

	if perfProf != nil {
		runtimeClassName := components.GetComponentName(perfProf.Name, components.ComponentNamePrefix)
		testpod.Spec.RuntimeClassName = &runtimeClassName
	}

	return testpod
}

func getTestPodWithAnnotations(annotations map[string]string, cpus int) *corev1.Pod {
	testpod := getTestPodWithProfileAndAnnotations(profile, annotations, cpus)

	testpod.Spec.NodeSelector = map[string]string{testutils.LabelHostname: workerRTNode.Name}

	return testpod
}

func cpuSpecToString(cpus *performancev2.CPU) (string, error) {
	if cpus == nil {
		return "", fmt.Errorf("performance CPU field is nil")
	}
	sb := strings.Builder{}
	if cpus.Reserved != nil {
		_, err := fmt.Fprintf(&sb, "reserved=[%s]", *cpus.Reserved)
		if err != nil {
			return "", err
		}
	}
	if cpus.Isolated != nil {
		_, err := fmt.Fprintf(&sb, " isolated=[%s]", *cpus.Isolated)
		if err != nil {
			return "", err
		}
	}
	if cpus.BalanceIsolated != nil {
		_, err := fmt.Fprintf(&sb, " balanceIsolated=%t", *cpus.BalanceIsolated)
		if err != nil {
			return "", err
		}
	}
	return sb.String(), nil
}

func logEventsForPod(testPod *corev1.Pod) {
	evs, err := events.GetEventsForObject(testclient.DataPlaneClient, testPod.Namespace, testPod.Name, string(testPod.UID))
	if err != nil {
		testlog.Error(err)
	}
	for _, event := range evs.Items {
		testlog.Warningf("-> %s %s %s", event.Action, event.Reason, event.Message)
	}
}

// getCPUswithLoadBalanceDisabled Return cpus which are not in any scheduling domain
func getCPUswithLoadBalanceDisabled(ctx context.Context, targetNode *corev1.Node) ([]string, error) {
	cmd := []string{"/bin/bash", "-c", "cat /proc/schedstat"}
	out, err := nodes.ExecCommand(ctx, targetNode, cmd)
	if err != nil {
		return nil, err
	}
	schedstatData := testutils.ToString(out)

	info, err := schedstat.ParseData(strings.NewReader(schedstatData))
	if err != nil {
		return nil, err
	}

	cpusWithoutDomain := []string{}
	for _, cpu := range info.GetCPUs() {
		doms, ok := info.GetDomains(cpu)
		if !ok {
			return nil, fmt.Errorf("unknown cpu: %v", cpu)
		}
		if len(doms) > 0 {
			continue
		}
		cpusWithoutDomain = append(cpusWithoutDomain, cpu)
	}

	return cpusWithoutDomain, nil
}

// getPodCpus return cpus used based on taskset
func getPodCpus(testpod *corev1.Pod) (string, error) {
	tasksetcmd := []string{"taskset", "-pc", "1"}
	testpodCpusByte, err := pods.ExecCommandOnPod(testclient.K8sClient, testpod, testpod.Spec.Containers[0].Name, tasksetcmd)
	if err != nil {
		return "", err
	}
	testpodCpusStr := string(testpodCpusByte)
	parts := strings.Split(strings.TrimSpace(testpodCpusStr), ":")
	cpus := strings.TrimSpace(parts[1])
	return cpus, err
}

// checkSchedulingDomains polls until testFunc succeeds against set of cpus
// that currently have load balancing disabled
func checkSchedulingDomains(ctx context.Context, workerRTNode *corev1.Node, testFunc func(cpuset.CPUSet) error, timeout, polling time.Duration, errMsg string) {
	pollCtx, cancel := context.WithTimeout(ctx, timeout+cpuManagerCommandGracePeriod)
	defer cancel()
	Eventually(func() error {
		disabled, err := disabledCPUSet(pollCtx, workerRTNode)
		if err != nil {
			return err
		}
		testlog.Infof("cpus with load balancing disabled are: %s", disabled.String())
		return testFunc(disabled)
	}).WithTimeout(timeout).WithPolling(polling).ShouldNot(HaveOccurred(), errMsg)
}

// disabledCPUSet returns the CPU set absent from every scheduling domain.
func disabledCPUSet(ctx context.Context, node *corev1.Node) (cpuset.CPUSet, error) {
	names, err := getCPUswithLoadBalanceDisabled(ctx, node)
	if err != nil {
		return cpuset.CPUSet{}, fmt.Errorf("Unable to fetch CPUs with load balancing disabled: %w", err)
	}
	ids, err := schedstat.MakeCPUIDListFromCPUList(names)
	if err != nil {
		return cpuset.CPUSet{}, err
	}
	return cpuset.New(ids...), nil
}

// busyCpuImageEnv return busycpus image used for crio quota annotations test
// This is required for running tests on disconnected environment where images are mirrored
// in private registries.
func busyCpuImageEnv() string {
	qeImageRegistry, ok := os.LookupEnv("IMAGE_REGISTRY")
	if !ok {
		qeImageRegistry = "quay.io/ocp-edge-qe/"
	}

	busyCpusImage, ok := os.LookupEnv("BUSY_CPUS_IMAGE")
	if !ok {
		busyCpusImage = "busycpus"
	}

	return fmt.Sprintf("%s%s", qeImageRegistry, busyCpusImage)
}

// getPodCpusetConfiguration gets the cpuset configuration for a pod
func getPodCpusetConfiguration(ctx context.Context, pod *corev1.Pod, containerName string, getter cgroup.ControllersGetter) (cpuset.CPUSet, error) {
	cpusetCfg := &controller.CpuSet{}
	err := getter.Container(ctx, pod, containerName, cpusetCfg)
	if err != nil {
		return cpuset.CPUSet{}, err
	}
	return cpuset.Parse(cpusetCfg.Cpus)
}

// verifyServiceCPUAffinity verifies that a service is restricted to reserved CPUs
func verifyServiceCPUAffinity(service string, expectedCpuset cpuset.CPUSet, targetNodes []corev1.Node) {
	for _, ctrlPlaneNode := range targetNodes {
		By(fmt.Sprintf("Checking service %s on node %s", service, ctrlPlaneNode.Name))

		// Get service PID
		cmd := []string{"pidof", service}
		pidInBytes, err := nodes.ExecCommand(context.TODO(), &ctrlPlaneNode, cmd)
		Expect(err).ToNot(HaveOccurred(), "unable to fetch pid of service %s on node %s", service, ctrlPlaneNode.Name)
		pid := strings.TrimSpace(string(pidInBytes))
		Expect(pid).ToNot(BeEmpty(), "PID for service %s on node %s is empty", service, ctrlPlaneNode.Name)

		// Get CPU affinity
		tasksetCmd := []string{"taskset", "-pc", pid}
		out, err := nodes.ExecCommand(context.TODO(), &ctrlPlaneNode, tasksetCmd)
		Expect(err).ToNot(HaveOccurred(), "unable to get CPU affinity for service %s on node %s", service, ctrlPlaneNode.Name)

		testlog.TaggedInfof("Info", "Affinity of %s service with pid %s on node %s is %s", service, pid, ctrlPlaneNode.Name, string(out))

		// Parse CPU affinity
		output := testutils.ToString(out)
		tasksetOutput := strings.Split(strings.TrimSpace(output), ":")
		cpus := strings.TrimSpace(tasksetOutput[1])
		serviceCpuset, err := cpuset.Parse(cpus)
		Expect(err).ToNot(HaveOccurred(), "unable to parse CPU set %s for service %s", cpus, service)

		// Verify CPU affinity matches expected reserved CPUs
		Expect(serviceCpuset.Equals(expectedCpuset)).To(BeTrue(),
			"Service %s on node %s is not isolated to reserved cpus. Expected: %s, Got: %s",
			service, ctrlPlaneNode.Name, expectedCpuset.String(), serviceCpuset.String())
	}
}

// isPodReady checks if the pod is in ready state
func isPodReady(pod *corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// parseTasksetOutput parses the taskset output and returns the CPU set
func parseTasksetOutput(output []byte) (cpuset.CPUSet, error) {
	affinityStr := testutils.ToString(output)
	parts := strings.Split(strings.TrimSpace(affinityStr), ":")
	if len(parts) < 2 {
		return cpuset.CPUSet{}, fmt.Errorf("invalid taskset output format: %s", affinityStr)
	}
	return cpuset.Parse(strings.TrimSpace(parts[1]))
}

func getTunedPodAffinity(ctx context.Context, workerRTNode *corev1.Node) (cpuset.CPUSet, error) {
	GinkgoHelper()
	tunedPod := nodes.TunedForNode(workerRTNode, false)
	if tunedPod == nil || len(tunedPod.Spec.Containers) == 0 {
		return cpuset.New(), fmt.Errorf("tuned pod or container spec not found on node %s", workerRTNode)
	}
	ctnName, err := pods.GetContainerIDByName(tunedPod, tunedPod.Spec.Containers[0].Name)
	if err != nil {
		return cpuset.New(), fmt.Errorf("failed to get tuned container: %v", err)
	}
	pid, err := nodes.ContainerPid(ctx, workerRTNode, ctnName)
	if err != nil {
		return cpuset.New(), fmt.Errorf("failed to get tuned pid: %v", err)
	}
	taskSetcmd := []string{"taskset", "-pc", pid}
	taskSetOutput, err := nodes.ExecCommand(ctx, workerRTNode, taskSetcmd)
	if err != nil {
		return cpuset.New(), fmt.Errorf("Unable to get taskset output: %v", err)
	}
	ctnCpuset, err := parseTasksetOutput(taskSetOutput)
	return ctnCpuset, err
}

func expectedInfraPodAffinity(ctx context.Context, node *corev1.Node, reservedCPUSet cpuset.CPUSet) (cpuset.CPUSet, error) {
	GinkgoHelper()
	var strictReservationPolicy string
	kubeletConfig, err := nodes.GetKubeletConfig(ctx, workerRTNode)
	if err != nil {
		return cpuset.New(), fmt.Errorf("Unable to fetch kubelet config: %v", err)
	}
	if kubeletConfig != nil && kubeletConfig.CPUManagerPolicyOptions != nil {
		strictReservationPolicy = kubeletConfig.CPUManagerPolicyOptions["strict-cpu-reservation"]
	}
	if checkForWorkloadPartitioning(ctx) || strictReservationPolicy == "true" {
		testlog.Info("WP or strict-cpu-reservation enabled → expecting reserved CPUs")
		return reservedCPUSet, nil
	}
	availableCPUSet, err := nodes.CpuManagerCpuSet(ctx, node)
	if err != nil {
		return cpuset.New(), fmt.Errorf("unable to get CPU manager state: %w", err)
	}
	testlog.Infof("Available CPUs from CPU manager: %s", availableCPUSet.String())
	return availableCPUSet, nil
}

func newPerContainerTestPod(namespace, runtimeClass, nodeName string, annotations map[string]string, containers ...containerConfig) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "test-percontainer-",
			Namespace:    namespace,
			Annotations:  annotations,
			Labels:       map[string]string{"name": "cpu-load-balance"},
		},
	}
	mem := resource.MustParse(guaranteedMemoryRequest)
	for _, c := range containers {
		cpu := resource.MustParse(c.cpus)
		pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{
			Name:    c.name,
			Image:   images.Test(),
			Command: []string{"sleep", "inf"},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: cpu, corev1.ResourceMemory: mem},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: cpu, corev1.ResourceMemory: mem},
			},
		})
	}
	pod.Spec.NodeName = nodeName
	pod.Spec.NodeSelector = map[string]string{testutils.LabelHostname: nodeName}
	pod.Spec.RuntimeClassName = &runtimeClass
	return pod
}

// assertLoadBalancingDisabled verifies disabledTarget CPUs are absent from scheduling domains
// while enabledTarget CPUs remain present
func assertLoadBalancingDisabled(ctx context.Context, node *corev1.Node, disabledTarget, enabledTarget cpuset.CPUSet) {
	testlog.Infof("expect load balancing disabled on %s and enabled on %s on node %s", disabledTarget.String(), enabledTarget.String(), node.Name)
	checkSchedulingDomains(ctx, node, func(disabled cpuset.CPUSet) error {
		if !disabledTarget.IsSubsetOf(disabled) {
			testlog.Infof("cpus %s are not all in the load-balance-disabled set %s on node %s", disabledTarget.String(), disabled.String(), node.Name)
			return fmt.Errorf("expected CPUs %s to have load balancing disabled, disabled set: %s", disabledTarget.String(), disabled.String())
		}
		overlap := enabledTarget.Intersection(disabled)
		if overlap.IsEmpty() {
			return nil
		}
		testlog.Infof("cpus %s were expected to stay load balanced but are disabled", overlap.String())
		return fmt.Errorf("expected CPUs %s to remain load balanced, disabled set: %s", enabledTarget.String(), disabled.String())
	}, cpuManagerReconcileTimeout, cpuManagerReconcilePoll, "per-container CPU load balancing state did not match expectation")
}

// assertIRQBalancingDisabled verifies disabledTarget CPUs are cleared from default_smp_affinity
// while enabledTarget CPUs remain set.
func assertIRQBalancingDisabled(ctx context.Context, node *corev1.Node, disabledTarget, enabledTarget cpuset.CPUSet) {
	testlog.Infof("expect CPUs %s removed from default_smp_affinity and %s kept on node %s", disabledTarget.String(), enabledTarget.String(), node.Name)
	pollCtx, cancel := context.WithTimeout(ctx, cpuManagerReconcileTimeout+cpuManagerCommandGracePeriod)
	defer cancel()
	Eventually(func() error {
		affinity, err := nodes.GetDefaultSmpAffinitySet(pollCtx, node)
		if err != nil {
			return err
		}
		removed := disabledTarget.Intersection(affinity)
		if !removed.IsEmpty() {
			testlog.Infof("cpus %s still in default_smp_affinity %s", removed.String(), affinity.String())
			return fmt.Errorf("expected CPUs %s removed from default_smp_affinity %s", disabledTarget.String(), affinity.String())
		}
		if enabledTarget.IsSubsetOf(affinity) {
			return nil
		}
		testlog.Infof("cpus %s missing from default_smp_affinity %s", enabledTarget.String(), affinity.String())
		return fmt.Errorf("expected CPUs %s present in default_smp_affinity %s", enabledTarget.String(), affinity.String())
	}).WithTimeout(cpuManagerReconcileTimeout).WithPolling(cpuManagerReconcilePoll).Should(Succeed(), "IRQ balancing did not match the expected per-container CPU sets on node %s", node.Name)
}

// deployAndGetCPUs creates a two-container pod pinned to node, waits until both
// container cpusets are published, and returns those sets in containers order
// Cleanup deletes the pod and polls until the CPU Manager and irqbalance have
// restored the CPUs this pod used
func deployAndGetCPUs(ctx context.Context,
	runtimeClass string,
	node *corev1.Node,
	annotations map[string]string,
	getter cgroup.ControllersGetter,
	containers ...containerConfig,
) (cpuset.CPUSet, cpuset.CPUSet) {
	GinkgoHelper()
	var cpusA, cpusB cpuset.CPUSet
	var cpusetsCaptured bool
	Expect(node).ToNot(BeNil(), "a node is required for the per-container test pod")
	Expect(containers).To(HaveLen(2), "expected exactly two containers in the per-container test pod")
	testlog.Infof("deploying per-container pod on %s runtimeClass %s annotations %v containers %s=%s %s=%s",
		node.Name, runtimeClass, annotations, containers[0].name, containers[0].cpus, containers[1].name, containers[1].cpus)
	baselineDisabled, err := disabledCPUSet(ctx, node)
	Expect(err).ToNot(HaveOccurred(), "failed to capture baseline scheduling domains on node %s", node.Name)
	baselineAffinity, err := nodes.GetDefaultSmpAffinitySet(ctx, node)
	Expect(err).ToNot(HaveOccurred(), "failed to capture baseline IRQ affinity on node %s", node.Name)
	testlog.Infof("baseline on %s: load-balance-disabled %s, default_smp_affinity %s", node.Name, baselineDisabled.String(), baselineAffinity.String())
	pod := newPerContainerTestPod(testutils.NamespaceTesting, runtimeClass, node.Name, annotations, containers...)
	Expect(testclient.DataPlaneClient.Create(ctx, pod)).To(Succeed(), "failed to create per-container test pod %s/%s", pod.Namespace, pod.GenerateName)
	testlog.Infof("created pod %s/%s pinned to %s", pod.Namespace, pod.Name, node.Name)
	DeferCleanup(func() {
		// The spec context is canceled before cleanup runs.
		restorePerContainerNodeState(context.Background(), node, pod, cpusA.Union(cpusB), cpusetsCaptured, baselineDisabled, baselineAffinity)
	})

	readyPod, err := pods.WaitForCondition(ctx, client.ObjectKeyFromObject(pod), corev1.PodReady, corev1.ConditionTrue, 5*time.Minute)
	logEventsForPod(readyPod)
	Expect(err).ToNot(HaveOccurred(), "per-container test pod %s/%s did not become Ready", pod.Namespace, pod.Name)
	Expect(readyPod.Spec.NodeName).To(Equal(node.Name), "per-container test pod %s/%s was scheduled to an unexpected node", readyPod.Namespace, readyPod.Name)
	Eventually(func() error {
		var err error
		cpusA, err = getPodCpusetConfiguration(ctx, readyPod, containers[0].name, getter)
		if err != nil {
			return err
		}
		cpusB, err = getPodCpusetConfiguration(ctx, readyPod, containers[1].name, getter)
		if err != nil {
			return err
		}
		if !cpusA.IsEmpty() && !cpusB.IsEmpty() {
			return nil
		}
		testlog.Infof("waiting for cpusets: %s=%s %s=%s", containers[0].name, cpusA.String(), containers[1].name, cpusB.String())
		return fmt.Errorf("container cpusets are not published yet")
	}).WithTimeout(cpuManagerReconcileTimeout).WithPolling(cpuManagerReconcilePoll).Should(Succeed(), "container cpusets were not published for pod %s/%s", pod.Namespace, pod.Name)
	cpusetsCaptured = true
	testlog.Infof("assigned cpus %s=%s %s=%s", containers[0].name, cpusA.String(), containers[1].name, cpusB.String())
	return cpusA, cpusB
}

// restorePerContainerNodeState deletes the pod and polls until its CPUs are back
// in scheduling domains and their default_smp_affinity membership matches the
// snapshot taken before the pod was created.
func restorePerContainerNodeState(ctx context.Context, node *corev1.Node, pod *corev1.Pod, released cpuset.CPUSet, cpusetsCaptured bool, baselineDisabled, baselineAffinity cpuset.CPUSet) {
	GinkgoHelper()
	testlog.Infof("deleting pod %s/%s and waiting for cpu-manager to release %s", pod.Namespace, pod.Name, released.String())
	deleteCtx, cancelDelete := context.WithTimeout(ctx, cpuManagerReconcileTimeout)
	err := pods.DeleteAndSync(deleteCtx, testclient.DataPlaneClient, pod)
	cancelDelete()
	Expect(err).To(Succeed(), "failed to delete per-container test pod %s/%s", pod.Namespace, pod.Name)
	pollCtx, cancelPoll := context.WithTimeout(ctx, cpuManagerReconcileTimeout+cpuManagerCommandGracePeriod)
	defer cancelPoll()
	Eventually(func() error {
		return nodeStateRestored(pollCtx, node, released, cpusetsCaptured, baselineDisabled, baselineAffinity)
	}).WithTimeout(cpuManagerReconcileTimeout).WithPolling(cpuManagerReconcilePoll).Should(Succeed(), "node %s did not restore its CPU scheduling and IRQ affinity state", node.Name)
}

// nodeStateRestored checks released CPUs against their baselines after complete
// cpuset capture, or compares full node-state snapshots when capture is incomplete.
func nodeStateRestored(ctx context.Context, node *corev1.Node, released cpuset.CPUSet, cpusetsCaptured bool, baselineDisabled, baselineAffinity cpuset.CPUSet) error {
	disabled, err := disabledCPUSet(ctx, node)
	if err != nil {
		return err
	}
	if !cpusetsCaptured {
		if !disabled.Equals(baselineDisabled) {
			testlog.Infof("disabled CPU set %s does not match baseline %s after incomplete cpuset capture", disabled.String(), baselineDisabled.String())
			return fmt.Errorf("disabled CPU set %s does not match baseline %s", disabled.String(), baselineDisabled.String())
		}
	} else {
		stillDisabled := released.Intersection(disabled)
		if !stillDisabled.IsEmpty() {
			testlog.Infof("cpus still absent from scheduling domains after pod delete: %s", stillDisabled.String())
			return fmt.Errorf("cpus %s still have load balancing disabled", stillDisabled.String())
		}
	}

	affinity, err := nodes.GetDefaultSmpAffinitySet(ctx, node)
	if err != nil {
		return err
	}
	if !cpusetsCaptured {
		if !affinity.Equals(baselineAffinity) {
			testlog.Infof("default_smp_affinity %s does not match baseline %s after incomplete cpuset capture", affinity.String(), baselineAffinity.String())
			return fmt.Errorf("default_smp_affinity %s does not match baseline %s", affinity.String(), baselineAffinity.String())
		}
		return nil
	}
	for _, cpuID := range released.List() {
		if baselineAffinity.Contains(cpuID) == affinity.Contains(cpuID) {
			continue
		}
		testlog.Infof("cpu %d default_smp_affinity membership is %t, baseline is %t (mask %s)", cpuID, affinity.Contains(cpuID), baselineAffinity.Contains(cpuID), affinity.String())
		return fmt.Errorf("cpu %d default_smp_affinity membership is %t, baseline is %t", cpuID, affinity.Contains(cpuID), baselineAffinity.Contains(cpuID))
	}
	return nil
}
