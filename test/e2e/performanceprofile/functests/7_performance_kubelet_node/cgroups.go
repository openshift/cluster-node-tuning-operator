package __performance_kubelet_node_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/cpuset"
	"sigs.k8s.io/controller-runtime/pkg/client"

	performancev2 "github.com/openshift/cluster-node-tuning-operator/pkg/apis/performanceprofile/v2"
	profilecomponent "github.com/openshift/cluster-node-tuning-operator/pkg/performanceprofile/controller/performanceprofile/components/profile"
	testutils "github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/baseload"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/cgroup"
	testclient "github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/client"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/cluster"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/discovery"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/images"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/label"
	testlog "github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/log"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/nodes"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/pods"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/profiles"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/systemd"
)

const (
	minRequiredCPUs = 8
	cpuSetReserved  = "reserved"
	cpuSetIsolated  = "isolated"
	cpuSetShared    = "shared"
	cpuSetOfflined  = "offlined"
	cgroupRoot      = "/rootfs/sys/fs/cgroup"
	cpuSetOvsDpdk   = "ovsDpdk"
)

var _ = Describe("[performance] Cgroups and affinity", Ordered, Label(string(label.OVSPinning)), func() {
	const (
		activationFile       = "/rootfs/var/lib/ovn-ic/etc/enable_dynamic_cpu_affinity"
		cpubalanceConfigFile = "/rootfs/etc/cpubalance.d/cpubalance-ocp-fully-dynamic.toml"
		cpubalanceService    = "cpubalance.service"
	)
	var (
		reservedCPUSet                cpuset.CPUSet
		isolatedCPUSet                cpuset.CPUSet
		ovsDpdkCPUSet                 cpuset.CPUSet
		workerRTNode                  *corev1.Node
		workerRTNodes                 []corev1.Node
		profile                       *performancev2.PerformanceProfile
		ovsSliceCgroup                string
		ctx                           context.Context = context.Background()
		ovsSystemdServices            []string
		isCgroupV2                    bool
		isWorkloadPartitioningEnabled bool
		cpuBalanceEnabled             bool
	)

	BeforeAll(func() {
		if discovery.Enabled() && testutils.ProfileNotFound {
			Skip("Discovery mode enabled, performance profile not found")
		}
		var err error
		workerRTNodes, err = nodes.GetByLabels(testutils.NodeSelectorLabels)
		Expect(err).ToNot(HaveOccurred())

		workerRTNodes, err = nodes.MatchingOptionalSelector(workerRTNodes)
		Expect(err).NotTo(HaveOccurred(), "filter nodes by the optional selector")
		Expect(workerRTNodes).NotTo(BeEmpty(), "no nodes match the test selector")
		workerRTNode = &workerRTNodes[0]

		if _, ok := workerRTNode.Labels["node-role.kubernetes.io/control-plane"]; ok {
			isSchedulable, err := cluster.IsControlPlaneSchedulable(ctx)
			Expect(err).ToNot(HaveOccurred(), "Unable to check if control plane is schedulable")
			if !isSchedulable {
				Skip("workerRTNode is a control plane node but masters are not schedulable")
			}
		}

		profile, err = profiles.GetByNodeLabels(testutils.NodeSelectorLabels)
		Expect(err).ToNot(HaveOccurred())

		Expect(profile).NotTo(BeNil())
		cpuBalanceEnabled = profilecomponent.IsCPUBalanceEnabled(profile)

		isCgroupV2, err = cgroup.IsVersion2(ctx, testclient.DataPlaneClient)
		Expect(err).ToNot(HaveOccurred())

		if cpuBalanceEnabled {
			Expect(isCgroupV2).To(BeTrue(), "cpubalance requires cgroup v2")
		}

		ovsSystemdServices = ovsSystemdServicesOnOvsSlice(ctx, workerRTNode)

		isWorkloadPartitioningEnabled, err = cluster.IsWorkloadPartitioningEnabled(ctx, testclient.Client)
		Expect(err).ToNot(HaveOccurred(), "Unable to check if workload partitioning is enabled")
		testlog.Infof("Workload partitioning enabled: %v", isWorkloadPartitioningEnabled)

		profileCPUSets := parseProfileCPUSets(profile)
		reservedCPUSet = profileCPUSets[cpuSetReserved]
		isolatedCPUSet = profileCPUSets[cpuSetIsolated]
		ovsDpdkCPUSet = profileCPUSets[cpuSetOvsDpdk]
		testlog.Infof("Reserved CPUSet: %s", reservedCPUSet)
		testlog.Infof("Isolated CPUSet: %s", isolatedCPUSet)
		if ovsDpdkCPUSet.Size() > 0 {
			testlog.Infof("OvsDpdk CPUSet: %s", ovsDpdkCPUSet)
		}
	})

	assertActivationFile := func(node *corev1.Node) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			// Both states return output successfully. A transport error must not
			// be mistaken for a missing file.
			out, err := nodes.ExecCommand(ctx, node, []string{"sh", "-c", `if [ -e "$1" ] || [ -L "$1" ]; then echo present; else echo absent; fi`, "sh", activationFile})
			g.Expect(err).NotTo(HaveOccurred())
			want := "present"
			if cpuBalanceEnabled {
				want = "absent"
			}
			g.Expect(strings.TrimSpace(string(out))).To(Equal(want))
		}, 2*time.Minute, 5*time.Second).Should(Succeed(), "OVN-K activation file on %s", node.Name)
	}

	assertCPUBalanceService := func(node *corev1.Node) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			for property, want := range map[string]string{"LoadState": "loaded", "ActiveState": "active", "UnitFileState": "enabled"} {
				value, err := systemd.ShowPropertyValue(ctx, cpubalanceService, property, node)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(strings.TrimSpace(value)).To(Equal(want), "%s on %s", property, node.Name)
			}
		}, 2*time.Minute, 5*time.Second).Should(Succeed(), "cpubalance requires the RPM on %s", node.Name)
	}

	waitForOVSAffinity := func(node *corev1.Node, services []string, allocated, released cpuset.CPUSet) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			want := expectedOvsAffinity(reservedCPUSet, isolatedCPUSet, allocated)
			if cpuBalanceEnabled {
				var err error
				want, err = expectedCPUBalanceAffinity(ctx, node, reservedCPUSet.Union(ovsDpdkCPUSet))
				g.Expect(err).NotTo(HaveOccurred())
				configured, err := readNodeCPUSet(ctx, node, filepath.Join(cgroupRoot, "ovs.slice", "cpuset.cpus"))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(configured).To(Equal(want))
			}
			g.Expect(want.IsEmpty()).To(BeFalse(), "expected a non-empty OVS CPU mask")
			g.Expect(want.Intersection(allocated).IsEmpty()).To(BeTrue(), "waiting for allocation of CPUs %s; pool is %s", allocated, want)
			g.Expect(released.IsSubsetOf(want)).To(BeTrue(), "waiting for CPUs %s to return to %s", released, want)
			pids, err := ovsPids(ctx, services, node)
			g.Expect(err).NotTo(HaveOccurred())
			affinities, err := getCPUMaskForPids(ctx, pids, node)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(affinities).NotTo(BeEmpty())
			for pid, mask := range affinities {
				g.Expect(mask).To(Equal(want), "OVS process %s on %s", pid, node.Name)
			}
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
	}

	Describe("[rfe_id: 64006][Dynamic OVS Pinning]", Ordered, Label(string(label.Tier0)), func() {
		Context("[Performance Profile applied]", func() {
			It("[test_id:64097] Activation file presence matches the CPU balancing mechanism", func() {
				for i := range workerRTNodes {
					assertActivationFile(&workerRTNodes[i])
				}
			})

			It("[test_id:73046] Verify ovn kube node pod have their cpuset.cpus set to all available cpus", func() {
				ovnKubenodepod, err := ovnCnfNodePod(ctx, workerRTNode)
				Expect(err).ToNot(HaveOccurred())
				containerIds, err := ovnPodContainers(&ovnKubenodepod)
				Expect(err).ToNot(HaveOccurred())
				Expect(containerIds).NotTo(BeEmpty())
				for _, ctn := range containerIds {
					var containerCgroupPath string
					pid, err := nodes.ContainerPid(ctx, workerRTNode, ctn)
					Expect(err).ToNot(HaveOccurred())
					cmd := []string{"cat", fmt.Sprintf("/rootfs/proc/%s/cgroup", pid)}
					out, err := nodes.ExecCommand(context.TODO(), workerRTNode, cmd)
					Expect(err).ToNot(HaveOccurred())
					cgroupPathOfPid, err := cgroup.PidParser(out)
					Expect(err).ToNot(HaveOccurred())
					if isCgroupV2 {
						containerCgroupPath = filepath.Join(cgroupRoot, cgroupPathOfPid)
					} else {
						controller := filepath.Join(cgroupRoot, "/cpuset")
						containerCgroupPath = filepath.Join(controller, cgroupPathOfPid)
					}
					cmd = []string{"cat", filepath.Join(containerCgroupPath, "/cpuset.cpus")}
					out, err = nodes.ExecCommand(ctx, workerRTNode, cmd)
					Expect(err).ToNot(HaveOccurred())
					cpus := testutils.ToString(out)
					containerCpuset, err := cpuset.Parse(cpus)
					Expect(err).ToNot(HaveOccurred())
					if isWorkloadPartitioningEnabled {
						Expect(containerCpuset.Equals(reservedCPUSet)).To(BeTrue(),
							"Under workload partitioning, OVN pod cpuset.cpus should match reserved cpus, got %s expected %s", containerCpuset, reservedCPUSet)
					} else {
						onlineCPUSet, err := nodes.GetOnlineCPUsSet(context.TODO(), workerRTNode)
						Expect(err).ToNot(HaveOccurred())
						Expect(containerCpuset.Equals(onlineCPUSet)).To(BeTrue(),
							"Burstable pod containers cpuset.cpus do not match total online cpus, got %s expected %s", containerCpuset, onlineCPUSet)
					}
				}

			})

		})

		Context("[Node Reboot]", Label(string(label.Tier1)), func() {
			It("[test_id:64099] Activation file state doesn't change", func() {
				rebootAffinityNode(ctx, workerRTNode)

				assertActivationFile(workerRTNode)
				if cpuBalanceEnabled {
					assertCPUBalanceService(workerRTNode)
				}
			})
		})

		Context("[cpubalance node configuration]", Label(string(label.Tier0)), func() {
			BeforeEach(func() {
				if !cpuBalanceEnabled {
					Skip("The profile does not enable cpubalance; OVN-K dynamic OVS pinning is in effect")
				}
			})

			It("cpubalance configuration is deployed and the service is enabled and active", func() {
				for i := range workerRTNodes {
					node := &workerRTNodes[i]
					out, err := nodes.ExecCommand(ctx, node, []string{"cat", cpubalanceConfigFile})
					Expect(err).NotTo(HaveOccurred(), "read cpubalance configuration on %s", node.Name)
					Expect(string(out)).To(ContainSubstring(`shared = "(online - kubelet_pods + kubelet_reserved) & all_scheduled"`))
					assertCPUBalanceService(node)
				}
			})

			It("housekeeping slices are weighted by the reserved CPU count", func() {
				weight := fmt.Sprintf("CPUWeight=%d", cpuWeightForCPUs(reservedCPUSet.Size()))
				for i := range workerRTNodes {
					node := &workerRTNodes[i]
					for unit, section := range map[string]string{
						"init.scope":    "[Scope]",
						"system.slice":  "[Slice]",
						"machine.slice": "[Slice]",
					} {
						path := "/rootfs/etc/systemd/system/" + unit + ".d/10-cpubalance-cpu-weight.conf"
						out, err := nodes.ExecCommand(ctx, node, []string{"cat", path})
						Expect(err).NotTo(HaveOccurred(), "read %s on %s", path, node.Name)
						Expect(string(out)).To(And(
							ContainSubstring(section),
							ContainSubstring(weight),
						), "unexpected weight drop-in for %s on %s", unit, node.Name)
					}
					// kubelet weights kubepods.slice from node allocatable
					// (the isolated count) on the same scale, so no drop-in
					// is deployed for it.
					path := "/rootfs/etc/systemd/system/kubepods.slice.d/10-cpubalance-cpu-weight.conf"
					_, err := nodes.ExecCommand(ctx, node, []string{"cat", path})
					Expect(err).To(HaveOccurred(), "no cpu weight drop-in may exist for kubepods.slice")
				}
			})
		})
	})

	Context("Verification of cgroup layout on the worker node", Label(string(label.Tier0)), func() {
		var ctx context.Context = context.TODO()
		var cgroupProcs, cgroupCpusetCpus, cgroupLoadBalance string
		BeforeAll(func() {
			pids, err := ovsPids(ctx, ovsSystemdServices, workerRTNode)
			Expect(err).ToNot(HaveOccurred(), "unable to fetch pid of ovs services")
			Expect(pids).NotTo(BeEmpty())
			cmd := []string{"cat", fmt.Sprintf("/rootfs/proc/%s/cgroup", pids[0])}
			out, err := nodes.ExecCommand(context.TODO(), workerRTNode, cmd)
			Expect(err).ToNot(HaveOccurred())
			ovsSliceCgroup, err = cgroup.PidParser(out)
			Expect(err).ToNot(HaveOccurred())
			parentCgroup := filepath.Dir(ovsSliceCgroup)
			Expect(parentCgroup).To(Equal("/ovs.slice"))
			if isCgroupV2 {
				cgroupProcs = fmt.Sprintf("/rootfs/sys/fs/cgroup/%s/cgroup.procs", ovsSliceCgroup)
				cgroupCpusetCpus = fmt.Sprintf("/rootfs/sys/fs/cgroup/%s/cpuset.cpus.effective", parentCgroup)
			} else {
				cgroupProcs = fmt.Sprintf("%s/cpuset/%s/cgroup.procs", cgroupRoot, parentCgroup)
				cgroupCpusetCpus = fmt.Sprintf("%s/cpuset/%s/cpuset.cpus", cgroupRoot, parentCgroup)
				cgroupLoadBalance = fmt.Sprintf("%s/cpuset/%s/cpuset.sched_load_balance", cgroupRoot, parentCgroup)
			}
		})
		chkOvsCgrpProcs := func(node *corev1.Node) (string, error) {
			testlog.Info("Verify cgroup.procs is not empty")
			cmd := []string{"cat", cgroupProcs}
			out, err := nodes.ExecCommand(context.TODO(), node, cmd)
			if err != nil {
				return "", err
			}
			output := testutils.ToString(out)
			return output, nil
		}
		chkOvsCgrpCpuset := func(node *corev1.Node) (string, error) {
			cmd := []string{"cat", cgroupCpusetCpus}
			out, err := nodes.ExecCommand(context.TODO(), node, cmd)
			if err != nil {
				return "", err
			}
			output := testutils.ToString(out)
			return output, nil
		}
		chkOvsCgroupLoadBalance := func(node *corev1.Node) (string, error) {
			cmd := []string{"cat", cgroupLoadBalance}
			out, err := nodes.ExecCommand(context.TODO(), node, cmd)
			if err != nil {
				return "", err
			}
			output := testutils.ToString(out)
			return output, nil
		}

		It("[test_id:64098] Verify cgroup layout on worker node", func() {
			// check cgroups.procs
			result, err := chkOvsCgrpProcs(workerRTNode)
			Expect(err).ToNot(HaveOccurred())
			Expect(result).To(Not(BeEmpty()))

			if cpuBalanceEnabled {
				waitForOVSAffinity(workerRTNode, ovsSystemdServices, cpuset.New(), cpuset.New())
				return
			}

			ovsCPUSetRaw, err := chkOvsCgrpCpuset(workerRTNode)
			Expect(err).NotTo(HaveOccurred())
			ovsCPUSet, err := cpuset.Parse(ovsCPUSetRaw)
			Expect(err).NotTo(HaveOccurred())
			onlineCPUSet, err := nodes.GetOnlineCPUsSet(ctx, workerRTNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(ovsCPUSet).To(Equal(onlineCPUSet.Difference(ovsDpdkCPUSet)))

			if isCgroupV2 {
				Skip("CPU load balance can be checked only functionally on cgroupv2")
			}
			result, err = chkOvsCgroupLoadBalance(workerRTNode)
			Expect(err).ToNot(HaveOccurred())
			Expect(result).To(Equal("0"))
		})
	})

	Describe("Affinity", func() {
		var ctx context.Context = context.TODO()
		Context("OVS process affinity", Label(string(label.Tier2)), func() {
			It("[test_id:64100] matches the expected CPU pool", func() {
				waitForOVSAffinity(workerRTNode, ovsSystemdServices, cpuset.New(), cpuset.New())
				if !cpuBalanceEnabled {
					want := reservedCPUSet.Union(isolatedCPUSet)
					if isWorkloadPartitioningEnabled {
						want = reservedCPUSet
					}
					Expect(getOvnContainerAffinity(ctx, workerRTNode)).To(Equal(want))
				}
			})

			It("[test_id:64101] Creating a Guaranteed pod modifies OVS affinity", func() {
				pod := createGuPod(ctx, workerRTNode)
				waitForOVSAffinity(workerRTNode, ovsSystemdServices, getGuPodCPUs(ctx, pod), cpuset.New())
			})

			It("[test_id:64102] OVS affinity follows Guaranteed pod creation and removal", func() {
				checkCpuCount(ctx, workerRTNode)
				first := createGuPod(ctx, workerRTNode)
				second := createGuPod(ctx, workerRTNode)
				firstCPUs, secondCPUs := getGuPodCPUs(ctx, first), getGuPodCPUs(ctx, second)

				By("Waiting for OVS affinity to exclude both pods' CPUs")
				waitForOVSAffinity(workerRTNode, ovsSystemdServices, firstCPUs.Union(secondCPUs), cpuset.New())

				By("Deleting the first pod and waiting for its CPUs to return to OVS")
				Expect(pods.DeleteAndSync(ctx, testclient.DataPlaneClient, first)).To(Succeed())
				waitForOVSAffinity(workerRTNode, ovsSystemdServices, secondCPUs, firstCPUs)

				By("Deleting the remaining pod and waiting for its CPUs to return to OVS")
				Expect(pods.DeleteAndSync(ctx, testclient.DataPlaneClient, second)).To(Succeed())
				waitForOVSAffinity(workerRTNode, ovsSystemdServices, cpuset.New(), firstCPUs.Union(secondCPUs))
			})

			It("[test_id:64103] OVS affinity still excludes Guaranteed pod CPUs after reboot", func() {
				checkCpuCount(ctx, workerRTNode)
				dp := newDeployment()
				dp.Spec.Template.Spec.NodeSelector = map[string]string{"kubernetes.io/hostname": workerRTNode.Name}
				Expect(testclient.DataPlaneClient.Create(ctx, dp)).To(Succeed())
				DeferCleanup(func(ctx SpecContext) error {
					return client.IgnoreNotFound(testclient.DataPlaneClient.Delete(ctx, dp))
				})

				listOpts := &client.ListOptions{
					Namespace:     dp.Namespace,
					FieldSelector: fields.SelectorFromSet(fields.Set{"spec.nodeName": workerRTNode.Name}),
					LabelSelector: labels.SelectorFromSet(dp.Spec.Selector.MatchLabels),
				}
				checkDeployment := func() {
					podList := waitForDeploymentReady(ctx, dp, listOpts, 2)
					waitForOVSAffinity(workerRTNode, ovsSystemdServices, guaranteedPodCPUs(ctx, podList), cpuset.New())
				}

				By("Verifying affinity before reboot")
				checkDeployment()
				rebootAffinityNode(ctx, workerRTNode)
				if cpuBalanceEnabled {
					assertCPUBalanceService(workerRTNode)
				}
				By("Verifying affinity after reboot")
				checkDeployment()
			})

			// In this test setup ROLE_WORKER_CNF can target control-plane nodes
			// (for example ROLE_WORKER_CNF=masters). Keep the baseline aligned with
			// the selected profile by validating OVS affinity against
			// reserved+isolated from that profile.
			It("[test_id: 89066] Verify OVS affinity is not restricted to reserved CPUs after control plane node reboot", func() {
				isSchedulable, err := cluster.IsControlPlaneSchedulable(ctx)
				Expect(err).ToNot(HaveOccurred(), "Unable to check if control plane is schedulable")
				if !isSchedulable {
					Skip("Control plane nodes are not schedulable")
				}

				if _, controlPlane := workerRTNode.Labels["node-role.kubernetes.io/control-plane"]; !controlPlane {
					Skip("The test profile does not target a control-plane node")
				}

				waitForOVSAffinity(workerRTNode, ovsSystemdServices, cpuset.New(), cpuset.New())
				rebootAffinityNode(ctx, workerRTNode)
				waitForOVSAffinity(workerRTNode, ovsSystemdServices, cpuset.New(), cpuset.New())
			})

			// Automates OCPBUGS-35347: ovs-vswitchd is using isolated cpu pool instead of reserved pool
			It("[test_id:75257] verify ovs-switchd threads inherit cpu affinity", func() {
				checkCpuCount(ctx, workerRTNode)

				checkThreads := func(allocated cpuset.CPUSet) {
					GinkgoHelper()
					waitForOVSAffinity(workerRTNode, ovsSystemdServices, allocated, cpuset.New())
					Eventually(func(g Gomega) {
						want := expectedOvsAffinity(reservedCPUSet, isolatedCPUSet, allocated)
						if cpuBalanceEnabled {
							var err error
							want, err = expectedCPUBalanceAffinity(ctx, workerRTNode, reservedCPUSet.Union(ovsDpdkCPUSet))
							g.Expect(err).NotTo(HaveOccurred())
						}
						masks, err := ovsSwitchdThreadAffinity(ctx, workerRTNode)
						g.Expect(err).NotTo(HaveOccurred())
						checked := 0
						for _, mask := range masks {
							if isOvsDpdkPMDThread(mask, ovsDpdkCPUSet) {
								continue
							}
							g.Expect(mask).To(Equal(want))
							checked++
						}
						g.Expect(checked).To(BeNumerically(">", 0))
					}, 3*time.Minute, 5*time.Second).Should(Succeed())
				}

				checkThreads(cpuset.New())
				first := createGuPod(ctx, workerRTNode)
				second := createGuPod(ctx, workerRTNode)
				secondCPUs := getGuPodCPUs(ctx, second)
				checkThreads(getGuPodCPUs(ctx, first).Union(secondCPUs))

				Expect(pods.DeleteAndSync(ctx, testclient.DataPlaneClient, first)).To(Succeed())
				replacement := createGuPod(ctx, workerRTNode)
				checkThreads(getGuPodCPUs(ctx, replacement).Union(secondCPUs))
			})
		})

		Context("Workload Partitioning OVS affinity", Label(string(label.Tier2)), func() {
			BeforeEach(func() {
				if !isWorkloadPartitioningEnabled {
					Skip("Workload partitioning is not enabled on this cluster")
				}
			})

			It("[test_id:89062] Verify OVN pod is restricted to reserved CPUs under workload partitioning", func() {
				ovnPod, err := ovnCnfNodePod(ctx, workerRTNode)
				Expect(err).ToNot(HaveOccurred(), "Unable to get ovnPod")
				containerIds, err := ovnPodContainers(&ovnPod)
				Expect(err).ToNot(HaveOccurred())

				By("Verify each OVN container's cgroup cpuset and process affinity are restricted to reserved CPUs")
				for _, ctn := range containerIds {
					pid, err := nodes.ContainerPid(ctx, workerRTNode, ctn)
					Expect(err).ToNot(HaveOccurred())

					ctnAffinity := taskSet(ctx, pid, workerRTNode)
					testlog.Infof("OVN container pid %s affinity: %s", pid, ctnAffinity)
					Expect(ctnAffinity).To(Equal(reservedCPUSet),
						"Under workload partitioning, OVN container pid %s affinity (%s) should equal reserved CPUs (%s)",
						pid, ctnAffinity, reservedCPUSet)
				}
			})

			It("[test_id:89063] Verify OVS affinity is wider than OVN pod under workload partitioning", func() {
				By("Get OVN container affinity")
				ovnPod, err := ovnCnfNodePod(ctx, workerRTNode)
				Expect(err).ToNot(HaveOccurred(), "Unable to get ovnPod")
				ovnContainerids, err := ovnPodContainers(&ovnPod)
				Expect(err).ToNot(HaveOccurred())
				Expect(ovnContainerids).NotTo(BeEmpty())
				containerPid, err := nodes.ContainerPid(ctx, workerRTNode, ovnContainerids[0])
				Expect(err).ToNot(HaveOccurred())
				var ctnCpuset cpuset.CPUSet
				Eventually(func() cpuset.CPUSet {
					ctnCpuset = taskSet(ctx, containerPid, workerRTNode)
					return ctnCpuset
				}, 2*time.Minute, 5*time.Second).Should(Equal(reservedCPUSet),
					"OVN container should be restricted to reserved CPUs under workload partitioning")
				testlog.Infof("OVN container affinity: %s", ctnCpuset)

				By("Get OVS process affinity and verify it is wider")
				pidList, err := ovsPids(ctx, ovsSystemdServices, workerRTNode)
				Expect(err).ToNot(HaveOccurred())
				pidToCPUs, err := getCPUMaskForPids(ctx, pidList, workerRTNode)
				Expect(err).ToNot(HaveOccurred())

				for pid, ovsAffinity := range pidToCPUs {
					testlog.Infof("OVS service pid %s affinity: %s", pid, ovsAffinity)
					Expect(reservedCPUSet.IsSubsetOf(ovsAffinity)).To(BeTrue(),
						"Reserved CPUs (%s) should be a subset of OVS affinity (%s)", reservedCPUSet, ovsAffinity)
					Expect(ovsAffinity.Equals(reservedCPUSet)).To(BeFalse(),
						"OVS affinity (%s) should be wider than reserved CPUs (%s) when no GU pods exist", ovsAffinity, reservedCPUSet)
				}
			})

			It("[test_id:89064] Verify reserved CPUs are always included in OVS affinity under workload partitioning", func() {
				checkCpuCount(ctx, workerRTNode)

				waitForOVSAffinity(workerRTNode, ovsSystemdServices, cpuset.New(), reservedCPUSet)
				pod := createGuPod(ctx, workerRTNode)
				assigned := getGuPodCPUs(ctx, pod)
				waitForOVSAffinity(workerRTNode, ovsSystemdServices, assigned, reservedCPUSet)
				Expect(pods.DeleteAndSync(ctx, testclient.DataPlaneClient, pod)).To(Succeed())
				waitForOVSAffinity(workerRTNode, ovsSystemdServices, cpuset.New(), reservedCPUSet.Union(assigned))
			})

			It("[test_id:89065] Verify OVS affinity excludes CPUs pinned by guaranteed pods under workload partitioning", func() {
				checkCpuCount(ctx, workerRTNode)

				isolatedCPUs := isolatedCPUSet
				isolatedCount := isolatedCPUs.Size()
				if isolatedCount < 2 {
					Skip("Not enough isolated CPUs to run this test")
				}

				nodeLoad, err := baseload.ForNode(ctx, testclient.DataPlaneClient, workerRTNode.Name)
				Expect(err).ToNot(HaveOccurred())
				availableCPUs := nodeLoad.AvailableCPUs(isolatedCount)
				availableCPUs = availableCPUs &^ 1 // round down to even to satisfy SMT alignment
				testlog.Infof("Isolated CPUs: %d, already consumed: %d, available (even-aligned): %d",
					isolatedCount, nodeLoad.CPURequestedCores(), availableCPUs)
				if availableCPUs < 2 {
					Skip(fmt.Sprintf("Not enough available isolated CPUs: %d available out of %d total", availableCPUs, isolatedCount))
				}

				By(fmt.Sprintf("Creating GU pods to consume %d available isolated CPUs", availableCPUs))
				allocated := cpuset.New()
				for range availableCPUs / 2 {
					pod := createGuPod(ctx, workerRTNode)
					allocated = allocated.Union(getGuPodCPUs(ctx, pod))
				}
				waitForOVSAffinity(workerRTNode, ovsSystemdServices, allocated, reservedCPUSet)
			})
		})

	})
})

