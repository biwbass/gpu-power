package power

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/biwbass/gpu-power/internal/proxmox"
)

const nodeName = "gpu.k8s.internal"

var t0 = time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

// ---- fakes ----------------------------------------------------------------

type fakePVE struct {
	mu            sync.Mutex
	status        proxmox.VMStatus
	starts        int
	shutdowns     []time.Duration
	failNext      error
	down          bool // the host is off: nothing answers
	guests        []proxmox.Guest
	hostShutdowns int
	hostFail      error
	statusErr     error // the API answers, with an error
}

var errDown = &proxmox.UnreachableError{Method: "GET", Path: "/api2/json", Err: context.DeadlineExceeded}

func (f *fakePVE) Status(context.Context) (proxmox.VMStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return "", errDown
	}
	if f.statusErr != nil {
		return "", f.statusErr
	}
	return f.status, nil
}
func (f *fakePVE) Guests(context.Context) ([]proxmox.Guest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.guests == nil {
		return []proxmox.Guest{{Kind: "qemu", VMID: 201, Status: string(f.status)}}, nil
	}
	return f.guests, nil
}
func (f *fakePVE) ShutdownHost(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hostFail != nil {
		return f.hostFail
	}
	f.hostShutdowns++
	return nil
}

type fakeWOL struct{ sent int }

func (f *fakeWOL) Wake(context.Context) error { f.sent++; return nil }
func (f *fakePVE) Start(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts++
	return nil
}
func (f *fakePVE) Shutdown(_ context.Context, d time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failNext; err != nil {
		f.failNext = nil
		return err
	}
	f.shutdowns = append(f.shutdowns, d)
	return nil
}

type fakeEvents struct{ reasons []string }

func (f *fakeEvents) Eventf(_ runtime.Object, _ runtime.Object, _, reason, _, _ string, _ ...interface{}) {
	f.reasons = append(f.reasons, reason)
}

type harness struct {
	t      *testing.T
	c      client.Client
	pve    *fakePVE
	ev     *fakeEvents
	m      *Metrics
	r      *Reconciler
	now    time.Time
	result ctrl.Result
}

func newHarness(t *testing.T, cfg Config, vm proxmox.VMStatus, objs ...client.Object) *harness {
	t.Helper()
	h := &harness{t: t, pve: &fakePVE{status: vm}, ev: &fakeEvents{}, now: t0}
	h.c = fake.NewClientBuilder().WithObjects(objs...).Build()
	h.m = NewMetrics(prometheus.NewRegistry())
	cfg.NodeName = nodeName
	h.r = New(h.c, h.pve, h.ev, h.m, cfg)
	h.r.Now = func() time.Time { return h.now }
	return h
}

// restart replaces the reconciler, as a pod restart would: in-memory state
// is lost, the Node's label and annotations are not.
func (h *harness) restart() {
	cfg, w := h.r.Cfg, h.r.WOL
	h.r = New(h.c, h.pve, h.ev, h.m, cfg)
	h.r.WOL = w
	h.r.Now = func() time.Time { return h.now }
}

func (h *harness) reconcile() {
	h.t.Helper()
	res, err := h.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: nodeName}})
	if err != nil {
		h.t.Fatalf("reconcile: %v", err)
	}
	h.result = res
}

// settle reconciles until the state stops changing (at most n times).
func (h *harness) settle(n int) {
	h.t.Helper()
	prev := State("?")
	for i := 0; i < n; i++ {
		h.reconcile()
		if s := h.state(); s == prev {
			return
		} else {
			prev = s
		}
	}
}

