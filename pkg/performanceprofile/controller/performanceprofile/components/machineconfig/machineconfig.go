package machineconfig

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"text/template"

	assets "github.com/openshift/cluster-node-tuning-operator/assets/performanceprofile"

	"github.com/coreos/go-systemd/unit"
	igntypes "github.com/coreos/ignition/v2/config/v3_2/types"
	"github.com/docker/go-units"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/klog/v2"
	"k8s.io/utils/cpuset"
	"k8s.io/utils/ptr"

	apiconfigv1 "github.com/openshift/api/config/v1"
	machineconfigv1 "github.com/openshift/api/machineconfiguration/v1"
	performancev2 "github.com/openshift/cluster-node-tuning-operator/pkg/apis/performanceprofile/v2"
	"github.com/openshift/cluster-node-tuning-operator/pkg/performanceprofile/controller/performanceprofile/components"
	profilecomponent "github.com/openshift/cluster-node-tuning-operator/pkg/performanceprofile/controller/performanceprofile/components/profile"
)

const (
	defaultIgnitionVersion       = "3.2.0"
	defaultIgnitionContentSource = "data:text/plain;charset=utf-8;base64"
)

const (
	// MCKernelRT is the value of the kernel setting in MachineConfig for the RT kernel
	MCKernelRT = "realtime"
	// MCKernelDefault is the value of the kernel setting in MachineConfig for the default kernel
	MCKernelDefault = "default"
	// MCKernel64kPages is the value of the kernel setting in MachineConfig for 64k-pages kernel on aarch64
	MCKernel64kPages = "64k-pages"
	// HighPerformanceRuntime contains the name of the high-performance runtime
	HighPerformanceRuntime = "high-performance"

	bashScriptsDir     = "/usr/local/bin"
	crioConfd          = "/etc/crio/crio.conf.d"
	crioRuntimesConfig = "99-runtimes.conf"

	// sysctl config
	defaultRPSMaskConfig  = "99-default-rps-mask.conf"
	sysctlConfigDir       = "/etc/sysctl.d/"
	sysctlTemplateRPSMask = "RPSMask"

	// Workload partitioning configs
	kubernetesConfDir      = "/etc/kubernetes"
	crioPartitioningConfig = "99-workload-pinning.conf"
	ocpPartitioningConfig  = "openshift-workload-pinning"

	// MixedCPUs config
	mixedCPUsConfig = "openshift-workload-mixed-cpus"
	// TBD
	defaultContainersLimit = "256"

	udevRulesDir         = "/etc/udev/rules.d"
	udevPhysicalRpsRules = "99-netdev-physical-rps.rules"
	udevHotplugRules     = "40-redhat-hotplug.rules"
	// scripts
	hugepagesAllocation       = "hugepages-allocation"
	setCPUsOffline            = "set-cpus-offline"
	setRPSMask                = "set-rps-mask"
	clearIRQBalanceBannedCPUs = "clear-irqbalance-banned-cpus"

	ovsSliceName                     = "ovs.slice"
	ovsDynamicPinningTriggerFile     = "ovs-enable-dynamic-cpu-affinity"
	ovsDynamicPinningTriggerHostFile = "/var/lib/ovn-ic/etc/enable_dynamic_cpu_affinity"

	cpubalanceConfigDir     = "/etc/cpubalance.d"
	cpubalanceConfigFile    = "cpubalance-ocp-fully-dynamic.toml"
	cpubalanceService       = "cpubalance.service"
	cpubalanceReloadDropin  = "01-reload-cpubalance.conf"
	cpubalanceCPUDropinName = "10-cpubalance-cpu-weight.conf"

	// The CPU weight scale kubelet applies to the kubepods cgroup: a CPU
	// count becomes CFS shares (count * 1024) which become a cgroup v2
	// cpu.weight through 1 + (shares - 2) * 9999 / 262142
	// (k8s.io/kubernetes/pkg/kubelet/cm MilliCPUToShares and getCPUWeight).
	cpuSharesPerCPU = 1024
	minCPUShares    = 2
	maxCPUShares    = 262144
	maxCPUWeight    = 10000

	ovsDpdkCPUsConfigure = "ovs-dpdk-cpus-configure"

	cpusetConfigure = "cpuset-configure"

	// ExecCPUAffinity config
	execCPUAffinityFirst = "first"
)

const (
	systemdSectionUnit     = "Unit"
	systemdSectionService  = "Service"
	systemdSectionInstall  = "Install"
	systemdDescription     = "Description"
	systemdBefore          = "Before"
	systemdAfter           = "After"
	systemdEnvironment     = "Environment"
	systemdType            = "Type"
	systemdRemainAfterExit = "RemainAfterExit"
	systemdExecStart       = "ExecStart"
	systemdWantedBy        = "WantedBy"
)

const (
	systemdServiceIRQBalance   = "irqbalance.service"
	systemdServiceKubelet      = "kubelet.service"
	systemdServiceCrio         = "crio.service"
	systemdServiceTunedOneShot = "ocp-tuned-one-shot.service"
	systemdServiceTypeOneshot  = "oneshot"
	systemdTargetMultiUser     = "multi-user.target"
	systemdTrue                = "true"
)

const (
	environmentHugepagesSize  = "HUGEPAGES_SIZE"
	environmentHugepagesCount = "HUGEPAGES_COUNT"
	environmentNUMANode       = "NUMA_NODE"
	environmentOfflineCpus    = "OFFLINE_CPUS"
)

