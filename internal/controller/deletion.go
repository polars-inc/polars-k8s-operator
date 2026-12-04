package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	computev1 "github.com/polars-inc/polars-k8s-operator/api/v1"
)

// clusterFinalizer holds a deleted PolarsCluster until everything it
// controls is gone, so a successor of the same name never finds its pods.
const clusterFinalizer = "compute.pola.rs/finalizer"

type ownedKind struct {
	kind string
	list client.ObjectList
	opts []client.ListOption
}

// reconcileDelete waits for each stage to be gone before starting the next:
// workers first so the scheduler sees them leave, and the Services and RBAC
// last because the scheduler uses them while it drains.
func (r *PolarsClusterReconciler) reconcileDelete(ctx context.Context, cluster *computev1.PolarsCluster) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(cluster, clusterFinalizer) {
		return ctrl.Result{}, nil
	}

	pods := func(component string) ownedKind {
		return ownedKind{kind: "Pod", list: &corev1.PodList{}, opts: []client.ListOption{
			client.MatchingLabels{clusterLabel: cluster.Name, componentLabel: component},
		}}
	}
	rest := []ownedKind{
		{kind: "ServiceAccount", list: &corev1.ServiceAccountList{}},
		{kind: "Service", list: &corev1.ServiceList{}},
		{kind: "Role", list: &rbacv1.RoleList{}},
		{kind: "RoleBinding", list: &rbacv1.RoleBindingList{}},
	}
	if r.GatewayAPIEnabled {
		rest = append(rest,
			ownedKind{kind: "GRPCRoute", list: &gatewayv1.GRPCRouteList{}},
			ownedKind{kind: "HTTPRoute", list: &gatewayv1.HTTPRouteList{}},
		)
	}
	stages := [][]ownedKind{{pods(componentWorker)}, {pods(componentScheduler)}, rest}

	for _, stage := range stages {
		remaining, err := r.deleteControlled(ctx, cluster, stage)
		if err != nil {
			return ctrl.Result{}, err
		}
		if len(remaining) > 0 {
			setReadyCondition(cluster, conditionReady, false, "Deleting", deletionMessage(remaining))
			cluster.Status.ObservedGeneration = cluster.Generation
			return ctrl.Result{}, r.Status().Update(ctx, cluster)
		}
	}

	controllerutil.RemoveFinalizer(cluster, clusterFinalizer)
	return ctrl.Result{}, r.Update(ctx, cluster)
}

// deleteControlled returns what's still present, terminating objects
// included; their watches requeue the cluster once they're gone. It lists
// uncached because the cache may not show a pod the last reconcile created,
// and missing it would release the finalizer early.
func (r *PolarsClusterReconciler) deleteControlled(ctx context.Context, cluster *computev1.PolarsCluster, kinds []ownedKind) ([]string, error) {
	var remaining []string
	for _, k := range kinds {
		if err := r.uncachedReader().List(ctx, k.list, append(k.opts, client.InNamespace(cluster.Namespace))...); err != nil {
			return nil, err
		}
		items, err := meta.ExtractList(k.list)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			obj, ok := item.(client.Object)
			if !ok || !v1.IsControlledBy(obj, cluster) {
				continue
			}
			remaining = append(remaining, k.kind+" "+obj.GetName())
			if obj.GetDeletionTimestamp() != nil {
				continue
			}
			// The UID precondition keeps a stale cache from deleting a
			// same-named object created since.
			if err := r.Delete(ctx, obj, client.Preconditions{UID: ptr.To(obj.GetUID())}); client.IgnoreNotFound(err) != nil {
				return nil, err
			}
		}
	}
	slices.Sort(remaining)
	return remaining, nil
}

// deletionMessage expects remaining sorted, so the status doesn't change
// between reconciles that find the same objects.
func deletionMessage(remaining []string) string {
	const shown = 3
	noun := "objects"
	if len(remaining) == 1 {
		noun = "object"
	}
	msg := fmt.Sprintf("waiting for %d %s to be deleted: %s", len(remaining), noun, strings.Join(remaining[:min(shown, len(remaining))], ", "))
	if len(remaining) > shown {
		msg += fmt.Sprintf(" and %d more", len(remaining)-shown)
	}
	return msg
}