func (h *harness) node() *corev1.Node {
	h.t.Helper()
	n := &corev1.Node{}
	if err := h.c.Get(context.Background(), types.NamespacedName{Name: nodeName}, n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func (h *harness) state() State { return State(h.node().Labels[LabelState]) }

func (h *harness) mutateNodeStatus(f func(*corev1.Node)) {
	h.t.Helper()
	n := h.node()
	f(n)
	// The tests only change status, which is a subresource: a plain Update
	// would leave it unchanged.
	if err := h.c.Status().Update(context.Background(), n); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) add(obj client.Object) {
	h.t.Helper()
	if err := h.c.Create(context.Background(), obj); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) expect(state State, cordoned bool) {
	h.t.Helper()
	n := h.node()
	if got := State(n.Labels[LabelState]); got != state {
		h.t.Fatalf("state = %q, want %q (events %v)", got, state, h.ev.reasons)
	}
	if n.Spec.Unschedulable != cordoned {
		h.t.Fatalf("cordoned = %v, want %v", n.Spec.Unschedulable, cordoned)
	}
}

// ---- fixtures -------------------------------------------------------------

func readyNode(state State, cordoned bool, gpu bool) *corev1.Node {
	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName, Labels: map[string]string{}},
		Spec:       corev1.NodeSpec{Unschedulable: cordoned},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue,
				LastTransitionTime: metav1.NewTime(t0.Add(-time.Hour)), LastHeartbeatTime: metav1.NewTime(t0.Add(-time.Minute))}},
			Allocatable: corev1.ResourceList{},
		},
	}
	if state != StateUnset {
		n.Labels[LabelState] = string(state)
	}
	if gpu {
		n.Status.Allocatable[GPUResource] = resource.MustParse("1")
	}
	return n
}

func notReady(n *corev1.Node, since time.Time) *corev1.Node {
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionUnknown, LastTransitionTime: metav1.NewTime(since)}}
	return n
}

func cilium(ready bool) *corev1.Pod {
	st := corev1.ConditionFalse
	if ready {
		st = corev1.ConditionTrue
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "cilium-gpu", Namespace: "kube-system", Labels: map[string]string{"k8s-app": "cilium"},
			OwnerReferences: []metav1.OwnerReference{{Kind: "DaemonSet", Name: "cilium", APIVersion: "apps/v1", UID: "ds", Controller: ptr(true)}}},
		Spec:   corev1.PodSpec{NodeName: nodeName},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: st}}},
	}
}

func workload(name string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "llm-inference"},
		Spec:       corev1.PodSpec{NodeName: nodeName},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

func pendingGPUPod(name string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "llm-inference"},
		Spec: corev1.PodSpec{Tolerations: []corev1.Toleration{
			{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "gpu", Effect: corev1.TaintEffectNoSchedule},
		}},
		Status: corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{
			{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable},
		}},
	}
}

func ptr[T any](v T) *T { return &v }

func defaultCfg() Config { return Config{RequireGPU: true} }

// ---- state machine --------------------------------------------------------

func TestFirstRunAdoptsARunningNode(t *testing.T) {
	h := newHarness(t, defaultCfg(), proxmox.StatusRunning, readyNode(StateUnset, false, true), cilium(true))
	h.settle(5)
	h.expect(StateAwake, false)
	if h.pve.starts != 0 {
		t.Errorf("started a running VM %d times", h.pve.starts)
	}
}

func TestIdleNodeSleeps(t *testing.T) {
	h := newHarness(t, defaultCfg(), proxmox.StatusRunning, readyNode(StateAwake, false, true), cilium(true))

	h.reconcile() // starts the idle clock
	h.expect(StateAwake, false)
	if _, ok := h.node().Annotations[AnnoIdleSince]; !ok {
		t.Fatal("idle-since not set")
	}
	if h.result.RequeueAfter <= 0 || h.result.RequeueAfter > maxPoll {
		t.Errorf("requeue = %v", h.result.RequeueAfter)
	}

	h.now = h.now.Add(9 * time.Minute)
	h.reconcile()
	h.expect(StateAwake, false)

	h.now = h.now.Add(2 * time.Minute)
	h.reconcile()
	h.expect(StateDraining, true)

	h.reconcile() // nothing to evict: shut down
	if len(h.pve.shutdowns) != 1 || h.pve.shutdowns[0] != 180*time.Second {
		t.Fatalf("shutdowns = %v, want one with 180s", h.pve.shutdowns)
	}
	h.expect(StateDraining, true)

	h.now = h.now.Add(40 * time.Second)
	h.pve.status = proxmox.StatusStopped
	h.reconcile()
	h.expect(StateAsleep, true)
	if got := testutil.ToFloat64(h.m.LastSleepSeconds); got != 40 {
		t.Errorf("last sleep = %vs, want 40", got)
	}
	if got := testutil.ToFloat64(h.m.State.WithLabelValues("asleep")); got != 1 {
		t.Errorf("state metric asleep = %v", got)
	}
	for _, k := range timestampKeys {
		if _, ok := h.node().Annotations[k]; ok && k != AnnoAsleepSince {
			t.Errorf("annotation %s left behind", k)
		}
	}
	if got := h.node().Annotations[AnnoAsleepSince]; got != h.now.Format(time.RFC3339) {
		t.Errorf("asleep-since = %q, want %s", got, h.now.Format(time.RFC3339))
	}
}