const (
	templateReservedCpus             = "ReservedCpus"
	templateSharedCpus               = "SharedCpus"
	templateContainersLimit          = "ContainersLimit"
	templateOvsSliceName             = "OvsSliceName"
	templateOvsSliceDefinitionFile   = "ovs.slice"
	templateOvsSliceUsageFile        = "01-use-ovs-slice.conf"
	templateWorkload                 = "Workload"
	templateCrioSharedCPUsAnnotation = "CrioSharedCPUsAnnotation"
	templateExecCPUAffinity          = "ExecCPUAffinity"
	templateMinInjectedGOMAXPROCS    = "MinInjectedGOMAXPROCS"
	templateOvsDpdkCpus              = "OvsDpdkCpus"
	templatePartitionType            = "PartitionType"
)

const crioMinGOMAXPROCS = 4

// New returns new machine configuration object for performance sensitive workloads
func New(profile *performancev2.PerformanceProfile, opts *components.MachineConfigOptions) (*machineconfigv1.MachineConfig, error) {
	if profile == nil {
		return nil, fmt.Errorf("performance profile is required")
	}
	if profile.Spec.CPU == nil {
		return nil, fmt.Errorf("performance profile %q requires spec.cpu", profile.Name)
	}
	if opts == nil {
		opts = &components.MachineConfigOptions{}
	}

	name := GetMachineConfigName(profile.Name)
	mc := &machineconfigv1.MachineConfig{
		TypeMeta: metav1.TypeMeta{
			APIVersion: machineconfigv1.GroupVersion.String(),
			Kind:       "MachineConfig",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: profilecomponent.GetMachineConfigLabel(profile),
		},
		Spec: machineconfigv1.MachineConfigSpec{},
	}

	ignitionConfig, err := getIgnitionConfig(profile, opts)
	if err != nil {
		return nil, err
	}

	rawIgnition, err := json.Marshal(ignitionConfig)
	if err != nil {
		return nil, err
	}
	mc.Spec.Config = runtime.RawExtension{Raw: rawIgnition}

	enableRTKernel := profile.Spec.RealTimeKernel != nil &&
		profile.Spec.RealTimeKernel.Enabled != nil &&
		*profile.Spec.RealTimeKernel.Enabled

	// Real time kernel with 64k-pages for aarch64 not yet supported and rejected in the validation webhook.
	if enableRTKernel {
		mc.Spec.KernelType = MCKernelRT
		klog.V(4).InfoS("MachineConfig realtime kernel type", "MachineConfig", mc.Name)
	} else if profile.Spec.KernelPageSize != nil && *profile.Spec.KernelPageSize == performancev2.KernelPageSize("64k") {
		// During validation, we ensure that nodes are based on aarch64 when the administrator specifies 64k for this field.
		// Hence, this assignment is guaranteed to be safe.
		mc.Spec.KernelType = MCKernel64kPages
		klog.V(4).InfoS("MachineConfig 64k-pages kernel type", "MachineConfig", mc.Name)
	} else {
		mc.Spec.KernelType = MCKernelDefault
		klog.V(4).InfoS("MachineConfig default kernel type", "MachineConfig", mc.Name)
	}

	return mc, nil
}

// GetMachineConfigName generates machine config name from the performance profile
func GetMachineConfigName(profileName string) string {
	name := components.GetComponentName(profileName, components.ComponentNamePrefix)
	return fmt.Sprintf("50-%s", name)
}

