package __performance_update

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	tunedv1 "github.com/openshift/cluster-node-tuning-operator/pkg/apis/tuned/v1"
	"github.com/openshift/cluster-node-tuning-operator/pkg/performanceprofile/controller/performanceprofile/components"

	testutils "github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils"
	testclient "github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/client"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/cluster"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/discovery"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/hypershift"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/infrastructure"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/label"
	testlog "github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/log"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/nodes"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/profiles"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/util"
	"github.com/openshift/cluster-node-tuning-operator/test/framework"
)

const (
	tunedRebootPatchName = "performance-patch"
	// tunedRebootSHMMNI matches deferred e2e TuneD manifests and must differ from the node default for sysctl verification after reboot.
	tunedRebootSHMMNI        = "8192"
	rebootNodeCommand        = "chroot /rootfs systemctl reboot"
	tunedProfilePollInterval = 10 * time.Second
)

var _ = Describe("[reboot][tuned] TuneD profile after node reboot", Ordered, Label(string(label.Tier3), string(label.Slow)), func() {
	var (
		ctx                           context.Context
		cs                            *framework.ClientSet
		workerCNFNodes                []corev1.Node
		targetNode                    *corev1.Node
		isSNO                         bool
		tunedPatch                    *tunedv1.Tuned
		performanceParentTunedProfile string
	)

	BeforeAll(func() {
		ctx = context.TODO()
		cs = framework.NewClientSet()

		// Todo: check assertions on hypershift and compact cluster
		if hypershift.IsHypershiftCluster() {
			Skip("HyperShift is not supported for this MNO reboot test")
		}
		if discovery.Enabled() && testutils.ProfileNotFound {
			Skip("Discovery mode enabled, performance profile not found")
		}

		var err error
		isSNO, err = cluster.IsSingleNode()
		Expect(err).ToNot(HaveOccurred(), "failed to detect whether cluster is single-node")
		if isSNO {
			Skip("This test targets MNO clusters with worker nodes; single-node clusters are out of scope")
		}

		perfProfile, err := profiles.GetByNodeLabels(testutils.NodeSelectorLabels)
		Expect(err).ToNot(HaveOccurred(), "failed to get performance profile for tuned reboot test")
		performanceParentTunedProfile = fmt.Sprintf("openshift-node-performance-%s", perfProfile.Name)

		workerCNFNodes, err = nodes.GetByLabels(testutils.NodeSelectorLabels)
		Expect(err).ToNot(HaveOccurred(), "failed to list worker CNF nodes by selector labels")
		workerCNFNodes, err = nodes.MatchingOptionalSelector(workerCNFNodes)
		Expect(err).ToNot(HaveOccurred(), "failed to apply optional node selector to worker CNF nodes")
		Expect(workerCNFNodes).ToNot(BeEmpty(), "expected at least one worker CNF node for tuned reboot test")

		targetNode = &workerCNFNodes[0]
		testlog.Info("selected first worker CNF node as reboot target for tuned reboot test")

		if existing := getTunedProfile(tunedRebootPatchName); existing != nil {
			testlog.Infof("Deleting Tuned Profile Patch: %s", tunedRebootPatchName)
			Expect(testclient.ControlPlaneClient.Delete(ctx, existing)).To(Succeed())
			waitForNodeTunedProfileApplied(cs, workerCNFNodes[0].Name, performanceParentTunedProfile)
		}

		tunedPatch, err = createTunedObject("", tunedRebootSHMMNI, tunedRebootPatchName, performanceParentTunedProfile)
		Expect(err).ToNot(HaveOccurred(), "failed to create tuned profile patch for reboot test")

		waitForNodeTunedProfileApplied(cs, targetNode.Name, tunedRebootPatchName)
	})

	AfterAll(func() {
		if tunedPatch == nil {
			return
		}
		Eventually(func() error {
			err := testclient.ControlPlaneClient.Delete(ctx, tunedPatch)
			if errors.IsNotFound(err) {
				return nil
			}
			return err
		}, 2*time.Minute, 10*time.Second).Should(Succeed(), "failed to delete tuned profile patch during test cleanup")
		if len(workerCNFNodes) == 0 {
			return
		}
		waitForNodeTunedProfileApplied(cs, workerCNFNodes[0].Name, performanceParentTunedProfile)
	})

	It("should keep TuneD profile healthy after worker reboot", func() {
		previousBootID, err := nodes.GetBootID(targetNode.Name)
		Expect(err).ToNot(HaveOccurred(), "failed to read boot ID before worker reboot")
		Expect(previousBootID).ToNot(BeEmpty(), "boot ID must be set before reboot to detect an actual restart")

		By("Rebooting target worker node")
		_, rebootErr := nodes.ExecCommand(ctx, targetNode, []string{"sh", "-c", rebootNodeCommand})
		if rebootErr != nil {
			testlog.Infof("reboot exec returned an error (may be expected once the node shuts down): %v", rebootErr)
			Eventually(func(g Gomega) {
				node, getErr := nodes.GetByName(targetNode.Name)
				if getErr != nil {
					return
				}
				if node.Status.NodeInfo.BootID != previousBootID {
					return
				}
				for _, c := range node.Status.Conditions {
					if c.Type == corev1.NodeReady && c.Status != corev1.ConditionTrue {
						return
					}
				}
				g.Expect(false).To(BeTrue(), "reboot command did not trigger node shutdown on the target worker")
			}, 2*time.Minute, 5*time.Second).Should(Succeed(), "reboot command failed to start on the target worker")
		}
		nodes.WaitForRebootedOrFail("tuned-reboot", targetNode.Name, previousBootID, 20*time.Minute, 10*time.Second)

		By("Waiting for the TuneD daemon on the rebooted node")
		nodes.TunedForNode(targetNode, isSNO)

		By("Verifying patched kernel.shmmni after reboot")
		expectKernelSHMMNIOnNode(ctx, targetNode, tunedRebootSHMMNI)

		By("Verifying TuneD profile is applied and not degraded after reboot")
		expectTunedProfileHealthyOnNode(ctx, cs, targetNode, tunedRebootPatchName)
	})
})

