package power

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/biwbass/gpu-power/internal/proxmox"
)

func hostCfg() Config {
	c := defaultCfg()
	c.HostIdleGrace = 30 * time.Minute
	return c
}

// hostHarness has stage 2 on: a host idle grace and a Wake-on-LAN sender.
func hostHarness(t *testing.T, cfg Config, vm proxmox.VMStatus, objs ...client.Object) (*harness, *fakeWOL) {
	t.Helper()
	h := newHarness(t, cfg, vm, objs...)
	w := &fakeWOL{}
	h.r.WOL = w
	return h, w
}

// sleepingNode is a Node whose VM is off: cordoned, not Ready, in state.
func sleepingNode(state State, annos map[string]string) *corev1.Node {
	n := notReady(readyNode(state, true, false), t0.Add(-time.Hour))
	n.Annotations = annos
	return n
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func (h *harness) countEvents(reason string) int {
	n := 0
	for _, r := range h.ev.reasons {
		if r == reason {
			n++
		}
	}
	return n
}

func TestHostShutsDownAfterTheVMHasSlept(t *testing.T) {
	h, _ := hostHarness(t, hostCfg(), proxmox.StatusStopped,
		sleepingNode(StateAsleep, map[string]string{AnnoAsleepSince: stamp(t0)}))

	h.now = t0.Add(29 * time.Minute)
	h.reconcile()
	h.expect(StateAsleep, true)
	if h.result.RequeueAfter > time.Minute {
		t.Errorf("requeue = %v", h.result.RequeueAfter)
	}

	h.now = t0.Add(31 * time.Minute)
	h.reconcile()
	h.expect(StateHostStopping, true)
	if h.pve.hostShutdowns != 1 {
		t.Fatalf("host shutdowns = %d", h.pve.hostShutdowns)
	}

	// Proxmox keeps answering for a while during its own shutdown.
	h.now = h.now.Add(10 * time.Second)
	h.reconcile()
	h.expect(StateHostStopping, true)

	// Then it goes quiet. One or two missed polls are not enough.
	h.pve.down = true
	for i := 0; i < 2; i++ {
		h.now = h.now.Add(10 * time.Second)
		h.reconcile()
		h.expect(StateHostStopping, true)
	}
	h.now = h.now.Add(10 * time.Second)
	h.reconcile()
	h.expect(StateHostOff, true)
	if h.countEvents("HostOff") != 1 {
		t.Errorf("events = %v", h.ev.reasons)
	}
	if testutil.ToFloat64(h.m.ProxmoxErrors.WithLabelValues("status")) != 0 {
		t.Error("an expected silence was counted as an API error")
	}
	if got := testutil.ToFloat64(h.m.State.WithLabelValues("host-off")); got != 1 {
		t.Errorf("state metric host-off = %v", got)
	}

	// Off, nothing waiting: it stays off without errors.
	h.now = h.now.Add(time.Hour)
	h.reconcile()
	h.expect(StateHostOff, true)
	if h.pve.hostShutdowns != 1 || h.pve.starts != 0 {
		t.Error("power calls while the host is off and idle")
	}
}

func TestStageTwoIsOffWithoutWakeOnLAN(t *testing.T) {
	// A host idle grace but no Wake-on-LAN: never shut down a host that
	// could not be woken again.
	h := newHarness(t, hostCfg(), proxmox.StatusStopped,
		sleepingNode(StateAsleep, map[string]string{AnnoAsleepSince: stamp(t0)}))
	h.now = t0.Add(5 * time.Hour)
	h.reconcile()
	h.expect(StateAsleep, true)
	if h.pve.hostShutdowns != 0 {
		t.Fatal("shut the host down with no way to wake it")
	}

	// And a Wake-on-LAN sender with no grace is off too.
	cfg := defaultCfg()
	h2, _ := hostHarness(t, cfg, proxmox.StatusStopped,
		sleepingNode(StateAsleep, map[string]string{AnnoAsleepSince: stamp(t0)}))
	h2.now = t0.Add(5 * time.Hour)
	h2.reconcile()
	if h2.pve.hostShutdowns != 0 {
		t.Fatal("shut the host down with HostIdleGrace zero")
	}
}

func TestAsleepWithoutAClockStartsOne(t *testing.T) {
	// Asleep from before stage 2: the clock starts now, not at the epoch.
	h, _ := hostHarness(t, hostCfg(), proxmox.StatusStopped, sleepingNode(StateAsleep, nil))
	h.reconcile()
	if got := h.node().Annotations[AnnoAsleepSince]; got != stamp(t0) {
		t.Fatalf("asleep-since = %q", got)
	}
	if h.pve.hostShutdowns != 0 {
		t.Fatal("shut down at once")
	}
}

func TestAnotherGuestKeepsTheHostOn(t *testing.T) {
	h, _ := hostHarness(t, hostCfg(), proxmox.StatusStopped,
		sleepingNode(StateAsleep, map[string]string{AnnoAsleepSince: stamp(t0)}))
	h.pve.guests = []proxmox.Guest{
		{Kind: "qemu", VMID: 201, Status: "stopped"},
		{Kind: "lxc", VMID: 300, Status: "running"},
	}
	for i := 0; i < 3; i++ {
		h.now = t0.Add(time.Duration(31+i) * time.Minute)
		h.reconcile()
	}
	h.expect(StateAsleep, true)
	if h.pve.hostShutdowns != 0 {
		t.Fatal("shut the host down under another guest")
	}
	if h.countEvents("HostBusy") != 1 {
		t.Errorf("HostBusy events = %d, want 1", h.countEvents("HostBusy"))
	}

	h.pve.guests[1].Status = "stopped"
	h.now = h.now.Add(time.Minute)
	h.reconcile()
	h.expect(StateHostStopping, true)
}

func TestWorkKeepsTheHostOn(t *testing.T) {
	// A Pending pod wakes the VM; it never reaches the host shutdown.
	h, _ := hostHarness(t, hostCfg(), proxmox.StatusStopped,
		sleepingNode(StateAsleep, map[string]string{AnnoAsleepSince: stamp(t0)}), pendingGPUPod("llama"))
	h.now = t0.Add(time.Hour)
	h.reconcile()
	h.expect(StateWaking, true)
	if h.pve.hostShutdowns != 0 {
		t.Fatal("shut the host down with work waiting")
	}
}

func TestFailedHostShutdownCallLeavesItOn(t *testing.T) {
	h, _ := hostHarness(t, hostCfg(), proxmox.StatusStopped,
		sleepingNode(StateAsleep, map[string]string{AnnoAsleepSince: stamp(t0)}))
	h.pve.hostFail = errors.New("403 Permission check failed (/nodes/pve, Sys.PowerMgmt)")
	h.now = t0.Add(31 * time.Minute)
	h.reconcile()
	h.expect(StateAsleep, true)
	if testutil.ToFloat64(h.m.HostShutdownFailures) != 1 ||
		testutil.ToFloat64(h.m.ProxmoxErrors.WithLabelValues("host_shutdown")) != 1 {
		t.Error("failure not counted")
	}
	// The clock restarts, so it does not retry every poll.
	if got := h.node().Annotations[AnnoAsleepSince]; got != stamp(h.now) {
		t.Errorf("asleep-since = %q", got)
	}
}

func TestHostThatKeepsAnsweringGoesBackToAsleep(t *testing.T) {
	h, _ := hostHarness(t, hostCfg(), proxmox.StatusStopped,
		sleepingNode(StateHostStopping, map[string]string{AnnoHostShutdownStarted: stamp(t0)}))
	h.now = t0.Add(4 * time.Minute)
	h.reconcile()
	h.expect(StateHostStopping, true)
	h.now = t0.Add(6 * time.Minute)
	h.reconcile()
	h.expect(StateAsleep, true)
	if testutil.ToFloat64(h.m.HostShutdownFailures) != 1 || h.countEvents("HostShutdownFailed") != 1 {
		t.Error("failure not reported")
	}
}

func TestWorkWakesAnOffHost(t *testing.T) {
	h, w := hostHarness(t, hostCfg(), proxmox.StatusStopped, sleepingNode(StateHostOff, nil), cilium(false))
	h.pve.down = true

	h.reconcile()
	h.expect(StateHostOff, true)
	if w.sent != 0 {
		t.Fatal("woke with nothing waiting")
	}

	h.add(pendingGPUPod("llama"))
	h.reconcile()
	h.expect(StateHostWaking, true)
	if w.sent != 1 {
		t.Fatalf("packets = %d", w.sent)
	}

	// Resent every 30s, not every poll.
	h.now = h.now.Add(10 * time.Second)
	h.reconcile()
	if w.sent != 1 {
		t.Fatalf("resent too soon: %d", w.sent)
	}
	h.now = h.now.Add(25 * time.Second)
	h.reconcile()
	if w.sent != 2 {
		t.Fatalf("not resent after 30s: %d", w.sent)
	}

	// The host is up and its API answers. onboot=1 has already started the
	// VM, so no start is needed.
	h.pve.down = false
	h.pve.status = proxmox.StatusRunning
	h.now = t0.Add(90 * time.Second)
	h.reconcile()
	h.expect(StateWaking, true)
	if got := testutil.ToFloat64(h.m.LastHostWakeSeconds); got != 90 {
		t.Errorf("host wake = %vs, want 90", got)
	}
	if got := h.node().Annotations[AnnoWakeStarted]; got != stamp(t0) {
		t.Errorf("wake-started = %q; the wake should count from the first packet", got)
	}

	// The usual VM wake from here, timed from the first packet.
	if err := h.c.Delete(context.Background(), cilium(false)); err != nil {
		t.Fatal(err)
	}
	h.add(cilium(true))
	h.mutateNodeStatus(func(n *corev1.Node) {
		n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue,
			LastHeartbeatTime: metav1.NewTime(t0.Add(150 * time.Second))}}
		n.Status.Allocatable = corev1.ResourceList{GPUResource: resource.MustParse("1")}
	})
	h.now = t0.Add(3 * time.Minute)
	h.reconcile()
	h.expect(StateAwake, false)
	if got := testutil.ToFloat64(h.m.LastWakeSeconds); got != 180 {
		t.Errorf("wake = %vs, want 180", got)
	}
	if h.pve.starts != 0 {
		t.Errorf("sent start to a VM onboot had started: %d", h.pve.starts)
	}
}