func rebootAffinityNode(ctx context.Context, node *corev1.Node) {
	GinkgoHelper()
	By(fmt.Sprintf("Rebooting node %q", node.Name))
	bootID, err := nodes.GetBootID(node.Name)
	Expect(err).NotTo(HaveOccurred())
	Expect(bootID).NotTo(BeEmpty())
	// The reboot can interrupt exec. Confirm it using the changed boot ID.
	_, _ = nodes.ExecCommand(ctx, node, []string{"chroot", "/rootfs", "systemctl", "reboot"})
	nodes.WaitForRebootedOrFail("Reboot", node.Name, bootID, 20*time.Minute, 30*time.Second)
}

func readNodeCPUSet(ctx context.Context, node *corev1.Node, path string) (cpuset.CPUSet, error) {
	out, err := nodes.ExecCommand(ctx, node, []string{"cat", path})
	if err != nil {
		return cpuset.CPUSet{}, fmt.Errorf("read %s on %s: %w", path, node.Name, err)
	}
	return cpuset.Parse(strings.TrimSpace(string(out)))
}

func expectedCPUBalanceAffinity(ctx context.Context, node *corev1.Node, reserved cpuset.CPUSet) (cpuset.CPUSet, error) {
	// Use the kubelet CPU manager checkpoint as an independent source for the
	// unallocated pool. Strict CPU reservation can omit reserved CPUs from it.
	pool, err := nodes.CpuManagerCpuSet(ctx, node)
	if err != nil {
		return cpuset.CPUSet{}, err
	}
	schedulable, err := readNodeCPUSet(ctx, node, filepath.Join(cgroupRoot, "cpuset.cpus.effective"))
	if err != nil {
		return cpuset.CPUSet{}, err
	}
	return pool.Union(reserved).Intersection(schedulable), nil
}

