# cpubalance: CPU partitioning and boot order

Enabled per PerformanceProfile with the `cpubalance: "new"` annotation.
Requires cgroup v2 and the cpubalance RPM, which provides
`cpubalance.service` (the daemon) and `cpubalance-first.service` (one
boot pass).

## Partitioning structure

    shared = (online - kubelet_pods + kubelet_reserved) & all_scheduled
    ovs    = shared + ovsdpdk

    /sys/fs/cgroup
    ├── init.scope      AllowedCPUs = shared (pid 1, alone)
    ├── system.slice    AllowedCPUs = shared
    ├── machine.slice   AllowedCPUs = shared
    ├── ovs.slice       AllowedCPUs = ovs
    │   └── ovs-vswitchd.service    Slice=ovs.slice, Delegate=cpuset cpu pids
    │       └── ovsdpdk.slice       cpuset partition (member|isolated) on the ovsdpdk CPUs
    ├── user.slice      AllowedCPUs = reserved (unmanaged by cpubalance; the floor stays)
    └── kubepods.slice  kubelet-owned; cpubalance never touches it

- `shared` — every CPU not exclusively held by a guaranteed pod, plus
  the kubelet reserved CPUs (`reservedSystemCPUs` = reserved ∪ ovsdpdk,
  plus the mixed-CPUs shared set when enabled), capped at
  `all_scheduled`: the root cgroup's `cpuset.cpus.effective`, which a
  valid partition shrinks. The mixed-CPUs shared CPUs flow in through
  that derivation: NTO adds them to `reservedSystemCPUs`, so
  cpubalance's kubelet source reports them as reserved, and housekeeping
  shares them with the `cpu-shared.crio.io` containers — the point of
  the feature. The housekeeping slices are weighted by the reserved ∪
  shared CPU count, so both sides get CPU time proportional to the CPUs
  they occupy when they compete.
- `ovs` — shared plus the DPDK CPUs, so the PMD threads'
  `pmd-cpu-mask` pins always fit the slice: before the `ovsdpdk.slice`
  partition exists, and once a valid partition removes those CPUs from
  `all_scheduled` (which would otherwise strip them from `shared` and
  break the partition under a cpubalance write).
- Housekeeping tasks carry no per-thread affinity request — no
  `systemd.cpu_affinity=` kernel argument, TuneD's `[systemd]` plugin
  disabled, its scheduler plugin touching only root-cgroup kernel
  threads (and user.slice, which is empty) — so every task follows its
  slice's AllowedCPUs in both directions and no affinity sweeps are
  configured.
- With `ovsDpdk` set, NTO generates `cpubalance-ovsdpdk.toml`, which
  sorts after the main configuration file and replaces its
  `ovsdpdk = "none"` constant with the profile's CPUs.
- cpubalance writes AllowedCPUs through systemd (`SetUnitProperties`,
  runtime): applied immediately, and re-applied whenever systemd
  re-creates a slice's cgroup.
- Boot floors — `AllowedCPUs=reserved` drop-ins on init.scope,
  system.slice, machine.slice and user.slice (ovs.slice spans reserved ∪
  ovsdpdk) — hold housekeeping from the first moment of boot until the
  first cpubalance pass, and return only after a reboot, before the
  daemon runs. user.slice keeps its floor permanently: cpubalance does
  not manage it, so anything landing there (a debug session) stays on
  the reserved CPUs, off pod CPUs.

## Boot order

- `cpubalance-first.service` — one `cpubalance --once` pass:
  - after `systemd-journald.service dbus.service system.slice
    machine.slice` and, via an NTO drop-in (`Wants=` + `After=`),
    `ovs.slice` — the pull creates the cgroup before the pass writes it
  - before `openvswitch.service tuned.service kubelet.service`,
    ordered by unit name, not `network.target` (OVS is a network
    provider that starts before it)
- OVS services (`openvswitch`, `ovsdb-server`, `ovs-vswitchd`) — wait
  for the boot pass (NTO drop-ins, `Wants`): PMD pinning lands in a
  configured slice, and a failed pass never blocks OVS
- `cpubalance.service` — the daemon, right after the boot pass and
  before the network stack (RPM unit; NTO adds `Delegate=cpuset`);
  nothing pins tasks per-thread ahead of it, so there is nothing to
  wait for
- `ocp-tuned-one-shot.service` — after `network.target`; waits for the
  boot pass (NTO drop-in, `Wants`) and reload-nudges the already-running
  daemon once its pass is done
- `ovs-dpdk-cpus-configure.service` (with `ovsDpdk`) — after
  `ovs-vswitchd.service`, before `kubelet.service`; builds the
  `ovsdpdk.slice` cpuset partition
- `kubelet.service` — after `kubelet-dependencies.target`