func TestBusyNodeStaysAwake(t *testing.T) {
	h := newHarness(t, defaultCfg(), proxmox.StatusRunning, readyNode(StateAwake, false, true), cilium(true), workload("llama"))
	for i := 0; i < 5; i++ {
		h.reconcile()
		h.now = h.now.Add(time.Hour)
	}
	h.expect(StateAwake, false)
	if len(h.pve.shutdowns) != 0 {
		t.Fatal("shut down a busy node")
	}
}

func TestWorkClearsTheIdleClock(t *testing.T) {
	h := newHarness(t, defaultCfg(), proxmox.StatusRunning, readyNode(StateAwake, false, true), cilium(true))
	h.reconcile()
	h.now = h.now.Add(8 * time.Minute)
	h.add(workload("llama"))
	h.reconcile()
	if _, ok := h.node().Annotations[AnnoIdleSince]; ok {
		t.Fatal("idle-since kept while a pod runs")
	}
}

func TestDaemonSetAndFinishedPodsDoNotKeepItAwake(t *testing.T) {
	done := workload("job-done")
	done.Status.Phase = corev1.PodSucceeded
	h := newHarness(t, defaultCfg(), proxmox.StatusRunning, readyNode(StateAwake, false, true), cilium(true), done)
	h.reconcile()
	h.now = h.now.Add(11 * time.Minute)
	h.reconcile()
	h.expect(StateDraining, true)
}

func TestPendingGPUPodAbortsTheDrain(t *testing.T) {
	n := readyNode(StateDraining, true, true)
	n.Annotations = map[string]string{AnnoDrainStarted: t0.Format(time.RFC3339)}
	h := newHarness(t, defaultCfg(), proxmox.StatusRunning, n, cilium(true), pendingGPUPod("llama-new"))
	h.reconcile()
	h.expect(StateAwake, false)
	if len(h.pve.shutdowns) != 0 {
		t.Fatal("shut down with a GPU pod waiting")
	}
	if testutil.ToFloat64(h.m.SleepsAborted) != 1 {
		t.Error("abort not counted")
	}
}

func TestDrainEvictsThenShutsDown(t *testing.T) {
	n := readyNode(StateDraining, true, true)
	n.Annotations = map[string]string{AnnoDrainStarted: t0.Format(time.RFC3339)}
	h := newHarness(t, defaultCfg(), proxmox.StatusRunning, n, cilium(true), workload("straggler"))
	h.reconcile()
	if len(h.pve.shutdowns) != 0 {
		t.Fatal("shut down before the drain finished")
	}
	p := &corev1.Pod{}
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: "llm-inference", Name: "straggler"}, p); err == nil {
		t.Fatal("straggler was not evicted")
	}
	if h.node().Spec.Unschedulable != true {
		t.Fatal("not cordoned while draining")
	}
	h.reconcile()
	if len(h.pve.shutdowns) != 1 {
		t.Fatalf("shutdowns = %d after the drain", len(h.pve.shutdowns))
	}
}

func TestDrainTimeoutAborts(t *testing.T) {
	n := readyNode(StateDraining, true, true)
	n.Annotations = map[string]string{AnnoDrainStarted: t0.Add(-6 * time.Minute).Format(time.RFC3339)}
	stuck := workload("stuck")
	stuck.DeletionTimestamp = ptr(metav1.NewTime(t0))
	stuck.Finalizers = []string{"example.com/hold"}
	h := newHarness(t, defaultCfg(), proxmox.StatusRunning, n, cilium(true), stuck)
	h.reconcile()
	h.expect(StateAwake, false)
	if len(h.pve.shutdowns) != 0 {
		t.Fatal("shut down with a pod still on the node")
	}
}