func TestHostUpButVMNotStartedGetsAStartLater(t *testing.T) {
	// onboot=0, or autostart is slow: the waking path sends start, but only
	// after startRetry, to give autostart its chance.
	h, _ := hostHarness(t, hostCfg(), proxmox.StatusStopped,
		sleepingNode(StateHostWaking, map[string]string{AnnoHostWakeStarted: stamp(t0)}), pendingGPUPod("llama"))
	h.now = t0.Add(2 * time.Minute)
	h.reconcile()
	h.expect(StateWaking, true)
	h.now = h.now.Add(30 * time.Second)
	h.reconcile()
	if h.pve.starts != 0 {
		t.Fatalf("start sent %d times before autostart had a chance", h.pve.starts)
	}
	h.now = h.now.Add(35 * time.Second)
	h.reconcile()
	if h.pve.starts != 1 {
		t.Fatalf("starts = %d, want 1", h.pve.starts)
	}
}

func TestSlowHostWakeIsReportedOnceAndKeepsSending(t *testing.T) {
	h, w := hostHarness(t, hostCfg(), proxmox.StatusStopped,
		sleepingNode(StateHostWaking, map[string]string{AnnoHostWakeStarted: stamp(t0)}))
	h.pve.down = true
	h.now = t0.Add(6 * time.Minute)
	h.reconcile()
	h.now = h.now.Add(time.Minute)
	h.reconcile()
	if testutil.ToFloat64(h.m.HostWakeTimeouts) != 1 || h.countEvents("HostWakeSlow") != 1 {
		t.Errorf("timeouts = %v, events %v", testutil.ToFloat64(h.m.HostWakeTimeouts), h.ev.reasons)
	}
	if w.sent != 1 {
		t.Fatalf("packets = %d, want 1 (slow resend after the timeout)", w.sent)
	}
	h.now = h.now.Add(61 * time.Second)
	h.reconcile()
	if w.sent != 2 {
		t.Fatalf("packets = %d; it should keep sending", w.sent)
	}
	h.expect(StateHostWaking, true)
}