func getIgnitionConfig(profile *performancev2.PerformanceProfile, opts *components.MachineConfigOptions) (*igntypes.Config, error) {
	cpuBalanceEnabled := profilecomponent.IsCPUBalanceEnabled(profile)
	var scripts []string
	ignitionConfig := &igntypes.Config{
		Ignition: igntypes.Ignition{
			Version: defaultIgnitionVersion,
		},
		Storage: igntypes.Storage{
			Files: []igntypes.File{},
		},
	}

	// add script files under the node /usr/local/bin directory
	if profilecomponent.IsRpsEnabled(profile) {
		scripts = []string{hugepagesAllocation, setRPSMask, setCPUsOffline, clearIRQBalanceBannedCPUs}
	} else {
		// realtime is explicitly disabled by workload hint
		scripts = []string{hugepagesAllocation, setCPUsOffline, clearIRQBalanceBannedCPUs}
	}
	mode := 0700
	for _, script := range scripts {
		dst := getBashScriptPath(script)
		content, err := assets.Scripts.ReadFile(fmt.Sprintf("scripts/%s.sh", script))
		if err != nil {
			return nil, err
		}
		addContent(ignitionConfig, content, dst, &mode)
	}

	// add crio config snippet under the node /etc/crio/crio.conf.d/ directory
	crioConfdRuntimesMode := 0644
	crioConfigSnippetContent, err := renderCrioConfigSnippet(profile, filepath.Join("configs", crioRuntimesConfig), opts)
	if err != nil {
		return nil, err
	}
	crioConfSnippetDst := filepath.Join(crioConfd, crioRuntimesConfig)
	addContent(ignitionConfig, crioConfigSnippetContent, crioConfSnippetDst, &crioConfdRuntimesMode)

	// do not add RPS handling when realtime is explicitly disabled by workload hint
	if profilecomponent.IsRpsEnabled(profile) {
		// configure default rps mask applied to all network devices
		sysctlConfContent, err := renderSysctlConf(profile, filepath.Join("configs", defaultRPSMaskConfig))
		if err != nil {
			return nil, err
		}
		sysctlConfFileMode := 0644
		sysctlConfDst := filepath.Join(sysctlConfigDir, defaultRPSMaskConfig)
		addContent(ignitionConfig, sysctlConfContent, sysctlConfDst, &sysctlConfFileMode)

		// if RPS disabled for physical devices revert the default RPS mask to 0
		if !profilecomponent.IsPhysicalRpsEnabled(profile) {
			// add rps udev rule
			rpsRulesMode := 0644
			var rpsRulesContent []byte
			rpsRulesContent, err = assets.Configs.ReadFile(filepath.Join("configs", udevPhysicalRpsRules))

			if err != nil {
				return nil, err
			}
			rpsRulesDst := filepath.Join(udevRulesDir, udevPhysicalRpsRules)
			addContent(ignitionConfig, rpsRulesContent, rpsRulesDst, &rpsRulesMode)

			rpsService, err := getSystemdContent(getRPSUnitOptions("0"))
			if err != nil {
				return nil, err
			}

			ignitionConfig.Systemd.Units = append(ignitionConfig.Systemd.Units, igntypes.Unit{
				Contents: &rpsService,
				Name:     getSystemdService("update-rps@"),
			})
		}
	}

	if profile.Spec.HugePages != nil {
		for _, page := range profile.Spec.HugePages.Pages {
			// we already allocated non NUMA specific hugepages via kernel arguments
			if page.Node == nil {
				continue
			}

			hugepagesSize, err := GetHugepagesSizeKilobytes(page.Size)
			if err != nil {
				return nil, err
			}

			hugepagesService, err := getSystemdContent(getHugepagesAllocationUnitOptions(
				hugepagesSize,
				page.Count,
				*page.Node,
			))
			if err != nil {
				return nil, err
			}

			ignitionConfig.Systemd.Units = append(ignitionConfig.Systemd.Units, igntypes.Unit{
				Contents: &hugepagesService,
				Enabled:  ptr.To(true),
				Name:     getSystemdService(fmt.Sprintf("%s-%skB-NUMA%d", hugepagesAllocation, hugepagesSize, *page.Node)),
			})
		}
	}

	if profile.Spec.CPU != nil && profile.Spec.CPU.Reserved != nil {
		// Workload partitioning specific configuration
		clusterIsPinned := opts.PinningMode != nil && *opts.PinningMode == apiconfigv1.CPUPartitioningAllNodes
		if clusterIsPinned {
			crioPartitionFileData, err := renderManagementCPUPinningConfig(profile.Spec.CPU, crioPartitioningConfig)
			if err != nil {
				return nil, err
			}
			crioPartitionDst := filepath.Join(crioConfd, crioPartitioningConfig)
			addContent(ignitionConfig, crioPartitionFileData, crioPartitionDst, &crioConfdRuntimesMode)

			ocpPartitionFileData, err := renderManagementCPUPinningConfig(profile.Spec.CPU, ocpPartitioningConfig)
			if err != nil {
				return nil, err
			}
			ocpPartitionDst := filepath.Join(kubernetesConfDir, ocpPartitioningConfig)
			addContent(ignitionConfig, ocpPartitionFileData, ocpPartitionDst, &crioConfdRuntimesMode)
		}

		// Support for cpu balancing configuration on RHEL 9 with cgroupv1
		cpusetConfigureService, err := getSystemdContent(getCpusetConfigureServiceOptions())
		if err != nil {
			return nil, err
		}

		ignitionConfig.Systemd.Units = append(ignitionConfig.Systemd.Units, igntypes.Unit{
			Contents: &cpusetConfigureService,
			Enabled:  ptr.To(true),
			Name:     getSystemdService(cpusetConfigure),
		})

		dst := getBashScriptPath(cpusetConfigure)
		content, err := getTemplatedOvsFile(assets.Scripts, fmt.Sprintf("scripts/%s.sh", cpusetConfigure), ovsSliceName)
		if err != nil {
			return nil, err
		}
		addContent(ignitionConfig, content, dst, &mode)
	}

	if profile.Spec.CPU.Offlined != nil {
		offlinedCPUSList, err := cpuset.Parse(string(*profile.Spec.CPU.Offlined))
		if err != nil {
			return nil, err
		}
		offlinedCPUSstring := components.ListToString(offlinedCPUSList.List())
		offlineCPUsService, err := getSystemdContent(getOfflineCPUs(offlinedCPUSstring))
		if err != nil {
			return nil, err
		}

		ignitionConfig.Systemd.Units = append(ignitionConfig.Systemd.Units, igntypes.Unit{
			Contents: &offlineCPUsService,
			Enabled:  ptr.To(true),
			Name:     getSystemdService(setCPUsOffline),
		})

		// Shadow the vendor hotplug udev rule with a same-named file in /etc/udev/rules.d
		// so udev ignores /usr/lib/udev/rules.d/ and does not re-online CPUs offlined by the profile.
		// The file carries only a comment explaining the shadowing (see the asset for details).
		udevHotplugRuleMode := 0644
		udevHotplugRuleContent, err := assets.Configs.ReadFile(filepath.Join("configs", udevHotplugRules))
		if err != nil {
			return nil, err
		}
		addContent(ignitionConfig, udevHotplugRuleContent, filepath.Join(udevRulesDir, udevHotplugRules), &udevHotplugRuleMode)
	}

	irqBalanceOpts, err := getIRQBalanceBannedCPUsOptions(opts.OvsDpdkCPUs)
	if err != nil {
		return nil, err
	}
	clearIRQBalanceBannedCPUsService, err := getSystemdContent(irqBalanceOpts)
	if err != nil {
		return nil, err
	}

	ignitionConfig.Systemd.Units = append(ignitionConfig.Systemd.Units, igntypes.Unit{
		Contents: &clearIRQBalanceBannedCPUsService,
		Enabled:  ptr.To(true),
		Name:     getSystemdService(clearIRQBalanceBannedCPUs),
	})

	// add ocp-tuned-one-shot service
	tunedOneShot, err := embeddedEnabledUnit(systemdServiceTunedOneShot)
	if err != nil {
		return nil, err
	}
	if cpuBalanceEnabled {
		content, err := assets.Configs.ReadFile(filepath.Join("configs", cpubalanceReloadDropin))
		if err != nil {
			return nil, fmt.Errorf("read cpubalance reload drop-in: %w", err)
		}
		tunedOneShot.Dropins = []igntypes.Dropin{{Name: cpubalanceReloadDropin, Contents: ptr.To(string(content))}}
	}
	ignitionConfig.Systemd.Units = append(ignitionConfig.Systemd.Units, tunedOneShot)

	if ok, ovsSliceName := MoveOvsIntoOwnSlice(); ok {
		// Create the OVS slice that will lift the cpu restrictions for better kernel networking performance
		// This is technically not necessary as systemd is smart enough
		// to create a slice when a unit references it.
		// However, this allows us to set the resources allocated and the cpu balancing

		ovsCgroupUnit, err := getOvsSliceDefinition(ovsSliceName)
		if err != nil {
			return nil, err
		}

		ovsMode := 0644
		addContent(ignitionConfig, ovsCgroupUnit, "/etc/systemd/system/"+ovsSliceName, &ovsMode)

		// Configure OVS services to use the newly created slice
		serviceOvsSlice, err := getOvsSliceUsage(ovsSliceName)
		if err != nil {
			return nil, err
		}

		addContent(ignitionConfig, serviceOvsSlice, "/etc/systemd/system/openvswitch.service.d/"+templateOvsSliceUsageFile, &ovsMode)
		addContent(ignitionConfig, serviceOvsSlice, "/etc/systemd/system/ovsdb-server.service.d/"+templateOvsSliceUsageFile, &ovsMode)

		if opts.OvsDpdkCPUs != "" {
			vswitchdDropin := fmt.Sprintf("[Service]\nSlice=%s\nDelegate=cpuset cpu pids\nEnvironment=OVS_DPDK_CPUS=%s\n", ovsSliceName, opts.OvsDpdkCPUs)
			addContent(ignitionConfig, []byte(vswitchdDropin), "/etc/systemd/system/ovs-vswitchd.service.d/"+templateOvsSliceUsageFile, &ovsMode)
		} else {
			addContent(ignitionConfig, serviceOvsSlice, "/etc/systemd/system/ovs-vswitchd.service.d/"+templateOvsSliceUsageFile, &ovsMode)
		}

		// Only one mechanism may manage OVS affinity.
		if !cpuBalanceEnabled {
			content, err := getTemplatedOvsFile(assets.Configs, filepath.Join("configs", ovsDynamicPinningTriggerFile), ovsSliceName)
			if err != nil {
				return nil, err
			}
			addContent(ignitionConfig, content, ovsDynamicPinningTriggerHostFile, &ovsMode)
		}
	}

	if cpuBalanceEnabled {
		content, err := assets.Configs.ReadFile(filepath.Join("configs", cpubalanceConfigFile))
		if err != nil {
			return nil, fmt.Errorf("read cpubalance configuration: %w", err)
		}
		addContent(ignitionConfig, content, filepath.Join(cpubalanceConfigDir, cpubalanceConfigFile), ptr.To(0644))

		service, err := embeddedEnabledUnit(cpubalanceService)
		if err != nil {
			return nil, err
		}
		ignitionConfig.Systemd.Units = append(ignitionConfig.Systemd.Units, service)

		// cpubalance lets housekeeping services and pods share the same CPUs,
		// so weight the housekeeping slices by the reserved CPU count, on the
		// same scale kubelet uses to weight kubepods with the isolated count
		// (node allocatable). Without this, the systemd default weight of 100
		// has system services compete against the much higher weight kubelet
		// gives kubepods.
		dropins, err := getCPUBalanceSliceDropins(profile)
		if err != nil {
			return nil, err
		}
		for _, dropin := range dropins {
			addContent(ignitionConfig, []byte(dropin.contents), dropin.path, ptr.To(0644))
		}
	}

	if opts.OvsDpdkCPUs != "" {
		partitionType := "member"
		if opts.DisableLoadBalancingForOvsDpdk {
			partitionType = "isolated"
		}

		scriptContent, err := renderTemplatedFile(assets.Scripts, fmt.Sprintf("scripts/%s.sh", ovsDpdkCPUsConfigure), map[string]string{
			templateOvsDpdkCpus:   opts.OvsDpdkCPUs,
			templatePartitionType: partitionType,
		})
		if err != nil {
			return nil, err
		}
		dst := getBashScriptPath(ovsDpdkCPUsConfigure)
		scriptFileMode := 0700
		addContent(ignitionConfig, scriptContent, dst, &scriptFileMode)

		ovsDpdkConfigureServiceContent, err := getSystemdContent(getOvsDpdkCpusConfigureOptions())
		if err != nil {
			return nil, err
		}
		ignitionConfig.Systemd.Units = append(ignitionConfig.Systemd.Units, igntypes.Unit{
			Contents: &ovsDpdkConfigureServiceContent,
			Enabled:  ptr.To(true),
			Name:     getSystemdService(ovsDpdkCPUsConfigure),
		})
	}

	// Configure a systemd dropin and sysconfig file so stalld uses sched_debug as its backend.
	// The dropin has no effect if stalld is not running, so it is safe to include unconditionally.
	// This can potentially be removed when RHEL-175242 is fixed.
	stalldSysconfigContent := []byte("BE=\"-b sched_debug\"\n")
	stalldSysconfigMode := 0644
	addContent(ignitionConfig, stalldSysconfigContent, "/etc/sysconfig/stalld-backend", &stalldSysconfigMode)

	stalldDropinContent := []byte("[Service]\nEnvironmentFile=/etc/sysconfig/stalld-backend\n")
	addContent(ignitionConfig, stalldDropinContent, "/etc/systemd/system/stalld.service.d/stalld-backend.conf", &stalldSysconfigMode)

	if opts.MixedCPUsEnabled {
		// ContainersLimit should be exposed as user-facing API in future updates
		content, err := renderMixedCPUsConfig(defaultContainersLimit, filepath.Join("configs", mixedCPUsConfig))
		if err != nil {
			return nil, err
		}
		addContent(ignitionConfig, content, filepath.Join(kubernetesConfDir, mixedCPUsConfig), ptr.To[int](0644))
	}
	return ignitionConfig, nil
}

