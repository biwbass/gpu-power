package power

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/biwbass/gpu-power/internal/proxmox"
)

// step is one pass of the state machine. Each handler changes s.v, persists
// it, and only then calls Proxmox, so a crash between the two leaves a state
// the next pass can finish from.
type step struct {
	r    *Reconciler
	ctx  context.Context
	node *corev1.Node
	vm   proxmox.VMStatus
	pods []corev1.Pod
	now  time.Time
	v    view
}

func requeue(d time.Duration) ctrl.Result { return ctrl.Result{RequeueAfter: d} }

func (s *step) log() logrLike {
	return logf.FromContext(s.ctx).WithValues("state", s.v.State, "vm", s.vm)
}

func (s *step) persist() error { return s.r.persist(s.ctx, s.node, s.v) }

func (s *step) run() (ctrl.Result, error) {
	switch {
	case s.v.State == StateHostStopping:
		return s.hostStillUp()
	case s.v.State == StateHostOff, s.v.State == StateHostWaking:
		return s.hostBack()
	case s.v.State == StateDraining && hasTime(s.v, AnnoShutdownStarted):
		return s.confirmShutdown()
	case s.vm == proxmox.StatusStopped:
		return s.whileStopped()
	default:
		return s.whileRunning()
	}
}

func hasTime(v view, key string) bool { _, ok := v.Times[key]; return ok }

// wantAwake returns why the node should stay or become awake, or "" if
// nothing needs it. The second value is the next time that could change
// on its own (the next maintenance window boundary), or zero.
func (s *step) wantAwake() (string, time.Time) {
	if s.maintenance() {
		return "", time.Time{}
	}
	if s.node.Annotations[AnnoHold] == HoldAwake {
		return "the " + AnnoHold + "=" + HoldAwake + " annotation is set", time.Time{}
	}
	if p := firstPendingGPUPod(s.pods, s.r.Cfg.TaintKey); p != nil {
		return fmt.Sprintf("pod %s/%s is waiting for the GPU node", p.Namespace, p.Name), time.Time{}
	}
	active, boundary := s.r.Cfg.Maintenance.At(s.now)
	if active {
		return "maintenance window until " + boundary.UTC().Format(time.RFC3339), boundary
	}
	return "", boundary
}

// maintenance reports whether the hold=maintenance annotation is set: no wakes
// and no host shutdown until it is removed.
func (s *step) maintenance() bool { return inMaintenance(s.node) }

func inMaintenance(n *corev1.Node) bool { return n.Annotations[AnnoHold] == HoldMaintenance }

func untilOrMax(now, t time.Time) time.Duration {
	if t.IsZero() {
		return maxPoll
	}
	if d := t.Sub(now); d > 0 && d < maxPoll {
		return d
	}
	return maxPoll
}

// ---- VM stopped -----------------------------------------------------------

func (s *step) whileStopped() (ctrl.Result, error) {
	switch s.v.State {
	case StateAsleep:
		return s.maybeWake()
	case StateWaking:
		if s.maintenance() {
			// The hold arrived mid-wake: stop sending start, and count the VM
			// as asleep again.
			s.enterAsleep()
			s.r.lastStart = time.Time{}
			if err := s.persist(); err != nil {
				return ctrl.Result{}, err
			}
			s.r.event(s.ctx, s.node, corev1.EventTypeNormal, "WakeCancelled",
				"VM still stopped and %s=%s is set; not starting it", AnnoHold, HoldMaintenance)
			return requeue(soon), nil
		}
		// Start was sent but the VM is not up yet. Proxmox answers start with
		// a task ID straight away, so give it a moment, then send it again.
		if err := s.start(); err != nil {
			return requeue(drainPoll), err
		}
		return requeue(drainPoll), nil
	default:
		// awake, draining before the shutdown call, or no state yet: the VM is
		// off without gpu-power having shut it down (a host crash, a person,
		// or the first run). Record it as asleep, so the normal wake path
		// takes over.
		if s.v.State == StateAwake || s.v.State == StateDraining {
			s.r.event(s.ctx, s.node, corev1.EventTypeWarning, "StoppedUnexpectedly",
				"VM is stopped while the node was %s; marking it asleep", s.v.State)
		}
		s.enterAsleep()
		if err := s.persist(); err != nil {
			return ctrl.Result{}, err
		}
		return requeue(soon), nil
	}
}

func (s *step) maybeWake() (ctrl.Result, error) {
	reason, next := s.wantAwake()
	if reason == "" {
		return s.maybeHostOff(next)
	}
	s.r.hostBusyNoted = false
	s.v.State = StateWaking
	s.v.Unschedulable = true
	s.v.clearAll()
	s.v.set(AnnoWakeStarted, s.now)
	if err := s.persist(); err != nil {
		return ctrl.Result{}, err
	}
	s.r.event(s.ctx, s.node, corev1.EventTypeNormal, "Waking", "Starting the VM: %s", reason)
	if err := s.start(); err != nil {
		return requeue(drainPoll), err
	}
	return requeue(shortPoll), nil
}

