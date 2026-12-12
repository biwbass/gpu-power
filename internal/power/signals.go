package power

import (
	"time"

	corev1 "k8s.io/api/core/v1"
)

// Names on the Node. The state label is what everything else keys on (the
// alert rules in #96, kube-state-metrics); the annotations are the
// controller's own timestamps, so a restart resumes where it left off.
const (
	LabelState          = "power.homelab.internal/state"
	AnnoHold            = "power.homelab.internal/hold"
	AnnoIdleSince       = "power.homelab.internal/idle-since"
	AnnoWakeStarted     = "power.homelab.internal/wake-started"
	AnnoDrainStarted    = "power.homelab.internal/drain-started"
	AnnoShutdownStarted = "power.homelab.internal/shutdown-started"
	// Stage 2 (bootstrap-device ADR 0003): the Proxmox host itself.
	AnnoAsleepSince         = "power.homelab.internal/asleep-since"
	AnnoHostShutdownStarted = "power.homelab.internal/host-shutdown-started"
	AnnoHostWakeStarted     = "power.homelab.internal/host-wake-started"

	// Values of AnnoHold. awake keeps the VM up and wakes it. maintenance is
	// for hardware work on the host: nothing wakes the VM or the host, not
	// even work waiting or the maintenance window, and the host is never
	// shut down. An idle VM still goes to sleep, so the state label stays
	// true. Not to be confused with the maintenance window
	// (--maintenance-schedule), which wakes the VM and which this overrides.
	HoldAwake       = "awake"
	HoldMaintenance = "maintenance"

	GPUResource corev1.ResourceName = "nvidia.com/gpu"
)

// State is the value of LabelState.
type State string

const (
	StateUnset    State = ""
	StateWaking   State = "waking"
	StateAwake    State = "awake"
	StateDraining State = "draining"
	StateAsleep   State = "asleep"

	// The host's states. The VM is off in all three, so for alerting they
	// count as asleep.
	StateHostStopping State = "host-stopping"
	StateHostOff      State = "host-off"
	StateHostWaking   State = "host-waking"
)

var allStates = []State{StateWaking, StateAwake, StateDraining, StateAsleep,
	StateHostStopping, StateHostOff, StateHostWaking}

func (s State) hostDown() bool {
	return s == StateHostStopping || s == StateHostOff || s == StateHostWaking
}

// isDaemonSetPod reports whether a DaemonSet owns the pod. Those stay bound to
// the node while it sleeps, so they neither keep it awake nor get drained.
func isDaemonSetPod(p *corev1.Pod) bool {
	for _, o := range p.OwnerReferences {
		if o.Kind == "DaemonSet" && o.Controller != nil && *o.Controller {
			return true
		}
	}
	return false
}

// isMirrorPod reports whether the pod is the API's copy of a static pod.
// It cannot be evicted and is managed by the kubelet itself.
func isMirrorPod(p *corev1.Pod) bool {
	_, ok := p.Annotations[corev1.MirrorPodAnnotationKey]
	return ok
}

func isTerminal(p *corev1.Pod) bool {
	return p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
}

// workloadPodsOn returns the pods that keep the node awake: bound to it, not
// finished, and not DaemonSet or static pods. Pods already terminating still
// count, because they are still running.
func workloadPodsOn(pods []corev1.Pod, node string) []*corev1.Pod {
	var out []*corev1.Pod
	for i := range pods {
		p := &pods[i]
		if p.Spec.NodeName != node || isTerminal(p) || isDaemonSetPod(p) || isMirrorPod(p) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// isPendingGPUPod is the wake signal: a pod the scheduler has tried and
// failed to place, that is meant for the GPU node because it tolerates its
// taint or asks for a GPU.
func isPendingGPUPod(p *corev1.Pod, taintKey string) bool {
	if p.Spec.NodeName != "" || p.Status.Phase != corev1.PodPending || p.DeletionTimestamp != nil {
		return false
	}
	if isDaemonSetPod(p) {
		return false
	}
	unschedulable := false
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Reason == corev1.PodReasonUnschedulable {
			unschedulable = true
		}
	}
	if !unschedulable {
		return false
	}
	return requestsGPU(p) || toleratesTaint(p, taintKey)
}

func requestsGPU(p *corev1.Pod) bool {
	for _, cs := range [][]corev1.Container{p.Spec.InitContainers, p.Spec.Containers} {
		for _, c := range cs {
			if q, ok := c.Resources.Limits[GPUResource]; ok && !q.IsZero() {
				return true
			}
			if q, ok := c.Resources.Requests[GPUResource]; ok && !q.IsZero() {
				return true
			}
		}
	}
	return false
}

// toleratesTaint matches tolerations that name the key. A blanket
// `operator: Exists` with no key tolerates everything, which says nothing
// about wanting a GPU, so it does not count.
func toleratesTaint(p *corev1.Pod, key string) bool {
	for _, t := range p.Spec.Tolerations {
		if t.Key == key && (t.Effect == "" || t.Effect == corev1.TaintEffectNoSchedule) {
			return true
		}
	}
	return false
}

func firstPendingGPUPod(pods []corev1.Pod, taintKey string) *corev1.Pod {
	for i := range pods {
		if isPendingGPUPod(&pods[i], taintKey) {
			return &pods[i]
		}
	}
	return nil
}

// nodeReadySince reports whether the Node is Ready and the kubelet has
// reported so at or after t. A zero t accepts any Ready.
func nodeReadySince(n *corev1.Node, t time.Time) bool {
	c := readyCondition(n)
	if c == nil || c.Status != corev1.ConditionTrue {
		return false
	}
	return t.IsZero() || !c.LastHeartbeatTime.Time.Before(t.Truncate(time.Second))
}

// readyCondition returns the Ready condition, if the node has one.
func readyCondition(n *corev1.Node) *corev1.NodeCondition {
	for i := range n.Status.Conditions {
		if n.Status.Conditions[i].Type == corev1.NodeReady {
			return &n.Status.Conditions[i]
		}
	}
	return nil
}

func gpuAllocatable(n *corev1.Node) bool {
	q, ok := n.Status.Allocatable[GPUResource]
	return ok && !q.IsZero()
}

// ciliumReady reports whether the Cilium agent pod on the node is Ready.
// Uncordoning before it is would let pods land on a node with no networking.
func ciliumReady(pods []corev1.Pod, node string) bool {
	for i := range pods {
		p := &pods[i]
		if p.Spec.NodeName != node || p.Namespace != "kube-system" || p.Labels["k8s-app"] != "cilium" {
			continue
		}
		for _, c := range p.Status.Conditions {
			if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
				return true
			}
		}
	}
	return false
}