func MoveOvsIntoOwnSlice() (bool, string) {
	// Make sure this does not interfere with SNO and workload partitioning
	// where OVS is intentionally still running in reserved only due to
	// workload partitioning restricting the cpuset for OVN-K pods.
	//
	// This will be propagated by the ovkube-node cpu affinity logic
	// and restrict OVS to reserved only.
	return true, ovsSliceName
}

func getBashScriptPath(scriptName string) string {
	return fmt.Sprintf("%s/%s.sh", bashScriptsDir, scriptName)
}

func getSystemdEnvironment(key string, value string) string {
	return fmt.Sprintf("%s=%s", key, value)
}

func getSystemdService(serviceName string) string {
	return fmt.Sprintf("%s.service", serviceName)
}

func embeddedEnabledUnit(name string) (igntypes.Unit, error) {
	content, err := assets.Configs.ReadFile(filepath.Join("configs", name))
	if err != nil {
		return igntypes.Unit{}, fmt.Errorf("read unit %s: %w", name, err)
	}
	return igntypes.Unit{Name: name, Enabled: ptr.To(true), Contents: ptr.To(string(content))}, nil
}

// cpuWeightForCPUs converts a CPU count to a cgroup v2 cpu.weight on kubelet's
// scale, so the weights below stay comparable to the kubepods weight kubelet
// derives from node allocatable.
func cpuWeightForCPUs(count int) int64 {
	shares := max(int64(count)*cpuSharesPerCPU, minCPUShares)
	if shares >= maxCPUShares {
		return maxCPUWeight
	}
	return 1 + (shares-minCPUShares)*9999/262142
}