// start sends status/start, at most once per startRetry.
func (s *step) start() error {
	r := s.r
	if !r.lastStart.IsZero() && s.now.Sub(r.lastStart) < startRetry {
		return nil
	}
	r.lastStart = s.now
	if r.Cfg.ObserveOnly {
		s.log().Info("observe-only: would start the VM")
		return nil
	}
	if err := r.PVE.Start(s.ctx); err != nil {
		r.Metrics.ProxmoxErrors.WithLabelValues("start").Inc()
		return fmt.Errorf("start VM: %w", err)
	}
	return nil
}

// ---- VM running -----------------------------------------------------------

func (s *step) whileRunning() (ctrl.Result, error) {
	switch s.v.State {
	case StateUnset, StateAsleep:
		// Running, but not because of us: started by hand, or the first run
		// against a node that was already up. Go through waking, which
		// checks readiness and uncordons.
		// The wake is complete once the kubelet has reported Ready since
		// wake-started. A node that is already up and reporting counts from
		// its last heartbeat, so adopting it does not wait for the next one.
		s.v.State = StateWaking
		if !hasTime(s.v, AnnoWakeStarted) {
			started := s.now
			if c := readyCondition(s.node); c != nil && c.Status == corev1.ConditionTrue &&
				!c.LastHeartbeatTime.IsZero() && c.LastHeartbeatTime.Time.Before(started) {
				started = c.LastHeartbeatTime.Time
			}
			s.v.set(AnnoWakeStarted, started)
		}
		if err := s.persist(); err != nil {
			return ctrl.Result{}, err
		}
		return requeue(soon), nil
	case StateWaking:
		return s.finishWake()
	case StateAwake:
		return s.whileAwake()
	case StateDraining:
		return s.drain()
	default:
		s.log().Info("unknown state label; treating it as waking", "label", s.v.State)
		s.v.State = StateWaking
		s.v.set(AnnoWakeStarted, s.now)
		return requeue(soon), s.persist()
	}
}

func (s *step) finishWake() (ctrl.Result, error) {
	cfg := s.r.Cfg
	started, _ := s.v.time(AnnoWakeStarted)
	var missing []string
	// Ready must be fresh: within about 50s of a shutdown the condition can
	// still read True from before it, with the kubelet not yet back.
	if !nodeReadySince(s.node, started) {
		missing = append(missing, "Node Ready since the wake started")
	}
	if !ciliumReady(s.pods, cfg.NodeName) {
		missing = append(missing, "Cilium agent Ready")
	}
	if cfg.RequireGPU && !gpuAllocatable(s.node) {
		missing = append(missing, string(GPUResource)+" allocatable")
	}
	if len(missing) > 0 {
		if !started.IsZero() && s.now.Sub(started) > cfg.WakeTimeout && !s.r.wakeTimeoutFor.Equal(started) {
			s.r.wakeTimeoutFor = started
			s.r.Metrics.WakeTimeouts.Inc()
			s.r.event(s.ctx, s.node, corev1.EventTypeWarning, "WakeSlow",
				"Still waiting after %s for: %s", s.now.Sub(started).Round(time.Second), strings.Join(missing, ", "))
		}
		return requeue(shortPoll), nil
	}

	s.v.State = StateAwake
	s.v.Unschedulable = false
	s.v.clearAll()
	if err := s.persist(); err != nil {
		return ctrl.Result{}, err
	}
	took := time.Duration(0)
	if !started.IsZero() {
		took = s.now.Sub(started)
		s.r.Metrics.LastWakeSeconds.Set(took.Seconds())
	}
	s.r.lastStart = time.Time{}
	s.r.event(s.ctx, s.node, corev1.EventTypeNormal, "Awake", "Node is ready and uncordoned after %s", took.Round(time.Second))
	return requeue(soon), nil
}

func (s *step) whileAwake() (ctrl.Result, error) {
	cfg := s.r.Cfg
	if work := workloadPodsOn(s.pods, cfg.NodeName); len(work) > 0 {
		if hasTime(s.v, AnnoIdleSince) {
			s.v.clear(AnnoIdleSince)
			return requeue(maxPoll), s.persist()
		}
		return requeue(maxPoll), nil
	}

	idleSince, ok := s.v.time(AnnoIdleSince)
	if !ok {
		s.v.set(AnnoIdleSince, s.now)
		if err := s.persist(); err != nil {
			return ctrl.Result{}, err
		}
		idleSince = s.now
	}
	if reason, next := s.wantAwake(); reason != "" {
		s.log().V(1).Info("idle, but staying awake", "reason", reason)
		return requeue(untilOrMax(s.now, next)), nil
	}
	if left := cfg.IdleGrace - s.now.Sub(idleSince); left > 0 {
		return requeue(left), nil
	}

	s.v.State = StateDraining
	s.v.Unschedulable = true
	s.v.set(AnnoDrainStarted, s.now)
	if err := s.persist(); err != nil {
		return ctrl.Result{}, err
	}
	s.r.event(s.ctx, s.node, corev1.EventTypeNormal, "Draining",
		"Idle since %s; cordoned, draining before shutdown", idleSince.UTC().Format(time.RFC3339))
	return requeue(soon), nil
}