// cpuWeightForCPUs mirrors the operator's conversion of a CPU count to a
// cgroup v2 cpu.weight, which in turn mirrors kubelet's scale
// (k8s.io/kubernetes/pkg/kubelet/cm): shares = count * 1024,
// weight = 1 + (shares - 2) * 9999 / 262142, clamped to 1..10000.
func cpuWeightForCPUs(count int) int64 {
	const (
		sharesPerCPU = 1024
		minShares    = 2
		maxShares    = 262144
		maxWeight    = 10000
	)
	shares := max(int64(count)*sharesPerCPU, minShares)
	if shares >= maxShares {
		return maxWeight
	}
	return 1 + (shares-minShares)*9999/262142
}

// checkCpuCount check if the node has sufficient cpus
func checkCpuCount(ctx context.Context, workerNode *corev1.Node) {
	GinkgoHelper()
	out, err := nodes.ExecCommand(ctx, workerNode, []string{"nproc", "--all"})
	if err != nil {
		Fail(fmt.Sprintf("Failed to fetch online CPUs: %v", err))
	}
	onlineCPUCount := testutils.ToString(out)
	onlineCPUInt, err := strconv.Atoi(onlineCPUCount)
	if err != nil {
		Fail(fmt.Sprintf("failed to convert online CPU count to integer: %v", err))
	}
	if onlineCPUInt <= minRequiredCPUs {
		Skip(fmt.Sprintf("This test requires more than %d isolated CPUs, current available CPUs: %s", minRequiredCPUs, onlineCPUCount))
	}
}

