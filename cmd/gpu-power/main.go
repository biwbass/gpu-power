// Command gpu-power powers the GPU worker VM on when GPU work is waiting and
// off when it has been idle, and the Proxmox host under it too. See README.md
// and bootstrap-device ADRs 0001 and 0003.
package main

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/biwbass/gpu-power/internal/power"
	"github.com/biwbass/gpu-power/internal/proxmox"
	"github.com/biwbass/gpu-power/internal/wol"
)

// env returns the environment variable, or def. Every flag can be set either
// way; flags win.
func env(name, def string) string {
	if v, ok := os.LookupEnv(name); ok {
		return v
	}
	return def
}

func envDuration(name string, def time.Duration) time.Duration {
	if v, ok := os.LookupEnv(name); ok {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
		fmt.Fprintf(os.Stderr, "ignoring %s=%q: not a duration\n", name, v)
	}
	return def
}

func envBool(name string, def bool) bool {
	if v, ok := os.LookupEnv(name); ok {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
		fmt.Fprintf(os.Stderr, "ignoring %s=%q: not a boolean\n", name, v)
	}
	return def
}

func envInt(name string, def int) int {
	if v, ok := os.LookupEnv(name); ok {
		if i, err := strconv.Atoi(v); err == nil {
			return i
		}
		fmt.Fprintf(os.Stderr, "ignoring %s=%q: not an integer\n", name, v)
	}
	return def
}

