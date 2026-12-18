package machineconfig

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"k8s.io/utils/ptr"

	igntypes "github.com/coreos/ignition/v2/config/v3_2/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"
	configv1 "github.com/openshift/api/config/v1"
	performancev2 "github.com/openshift/cluster-node-tuning-operator/pkg/apis/performanceprofile/v2"
	"sigs.k8s.io/yaml"

	"github.com/openshift/cluster-node-tuning-operator/pkg/performanceprofile/controller/performanceprofile/components"
	testutils "github.com/openshift/cluster-node-tuning-operator/pkg/performanceprofile/utils/testing"
)

var spaceRegex = regexp.MustCompile(`\s*`)

const hugepagesAllocationService = `
      - contents: |
          [Unit]
          Description=Hugepages-1048576kB allocation on the node 0
          Before=kubelet.service

          [Service]
          Environment=HUGEPAGES_COUNT=4
          Environment=HUGEPAGES_SIZE=1048576
          Environment=NUMA_NODE=0
          Type=oneshot
          RemainAfterExit=true
          ExecStart=/usr/local/bin/hugepages-allocation.sh

          [Install]
          WantedBy=multi-user.target
        enabled: true
        name: hugepages-allocation-1048576kB-NUMA0.service
`

const offlineCPUS = `
      - contents: |
          [Unit]
          Description=Set cpus offline: 6,7
          Before=kubelet.service

          [Service]
          Environment=OFFLINE_CPUS=6,7
          Type=oneshot
          RemainAfterExit=true
          ExecStart=/usr/local/bin/set-cpus-offline.sh

          [Install]
          WantedBy=multi-user.target
        enabled: true
        name: set-cpus-offline.service
`

const clearBannedCPUs = `
      - contents: |
          [Unit]
          Description=Clear the IRQBalance Banned CPU mask early in the boot
          Before=kubelet.service
          Before=irqbalance.service

          [Service]
          Type=oneshot
          RemainAfterExit=true
          ExecStart=/usr/local/bin/clear-irqbalance-banned-cpus.sh

          [Install]
          WantedBy=multi-user.target
        enabled: true
        name: clear-irqbalance-banned-cpus.service
`

var CPUs = []int{1, 2, 3, 4, 5, 6, 7, 8, 9}
var CPUstring = "1,2,3,4,5,6,7,8,9"