// ovnCnfNodePod returns OVN Kubenode pods running on the worker cnf node
func ovnCnfNodePod(ctx context.Context, workerNode *corev1.Node) (corev1.Pod, error) {
	var ovnKubeNodePod corev1.Pod
	ovnpods := &corev1.PodList{}
	options := &client.ListOptions{
		Namespace: "openshift-ovn-kubernetes",
	}
	err := testclient.DataPlaneClient.List(ctx, ovnpods, options)
	if err != nil {
		return ovnKubeNodePod, err
	}
	for _, pod := range ovnpods.Items {
		if strings.Contains(pod.Name, "node") && pod.Spec.NodeName == workerNode.Name {
			ovnKubeNodePod = pod
			break
		}
	}
	testlog.Infof("ovn kube node pod running on %s is %s", workerNode.Name, ovnKubeNodePod.Name)
	if ovnKubeNodePod.Name == "" {
		return ovnKubeNodePod, fmt.Errorf("no OVN node pod found on %s", workerNode.Name)
	}
	return ovnKubeNodePod, nil
}

// ovnPodContainers returns containerids of all containers running inside ovn kube node pod
func ovnPodContainers(ovnKubeNodePod *corev1.Pod) ([]string, error) {
	var ovnKubeNodePodContainerids []string
	var errRet error
	for _, ovnctn := range ovnKubeNodePod.Spec.Containers {
		ctnName, err := pods.GetContainerIDByName(ovnKubeNodePod, ovnctn.Name)
		if err != nil {
			err = fmt.Errorf("unable to fetch container id of %v", ovnctn)
			errRet = err
		}
		ovnKubeNodePodContainerids = append(ovnKubeNodePodContainerids, ctnName)
	}
	return ovnKubeNodePodContainerids, errRet
}

