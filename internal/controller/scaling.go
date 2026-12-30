package controller

import (
	"context"
	"fmt"

	rbacv1 "k8s.io/api/rbac/v1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	rbacv1ac "k8s.io/client-go/applyconfigurations/rbac/v1"

	nanookv1 "github.com/polars-inc/polars-nanook-k8s-operator/api/v1"
)

// autoscalingEnabled reports whether the scheduler resizes the worker pool
// itself, which setting workerPool.minReplicas opts into.
func autoscalingEnabled(cluster *nanookv1.PolarsNanookCluster) bool {
	return cluster.Spec.WorkerPool.MinReplicas != nil
}

// scaleOnlyVerb marks the accounts that the chart's admission policy limits to
// scaling. It grants nothing by itself.
const scaleOnlyVerb = "scale-only"

// scalingRBACName names the Role and RoleBinding that let the scheduler
// resize its own worker pool.
func scalingRBACName(cluster *nanookv1.PolarsNanookCluster) string {
	return fmt.Sprintf("%s-scheduler-scaling", cluster.Name)
}

// reconcileScalingRBAC lets the scheduler's ServiceAccount get, list, watch
// and patch this PolarsNanookCluster, as its autoscaler does. Every verb is limited
// to the cluster's name, which works for list and watch because the autoscaler
// watches with a metadata.name field selector.
func (r *PolarsNanookClusterReconciler) reconcileScalingRBAC(ctx context.Context, cluster *nanookv1.PolarsNanookCluster) error {
	if !autoscalingEnabled(cluster) {
		return nil
	}

	meta := v1.ObjectMeta{Name: scalingRBACName(cluster), Namespace: cluster.Namespace}
	role := &rbacv1.Role{ObjectMeta: meta}
	binding := &rbacv1.RoleBinding{ObjectMeta: meta}

	labels := standardLabels(cluster, componentScheduler)
	if err := r.applyOwned(ctx, cluster, role, rbacv1ac.Role(meta.Name, meta.Namespace).
		WithLabels(labels).
		WithOwnerReferences(controllerRef(cluster)).
		WithRules(rbacv1ac.PolicyRule().
			WithAPIGroups(nanookv1.GroupVersion.Group).
			WithResources("polarsnanookclusters").
			WithResourceNames(cluster.Name).
			WithVerbs("get", "list", "watch", "patch", scaleOnlyVerb)),
		"ScalingRBAC"); err != nil {
		return err
	}

	return r.applyOwned(ctx, cluster, binding, rbacv1ac.RoleBinding(meta.Name, meta.Namespace).
		WithLabels(labels).
		WithOwnerReferences(controllerRef(cluster)).
		WithRoleRef(rbacv1ac.RoleRef().WithAPIGroup(rbacv1.GroupName).WithKind("Role").WithName(meta.Name)).
		WithSubjects(rbacv1ac.Subject().
			WithKind(rbacv1.ServiceAccountKind).
			WithName(schedulerServiceAccount(cluster)).
			WithNamespace(cluster.Namespace)),
		"ScalingRBAC")
}
