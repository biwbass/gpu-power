package power

import (
	"context"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type logrLike = logr.Logger

// evictPod uses the Eviction API, so PodDisruptionBudgets are honoured. RBAC
// cannot limit eviction to one node, so callers pass only pods whose
// spec.nodeName is the GPU node (workloadPodsOn).
func evictPod(ctx context.Context, c client.Client, p *corev1.Pod) error {
	return c.SubResource("eviction").Create(ctx, p, &policyv1.Eviction{
		ObjectMeta: metav1.ObjectMeta{Name: p.Name, Namespace: p.Namespace},
	})
}