// sliceDropin is a systemd drop-in file deployed at a fixed path.
type sliceDropin struct {
	path     string
	contents string
}

// getCPUBalanceSliceDropins returns drop-ins that weight the housekeeping
// cgroups cpubalance lets mix with pods on the same CPUs, proportionally to
// the reserved CPU count. kubelet already weights kubepods.slice with the
// isolated CPU count (node allocatable) on the same scale, so both sides get
// CPU time proportional to the CPUs they are expected to occupy when they
// compete.
func getCPUBalanceSliceDropins(profile *performancev2.PerformanceProfile) ([]sliceDropin, error) {
	if profile.Spec.CPU.Reserved == nil {
		return nil, fmt.Errorf("performance profile %q requires spec.cpu.reserved", profile.Name)
	}
	reserved, err := cpuset.Parse(string(*profile.Spec.CPU.Reserved))
	if err != nil {
		return nil, fmt.Errorf("parse reserved CPUs %q: %w", string(*profile.Spec.CPU.Reserved), err)
	}

	// init.scope is a scope unit, the rest are slices. kubepods.slice is
	// deliberately absent: kubelet already weights it with the isolated CPU
	// count, derived from node allocatable, on this same scale.
	weighted := []struct {
		unit    string
		section string
	}{
		{unit: "init.scope", section: "Scope"},
		{unit: "system.slice", section: "Slice"},
		{unit: "machine.slice", section: "Slice"},
	}
	weight := fmt.Sprintf("CPUWeight=%d", cpuWeightForCPUs(reserved.Size()))

	dropins := make([]sliceDropin, 0, len(weighted))
	for _, w := range weighted {
		var contents strings.Builder
		fmt.Fprintln(&contents, "# Managed by the Node Tuning Operator. Do not edit.")
		fmt.Fprintln(&contents, "#")
		fmt.Fprintln(&contents, "# cpubalance lets housekeeping services and pods share the same CPUs.")
		fmt.Fprintln(&contents, "# Weight this cgroup by the number of reserved CPUs housekeeping is")
		fmt.Fprintln(&contents, "# expected to occupy, on kubelet's own cpu.weight scale, so housekeeping")
		fmt.Fprintln(&contents, "# and pods (which kubelet weights with the isolated CPU count) receive")
		fmt.Fprintln(&contents, "# CPU time proportional to their CPU count when they compete.")
		fmt.Fprintln(&contents, "")
		fmt.Fprintf(&contents, "[%s]\n", w.section)
		fmt.Fprintln(&contents, weight)
		dropins = append(dropins, sliceDropin{
			path:     "/etc/systemd/system/" + w.unit + ".d/" + cpubalanceCPUDropinName,
			contents: contents.String(),
		})
	}
	return dropins, nil
}