// getCPUMaskForPids returns cpu mask of ovs process pids
func getCPUMaskForPids(ctx context.Context, pidList []string, targetNode *corev1.Node) (map[string]cpuset.CPUSet, error) {
	pidToCPUSet := make(map[string]cpuset.CPUSet, len(pidList))
	for _, pid := range pidList {
		cmd := []string{"taskset", "-pc", pid}
		out, err := nodes.ExecCommand(ctx, targetNode, cmd)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch cpus of %s: %s", pid, err)
		}
		cpumask := testutils.ToString(out)

		maskSet, err := parseTasksetCPUSet(cpumask)
		if err != nil {
			return nil, fmt.Errorf("parse affinity of PID %s: %w", pid, err)
		}
		pidToCPUSet[pid] = maskSet
	}

	return pidToCPUSet, nil
}

func newDeployment() *appsv1.Deployment {
	var replicas int32 = 2
	dp := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "test-",
			Labels: map[string]string{
				"testDeployment": "",
			},
			Namespace: testutils.NamespaceTesting,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"type": "telco",
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"type": "telco",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:    "test",
							Image:   images.Test(),
							Command: []string{"sleep", "inf"},
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									corev1.ResourceMemory: resource.MustParse("200Mi"),
									corev1.ResourceCPU:    resource.MustParse("2"),
								},
							},
						},
					},
				},
			},
		},
	}
	return dp
}