func TestFailedShutdownCallAborts(t *testing.T) {
	n := readyNode(StateDraining, true, true)
	n.Annotations = map[string]string{AnnoDrainStarted: t0.Format(time.RFC3339)}
	h := newHarness(t, defaultCfg(), proxmox.StatusRunning, n, cilium(true))
	h.pve.failNext = context.DeadlineExceeded
	h.reconcile()
	h.expect(StateAwake, false)
	if testutil.ToFloat64(h.m.ProxmoxErrors.WithLabelValues("shutdown")) != 1 {
		t.Error("shutdown error not counted")
	}
}

func TestGuestThatWillNotStopIsLeftRunning(t *testing.T) {
	n := readyNode(StateDraining, true, true)
	n.Annotations = map[string]string{AnnoShutdownStarted: t0.Format(time.RFC3339)}
	h := newHarness(t, defaultCfg(), proxmox.StatusRunning, n, cilium(true))

	h.now = t0.Add(3 * time.Minute)
	h.reconcile()
	h.expect(StateDraining, true) // still inside timeout + margin

	h.now = t0.Add(5 * time.Minute)
	h.reconcile()
	h.expect(StateAwake, false)
	if testutil.ToFloat64(h.m.SleepFailures) != 1 {
		t.Error("sleep failure not counted")
	}
	if len(h.pve.shutdowns) != 0 || h.pve.starts != 0 {
		t.Error("made a second power call instead of leaving it to a person")
	}
}

func TestPendingPodWakesAnAsleepVM(t *testing.T) {
	n := notReady(readyNode(StateAsleep, true, false), t0.Add(-time.Hour))
	h := newHarness(t, defaultCfg(), proxmox.StatusStopped, n, cilium(false))

	h.reconcile()
	h.expect(StateAsleep, true)
	if h.pve.starts != 0 {
		t.Fatal("woke with nothing waiting")
	}

	h.add(pendingGPUPod("llama"))
	h.reconcile()
	h.expect(StateWaking, true)
	if h.pve.starts != 1 {
		t.Fatalf("starts = %d", h.pve.starts)
	}

	// Still stopped a few seconds later: no second start inside startRetry.
	h.now = h.now.Add(5 * time.Second)
	h.reconcile()
	if h.pve.starts != 1 {
		t.Fatalf("start re-sent too soon: %d", h.pve.starts)
	}

	// Booted: Node Ready, but Cilium and the GPU are not there yet.
	h.pve.status = proxmox.StatusRunning
	h.mutateNodeStatus(func(n *corev1.Node) {
		n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue,
			LastHeartbeatTime: metav1.NewTime(h.now.Add(30 * time.Second))}}
	})
	h.now = h.now.Add(40 * time.Second)
	h.reconcile()
	h.expect(StateWaking, true)

	// Cilium ready, GPU still missing.
	if err := h.c.Delete(context.Background(), cilium(false)); err != nil {
		t.Fatal(err)
	}
	h.add(cilium(true))
	h.reconcile()
	h.expect(StateWaking, true)

	h.mutateNodeStatus(func(n *corev1.Node) { n.Status.Allocatable = corev1.ResourceList{GPUResource: resource.MustParse("1")} })
	h.now = h.now.Add(15 * time.Second)
	h.reconcile()
	h.expect(StateAwake, false)
	if got := testutil.ToFloat64(h.m.LastWakeSeconds); got != 60 {
		t.Errorf("last wake = %vs, want 60", got)
	}
}

func TestStaleReadyDoesNotEndAWake(t *testing.T) {
	// Asleep for only a few seconds: the Node still reads Ready from before
	// the shutdown, with a heartbeat older than the wake.
	h := newHarness(t, defaultCfg(), proxmox.StatusStopped, readyNode(StateAsleep, true, true), cilium(true), pendingGPUPod("llama"))
	h.reconcile()
	h.expect(StateWaking, true)
	h.pve.status = proxmox.StatusRunning
	h.now = h.now.Add(10 * time.Second)
	h.reconcile()
	h.expect(StateWaking, true)

	h.mutateNodeStatus(func(n *corev1.Node) {
		n.Status.Conditions[0].LastHeartbeatTime = metav1.NewTime(h.now)
	})
	h.reconcile()
	h.expect(StateAwake, false)
}