func TestHostPoweredOnByHandWithNothingWaiting(t *testing.T) {
	h, _ := hostHarness(t, hostCfg(), proxmox.StatusStopped, sleepingNode(StateHostOff, nil))
	h.reconcile()
	h.expect(StateAsleep, true)
	if got := h.node().Annotations[AnnoAsleepSince]; got != stamp(t0) {
		t.Errorf("asleep-since = %q; the host idle clock should restart", got)
	}
	if h.countEvents("HostUp") != 1 {
		t.Errorf("events = %v", h.ev.reasons)
	}
}

func TestPowerCutIsRecoveredByWakeOnLAN(t *testing.T) {
	h, w := hostHarness(t, hostCfg(), proxmox.StatusRunning, readyNode(StateAwake, false, true), cilium(true))
	h.pve.down = true

	// Nothing waiting: it waits, polling, without failing the reconcile.
	h.reconcile()
	h.expect(StateAwake, false)
	if h.result.RequeueAfter != unreachablePoll {
		t.Errorf("requeue = %v, want %v", h.result.RequeueAfter, unreachablePoll)
	}
	if testutil.ToFloat64(h.m.ProxmoxErrors.WithLabelValues("status")) != 1 {
		t.Error("unexpected silence not counted")
	}

	// Work arrives. Within a minute of the API going quiet, wait.
	h.add(pendingGPUPod("llama-replacement"))
	h.now = t0.Add(30 * time.Second)
	h.reconcile()
	if w.sent != 0 {
		t.Fatal("sent Wake-on-LAN before the grace")
	}
	h.now = t0.Add(61 * time.Second)
	h.reconcile()
	h.expect(StateHostWaking, true)
	if w.sent != 1 {
		t.Fatalf("packets = %d", w.sent)
	}
}