// ovsSystemdServicesOnOvsSlice returns the systemd services dependent on ovs.slice cgroup
func ovsSystemdServicesOnOvsSlice(ctx context.Context, workerRTNode *corev1.Node) []string {
	GinkgoHelper()
	ovsServices, err := systemd.ShowPropertyValue(ctx, "ovs.slice", "RequiredBy", workerRTNode)
	Expect(err).ToNot(HaveOccurred())
	services := strings.Fields(ovsServices)
	Expect(services).NotTo(BeEmpty(), "no OVS services found in ovs.slice")
	return services
}

// ovsPids Returns Pid of ovs services running inside the ovs.slice cgroup
func ovsPids(ctx context.Context, ovsSystemdServices []string, workerRTNode *corev1.Node) ([]string, error) {
	var pidList []string
	for _, service := range ovsSystemdServices {
		serviceType, err := systemd.ShowPropertyValue(ctx, service, "Type", workerRTNode)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(serviceType) == "oneshot" {
			continue
		}
		pid, err := systemd.ShowPropertyValue(ctx, service, "MainPID", workerRTNode)
		if err != nil {
			return nil, err
		}
		pid = strings.TrimSpace(pid)
		if n, err := strconv.Atoi(pid); err != nil || n <= 0 {
			return nil, fmt.Errorf("no running main PID for %s: %q", service, pid)
		}
		pidList = append(pidList, pid)
	}
	if len(pidList) == 0 {
		return nil, fmt.Errorf("no running OVS processes on %s", workerRTNode.Name)
	}
	return pidList, nil
}