func TestSlowWakeIsReportedOnce(t *testing.T) {
	n := readyNode(StateWaking, true, false)
	n.Annotations = map[string]string{AnnoWakeStarted: t0.Format(time.RFC3339)}
	h := newHarness(t, defaultCfg(), proxmox.StatusRunning, n, cilium(true))
	h.now = t0.Add(11 * time.Minute)
	h.reconcile()
	h.now = h.now.Add(time.Minute)
	h.reconcile()
	h.expect(StateWaking, true)
	if got := testutil.ToFloat64(h.m.WakeTimeouts); got != 1 {
		t.Errorf("wake timeouts = %v, want 1", got)
	}
}

func TestHoldKeepsItAwakeAndWakesIt(t *testing.T) {
	n := readyNode(StateAwake, false, true)
	n.Annotations = map[string]string{AnnoHold: HoldAwake}
	h := newHarness(t, defaultCfg(), proxmox.StatusRunning, n, cilium(true))
	h.reconcile()
	h.now = h.now.Add(2 * time.Hour)
	h.reconcile()
	h.expect(StateAwake, false)

	asleep := readyNode(StateAsleep, true, false)
	asleep.Annotations = map[string]string{AnnoHold: HoldAwake}
	h2 := newHarness(t, defaultCfg(), proxmox.StatusStopped, asleep)
	h2.reconcile()
	if h2.pve.starts != 1 {
		t.Fatal("hold=awake did not wake an asleep VM")
	}
}