var _ = Describe("Machine Config", func() {

	Context("machine config creation ", func() {
		It("should create machine config with valid assets", func() {
			profile := testutils.NewPerformanceProfile("test")
			profile.Spec.HugePages.Pages[0].Node = ptr.To(int32(0))

			_, err := New(profile, &components.MachineConfigOptions{})
			Expect(err).ToNot(HaveOccurred())
		})
	})

	Context("machine config creation with disabled RPS", func() {
		It("should create machine config with no trace of RPS", func() {
			profile := testutils.NewPerformanceProfile("test")
			profile.Annotations = map[string]string{}
			profile.Annotations[performancev2.PerformanceProfileEnableRpsAnnotation] = "false"

			mc, err := New(profile, &components.MachineConfigOptions{})
			Expect(err).ToNot(HaveOccurred())

			result := igntypes.Config{}

			err = json.Unmarshal(mc.Spec.Config.Raw, &result)
			Expect(err).ToNot(HaveOccurred())

			for _, f := range result.Storage.Files {
				Expect(f.Path).To(Not(ContainSubstring("rps")), "rps configuration %s should not be present", f.Path)
			}

			for _, f := range result.Systemd.Units {
				Expect(f.Name).To(Not(ContainSubstring("rps")), "rps systemd unit %s should not be present", f.Name)
			}
		})

		It("should create machine config with no trace of RPS when explicitly disabled with 'disable'", func() {
			profile := testutils.NewPerformanceProfile("test")
			profile.Annotations = map[string]string{}
			profile.Annotations[performancev2.PerformanceProfileEnableRpsAnnotation] = "disable"

			mc, err := New(profile, &components.MachineConfigOptions{})
			Expect(err).ToNot(HaveOccurred())

			result := igntypes.Config{}

			err = json.Unmarshal(mc.Spec.Config.Raw, &result)
			Expect(err).ToNot(HaveOccurred())

			for _, f := range result.Storage.Files {
				Expect(f.Path).To(Not(ContainSubstring("rps")), "rps configuration %s should not be present", f.Path)
			}

			for _, f := range result.Systemd.Units {
				Expect(f.Name).To(Not(ContainSubstring("rps")), "rps systemd unit %s should not be present", f.Name)
			}
		})
	})

	Context("machine config creation with CRI-O runtime config", func() {
		crioRuntimeConfigPath := filepath.Join(crioConfd, crioRuntimesConfig)

		It("should create machine config with exec-cpu-affinity set by default", func() {
			profile := testutils.NewPerformanceProfile("test")

			mc, err := New(profile, &components.MachineConfigOptions{})
			Expect(err).ToNot(HaveOccurred())

			result := igntypes.Config{}
			Expect(json.Unmarshal(mc.Spec.Config.Raw, &result)).To(Succeed())

			var content string
			for _, f := range result.Storage.Files {
				if f.Path == crioRuntimeConfigPath {
					base64Data := strings.TrimPrefix(*f.Contents.Source, "data:text/plain;charset=utf-8;base64,")
					decoded, err := base64.StdEncoding.DecodeString(base64Data)
					Expect(err).ToNot(HaveOccurred())
					content = string(decoded)
					break
				}
			}
			Expect(content).ToNot(BeEmpty(), "crio runtime config not found")
			Expect(content).To(ContainSubstring("exec_cpu_affinity = \"first\""))
		})

		It("should create machine config without exec-cpu-affinity when annotation is set to none", func() {
			profile := testutils.NewPerformanceProfile("test")
			profile.Annotations = map[string]string{}
			profile.Annotations[performancev2.PerformanceProfileExecCPUAffinityAnnotation] = performancev2.PerformanceProfileExecCPUAffinityDisable

			mc, err := New(profile, &components.MachineConfigOptions{})
			Expect(err).ToNot(HaveOccurred())

			result := igntypes.Config{}
			Expect(json.Unmarshal(mc.Spec.Config.Raw, &result)).To(Succeed())

			var content string
			for _, f := range result.Storage.Files {
				if f.Path == crioRuntimeConfigPath {
					base64Data := strings.TrimPrefix(*f.Contents.Source, "data:text/plain;charset=utf-8;base64,")
					decoded, err := base64.StdEncoding.DecodeString(base64Data)
					Expect(err).ToNot(HaveOccurred())
					content = string(decoded)
					break
				}
			}
			Expect(content).ToNot(BeEmpty(), "crio runtime config not found")
			Expect(content).To(Not(ContainSubstring("exec_cpu_affinity = \"first\"")))
		})

		It("should create machine config with min_injected_gomaxprocs set to 4", func() {
			profile := testutils.NewPerformanceProfile("test")

			mc, err := New(profile, &components.MachineConfigOptions{})
			Expect(err).ToNot(HaveOccurred())

			result := igntypes.Config{}
			Expect(json.Unmarshal(mc.Spec.Config.Raw, &result)).To(Succeed())

			var content string
			for _, f := range result.Storage.Files {
				if f.Path == crioRuntimeConfigPath {
					base64Data := strings.TrimPrefix(*f.Contents.Source, "data:text/plain;charset=utf-8;base64,")
					decoded, err := base64.StdEncoding.DecodeString(base64Data)
					Expect(err).ToNot(HaveOccurred())
					content = string(decoded)
					break
				}
			}
			Expect(content).ToNot(BeEmpty(), "crio runtime config not found")
			Expect(content).To(ContainSubstring("min_injected_gomaxprocs = 4"))
		})
	})

	Context("machine config creation with enabled RPS using alternative values", func() {
		It("should create machine config with RPS configuration when enabled with 'enable'", func() {
			profile := testutils.NewPerformanceProfile("test")
			profile.Annotations = map[string]string{}
			profile.Annotations[performancev2.PerformanceProfileEnableRpsAnnotation] = "enable"

			mc, err := New(profile, &components.MachineConfigOptions{})
			Expect(err).ToNot(HaveOccurred())

			result := igntypes.Config{}

			err = json.Unmarshal(mc.Spec.Config.Raw, &result)
			Expect(err).ToNot(HaveOccurred())

			// Should have RPS-related files and services
			rpsFilesFound := false
			for _, f := range result.Storage.Files {
				if strings.Contains(f.Path, "rps") {
					rpsFilesFound = true
					break
				}
			}
			Expect(rpsFilesFound).To(BeTrue(), "RPS configuration files should be present")
		})
	})

	Context("with hugepages with specified NUMA node and offlinedCPUs", func() {
		var manifest string

		BeforeEach(func() {
			profile := testutils.NewPerformanceProfile("test")
			profile.Spec.HugePages.Pages[0].Node = ptr.To(int32(0))

			labelKey, labelValue := components.GetFirstKeyAndValue(profile.Spec.MachineConfigLabel)
			mc, err := New(profile, &components.MachineConfigOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(mc.Spec.KernelType).To(Equal(MCKernelRT))

			y, err := yaml.Marshal(mc)
			Expect(err).ToNot(HaveOccurred())

			manifest = string(y)
			Expect(manifest).To(ContainSubstring(fmt.Sprintf("%s: %s", labelKey, labelValue)))
		})

		It("should not add hugepages kernel boot parameters", func() {
			Expect(manifest).ToNot(ContainSubstring("- hugepagesz=1G"))
			Expect(manifest).ToNot(ContainSubstring("- hugepages=4"))
		})

		It("should add systemd unit to allocate hugepages", func() {
			Expect(manifest).To(ContainSubstring(hugepagesAllocationService))
		})

		It("should add systemd unit to offlineCPUs", func() {
			Expect(manifest).To(ContainSubstring(offlineCPUS))
		})

		// doesn't depend on hugepages or offlined CPUs
		It("should create systemd unit for clearing banned CPUs", func() {
			Expect(manifest).To(ContainSubstring(clearBannedCPUs))
		})
	})

	Context("stalld backend configuration", func() {
		It("should include stalld sysconfig and systemd dropin files", func() {
			profile := testutils.NewPerformanceProfile("test")

			mc, err := New(profile, &components.MachineConfigOptions{})
			Expect(err).ToNot(HaveOccurred())

			result := igntypes.Config{}
			Expect(json.Unmarshal(mc.Spec.Config.Raw, &result)).To(Succeed())

			fileContents := map[string]string{}
			for _, f := range result.Storage.Files {
				Expect(f.Contents.Source).ToNot(BeNil(), "file %s has nil source", f.Path)
				base64Data := strings.TrimPrefix(*f.Contents.Source, "data:text/plain;charset=utf-8;base64,")
				decoded, err := base64.StdEncoding.DecodeString(base64Data)
				Expect(err).ToNot(HaveOccurred())
				fileContents[f.Path] = string(decoded)
			}

			Expect(fileContents).To(HaveKeyWithValue("/etc/sysconfig/stalld-backend", "BE=\"-b sched_debug\"\n"))
			Expect(fileContents).To(HaveKeyWithValue("/etc/systemd/system/stalld.service.d/stalld-backend.conf", "[Service]\nEnvironmentFile=/etc/sysconfig/stalld-backend\n"))
		})
	})

	Context("check listToString ", func() {
		It("should create string from CPUSet", func() {
			res := components.ListToString(CPUs)
			Expect(res).To(Equal(CPUstring))
		})
	})

	Context("check systemd units", func() {
		It("should generate clear-banned-cpus unit", func() {
			irqOpts, err := getIRQBalanceBannedCPUsOptions("")
			Expect(err).ToNot(HaveOccurred())
			unit, err := getSystemdContent(irqOpts)
			Expect(err).ToNot(HaveOccurred())
			expected := `[Unit]
Description=Clear the IRQBalance Banned CPU mask early in the boot
Before=kubelet.service
Before=irqbalance.service

[Service]
Type=oneshot
RemainAfterExit=true
ExecStart=/usr/local/bin/clear-irqbalance-banned-cpus.sh

[Install]
WantedBy=multi-user.target
`
			Expect(unit).To(Equal(expected))
		})
	})
})

var _ = Describe("Pinning Config", func() {
	type test struct {
		desc        string
		src         string
		cpuSet      *performancev2.CPU
		expected    string
		expectedErr types.GomegaMatcher
	}

	var testCases []test
	testCases = append(testCases, test{
		desc: "pinned workloads infrastructure, should render pinned crio config",
		src:  crioPartitioningConfig,
		cpuSet: &performancev2.CPU{
			Reserved: cpuSetRef("0-1"),
			Isolated: cpuSetRef("2-3"),
		},
		expected: `
			[crio.runtime.workloads.management]
			activation_annotation = "target.workload.openshift.io/management"
			annotation_prefix = "resources.workload.openshift.io"
			resources = { "cpushares" = 0, "cpuset" = "0-1" }
			`,
	})
	testCases = append(testCases, test{
		desc: "pinned workloads infrastructure, should render openshift pinning config",
		src:  ocpPartitioningConfig,
		cpuSet: &performancev2.CPU{
			Reserved: cpuSetRef("0-1"),
			Isolated: cpuSetRef("2-3"),
		},
		expected: `
			{
				"management": {
					"cpuset": "0-1"
				}
			}
			`,
	})
	testCases = append(testCases, test{
		desc:        "should fail when CPUSet is nil",
		src:         ocpPartitioningConfig,
		cpuSet:      nil,
		expectedErr: Equal(errors.New("cpu value is required, skipping generating file")),
	})

	Describe("Pinning Config", func() {
		for _, t := range testCases {
			tc := t
			When(tc.desc, func() {
				It("should match expected", func() {
					f, err := renderManagementCPUPinningConfig(tc.cpuSet, tc.src)
					if tc.expectedErr == nil {
						tc.expectedErr = BeNil()
					}
					Expect(err).Should(tc.expectedErr)

					result := removeAllWhiteSpace(string(f))
					expected := removeAllWhiteSpace(tc.expected)

					Expect(result).To(Equal(expected))
				})
			})
		}
	})
})

var _ = Describe("Bootstrap Pinning Config", func() {

	allNodes := configv1.CPUPartitioningAllNodes
	none := configv1.CPUPartitioningNone
	defaultEmptyCrio := []byte(`
[crio.runtime.workloads.management]
activation_annotation = "target.workload.openshift.io/management"
annotation_prefix = "resources.workload.openshift.io"
resources = { "cpushares" = 0, "cpuset" = "" }
`)
	defaultEmptyKubelet := []byte(`
{
  "management": {
    "cpuset": ""
  }
}
`)

	expected := map[string][]byte{
		"/etc/kubernetes/openshift-workload-pinning":             defaultEmptyKubelet,
		"/etc/crio/crio.conf.d/01-workload-pinning-default.conf": defaultEmptyCrio,
	}

	Context("should generate config", func() {
		It("when cpu partitioning set", func() {
			mc, err := BootstrapWorkloadPinningMC("master", &allNodes)
			Expect(err).ToNot(HaveOccurred())
			Expect(mc).ToNot(BeNil())
		})

		It("with correct ignition configs", func() {
			mc, err := BootstrapWorkloadPinningMC("master", &allNodes)
			Expect(err).ToNot(HaveOccurred())

			result := igntypes.Config{}

			err = json.Unmarshal(mc.Spec.Config.Raw, &result)
			Expect(err).ToNot(HaveOccurred())
			Expect(result.Storage.Files).To(HaveLen(2))

			for _, f := range result.Storage.Files {
				nonEncodedContent, ok := expected[f.Path]
				Expect(ok).To(BeTrue(), "path %s is not present in expected map", f.Path)
				encoded := base64.StdEncoding.EncodeToString(nonEncodedContent)
				Expect(f.Contents.Source).ToNot(BeNil())
				Expect(*f.Contents.Source).To(
					Equal(fmt.Sprintf("%s,%s", defaultIgnitionContentSource, encoded)),
					"path %s contains content mismatch", f.Path)
			}
		})
	})

	Context("should not be generated", func() {
		It("with cpu partitioning set to none", func() {
			mc, err := BootstrapWorkloadPinningMC("master", &none)
			Expect(err).ToNot(HaveOccurred())
			Expect(mc).To(BeNil())
		})

		It("with nil being provided", func() {
			mc, err := BootstrapWorkloadPinningMC("master", nil)
			Expect(err).To(HaveOccurred())
			Expect(mc).To(BeNil())
		})
	})
})

var _ = Describe("Machine Config OVS-DPDK CPUs", func() {
	Context("ovs-dpdk-cpus-configure service and script", func() {
		It("should create ovs-dpdk-cpus-configure service when ovs-dpdk cpus are specified", func() {
			profile := testutils.NewPerformanceProfile("test")
			mc, err := New(profile, &components.MachineConfigOptions{
				OvsDpdkCPUs: "4-7",
			})
			Expect(err).ToNot(HaveOccurred())

			result := igntypes.Config{}
			err = json.Unmarshal(mc.Spec.Config.Raw, &result)
			Expect(err).ToNot(HaveOccurred())

			found := false
			for _, u := range result.Systemd.Units {
				if u.Name == "ovs-dpdk-cpus-configure.service" {
					found = true
					Expect(u.Enabled).ToNot(BeNil())
					Expect(*u.Enabled).To(BeTrue())
				}
			}
			Expect(found).To(BeTrue(), "ovs-dpdk-cpus-configure.service should be present")
		})

		It("should create ovs-dpdk-cpus-configure script when ovs-dpdk cpus are specified", func() {
			profile := testutils.NewPerformanceProfile("test")
			mc, err := New(profile, &components.MachineConfigOptions{
				OvsDpdkCPUs: "4-7",
			})
			Expect(err).ToNot(HaveOccurred())

			result := igntypes.Config{}
			err = json.Unmarshal(mc.Spec.Config.Raw, &result)
			Expect(err).ToNot(HaveOccurred())

			found := false
			for _, f := range result.Storage.Files {
				if f.Path == "/usr/local/bin/ovs-dpdk-cpus-configure.sh" {
					found = true
					break
				}
			}
			Expect(found).To(BeTrue(), "ovs-dpdk-cpus-configure.sh script should be present")
		})

		It("should not create ovs-dpdk-cpus-configure service when ovs-dpdk cpus are not specified", func() {
			profile := testutils.NewPerformanceProfile("test")
			mc, err := New(profile, &components.MachineConfigOptions{})
			Expect(err).ToNot(HaveOccurred())

			result := igntypes.Config{}
			err = json.Unmarshal(mc.Spec.Config.Raw, &result)
			Expect(err).ToNot(HaveOccurred())

			for _, u := range result.Systemd.Units {
				Expect(u.Name).ToNot(Equal("ovs-dpdk-cpus-configure.service"),
					"ovs-dpdk-cpus-configure.service should not be present when no OVS-DPDK CPUs")
			}
		})
	})

	Context("ovs-vswitchd drop-in with ovs-dpdk cpus", func() {
		It("should include OVS_DPDK_CPUS environment variable in ovs-vswitchd drop-in when OvsDpdkCPUs is set", func() {
			profile := testutils.NewPerformanceProfile("test")
			mc, err := New(profile, &components.MachineConfigOptions{
				OvsDpdkCPUs: "4-7",
			})
			Expect(err).ToNot(HaveOccurred())

			result := igntypes.Config{}
			err = json.Unmarshal(mc.Spec.Config.Raw, &result)
			Expect(err).ToNot(HaveOccurred())

			found := false
			foundDelegate := false
			for _, f := range result.Storage.Files {
				if strings.Contains(f.Path, "ovs-vswitchd.service.d") {
					base64Data := strings.TrimPrefix(*f.Contents.Source, "data:text/plain;charset=utf-8;base64,")
					decoded, err := base64.StdEncoding.DecodeString(base64Data)
					Expect(err).ToNot(HaveOccurred())
					content := string(decoded)
					if strings.Contains(content, "OVS_DPDK_CPUS=4-7") {
						found = true
					}
					if strings.Contains(content, "Delegate=cpuset cpu pids") {
						foundDelegate = true
					}
				}
			}
			Expect(found).To(BeTrue(), "ovs-vswitchd drop-in should contain Environment=OVS_DPDK_CPUS=4-7")
			Expect(foundDelegate).To(BeTrue(), "ovs-vswitchd drop-in should contain Delegate=cpuset cpu pids")
		})
	})

	Context("DisableLoadBalancingForOvsDpdk option", func() {
		It("should still create OVS slice regardless of DisableLoadBalancingForOvsDpdk", func() {
			profile := testutils.NewPerformanceProfile("test")
			mc, err := New(profile, &components.MachineConfigOptions{
				OvsDpdkCPUs:                    "4-7",
				DisableLoadBalancingForOvsDpdk: true,
			})
			Expect(err).ToNot(HaveOccurred())

			result := igntypes.Config{}
			err = json.Unmarshal(mc.Spec.Config.Raw, &result)
			Expect(err).ToNot(HaveOccurred())

			foundOvsSlice := false
			for _, f := range result.Storage.Files {
				if strings.Contains(f.Path, ovsSliceName) {
					foundOvsSlice = true
					break
				}
			}
			Expect(foundOvsSlice).To(BeTrue(), "OVS slice definition should still be present")
		})
	})

	Context("IRQBALANCE_BANNED_CPUS for ovs-dpdk cpus", func() {
		It("should set IRQBALANCE_BANNED_CPUS when ovs-dpdk cpus are specified", func() {
			profile := testutils.NewPerformanceProfile("test")
			ovsDpdkCPUs := performancev2.CPUSet("2-3")
			profile.Spec.CPU.OvsDpdk = &ovsDpdkCPUs
			mc, err := New(profile, &components.MachineConfigOptions{
				OvsDpdkCPUs: "2-3",
			})
			Expect(err).ToNot(HaveOccurred())

			result := igntypes.Config{}
			err = json.Unmarshal(mc.Spec.Config.Raw, &result)
			Expect(err).ToNot(HaveOccurred())

			found := false
			for _, u := range result.Systemd.Units {
				if u.Name == "clear-irqbalance-banned-cpus.service" && u.Contents != nil {
					if strings.Contains(*u.Contents, "OVS_DPDK_CPUS=c") {
						found = true
					}
				}
			}
			Expect(found).To(BeTrue(), "OVS_DPDK_CPUS should be set to hex mask of OVS-DPDK CPUs 2-3 (0xc)")
		})

		It("should not set IRQBALANCE_BANNED_CPUS when ovs-dpdk cpus are not specified", func() {
			profile := testutils.NewPerformanceProfile("test")
			mc, err := New(profile, &components.MachineConfigOptions{})
			Expect(err).ToNot(HaveOccurred())

			result := igntypes.Config{}
			err = json.Unmarshal(mc.Spec.Config.Raw, &result)
			Expect(err).ToNot(HaveOccurred())

			for _, u := range result.Systemd.Units {
				if u.Name == "clear-irqbalance-banned-cpus.service" && u.Contents != nil {
					Expect(*u.Contents).ToNot(ContainSubstring("OVS_DPDK_CPUS"),
						"IRQBALANCE_BANNED_CPUS should not be set when no OVS-DPDK CPUs")
				}
			}
		})
	})
})

var _ = Describe("Machine Config cpubalance", func() {
	DescribeTable("selects one balancing mechanism", func(annotations map[string]string, wantCPUBalance bool) {
		profile := testutils.NewPerformanceProfile("test")
		profile.Annotations = annotations
		mc, err := New(profile, nil)
		Expect(err).NotTo(HaveOccurred())

		var result igntypes.Config
		Expect(json.Unmarshal(mc.Spec.Config.Raw, &result)).To(Succeed())
		files := make(map[string]igntypes.File, len(result.Storage.Files))
		for _, file := range result.Storage.Files {
			files[file.Path] = file
		}
		units := make(map[string]igntypes.Unit, len(result.Systemd.Units))
		for _, unit := range result.Systemd.Units {
			units[unit.Name] = unit
		}

		const configPath = "/etc/cpubalance.d/cpubalance-ocp-fully-dynamic.toml"
		const triggerPath = "/var/lib/ovn-ic/etc/enable_dynamic_cpu_affinity"
		Expect(files).To(HaveKey("/etc/systemd/system/ovs.slice"))
		ovsDropins := make(map[string]string, 3)
		for _, service := range []string{"openvswitch", "ovsdb-server", "ovs-vswitchd"} {
			path := "/etc/systemd/system/" + service + ".service.d/01-use-ovs-slice.conf"
			Expect(files).To(HaveKey(path))
			ovsDropins[path] = fileContents(files, path)
		}
		if !wantCPUBalance {
			Expect(files).To(HaveKey(triggerPath))
			Expect(files).NotTo(HaveKey(configPath))
			Expect(units).NotTo(HaveKey("cpubalance.service"))
			Expect(units).NotTo(HaveKey("cpubalance-first.service"))
			Expect(units["ocp-tuned-one-shot.service"].Dropins).To(BeEmpty())
			for _, dropin := range cpubalanceSliceDropinPaths() {
				Expect(files).NotTo(HaveKey(dropin), "cpu weight drop-ins must not be deployed without cpubalance")
			}
			for _, dropin := range cpubalanceAllowedCPUDropinPaths() {
				Expect(files).NotTo(HaveKey(dropin), "AllowedCPUs boot floors must not be deployed without cpubalance")
			}
			Expect(files).NotTo(HaveKey("/etc/systemd/system/cpubalance-first.service.d/01-use-ovs-slice.conf"))
			for path, contents := range ovsDropins {
				Expect(contents).NotTo(ContainSubstring("cpubalance-first.service"),
					"OVS drop-in %s must not wait for cpubalance without the opt-in", path)
			}
			return
		}

		Expect(files).NotTo(HaveKey(triggerPath))
		Expect(files).To(HaveKey(configPath))
		config := files[configPath]
		Expect(config.Mode).To(HaveValue(Equal(0644)))
		Expect(config.Contents.Source).NotTo(BeNil())
		Expect(fileContents(files, configPath)).To(ContainSubstring(`shared = "(online - kubelet_pods + kubelet_reserved) & all_scheduled"`))

		Expect(units).To(HaveKey("cpubalance.service"))
		service := units["cpubalance.service"]
		Expect(service.Enabled).To(HaveValue(BeTrue()))
		Expect(service.Contents).To(BeNil(), "the RPM owns the daemon unit")
		Expect(service.Dropins).To(ConsistOf(And(
			HaveField("Name", Equal("01-cpubalance-node.conf")),
			// Ordering only: the RPM unit starts the daemon right after
			// the boot pass, before early TuneD; nothing to wait for.
			HaveField("Contents", HaveValue(And(
				ContainSubstring("Delegate=cpuset\n"),
				Not(ContainSubstring("After=ocp-tuned-one-shot.service")),
			))),
		)))

		// The RPM owns the boot pass too; only its OVS drop-in is generated.
		Expect(units).NotTo(HaveKey("cpubalance-first.service"))
		for path, contents := range ovsDropins {
			Expect(contents).To(And(
				ContainSubstring("Wants=cpubalance-first.service\n"),
				ContainSubstring("After=cpubalance-first.service\n"),
				ContainSubstring("Slice=ovs.slice\n"),
			), "OVS drop-in %s must wait for the boot pass", path)
		}
		// The boot pass pulls ovs.slice so the write finds the cgroup.
		firstPassSliceDropin := "/etc/systemd/system/cpubalance-first.service.d/01-use-ovs-slice.conf"
		Expect(files).To(HaveKey(firstPassSliceDropin))
		Expect(fileContents(files, firstPassSliceDropin)).To(And(
			ContainSubstring("Wants=ovs.slice\n"),
			ContainSubstring("After=ovs.slice\n"),
		))
		Expect(units).To(HaveKey("ocp-tuned-one-shot.service"))
		Expect(units["ocp-tuned-one-shot.service"].Dropins).To(ConsistOf(And(
			HaveField("Name", Equal("01-reload-cpubalance.conf")),
			HaveField("Contents", HaveValue(And(
				ContainSubstring("Wants=cpubalance-first.service\n"),
				ContainSubstring("After=cpubalance-first.service\n"),
				Not(ContainSubstring("Requires=cpubalance-first.service")),
				ContainSubstring("ExecStartPost=-/usr/bin/systemctl --no-block try-reload-or-restart cpubalance.service\n"),
			))),
		)))

		// testutils.NewPerformanceProfile reserves "0-3" (4 CPUs): the
		// housekeeping weight is 157 on kubelet's cpu.weight scale. kubelet
		// weights kubepods.slice itself with the isolated count (node
		// allocatable), so it gets no drop-in.
		for path, want := range map[string]string{
			"/etc/systemd/system/init.scope.d/10-cpubalance-cpu-weight.conf":    "[Scope]\nCPUWeight=157\n",
			"/etc/systemd/system/system.slice.d/10-cpubalance-cpu-weight.conf":  "[Slice]\nCPUWeight=157\n",
			"/etc/systemd/system/machine.slice.d/10-cpubalance-cpu-weight.conf": "[Slice]\nCPUWeight=157\n",
		} {
			Expect(files).To(HaveKey(path))
			Expect(files[path].Mode).To(HaveValue(Equal(0644)))
			Expect(fileContents(files, path)).To(ContainSubstring(want))
		}
		Expect(files).NotTo(HaveKey("/etc/systemd/system/kubepods.slice.d/10-cpubalance-cpu-weight.conf"),
			"kubelet derives the kubepods weight from node allocatable; no drop-in is needed")

		// The same slices carry an AllowedCPUs boot floor: reserved
		// until cpubalance's first pass, and re-applied by cpubalance's
		// runtime property afterwards, never a stale value. user.slice
		// keeps its floor: cpubalance does not manage it.
		for path, want := range map[string]string{
			"/etc/systemd/system/init.scope.d/10-cpubalance-allowed-cpus.conf":    "[Scope]\nAllowedCPUs=0-3\n",
			"/etc/systemd/system/system.slice.d/10-cpubalance-allowed-cpus.conf":  "[Slice]\nAllowedCPUs=0-3\n",
			"/etc/systemd/system/machine.slice.d/10-cpubalance-allowed-cpus.conf": "[Slice]\nAllowedCPUs=0-3\n",
			"/etc/systemd/system/user.slice.d/10-cpubalance-allowed-cpus.conf":    "[Slice]\nAllowedCPUs=0-3\n",
			"/etc/systemd/system/ovs.slice.d/10-cpubalance-allowed-cpus.conf":     "[Slice]\nAllowedCPUs=0-3\n",
		} {
			Expect(files).To(HaveKey(path))
			Expect(files[path].Mode).To(HaveValue(Equal(0644)))
			Expect(fileContents(files, path)).To(ContainSubstring(want))
		}

		// Without OVS-DPDK CPUs the ovsdpdk constant stays "none" in
		// the main configuration; no override file is deployed.
		Expect(files).NotTo(HaveKey("/etc/cpubalance.d/cpubalance-ovsdpdk.toml"))
	},
		Entry("with the exact opt-in", map[string]string{"cpubalance": "new"}, true),
		Entry("with no annotation", nil, false),
		Entry("with an unknown value", map[string]string{"cpubalance": "old"}, false),
	)
})

var _ = Describe("Machine Config cpubalance mixed cpus", func() {
	It("weights housekeeping by the reserved plus shared CPUs", func() {
		profile := testutils.NewPerformanceProfile("test")
		profile.Annotations = map[string]string{"cpubalance": "new"}
		mixedCpus := true
		profile.Spec.WorkloadHints = &performancev2.WorkloadHints{MixedCpus: &mixedCpus}
		// testutils.NewPerformanceProfile reserves "0-3" and shares "8-9":
		// 6 CPUs of expected occupancy, weight 235 on kubelet's
		// cpu.weight scale (4 CPUs would be 157, the non-mixed weight).
		mc, err := New(profile, &components.MachineConfigOptions{MixedCPUsEnabled: true})
		Expect(err).NotTo(HaveOccurred())

		var result igntypes.Config
		Expect(json.Unmarshal(mc.Spec.Config.Raw, &result)).To(Succeed())
		files := make(map[string]igntypes.File, len(result.Storage.Files))
		for _, file := range result.Storage.Files {
			files[file.Path] = file
		}
		for _, unit := range []string{"init.scope", "system.slice", "machine.slice"} {
			path := "/etc/systemd/system/" + unit + ".d/10-cpubalance-cpu-weight.conf"
			Expect(files).To(HaveKey(path))
			Expect(fileContents(files, path)).To(ContainSubstring("CPUWeight=235\n"),
				"housekeeping occupies reserved (0-3) plus shared (8-9) CPUs with mixed CPUs enabled")
		}
		// The boot floors stay reserved-only: they hold housekeeping
		// from the first moment of boot, and the first cpubalance pass
		// widens the pool (which includes the shared CPUs through the
		// kubelet reservedSystemCPUs derivation).
		Expect(fileContents(files, "/etc/systemd/system/system.slice.d/10-cpubalance-allowed-cpus.conf")).
			To(ContainSubstring("[Slice]\nAllowedCPUs=0-3\n"))
	})
})

var _ = Describe("Machine Config cpubalance ovs-dpdk", func() {
	It("adds the DPDK CPUs to the OVS slice mask and boot floor", func() {
		profile := testutils.NewPerformanceProfile("test")
		profile.Annotations = map[string]string{"cpubalance": "new"}
		ovsDpdkCPUs := performancev2.CPUSet("10-11")
		profile.Spec.CPU.OvsDpdk = &ovsDpdkCPUs
		mc, err := New(profile, nil)
		Expect(err).NotTo(HaveOccurred())

		var result igntypes.Config
		Expect(json.Unmarshal(mc.Spec.Config.Raw, &result)).To(Succeed())
		files := make(map[string]igntypes.File, len(result.Storage.Files))
		for _, file := range result.Storage.Files {
			files[file.Path] = file
		}

		// The override file replaces the main configuration's "none"
		// constant, so ovs = shared + ovsdpdk spans the PMD CPUs.
		const overridePath = "/etc/cpubalance.d/cpubalance-ovsdpdk.toml"
		Expect(files).To(HaveKey(overridePath))
		override := fileContents(files, overridePath)
		Expect(override).To(ContainSubstring("[override]\nconstants = true\n"))
		Expect(override).To(ContainSubstring("ovsdpdk = \"10-11\"\n"))

		// The OVS boot floor spans them too, so the fail-open path
		// (the boot pass failing) still lets ovs-vswitchd pin its PMD
		// threads; the other floors stay reserved-only.
		ovsFloor := "/etc/systemd/system/ovs.slice.d/10-cpubalance-allowed-cpus.conf"
		Expect(files).To(HaveKey(ovsFloor))
		Expect(fileContents(files, ovsFloor)).To(ContainSubstring("[Slice]\nAllowedCPUs=0-3,10-11\n"))
		Expect(fileContents(files, "/etc/systemd/system/system.slice.d/10-cpubalance-allowed-cpus.conf")).
			To(ContainSubstring("[Slice]\nAllowedCPUs=0-3\n"))
	})
})

func cpubalanceSliceDropinPaths() []string {
	return []string{
		"/etc/systemd/system/init.scope.d/10-cpubalance-cpu-weight.conf",
		"/etc/systemd/system/system.slice.d/10-cpubalance-cpu-weight.conf",
		"/etc/systemd/system/machine.slice.d/10-cpubalance-cpu-weight.conf",
	}
}

func cpubalanceAllowedCPUDropinPaths() []string {
	return []string{
		"/etc/systemd/system/init.scope.d/10-cpubalance-allowed-cpus.conf",
		"/etc/systemd/system/system.slice.d/10-cpubalance-allowed-cpus.conf",
		"/etc/systemd/system/machine.slice.d/10-cpubalance-allowed-cpus.conf",
		"/etc/systemd/system/user.slice.d/10-cpubalance-allowed-cpus.conf",
		"/etc/systemd/system/ovs.slice.d/10-cpubalance-allowed-cpus.conf",
	}
}

// fileContents decodes an ignition file's data-URL contents.
func fileContents(files map[string]igntypes.File, path string) string {
	ExpectWithOffset(1, files).To(HaveKey(path))
	source := files[path].Contents.Source
	ExpectWithOffset(1, source).NotTo(BeNil())
	encoded, ok := strings.CutPrefix(*source, "data:text/plain;charset=utf-8;base64,")
	ExpectWithOffset(1, ok).To(BeTrue())
	content, err := base64.StdEncoding.DecodeString(encoded)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return string(content)
}

var _ = DescribeTable("cpuWeightForCPUs", func(count int, want int64) {
	Expect(cpuWeightForCPUs(count)).To(Equal(want))
},
	// kubelet's scale: shares = count*1024, weight = 1 + (shares-2)*9999/262142.
	Entry("no CPUs gets the minimum weight", 0, int64(1)),
	Entry("one CPU", 1, int64(39)),
	Entry("two CPUs", 2, int64(79)),
	Entry("four CPUs", 4, int64(157)),
	Entry("256 CPUs saturates the shares range", 256, int64(10000)),
	Entry("more CPUs than the shares range", 512, int64(10000)),
)

var _ = Describe("Machine Config invalid input", func() {
	It("rejects a nil profile", func() {
		_, err := New(nil, nil)
		Expect(err).To(MatchError(ContainSubstring("profile is required")))
	})

	It("rejects a profile with no CPU configuration", func() {
		profile := testutils.NewPerformanceProfile("test")
		profile.Spec.CPU = nil
		_, err := New(profile, nil)
		Expect(err).To(MatchError(ContainSubstring("requires spec.cpu")))
	})

	It("rejects mixed CPUs without a shared CPU set", func() {
		profile := testutils.NewPerformanceProfile("test")
		profile.Spec.CPU.Shared = nil
		_, err := New(profile, &components.MachineConfigOptions{MixedCPUsEnabled: true})
		Expect(err).To(MatchError(ContainSubstring("requires spec.cpu.shared")))
	})
})

func removeAllWhiteSpace(str string) string {
	return spaceRegex.ReplaceAllString(str, "")
}

func cpuSetRef(set string) *performancev2.CPUSet {
	re := performancev2.CPUSet(set)
	return &re
}