func main() {
	var (
		cfg           power.Config
		pveURL        = flag.String("pve-url", env("PVE_URL", ""), "Proxmox API base URL, https://host:8006 (env PVE_URL)")
		pveNode       = flag.String("pve-node", env("PVE_NODE", ""), "Proxmox node that hosts the VM (env PVE_NODE)")
		vmid          = flag.Int("vmid", envInt("PVE_VMID", 201), "the GPU worker's VM ID (env PVE_VMID)")
		maintSchedule = flag.String("maintenance-schedule", env("MAINTENANCE_SCHEDULE", "0 3 1 * *"), "cron expression for the maintenance wake; empty disables it (env MAINTENANCE_SCHEDULE)")
		maintDuration = flag.Duration("maintenance-duration", envDuration("MAINTENANCE_DURATION", 2*time.Hour), "how long each maintenance wake lasts (env MAINTENANCE_DURATION)")
		metricsAddr   = flag.String("metrics-bind-address", env("METRICS_BIND_ADDRESS", ":8080"), "metrics endpoint (env METRICS_BIND_ADDRESS)")
		probeAddr     = flag.String("health-probe-bind-address", env("HEALTH_PROBE_BIND_ADDRESS", ":8081"), "health and readiness endpoint (env HEALTH_PROBE_BIND_ADDRESS)")
		wolMAC        = flag.String("wol-mac", env("WOL_MAC", ""), "the Proxmox host's MAC, for Wake-on-LAN; empty turns the host stage off (env WOL_MAC)")
		wolAddr       = flag.String("wol-address", env("WOL_ADDRESS", wol.DefaultAddress), "where to send the magic packet, host:port (env WOL_ADDRESS)")
		leaderElect   = flag.Bool("leader-elect", envBool("LEADER_ELECT", true), "use a Lease so only one replica acts (env LEADER_ELECT)")
		leaderElectNS = flag.String("leader-election-namespace", env("POD_NAMESPACE", ""), "namespace for the Lease (env POD_NAMESPACE)")
	)
	flag.StringVar(&cfg.NodeName, "node-name", env("NODE_NAME", "gpu.k8s.internal"), "the GPU worker's Node name (env NODE_NAME)")
	flag.StringVar(&cfg.TaintKey, "taint-key", env("TAINT_KEY", "dedicated"), "key of the GPU node's taint (env TAINT_KEY)")
	flag.DurationVar(&cfg.IdleGrace, "idle-grace", envDuration("IDLE_GRACE", 10*time.Minute), "idle this long before sleeping (env IDLE_GRACE)")
	flag.DurationVar(&cfg.ShutdownTimeout, "shutdown-timeout", envDuration("SHUTDOWN_TIMEOUT", 180*time.Second), "Proxmox shutdown timeout; keep it above the kubelet's shutdownGracePeriod (env SHUTDOWN_TIMEOUT)")
	flag.DurationVar(&cfg.WakeTimeout, "wake-timeout", envDuration("WAKE_TIMEOUT", 10*time.Minute), "report a wake that takes longer than this (env WAKE_TIMEOUT)")
	flag.DurationVar(&cfg.DrainTimeout, "drain-timeout", envDuration("DRAIN_TIMEOUT", 5*time.Minute), "abort a sleep if pods are still on the node after this (env DRAIN_TIMEOUT)")
	flag.DurationVar(&cfg.UnreachableAfter, "unreachable-after", envDuration("UNREACHABLE_AFTER", 10*time.Minute), "report a running VM whose Node has not been Ready for this long (env UNREACHABLE_AFTER)")
	flag.BoolVar(&cfg.RequireGPU, "require-gpu", envBool("REQUIRE_GPU", true), "a wake is done only once nvidia.com/gpu is allocatable (env REQUIRE_GPU)")
	flag.DurationVar(&cfg.HostIdleGrace, "host-idle-grace", envDuration("HOST_IDLE_GRACE", 30*time.Minute), "VM asleep this long before the Proxmox host is shut down too; 0 turns that off (env HOST_IDLE_GRACE)")
	flag.DurationVar(&cfg.HostShutdownTimeout, "host-shutdown-timeout", envDuration("HOST_SHUTDOWN_TIMEOUT", 5*time.Minute), "give up on a host shutdown if the API still answers after this (env HOST_SHUTDOWN_TIMEOUT)")
	flag.DurationVar(&cfg.HostWakeTimeout, "host-wake-timeout", envDuration("HOST_WAKE_TIMEOUT", 5*time.Minute), "report a host wake that takes longer than this (env HOST_WAKE_TIMEOUT)")
	flag.BoolVar(&cfg.ObserveOnly, "observe-only", envBool("OBSERVE_ONLY", false), "log decisions but change nothing (env OBSERVE_ONLY)")

	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := ctrl.Log.WithName("setup")

	fail := func(msg string, err error) {
		log.Error(err, msg)
		os.Exit(1)
	}

	window, err := power.ParseWindow(*maintSchedule, *maintDuration)
	if err != nil {
		fail("bad maintenance window", err)
	}
	cfg.Maintenance = window

	pve, err := proxmox.New(*pveURL, *pveNode, *vmid, os.Getenv("PVE_TOKEN_ID"), os.Getenv("PVE_TOKEN_SECRET"))
	if err != nil {
		fail("bad Proxmox settings", err)
	}
	cfg.VMID = *vmid

	var waker power.Waker
	switch {
	case *wolMAC == "":
		log.Info("no WOL_MAC: the Proxmox host stays on (stage 2 off)")
	case cfg.HostIdleGrace <= 0:
		log.Info("HOST_IDLE_GRACE is 0: the Proxmox host stays on (stage 2 off)")
	default:
		s, err := wol.New(*wolMAC, *wolAddr)
		if err != nil {
			fail("bad Wake-on-LAN settings", err)
		}
		waker = s
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Metrics:                 metricsserver.Options{BindAddress: *metricsAddr},
		HealthProbeBindAddress:  *probeAddr,
		LeaderElection:          *leaderElect,
		LeaderElectionID:        "gpu-power",
		LeaderElectionNamespace: *leaderElectNS,
		// The only Node it needs is the GPU worker; cache just that one.
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			&corev1.Node{}: {Field: fields.OneTermEqualSelector("metadata.name", cfg.NodeName)},
		}},
	})
	if err != nil {
		fail("create manager", err)
	}

	m := power.NewMetrics(metrics.Registry)
	r := power.New(mgr.GetClient(), pve, mgr.GetEventRecorder("gpu-power"), m, cfg)
	r.WOL = waker
	if err := r.SetupWithManager(mgr); err != nil {
		fail("set up controller", err)
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		fail("health check", err)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		fail("ready check", err)
	}

	log.Info("starting", "node", cfg.NodeName, "vmid", *vmid, "observeOnly", cfg.ObserveOnly,
		"idleGrace", cfg.IdleGrace, "hostStage", waker != nil, "hostIdleGrace", cfg.HostIdleGrace,
		"maintenance", *maintSchedule)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		fail("manager stopped", err)
	}
}