// waitForNodeTunedProfileApplied waits until the node's Profile CR reports the expected
// active TuneD profile (Status.TunedProfile) with Applied=True and Degraded=False.
func waitForNodeTunedProfileApplied(cs *framework.ClientSet, nodeName, expectedTunedProfile string) {
	GinkgoHelper()
	Expect(util.WaitForProfileConditionStatus(cs, tunedProfilePollInterval, 2*time.Minute, nodeName, expectedTunedProfile,
		tunedv1.TunedProfileApplied, corev1.ConditionTrue)).To(Succeed(),
		"Timed out waiting for TuneD profile %q to be applied on node %s", expectedTunedProfile, nodeName)
	Expect(util.WaitForProfileConditionStatus(cs, tunedProfilePollInterval, 2*time.Minute, nodeName, expectedTunedProfile,
		tunedv1.TunedDegraded, corev1.ConditionFalse)).To(Succeed(),
		"Timed out waiting for TuneD profile %q to be healthy on node %s", expectedTunedProfile, nodeName)
}

// expectTunedProfileHealthyOnNode waits until the TuneD Profile is applied and not degraded.
// Run after post-reboot sysctl checks so assertions reflect the current boot. On VM nodes a
// True Degraded condition is logged as a warning only.
func expectTunedProfileHealthyOnNode(ctx context.Context, cs *framework.ClientSet, node *corev1.Node, expectedTunedProfile string) {
	GinkgoHelper()

	Expect(util.WaitForProfileConditionStatus(cs, tunedProfilePollInterval, 10*time.Minute, node.Name, expectedTunedProfile,
		tunedv1.TunedProfileApplied, corev1.ConditionTrue)).To(Succeed(),
		"TuneD profile %q was not applied on node %s after reboot", expectedTunedProfile, node.Name)

	Eventually(func(g Gomega) {
		key := types.NamespacedName{
			Name:      node.Name,
			Namespace: components.NamespaceNodeTuningOperator,
		}
		tunedProfile := &tunedv1.Profile{}
		g.Expect(testclient.DataPlaneClient.Get(ctx, key, tunedProfile)).To(Succeed(),
			"failed to get TuneD Profile for reboot target worker")

		g.Expect(tunedProfile.Status.TunedProfile).To(Equal(expectedTunedProfile),
			"unexpected active TuneD profile on node after reboot")

		degraded := findTunedProfileCondition(tunedProfile.Status.Conditions, tunedv1.TunedDegraded)
		g.Expect(degraded).ToNot(BeNil(), "Degraded condition not found in TuneD profile status")

		if degraded.Status == corev1.ConditionTrue {
			isVM, err := infrastructure.IsVM(context.TODO(), node)
			g.Expect(err).ToNot(HaveOccurred(), "failed to detect whether reboot target runs on VM infrastructure")
			if isVM {
				testlog.Warning("TuneD profile is degraded on a VM worker after reboot")
				return
			}
		}
		g.Expect(degraded.Status).To(Equal(corev1.ConditionFalse),
			"TuneD profile must not be degraded on the target worker after reboot")
	}).WithTimeout(10*time.Minute).WithPolling(tunedProfilePollInterval).Should(Succeed(),
		"TuneD profile did not report healthy degraded status after reboot")
}

// expectKernelSHMMNIOnNode verifies kernel.shmmni on the node matches the patched value.
func expectKernelSHMMNIOnNode(ctx context.Context, node *corev1.Node, expected string) {
	GinkgoHelper()
	execSysctlOnWorkers(ctx, []corev1.Node{*node}, map[string]string{
		"kernel.shmmni": expected,
	})
}

// findTunedProfileCondition returns the Profile status condition of the given type, if present.
func findTunedProfileCondition(conditions []tunedv1.StatusCondition, conditionType tunedv1.ConditionType) *tunedv1.StatusCondition {
	for _, condition := range conditions {
		if condition.Type == conditionType {
			return &condition
		}
	}
	return nil
}