func getSystemdContent(options []*unit.UnitOption) (string, error) {
	outReader := unit.Serialize(options)
	outBytes, err := io.ReadAll(outReader)
	if err != nil {
		return "", err
	}
	return string(outBytes), nil
}

// GetHugepagesSizeKilobytes retruns hugepages size in kilobytes
// Validation ensures that hugepagesSize is compatible with the platform architecture,
// so encountering an error here is unexpected.
func GetHugepagesSizeKilobytes(hugepagesSize performancev2.HugePageSize) (string, error) {
	size, err := units.RAMInBytes(string(hugepagesSize))
	if err != nil {
		return "", fmt.Errorf("failed to parse hugepages size: %w", err)
	}

	return strconv.FormatInt(size/1024, 10), nil
}

func renderTemplatedFile(fsys fs.FS, templateName string, args map[string]string) ([]byte, error) {
	tmpl, err := template.ParseFS(fsys, templateName)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, args); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func getTemplatedOvsFile(fsys fs.FS, templateName string, name string) ([]byte, error) {
	return renderTemplatedFile(fsys, templateName, map[string]string{
		templateOvsSliceName: name,
	})
}

func getOvsSliceDefinition(name string) ([]byte, error) {
	return getTemplatedOvsFile(assets.Configs, filepath.Join("configs", templateOvsSliceDefinitionFile), name)
}

func getOvsSliceUsage(name string) ([]byte, error) {
	return getTemplatedOvsFile(assets.Configs, filepath.Join("configs", templateOvsSliceUsageFile), name)
}

func getCpusetConfigureServiceOptions() []*unit.UnitOption {
	return []*unit.UnitOption{
		// [Unit]
		// Description
		unit.NewUnitOption(systemdSectionUnit, systemdDescription, "Move services to reserved cpuset"),
		// Before
		unit.NewUnitOption(systemdSectionUnit, systemdBefore, systemdServiceKubelet),
		// After
		unit.NewUnitOption(systemdSectionUnit, systemdAfter, systemdServiceCrio),
		// Type
		unit.NewUnitOption(systemdSectionService, systemdType, systemdServiceTypeOneshot),
		// ExecStart
		unit.NewUnitOption(systemdSectionService, systemdExecStart, getBashScriptPath(cpusetConfigure)),
		// [Install]
		// WantedBy
		unit.NewUnitOption(systemdSectionInstall, systemdWantedBy, systemdTargetMultiUser+" "+systemdServiceCrio),
	}
}

func getOvsDpdkCpusConfigureOptions() []*unit.UnitOption {
	return []*unit.UnitOption{
		// [Unit]
		// Description
		unit.NewUnitOption(systemdSectionUnit, systemdDescription, "Configure OVS-DPDK cpuset partition inside ovs-vswitchd.service cgroup"),
		unit.NewUnitOption(systemdSectionUnit, "Requires", "ovs-vswitchd.service"),
		// Before
		unit.NewUnitOption(systemdSectionUnit, systemdBefore, systemdServiceKubelet),
		// After
		unit.NewUnitOption(systemdSectionUnit, systemdAfter, "ovs-vswitchd.service"),
		// [Service]
		// Type
		unit.NewUnitOption(systemdSectionService, systemdType, systemdServiceTypeOneshot),
		// RemainAfterExit
		unit.NewUnitOption(systemdSectionService, systemdRemainAfterExit, systemdTrue),
		// ExecStart
		unit.NewUnitOption(systemdSectionService, systemdExecStart, getBashScriptPath(ovsDpdkCPUsConfigure)),
		// [Install]
		// WantedBy
		unit.NewUnitOption(systemdSectionInstall, systemdWantedBy, systemdTargetMultiUser),
	}
}

func getIRQBalanceBannedCPUsOptions(ovsDpdkCPUs string) ([]*unit.UnitOption, error) {
	opts := []*unit.UnitOption{
		// [Unit]
		// Description
		unit.NewUnitOption(systemdSectionUnit, systemdDescription, "Clear the IRQBalance Banned CPU mask early in the boot"),
		// Before
		unit.NewUnitOption(systemdSectionUnit, systemdBefore, systemdServiceKubelet),
		unit.NewUnitOption(systemdSectionUnit, systemdBefore, systemdServiceIRQBalance),
		// [Service]
		// Type
		unit.NewUnitOption(systemdSectionService, systemdType, systemdServiceTypeOneshot),
		// RemainAfterExit
		unit.NewUnitOption(systemdSectionService, systemdRemainAfterExit, systemdTrue),
		// ExecStart
		unit.NewUnitOption(systemdSectionService, systemdExecStart, getBashScriptPath(clearIRQBalanceBannedCPUs)),
		// [Install]
		// WantedBy
		unit.NewUnitOption(systemdSectionInstall, systemdWantedBy, systemdTargetMultiUser),
	}
	if ovsDpdkCPUs != "" {
		ovsDpdkMask, err := components.CPUListToHexMask(ovsDpdkCPUs)
		if err != nil {
			return nil, fmt.Errorf("failed to convert OVS-DPDK CPUs %q to hex mask: %w", ovsDpdkCPUs, err)
		}
		opts = append(opts,
			unit.NewUnitOption(systemdSectionService, systemdEnvironment, getSystemdEnvironment("OVS_DPDK_CPUS", ovsDpdkMask)),
		)
	}
	return opts, nil
}

