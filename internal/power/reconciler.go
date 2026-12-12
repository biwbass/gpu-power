// Package power is the gpu-power state machine: it wakes the GPU worker VM
// when GPU work is waiting and puts it to sleep when it has been idle, as
// designed in bootstrap-device's ADR 0001.
package power

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/biwbass/gpu-power/internal/proxmox"
)

// Config is everything the state machine needs to know. Zero durations are
// replaced by the defaults in withDefaults.
type Config struct {
	NodeName string
	VMID     int // the GPU worker's VM; every other guest blocks a host shutdown
	// TaintKey is the GPU node's taint (dedicated=gpu:NoSchedule). A Pending
	// pod that tolerates it is a wake signal.
	TaintKey string

	IdleGrace       time.Duration // idle this long before sleeping
	ShutdownTimeout time.Duration // passed to Proxmox status/shutdown
	WakeTimeout     time.Duration // longer than this to become ready is reported
	DrainTimeout    time.Duration // pods still on the node after this abort the sleep
	// UnreachableAfter: VM running but Node not Ready for this long is reported.
	UnreachableAfter time.Duration
	// RequireGPU: a wake is complete only once nvidia.com/gpu is allocatable.
	RequireGPU bool

	Maintenance *Window

	// Stage 2 (bootstrap-device ADR 0003). HostIdleGrace is how long the VM
	// stays asleep before the Proxmox host is shut down too; zero turns the
	// stage off. It also needs a Waker on the Reconciler.
	HostIdleGrace       time.Duration
	HostShutdownTimeout time.Duration // API still answering after this: give up
	HostWakeTimeout     time.Duration // API not answering after this: report

	// ObserveOnly logs every decision but changes nothing: no Proxmox start or
	// shutdown, no cordon, no eviction, no Node patch. The state machine runs
	// on an in-memory copy of the Node's state instead.
	ObserveOnly bool
}

// Fixed timings that are not worth a flag.
const (
	startRetry     = 60 * time.Second // re-send start if the VM is still stopped
	shutdownMargin = 60 * time.Second // grace on top of ShutdownTimeout before giving up
	maxPoll        = time.Minute      // Proxmox is not watched, so poll at least this often
	soon           = time.Second
	shortPoll      = 10 * time.Second
	drainPoll      = 5 * time.Second

	hostDownPolls   = 3                // unanswered polls in a row before a stopping host counts as off
	hostDownGrace   = time.Minute      // API silent this long, with work waiting: send Wake-on-LAN
	wolResend       = 30 * time.Second // resend the magic packet this often while waking the host
	wolResendSlow   = 2 * time.Minute  // ... and this often once the host wake timeout has passed
	unreachablePoll = 30 * time.Second
)

// Waker sends a Wake-on-LAN packet to the Proxmox host.
type Waker interface {
	Wake(ctx context.Context) error
}

func (c Config) withDefaults() Config {
	if c.VMID == 0 {
		c.VMID = 201
	}
	if c.TaintKey == "" {
		c.TaintKey = "dedicated"
	}
	if c.IdleGrace == 0 {
		c.IdleGrace = 10 * time.Minute
	}
	if c.ShutdownTimeout == 0 {
		c.ShutdownTimeout = 180 * time.Second
	}
	if c.WakeTimeout == 0 {
		c.WakeTimeout = 10 * time.Minute
	}
	if c.DrainTimeout == 0 {
		c.DrainTimeout = 5 * time.Minute
	}
	if c.UnreachableAfter == 0 {
		c.UnreachableAfter = 10 * time.Minute
	}
	if c.HostShutdownTimeout == 0 {
		c.HostShutdownTimeout = 5 * time.Minute
	}
	if c.HostWakeTimeout == 0 {
		c.HostWakeTimeout = 5 * time.Minute
	}
	return c
}

// EventRecorder is the subset of the events.k8s.io recorder used here.
type EventRecorder interface {
	Eventf(regarding runtime.Object, related runtime.Object, eventtype, reason, action, note string, args ...interface{})
}

// Reconciler drives the GPU node through waking, awake, draining and asleep.
// It runs as a single worker, so the in-memory fields need no locking.
type Reconciler struct {
	client.Client
	PVE     proxmox.API
	Events  EventRecorder
	Metrics *Metrics
	Cfg     Config
	Now     func() time.Time
	// WOL wakes the Proxmox host. Nil, or Cfg.HostIdleGrace zero, turns
	// stage 2 off.
	WOL       Waker
	shadow    *view     // ObserveOnly: the state the Node would have
	lastStart time.Time // rate-limits start calls
	lastWOL   time.Time // rate-limits magic packets
	// apiDownSince is when the API last stopped answering outside the
	// host-* states; downPolls counts unanswered polls while host-stopping.
	apiDownSince time.Time
	downPolls    int
	// Report each of these once per episode, not every poll.
	hostWakeTimeoutFor time.Time
	hostBusyNoted      bool
	// Report each wake timeout and unreachable spell once, not every poll.
	wakeTimeoutFor   time.Time
	unreachableNoted bool
	// maintenance is the hold=maintenance seen on the last pass, to record
	// one Event when it is set or removed.
	maintenance bool
}