func TestMaintenanceWindowWakesAndHolds(t *testing.T) {
	w, err := ParseWindow("0 3 1 * *", 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cfg := defaultCfg()
	cfg.Maintenance = w
	h := newHarness(t, cfg, proxmox.StatusStopped, readyNode(StateAsleep, true, false))
	h.now = time.Date(2027, 1, 1, 3, 30, 0, 0, time.UTC)
	h.reconcile()
	if h.pve.starts != 1 {
		t.Fatal("did not wake for the maintenance window")
	}

	h2 := newHarness(t, cfg, proxmox.StatusStopped, readyNode(StateAsleep, true, false))
	h2.now = time.Date(2027, 1, 1, 5, 30, 0, 0, time.UTC)
	h2.reconcile()
	if h2.pve.starts != 0 {
		t.Fatal("woke outside the window")
	}
}

func TestUnplannedStopMarksItAsleep(t *testing.T) {
	h := newHarness(t, defaultCfg(), proxmox.StatusStopped, notReady(readyNode(StateAwake, false, true), t0), cilium(true))
	h.reconcile()
	h.expect(StateAsleep, true)
	if len(h.ev.reasons) == 0 || h.ev.reasons[0] != "StoppedUnexpectedly" {
		t.Errorf("events = %v", h.ev.reasons)
	}
}

func TestResumesAfterARestartMidShutdown(t *testing.T) {
	n := readyNode(StateDraining, true, true)
	n.Annotations = map[string]string{AnnoShutdownStarted: t0.Format(time.RFC3339)}
	h := newHarness(t, defaultCfg(), proxmox.StatusRunning, n, cilium(true))
	h.now = t0.Add(30 * time.Second)
	h.reconcile()
	h.restart()
	h.pve.status = proxmox.StatusStopped
	h.now = t0.Add(50 * time.Second)
	h.reconcile()
	h.expect(StateAsleep, true)
	if len(h.pve.shutdowns) != 0 {
		t.Error("sent a second shutdown after the restart")
	}
}

func TestResumesAfterARestartMidWake(t *testing.T) {
	n := notReady(readyNode(StateWaking, true, false), t0)
	n.Annotations = map[string]string{AnnoWakeStarted: t0.Format(time.RFC3339)}
	h := newHarness(t, defaultCfg(), proxmox.StatusStopped, n, cilium(false))
	h.restart()
	h.now = t0.Add(90 * time.Second)
	h.reconcile()
	h.expect(StateWaking, true)
	if h.pve.starts != 1 {
		t.Fatalf("starts = %d; a restart mid-wake should re-send start", h.pve.starts)
	}
}

func TestUnreachableWhileRunning(t *testing.T) {
	n := notReady(readyNode(StateAwake, false, true), t0.Add(-11*time.Minute))
	h := newHarness(t, defaultCfg(), proxmox.StatusRunning, n, cilium(true), workload("llama"))
	h.reconcile()
	h.reconcile()
	if testutil.ToFloat64(h.m.UnreachableWhileAwake) != 1 {
		t.Fatal("gauge not set")
	}
	count := 0
	for _, r := range h.ev.reasons {
		if r == "NodeUnreachable" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("NodeUnreachable events = %d, want 1", count)
	}
	if h.pve.starts != 0 || len(h.pve.shutdowns) != 0 {
		t.Error("made a power call for an unreachable node")
	}
}

func TestObserveOnlyChangesNothing(t *testing.T) {
	cfg := defaultCfg()
	cfg.ObserveOnly = true
	h := newHarness(t, cfg, proxmox.StatusRunning, readyNode(StateUnset, false, true), cilium(true), workload("idle-soon"))
	before := h.node()

	h.settle(5) // adopt, in memory
	if err := h.c.Delete(context.Background(), workload("idle-soon")); err != nil {
		t.Fatal(err)
	}
	h.reconcile()                       // idle clock
	h.now = h.now.Add(11 * time.Minute) // past the grace
	h.reconcile()                       // draining (shadow)
	h.reconcile()                       // would shut down; resets
	if h.r.shadow == nil || h.r.shadow.State != StateAwake {
		t.Fatalf("shadow = %+v", h.r.shadow)
	}

	after := h.node()
	if after.ResourceVersion != before.ResourceVersion {
		t.Fatalf("node was written in observe-only mode: %v -> %v", before.ResourceVersion, after.ResourceVersion)
	}
	if h.pve.starts != 0 || len(h.pve.shutdowns) != 0 {
		t.Fatal("power calls in observe-only mode")
	}
	if len(h.ev.reasons) != 0 {
		t.Fatalf("events recorded in observe-only mode: %v", h.ev.reasons)
	}
	if testutil.ToFloat64(h.m.ObserveOnly) != 1 {
		t.Error("observe-only gauge not set")
	}
}

// ---- signals and schedule -------------------------------------------------

func TestPendingGPUPodSignal(t *testing.T) {
	if !isPendingGPUPod(pendingGPUPod("a"), "dedicated") {
		t.Error("tolerating pod not matched")
	}

	gpuReq := pendingGPUPod("b")
	gpuReq.Spec.Tolerations = nil
	gpuReq.Spec.Containers = []corev1.Container{{Name: "c", Resources: corev1.ResourceRequirements{
		Limits: corev1.ResourceList{GPUResource: resource.MustParse("1")}}}}
	if !isPendingGPUPod(gpuReq, "dedicated") {
		t.Error("GPU-requesting pod not matched")
	}

	blanket := pendingGPUPod("c")
	blanket.Spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
	if isPendingGPUPod(blanket, "dedicated") {
		t.Error("a blanket toleration counted as wanting the GPU")
	}

	notYet := pendingGPUPod("d")
	notYet.Status.Conditions = nil
	if isPendingGPUPod(notYet, "dedicated") {
		t.Error("a pod the scheduler has not tried yet counted")
	}

	ds := pendingGPUPod("e")
	ds.OwnerReferences = []metav1.OwnerReference{{Kind: "DaemonSet", Name: "x", APIVersion: "apps/v1", UID: "u", Controller: ptr(true)}}
	if isPendingGPUPod(ds, "dedicated") {
		t.Error("a DaemonSet pod counted")
	}
}

func TestWindow(t *testing.T) {
	w, err := ParseWindow("0 3 1 * *", 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	in, end := w.At(time.Date(2027, 3, 1, 4, 0, 0, 0, time.UTC))
	if !in || !end.Equal(time.Date(2027, 3, 1, 5, 0, 0, 0, time.UTC)) {
		t.Errorf("inside: %v, end %v", in, end)
	}
	in, next := w.At(time.Date(2027, 3, 1, 5, 0, 1, 0, time.UTC))
	if in || !next.Equal(time.Date(2027, 4, 1, 3, 0, 0, 0, time.UTC)) {
		t.Errorf("after: %v, next %v", in, next)
	}
	if none, _ := ParseWindow("", time.Hour); none != nil {
		t.Error("empty schedule should disable the window")
	}
	if _, err := ParseWindow("not cron", time.Hour); err == nil {
		t.Error("bad cron accepted")
	}
	var nilW *Window
	if in, _ := nilW.At(t0); in {
		t.Error("nil window active")
	}
}