// taskSet returns cpus used by the pid
func taskSet(ctx context.Context, pid string, workerRTNode *corev1.Node) cpuset.CPUSet {
	GinkgoHelper()
	cmd := []string{"taskset", "-pc", pid}
	out, err := nodes.ExecCommand(ctx, workerRTNode, cmd)
	Expect(err).ToNot(HaveOccurred(), "unable to fetch cpus using taskset")
	ctnCpuset, err := parseTasksetCPUSet(string(out))
	Expect(err).NotTo(HaveOccurred())
	return ctnCpuset
}

func parseTasksetCPUSet(output string) (cpuset.CPUSet, error) {
	_, mask, ok := strings.Cut(output, ":")
	mask = strings.TrimSpace(mask)
	if !ok || mask == "" {
		return cpuset.CPUSet{}, fmt.Errorf("unexpected taskset output: %q", output)
	}
	return cpuset.Parse(mask)
}

// ovsSwitchdThreadAffinity returns cpu affinity of ovs-vswitchd threads
func ovsSwitchdThreadAffinity(ctx context.Context, node *corev1.Node) ([]cpuset.CPUSet, error) {
	pid, err := systemd.ShowPropertyValue(ctx, "ovs-vswitchd.service", "MainPID", node)
	if err != nil {
		return nil, err
	}
	pid = strings.TrimSpace(pid)
	if n, err := strconv.Atoi(pid); err != nil || n <= 0 {
		return nil, fmt.Errorf("no running ovs-vswitchd PID: %q", pid)
	}
	out, err := nodes.ExecCommand(ctx, node, []string{"taskset", "-apc", pid})
	if err != nil {
		return nil, err
	}
	var masks []cpuset.CPUSet
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		mask, err := parseTasksetCPUSet(line)
		if err != nil {
			return nil, err
		}
		masks = append(masks, mask)
	}
	return masks, nil
}

// isOvsDpdkPMDThread returns true when the thread's CPU affinity falls entirely
// within the ovsDpdk CPU set, indicating it is a DPDK PMD thread managed by
// the ovsdpdk.slice cgroup rather than a regular OVS service thread.
func isOvsDpdkPMDThread(threadCPUs, ovsDpdkCPUs cpuset.CPUSet) bool {
	return ovsDpdkCPUs.Size() > 0 && threadCPUs.IsSubsetOf(ovsDpdkCPUs)
}

// expectedOvsAffinity is the legacy OVN-K pool for the test profile.
func expectedOvsAffinity(reservedCPUs, isolatedCPUs, guPodCPUs cpuset.CPUSet) cpuset.CPUSet {
	return reservedCPUs.Union(isolatedCPUs).Difference(guPodCPUs)
}