// New returns a Reconciler with defaults applied.
func New(c client.Client, pve proxmox.API, ev EventRecorder, m *Metrics, cfg Config) *Reconciler {
	m.ObserveOnly.Set(0)
	if cfg.ObserveOnly {
		m.ObserveOnly.Set(1)
	}
	return &Reconciler{Client: c, PVE: pve, Events: ev, Metrics: m, Cfg: cfg.withDefaults(), Now: time.Now}
}

// SetupWithManager watches the GPU Node, and every Pod that is on it or is a
// wake signal for it. Everything maps to one reconcile key: the Node.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	name := r.Cfg.NodeName
	key := []reconcile.Request{{NamespacedName: types.NamespacedName{Name: name}}}
	return ctrl.NewControllerManagedBy(mgr).
		Named("gpu-power").
		For(&corev1.Node{}, builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return o.GetName() == name
		}))).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
			p, ok := o.(*corev1.Pod)
			if !ok {
				return nil
			}
			if p.Spec.NodeName == name || isPendingGPUPod(p, r.Cfg.TaintKey) {
				return key
			}
			return nil
		})).
		Complete(r)
}

// Reconcile reads the Node, the VM and the pods, and takes at most one step.
func (r *Reconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	node := &corev1.Node{}
	if err := r.Get(ctx, types.NamespacedName{Name: r.Cfg.NodeName}, node); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	v := r.load(node)
	if m := inMaintenance(node); m != r.maintenance {
		r.maintenance = m
		if m {
			r.Metrics.Maintenance.Set(1)
			r.event(ctx, node, corev1.EventTypeNormal, "MaintenanceOn",
				"%s=%s: no wakes and no host shutdown until it is removed", AnnoHold, HoldMaintenance)
		} else {
			r.Metrics.Maintenance.Set(0)
			r.event(ctx, node, corev1.EventTypeNormal, "MaintenanceOff", "Maintenance hold removed")
		}
	}
	vm, statusErr := r.PVE.Status(ctx)
	unreachable := statusErr != nil && proxmox.IsUnreachable(statusErr)
	if statusErr != nil && !unreachable && !v.State.hostDown() {
		// The API answered with an error (a bad token, a bad node name):
		// not a power state, so back off and let a person look.
		r.Metrics.ProxmoxErrors.WithLabelValues("status").Inc()
		return ctrl.Result{}, fmt.Errorf("read VM status: %w", statusErr)
	}
	var pods corev1.PodList
	if err := r.List(ctx, &pods); err != nil {
		return ctrl.Result{}, fmt.Errorf("list pods: %w", err)
	}

	now := r.Now()
	s := &step{r: r, ctx: ctx, node: node, vm: vm, pods: pods.Items, now: now, v: v}
	var res ctrl.Result
	var err error
	switch {
	case unreachable:
		res, err = s.whileUnreachable(statusErr)
	case statusErr != nil && v.State == StateHostStopping:
		// Proxmox half way through its own shutdown: still up.
		res, err = s.hostStillUp()
	case statusErr != nil:
		// host-off or host-waking, and the API answers with an error: the
		// host is booting and its services are not ready yet. Keep waking.
		logf.FromContext(ctx).V(1).Info("Proxmox API answers but is not ready", "error", statusErr.Error())
		res, err = s.whileUnreachable(statusErr)
	default:
		r.apiDownSince = time.Time{}
		res, err = s.run()
		r.checkUnreachable(ctx, node, vm, s.v.State, now)
	}

	r.Metrics.setState(s.v.State)
	if res.RequeueAfter <= 0 || res.RequeueAfter > maxPoll {
		res.RequeueAfter = maxPoll
	}
	return res, err
}

// checkUnreachable reports a VM that Proxmox says is running while its Node
// has not been Ready for a long time. It never resets the VM: a person
// decides that (ADR 0001, section 3).
func (r *Reconciler) checkUnreachable(ctx context.Context, node *corev1.Node, vm proxmox.VMStatus, st State, now time.Time) {
	c := readyCondition(node)
	bad := vm == proxmox.StatusRunning && st == StateAwake && c != nil &&
		c.Status != corev1.ConditionTrue && now.Sub(c.LastTransitionTime.Time) > r.Cfg.UnreachableAfter
	if !bad {
		r.Metrics.UnreachableWhileAwake.Set(0)
		r.unreachableNoted = false
		return
	}
	r.Metrics.UnreachableWhileAwake.Set(1)
	if !r.unreachableNoted {
		r.unreachableNoted = true
		r.event(ctx, node, corev1.EventTypeWarning, "NodeUnreachable",
			"VM is running but the Node has not been Ready since %s; not resetting it",
			c.LastTransitionTime.UTC().Format(time.RFC3339))
	}
}

func (r *Reconciler) event(ctx context.Context, node *corev1.Node, typ, reason, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	log := logf.FromContext(ctx)
	if r.Cfg.ObserveOnly {
		log.Info("observe-only: would record event", "reason", reason, "message", msg)
		return
	}
	log.Info(msg, "reason", reason)
	if r.Events != nil {
		r.Events.Eventf(node, nil, typ, reason, "PowerState", "%s", msg)
	}
}