func getHugepagesAllocationUnitOptions(hugepagesSize string, hugepagesCount int32, numaNode int32) []*unit.UnitOption {
	return []*unit.UnitOption{
		// [Unit]
		// Description
		unit.NewUnitOption(systemdSectionUnit, systemdDescription, fmt.Sprintf("Hugepages-%skB allocation on the node %d", hugepagesSize, numaNode)),
		// Before
		unit.NewUnitOption(systemdSectionUnit, systemdBefore, systemdServiceKubelet),
		// [Service]
		// Environment
		unit.NewUnitOption(systemdSectionService, systemdEnvironment, getSystemdEnvironment(environmentHugepagesCount, fmt.Sprint(hugepagesCount))),
		unit.NewUnitOption(systemdSectionService, systemdEnvironment, getSystemdEnvironment(environmentHugepagesSize, hugepagesSize)),
		unit.NewUnitOption(systemdSectionService, systemdEnvironment, getSystemdEnvironment(environmentNUMANode, fmt.Sprint(numaNode))),
		// Type
		unit.NewUnitOption(systemdSectionService, systemdType, systemdServiceTypeOneshot),
		// RemainAfterExit
		unit.NewUnitOption(systemdSectionService, systemdRemainAfterExit, systemdTrue),
		// ExecStart
		unit.NewUnitOption(systemdSectionService, systemdExecStart, getBashScriptPath(hugepagesAllocation)),
		// [Install]
		// WantedBy
		unit.NewUnitOption(systemdSectionInstall, systemdWantedBy, systemdTargetMultiUser),
	}
}

func getOfflineCPUs(offlineCpus string) []*unit.UnitOption {
	return []*unit.UnitOption{
		// [Unit]
		// Description
		unit.NewUnitOption(systemdSectionUnit, systemdDescription, fmt.Sprintf("Set cpus offline: %s", offlineCpus)),
		// Before
		unit.NewUnitOption(systemdSectionUnit, systemdBefore, systemdServiceKubelet),
		// Environment
		unit.NewUnitOption(systemdSectionService, systemdEnvironment, getSystemdEnvironment(environmentOfflineCpus, offlineCpus)),
		// Type
		unit.NewUnitOption(systemdSectionService, systemdType, systemdServiceTypeOneshot),
		// RemainAfterExit
		unit.NewUnitOption(systemdSectionService, systemdRemainAfterExit, systemdTrue),
		// ExecStart
		unit.NewUnitOption(systemdSectionService, systemdExecStart, getBashScriptPath(setCPUsOffline)),
		// [Install]
		// WantedBy
		unit.NewUnitOption(systemdSectionInstall, systemdWantedBy, systemdTargetMultiUser),
	}
}

func getRPSUnitOptions(rpsMask string) []*unit.UnitOption {
	cmd := fmt.Sprintf("%s %%I %s", getBashScriptPath(setRPSMask), rpsMask)
	return []*unit.UnitOption{
		// [Unit]
		// Description
		unit.NewUnitOption(systemdSectionUnit, systemdDescription, "Sets network devices RPS mask"),
		// [Service]
		// Type
		unit.NewUnitOption(systemdSectionService, systemdType, systemdServiceTypeOneshot),
		// ExecStart
		unit.NewUnitOption(systemdSectionService, systemdExecStart, cmd),
	}
}

func addContent(ignitionConfig *igntypes.Config, content []byte, dst string, mode *int) {
	contentBase64 := base64.StdEncoding.EncodeToString(content)
	ignitionConfig.Storage.Files = append(ignitionConfig.Storage.Files, igntypes.File{
		Node: igntypes.Node{
			Path: dst,
		},
		FileEmbedded1: igntypes.FileEmbedded1{
			Contents: igntypes.Resource{
				Source: ptr.To[string](fmt.Sprintf("%s,%s", defaultIgnitionContentSource, contentBase64)),
			},
			Mode: mode,
		},
	})
}

func renderCrioConfigSnippet(profile *performancev2.PerformanceProfile, src string, opts *components.MachineConfigOptions) ([]byte, error) {
	templateArgs := map[string]string{}

	if profile.Spec.CPU.Reserved != nil {
		templateArgs[templateReservedCpus] = string(*profile.Spec.CPU.Reserved)
	}

	if profilecomponent.IsExecCPUAffinityEnabled(profile) {
		templateArgs[templateExecCPUAffinity] = execCPUAffinityFirst
	}

	if opts.MixedCPUsEnabled {
		if profile.Spec.CPU.Shared == nil {
			return nil, fmt.Errorf("performance profile %q requires spec.cpu.shared when mixed CPUs are enabled", profile.Name)
		}
		templateArgs[templateSharedCpus] = string(*profile.Spec.CPU.Shared)
		templateArgs[templateCrioSharedCPUsAnnotation] = "cpu-shared.crio.io"
	}

	templateArgs[templateMinInjectedGOMAXPROCS] = strconv.Itoa(crioMinGOMAXPROCS)

	profileTemplate, err := template.ParseFS(assets.Configs, src)
	if err != nil {
		return nil, err
	}

	crioConfig := &bytes.Buffer{}
	if err := profileTemplate.Execute(crioConfig, templateArgs); err != nil {
		return nil, err
	}

	return crioConfig.Bytes(), nil
}

