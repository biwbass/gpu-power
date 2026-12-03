package power

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// timestampKeys are the annotations the controller owns. The hold annotation
// is not one of them: it belongs to people, and is only ever read.
var timestampKeys = []string{AnnoIdleSince, AnnoWakeStarted, AnnoDrainStarted, AnnoShutdownStarted,
	AnnoAsleepSince, AnnoHostShutdownStarted, AnnoHostWakeStarted}

// view is the part of the Node the controller writes: the state label, the
// cordon, and its timestamp annotations.
type view struct {
	State         State
	Unschedulable bool
	Times         map[string]time.Time
}

func (v view) clone() view {
	c := v
	c.Times = make(map[string]time.Time, len(v.Times))
	for k, t := range v.Times {
		c.Times[k] = t
	}
	return c
}

func (v view) time(key string) (time.Time, bool) {
	t, ok := v.Times[key]
	return t, ok
}

func (v *view) set(key string, t time.Time) { v.Times[key] = t.UTC().Truncate(time.Second) }

func (v *view) clear(keys ...string) {
	for _, k := range keys {
		delete(v.Times, k)
	}
}

func (v *view) clearAll() { v.clear(timestampKeys...) }

// load reads the view from the Node, or from the in-memory shadow in
// observe-only mode once there is one.
func (r *Reconciler) load(node *corev1.Node) view {
	if r.Cfg.ObserveOnly && r.shadow != nil {
		return r.shadow.clone()
	}
	v := view{
		State:         State(node.Labels[LabelState]),
		Unschedulable: node.Spec.Unschedulable,
		Times:         map[string]time.Time{},
	}
	for _, k := range timestampKeys {
		if s, ok := node.Annotations[k]; ok {
			if t, err := time.Parse(time.RFC3339, s); err == nil {
				v.Times[k] = t
			}
		}
	}
	return v
}

// persist writes the view to the Node with a merge patch, or to the shadow in
// observe-only mode. The Node object is updated in place, so later steps in
// the same reconcile see the result.
func (r *Reconciler) persist(ctx context.Context, node *corev1.Node, v view) error {
	if r.Cfg.ObserveOnly {
		prev := "<node>"
		if r.shadow != nil {
			prev = string(r.shadow.State)
		}
		if r.shadow == nil || r.shadow.State != v.State || r.shadow.Unschedulable != v.Unschedulable {
			logf.FromContext(ctx).Info("observe-only: would update node",
				"from", prev, "state", v.State, "cordoned", v.Unschedulable)
		}
		c := v.clone()
		r.shadow = &c
		return nil
	}

	orig := node.DeepCopy()
	if node.Labels == nil {
		node.Labels = map[string]string{}
	}
	if v.State == StateUnset {
		delete(node.Labels, LabelState)
	} else {
		node.Labels[LabelState] = string(v.State)
	}
	node.Spec.Unschedulable = v.Unschedulable
	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	for _, k := range timestampKeys {
		if t, ok := v.Times[k]; ok {
			node.Annotations[k] = t.UTC().Format(time.RFC3339)
		} else {
			delete(node.Annotations, k)
		}
	}
	return r.Patch(ctx, node, client.MergeFrom(orig))
}