// getOvnContainerAffinity returns the CPU affinity of the first OVN container
// on the given node, waiting 30s for affinity to stabilise.
func getOvnContainerAffinity(ctx context.Context, node *corev1.Node) cpuset.CPUSet {
	GinkgoHelper()
	ovnPod, err := ovnCnfNodePod(ctx, node)
	Expect(err).ToNot(HaveOccurred(), "Unable to get ovnPod")
	containerIds, err := ovnPodContainers(&ovnPod)
	Expect(err).ToNot(HaveOccurred())
	Expect(containerIds).NotTo(BeEmpty())
	pid, err := nodes.ContainerPid(ctx, node, containerIds[0])
	Expect(err).ToNot(HaveOccurred())
	time.Sleep(30 * time.Second)
	affinity := taskSet(ctx, pid, node)
	testlog.Infof("OVN container %s affinity: %s", ovnPod.Name, affinity)
	return affinity
}

func parseProfileCPUSets(profile *performancev2.PerformanceProfile) map[string]cpuset.CPUSet {
	GinkgoHelper()
	Expect(profile).NotTo(BeNil())
	Expect(profile.Spec.CPU).NotTo(BeNil())
	cpuSets := map[string]cpuset.CPUSet{
		cpuSetReserved: cpuset.New(),
		cpuSetIsolated: cpuset.New(),
		cpuSetShared:   cpuset.New(),
		cpuSetOfflined: cpuset.New(),
		cpuSetOvsDpdk:  cpuset.New(),
	}

	parseCPUSet := func(name string, raw *performancev2.CPUSet) {
		if raw == nil {
			return
		}
		parsed, err := cpuset.Parse(string(*raw))
		Expect(err).ToNot(HaveOccurred(), "Failed to parse %s CPUs from profile", name)
		cpuSets[name] = parsed
	}

	parseCPUSet(cpuSetReserved, profile.Spec.CPU.Reserved)
	parseCPUSet(cpuSetIsolated, profile.Spec.CPU.Isolated)
	parseCPUSet(cpuSetShared, profile.Spec.CPU.Shared)
	parseCPUSet(cpuSetOfflined, profile.Spec.CPU.Offlined)
	parseCPUSet(cpuSetOvsDpdk, profile.Spec.CPU.OvsDpdk)

	return cpuSets
}

// createGuPod creates a 2-CPU Guaranteed QoS pod on the given node, waits for
// it to be ready, and returns it.
func createGuPod(ctx context.Context, node *corev1.Node) *corev1.Pod {
	GinkgoHelper()
	testpod := pods.GetTestPod()
	testpod.Namespace = testutils.NamespaceTesting
	testpod.Spec.Containers[0].Resources = corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("2"),
			corev1.ResourceMemory: resource.MustParse("200Mi"),
		},
	}
	testpod.Spec.NodeSelector = map[string]string{testutils.LabelHostname: node.Name}
	Expect(testclient.DataPlaneClient.Create(ctx, testpod)).To(Succeed())
	DeferCleanup(pods.DeleteAndSync, testclient.DataPlaneClient, testpod.DeepCopy())
	testpod, err := pods.WaitForCondition(ctx, client.ObjectKeyFromObject(testpod), corev1.PodReady, corev1.ConditionTrue, 5*time.Minute)
	pods.DumpStateOnFailure(ctx, testclient.K8sClient, testpod, err)
	Expect(err).ToNot(HaveOccurred())
	Expect(testpod).NotTo(BeNil())
	Expect(testpod.Status.QOSClass).To(Equal(corev1.PodQOSGuaranteed))
	return testpod
}

// waitForDeploymentReady polls until the deployment has the expected number of
// ready replicas and returns the matching pod list.
func waitForDeploymentReady(ctx context.Context, dp *appsv1.Deployment, listOpts *client.ListOptions, replicas int32) *corev1.PodList {
	GinkgoHelper()
	podList := &corev1.PodList{}
	dpObj := client.ObjectKeyFromObject(dp)
	Eventually(func() bool {
		if err := testclient.DataPlaneClient.List(ctx, podList, listOpts); err != nil {
			return false
		}
		if err := testclient.DataPlaneClient.Get(ctx, dpObj, dp); err != nil {
			return false
		}
		if dp.Status.ReadyReplicas != replicas {
			testlog.Warningf("Deployment %q: %d/%d replicas ready", dpObj.String(), dp.Status.ReadyReplicas, replicas)
			return false
		}
		ready := 0
		for _, pod := range podList.Items {
			for _, condition := range pod.Status.Conditions {
				if pod.DeletionTimestamp == nil && condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
					podList.Items[ready] = pod
					ready++
					break
				}
			}
		}
		if ready != int(replicas) {
			return false
		}
		podList.Items = podList.Items[:ready]
		return true
	}, 5*time.Minute, 10*time.Second).Should(BeTrue())
	return podList
}

// guaranteedPodCPUs returns the union of CPUs assigned to the ready pods.
func guaranteedPodCPUs(ctx context.Context, podList *corev1.PodList) cpuset.CPUSet {
	GinkgoHelper()
	allCPUs := cpuset.New()
	for i := range podList.Items {
		allCPUs = allCPUs.Union(getGuPodCPUs(ctx, &podList.Items[i]))
	}
	return allCPUs
}

// getGuPodCPUs extracts the exclusively pinned CPUs from a Guaranteed QoS pod
// by running taskset inside the pod.
func getGuPodCPUs(ctx context.Context, pod *corev1.Pod) cpuset.CPUSet {
	GinkgoHelper()
	cmd := []string{"taskset", "-pc", "1"}
	outputb, err := pods.ExecCommandOnPod(testclient.K8sClient, pod, "", cmd)
	Expect(err).ToNot(HaveOccurred())
	podCPUs, err := parseTasksetCPUSet(string(outputb))
	Expect(err).NotTo(HaveOccurred())
	Expect(podCPUs.Size()).To(Equal(2), "expected an exclusive two-CPU allocation for %s", pod.Name)
	return podCPUs
}