func TestUnreachableWithoutWakeOnLANOnlyWaits(t *testing.T) {
	h := newHarness(t, defaultCfg(), proxmox.StatusRunning, readyNode(StateAwake, false, true), cilium(true), pendingGPUPod("llama"))
	h.pve.down = true
	h.now = t0.Add(time.Hour)
	h.reconcile()
	h.now = t0.Add(2 * time.Hour)
	h.reconcile()
	h.expect(StateAwake, false)
}

func TestResumesAfterARestartMidHostWake(t *testing.T) {
	h, w := hostHarness(t, hostCfg(), proxmox.StatusStopped,
		sleepingNode(StateHostWaking, map[string]string{AnnoHostWakeStarted: stamp(t0)}))
	h.pve.down = true
	h.now = t0.Add(20 * time.Second)
	h.reconcile()
	h.restart()
	h.now = t0.Add(25 * time.Second)
	h.reconcile()
	h.expect(StateHostWaking, true)
	if w.sent != 2 {
		t.Errorf("packets = %d; a restart should resend at once", w.sent)
	}
}

func TestObserveOnlyNeverShutsTheHostDown(t *testing.T) {
	cfg := hostCfg()
	cfg.ObserveOnly = true
	h, _ := hostHarness(t, cfg, proxmox.StatusStopped,
		sleepingNode(StateAsleep, map[string]string{AnnoAsleepSince: stamp(t0)}))
	before := h.node().ResourceVersion
	h.now = t0.Add(time.Hour)
	h.reconcile()
	h.reconcile()
	if h.pve.hostShutdowns != 0 {
		t.Fatal("observe-only shut the host down")
	}
	if h.node().ResourceVersion != before {
		t.Fatal("observe-only wrote the node")
	}
}

func TestHostBootingWithAPIErrorsKeepsWaking(t *testing.T) {
	// pveproxy is up before the rest of Proxmox: a 5xx is not "awake" yet,
	// and must not fail the reconcile into backoff.
	h, w := hostHarness(t, hostCfg(), proxmox.StatusStopped,
		sleepingNode(StateHostWaking, map[string]string{AnnoHostWakeStarted: stamp(t0)}), pendingGPUPod("llama"))
	h.pve.statusErr = &proxmox.HTTPError{Method: "GET", Path: "/api2/json/nodes/pve/qemu/201/status/current", Status: "595 Connection refused"}
	h.now = t0.Add(time.Minute)
	h.reconcile()
	h.expect(StateHostWaking, true)
	if w.sent != 1 {
		t.Errorf("packets = %d", w.sent)
	}

	// And while stopping, an error answer means it is still up.
	h2, _ := hostHarness(t, hostCfg(), proxmox.StatusStopped,
		sleepingNode(StateHostStopping, map[string]string{AnnoHostShutdownStarted: stamp(t0)}))
	h2.pve.statusErr = h.pve.statusErr
	h2.now = t0.Add(30 * time.Second)
	h2.reconcile()
	h2.expect(StateHostStopping, true)
}

func maintenanceHold() map[string]string { return map[string]string{AnnoHold: HoldMaintenance} }