// drain evicts what is left, checks nothing new needs the node, and then
// asks Proxmox for a clean shutdown.
func (s *step) drain() (ctrl.Result, error) {
	cfg := s.r.Cfg
	if reason, _ := s.wantAwake(); reason != "" {
		return s.abort(reason)
	}

	if work := workloadPodsOn(s.pods, cfg.NodeName); len(work) > 0 {
		started, ok := s.v.time(AnnoDrainStarted)
		if ok && s.now.Sub(started) > cfg.DrainTimeout {
			return s.abort(fmt.Sprintf("%d pod(s) still on the node after %s, first %s/%s",
				len(work), cfg.DrainTimeout, work[0].Namespace, work[0].Name))
		}
		s.evict(work)
		if !cfg.ObserveOnly {
			return requeue(drainPoll), nil
		}
		// Observe-only evicts nothing, so pretend it worked and carry on to
		// show what would happen next.
	}

	s.v.set(AnnoShutdownStarted, s.now)
	if err := s.persist(); err != nil {
		return ctrl.Result{}, err
	}

	if cfg.ObserveOnly {
		s.log().Info("observe-only: would shut the VM down now; resetting the idle clock instead",
			"timeout", cfg.ShutdownTimeout)
		s.v.State = StateAwake
		s.v.Unschedulable = false
		s.v.clearAll()
		s.v.set(AnnoIdleSince, s.now)
		return requeue(soon), s.persist()
	}

	if err := s.r.PVE.Shutdown(s.ctx, cfg.ShutdownTimeout); err != nil {
		s.r.Metrics.ProxmoxErrors.WithLabelValues("shutdown").Inc()
		return s.abort("the shutdown call failed: " + err.Error())
	}
	s.r.event(s.ctx, s.node, corev1.EventTypeNormal, "ShuttingDown",
		"Asked Proxmox for a clean shutdown (timeout %s)", cfg.ShutdownTimeout)
	return requeue(shortPoll), nil
}

func (s *step) evict(pods []*corev1.Pod) {
	for _, p := range pods {
		if p.DeletionTimestamp != nil {
			continue
		}
		if s.r.Cfg.ObserveOnly {
			s.log().Info("observe-only: would evict", "pod", p.Namespace+"/"+p.Name)
			continue
		}
		if err := evictPod(s.ctx, s.r.Client, p); err != nil {
			// Usually a PodDisruptionBudget saying not now (429). Retried on
			// the next pass until DrainTimeout.
			s.log().Info("eviction refused", "pod", p.Namespace+"/"+p.Name, "error", err.Error())
		}
	}
}

func (s *step) abort(reason string) (ctrl.Result, error) {
	s.v.State = StateAwake
	s.v.Unschedulable = false
	s.v.clearAll()
	if err := s.persist(); err != nil {
		return ctrl.Result{}, err
	}
	s.r.Metrics.SleepsAborted.Inc()
	s.r.event(s.ctx, s.node, corev1.EventTypeWarning, "SleepAborted", "Uncordoned, staying awake: %s", reason)
	return requeue(soon), nil
}

// confirmShutdown waits for Proxmox to report the VM stopped. It never
// escalates: if the guest does not stop, the VM is left running and the node
// goes back to awake, for a person to look at.
func (s *step) confirmShutdown() (ctrl.Result, error) {
	cfg := s.r.Cfg
	started, _ := s.v.time(AnnoShutdownStarted)
	if s.vm == proxmox.StatusStopped {
		s.enterAsleep()
		if err := s.persist(); err != nil {
			return ctrl.Result{}, err
		}
		took := s.now.Sub(started)
		s.r.Metrics.LastSleepSeconds.Set(took.Seconds())
		s.r.event(s.ctx, s.node, corev1.EventTypeNormal, "Asleep", "VM stopped after %s; node stays cordoned", took.Round(time.Second))
		return requeue(soon), nil
	}
	if s.now.Sub(started) <= cfg.ShutdownTimeout+shutdownMargin {
		return requeue(shortPoll), nil
	}
	s.v.State = StateAwake
	s.v.Unschedulable = false
	s.v.clearAll()
	if err := s.persist(); err != nil {
		return ctrl.Result{}, err
	}
	s.r.Metrics.SleepFailures.Inc()
	s.r.event(s.ctx, s.node, corev1.EventTypeWarning, "SleepFailed",
		"VM still running %s after the shutdown call; uncordoned and left running (no hard stop)",
		s.now.Sub(started).Round(time.Second))
	return requeue(soon), nil
}