// Render out the CPU pinning configuration for CRIO and Kubelet
// The rendered files will make use of the `reserved` CPUs to generate the configuration files.
// The template files listed below
// [./assets/performanceprofile/configs/99-workload-pinning.conf] - CRI-O Config
// [./assets/performanceprofile/configs/openshift-workload-pinning] - Kubelet Config
//
// Note:
// The CRI-O Config for `cpushares` must be set to zero.
// Not setting it causes the TOML to not be parsed by CRI-O which is why the template value is set to zero.
// Further, it should not be configurable through the API, as the Kubelet will inject the correct cpu share annotations according to the pod spec.
// Carried patches in https://github.com/openshift/kubernetes/pull/706
func renderManagementCPUPinningConfig(cpuv2 *performancev2.CPU, src string) ([]byte, error) {
	if cpuv2 == nil {
		return nil, fmt.Errorf("cpu value is required, skipping generating file")
	}
	// In the future we might enhance this to allow more annotations, currently it's assumed
	// this will only be related to management "Infrastrcture" workloads
	vars := map[string]string{
		templateWorkload:     "management",
		templateReservedCpus: string(*cpuv2.Reserved),
	}
	embdedFilePath := filepath.Join("configs", src)

	profileTemplate, err := template.ParseFS(assets.Configs, embdedFilePath)
	if err != nil {
		return nil, err
	}

	pinningConfigData := &bytes.Buffer{}
	if err := profileTemplate.Execute(pinningConfigData, vars); err != nil {
		return nil, err
	}

	return pinningConfigData.Bytes(), nil
}

// BootstrapWorkloadPinningMC creates an initial state MachineConfig resource that establishes an empty CPU set for both
// CRIO config and Kubelet config. The purpose is provide empty state initialization for both CRIO and Kubelet so that the nodes
// always start and join the cluster in a Workload Pinning configuration.
//
// When a performance profiles is created, they will override the config files in this MC with the desired CPU Set. If that performance
// profile were to be deleted later on, this initial MC will be the fallback that MCO re-renders and maintain a workload pinning configuration.
func BootstrapWorkloadPinningMC(role string, pinningMode *apiconfigv1.CPUPartitioningMode) (*machineconfigv1.MachineConfig, error) {
	if pinningMode == nil {
		return nil, fmt.Errorf("can not generate configs, CPUPartitioningMode is nil")
	}

	if *pinningMode != apiconfigv1.CPUPartitioningAllNodes {
		return nil, nil
	}

	mode := 420
	emptySet := performancev2.CPUSet("")
	emptySetCPU := performancev2.CPU{Reserved: &emptySet}

	ocpPartitionEmptySetFileData, err := renderManagementCPUPinningConfig(&emptySetCPU, ocpPartitioningConfig)
	if err != nil {
		return nil, err
	}

	crioPartitionEmptySetFileData, err := renderManagementCPUPinningConfig(&emptySetCPU, crioPartitioningConfig)
	if err != nil {
		return nil, err
	}

	// We add lower hierarchical config file name so as to not disturb any
	// pre-existing files that users might have for workload pinning
	crioDefaultPartitioningConfig := "01-workload-pinning-default.conf"

	mc := &machineconfigv1.MachineConfig{
		TypeMeta: metav1.TypeMeta{
			APIVersion: machineconfigv1.GroupVersion.String(),
			Kind:       "MachineConfig",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("01-%s-cpu-partitioning", role),
			Labels: map[string]string{
				"machineconfiguration.openshift.io/role": role,
			},
		},
		Spec: machineconfigv1.MachineConfigSpec{},
	}

	ignitionConfig := &igntypes.Config{
		Ignition: igntypes.Ignition{
			Version: igntypes.MaxVersion.String(),
		},
	}

	// Add empty set kubelet configuration file
	addContent(
		ignitionConfig,
		ocpPartitionEmptySetFileData,
		filepath.Join(kubernetesConfDir, ocpPartitioningConfig),
		&mode)
	// Add empty set crio configuration file
	addContent(
		ignitionConfig,
		crioPartitionEmptySetFileData,
		filepath.Join(crioConfd, crioDefaultPartitioningConfig),
		&mode)

	rawIgnition, err := json.Marshal(ignitionConfig)
	if err != nil {
		return nil, err
	}
	mc.Spec.Config = runtime.RawExtension{Raw: rawIgnition}
	return mc, nil
}

func renderSysctlConf(profile *performancev2.PerformanceProfile, src string) ([]byte, error) {
	if profile.Spec.CPU == nil || profile.Spec.CPU.Reserved == nil {
		return nil, nil
	}

	rpsMask, err := components.CPUListToMaskList(string(*profile.Spec.CPU.Reserved))
	if err != nil {
		return nil, err
	}

	templateArgs := map[string]string{
		sysctlTemplateRPSMask: rpsMask,
	}

	sysctlConfigTemplate, err := template.ParseFS(assets.Configs, src)
	if err != nil {
		return nil, err
	}

	sysctlConfig := &bytes.Buffer{}
	if err = sysctlConfigTemplate.Execute(sysctlConfig, templateArgs); err != nil {
		return nil, err
	}

	return sysctlConfig.Bytes(), nil
}

func renderMixedCPUsConfig(containersLimitValue string, src string) ([]byte, error) {
	templateArgs := map[string]string{
		templateContainersLimit: containersLimitValue,
	}
	mixedCPUsConfigTemplate, err := template.ParseFS(assets.Configs, src)
	if err != nil {
		return nil, err
	}
	mixedCpusConfig := &bytes.Buffer{}
	if err = mixedCPUsConfigTemplate.Execute(mixedCpusConfig, templateArgs); err != nil {
		return nil, err
	}
	return mixedCpusConfig.Bytes(), nil
}