func TestMaintenanceHoldBlocksEveryWake(t *testing.T) {
	w, err := ParseWindow("0 3 1 * *", 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cfg := hostCfg()
	cfg.Maintenance = w

	// VM asleep, a GPU pod waiting, inside the maintenance window: no start.
	h, _ := hostHarness(t, cfg, proxmox.StatusStopped, sleepingNode(StateAsleep, maintenanceHold()), pendingGPUPod("llama"))
	h.now = time.Date(2027, 1, 1, 3, 30, 0, 0, time.UTC)
	h.reconcile()
	h.expect(StateAsleep, true)
	if h.pve.starts != 0 {
		t.Fatal("started the VM during maintenance")
	}
	if testutil.ToFloat64(h.m.Maintenance) != 1 || h.countEvents("MaintenanceOn") != 1 {
		t.Error("maintenance not reported")
	}

	// Host off, work waiting: no Wake-on-LAN.
	h2, wol := hostHarness(t, cfg, proxmox.StatusStopped, sleepingNode(StateHostOff, maintenanceHold()), pendingGPUPod("llama"))
	h2.pve.down = true
	h2.reconcile()
	h2.now = h2.now.Add(10 * time.Minute)
	h2.reconcile()
	h2.expect(StateHostOff, true)
	if wol.sent != 0 {
		t.Fatalf("sent %d magic packets during maintenance", wol.sent)
	}

	// A power cut while asleep, work waiting: still no Wake-on-LAN.
	h3, wol3 := hostHarness(t, cfg, proxmox.StatusStopped, sleepingNode(StateAsleep, maintenanceHold()), pendingGPUPod("llama"))
	h3.pve.down = true
	for i := 0; i < 5; i++ {
		h3.reconcile()
		h3.now = h3.now.Add(time.Minute)
	}
	if wol3.sent != 0 {
		t.Fatalf("sent %d magic packets after a power cut during maintenance", wol3.sent)
	}
}

func TestMaintenanceHoldNeverShutsTheHostDown(t *testing.T) {
	h, _ := hostHarness(t, hostCfg(), proxmox.StatusStopped,
		sleepingNode(StateAsleep, map[string]string{AnnoHold: HoldMaintenance, AnnoAsleepSince: stamp(t0)}))
	h.now = t0.Add(2 * time.Hour)
	h.reconcile()
	h.expect(StateAsleep, true)
	if h.pve.hostShutdowns != 0 {
		t.Fatal("shut the host down during maintenance")
	}

	// Removing the hold lets the host stage carry on.
	n := h.node()
	delete(n.Annotations, AnnoHold)
	if err := h.c.Update(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	h.expect(StateHostStopping, true)
	if h.countEvents("MaintenanceOff") != 1 {
		t.Error("removal not reported")
	}
}

func TestMaintenanceHoldStillLetsAnIdleVMSleep(t *testing.T) {
	n := readyNode(StateAwake, false, true)
	n.Annotations = map[string]string{AnnoHold: HoldMaintenance, AnnoIdleSince: stamp(t0)}
	h := newHarness(t, defaultCfg(), proxmox.StatusRunning, n, cilium(true))
	h.now = t0.Add(11 * time.Minute)
	h.reconcile()
	h.expect(StateDraining, true)
}

func TestMaintenanceHoldCancelsAWakeInProgress(t *testing.T) {
	h, _ := hostHarness(t, hostCfg(), proxmox.StatusStopped,
		sleepingNode(StateWaking, map[string]string{AnnoHold: HoldMaintenance, AnnoWakeStarted: stamp(t0)}))
	h.reconcile()
	h.expect(StateAsleep, true)
	if h.pve.starts != 0 || h.countEvents("WakeCancelled") != 1 {
		t.Errorf("starts = %d, events = %v", h.pve.starts, h.ev.reasons)
	}

	h2, wol := hostHarness(t, hostCfg(), proxmox.StatusStopped,
		sleepingNode(StateHostWaking, map[string]string{AnnoHold: HoldMaintenance, AnnoHostWakeStarted: stamp(t0)}))
	h2.pve.down = true
	h2.reconcile()
	h2.now = h2.now.Add(time.Minute)
	h2.reconcile()
	h2.expect(StateHostOff, true)
	if wol.sent != 0 || h2.countEvents("HostWakeCancelled") != 1 {
		t.Errorf("packets = %d, events = %v", wol.sent, h2.ev.reasons)
	}
}
