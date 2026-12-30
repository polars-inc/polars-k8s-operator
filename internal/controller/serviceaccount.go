package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	nanookv1 "github.com/polars-inc/polars-nanook-k8s-operator/api/v1"
)

// defaultServiceAccountName is the namespace's default ServiceAccount, used
// when reusing (Create: false) and Name is empty.
const defaultServiceAccountName = "default"

// schedulerServiceAccountSpec returns the scheduler's ServiceAccountSpec, or
// nil when scheduler or serviceAccount is unset. An autoscaling scheduler
// gets its own ServiceAccount by default, so the workers, which run as the
// namespace's default one, don't share its access to the PolarsNanookCluster.
func schedulerServiceAccountSpec(cluster *nanookv1.PolarsNanookCluster) *nanookv1.ServiceAccountSpec {
	if s := cluster.Spec.Scheduler; s != nil && s.ServiceAccount != nil {
		return s.ServiceAccount
	}
	if autoscalingEnabled(cluster) {
		return &nanookv1.ServiceAccountSpec{Create: true}
	}
	return nil
}

// workerServiceAccountSpec returns the worker pool's ServiceAccountSpec, or
// nil when unset.
func workerServiceAccountSpec(cluster *nanookv1.PolarsNanookCluster) *nanookv1.ServiceAccountSpec {
	return cluster.Spec.WorkerPool.ServiceAccount
}

// schedulerServiceAccountName is the default name the operator creates the
// scheduler's ServiceAccount under when Create is true and Name is empty.
func schedulerServiceAccountName(cluster *nanookv1.PolarsNanookCluster) string {
	return fmt.Sprintf("%s-scheduler", cluster.Name)
}

// workerServiceAccountName is the default name the operator creates the
// worker pool's ServiceAccount under when Create is true and Name is empty.
func workerServiceAccountName(cluster *nanookv1.PolarsNanookCluster) string {
	return fmt.Sprintf("%s-worker", cluster.Name)
}

// schedulerServiceAccount is the ServiceAccount the scheduler pod runs as,
// and so the one its scaling RoleBinding names.
func schedulerServiceAccount(cluster *nanookv1.PolarsNanookCluster) string {
	return resolveServiceAccountName(schedulerServiceAccountSpec(cluster), schedulerServiceAccountName(cluster))
}

// resolveServiceAccountName is the name a pod runs as: defaultName when spec
// requests creation and Name is empty, "default" when reusing and Name is
// empty, otherwise Name verbatim.
func resolveServiceAccountName(spec *nanookv1.ServiceAccountSpec, defaultName string) string {
	if spec == nil {
		return defaultServiceAccountName
	}
	if spec.Name != "" {
		return spec.Name
	}
	if spec.Create {
		return defaultName
	}
	return defaultServiceAccountName
}

// reconcileServiceAccount creates and owns the ServiceAccount when spec
// requests it; a no-op (an existing ServiceAccount is left untouched)
// otherwise.
func (r *PolarsNanookClusterReconciler) reconcileServiceAccount(ctx context.Context, cluster *nanookv1.PolarsNanookCluster, component, name string, spec *nanookv1.ServiceAccountSpec) error {
	if spec == nil || !spec.Create {
		return nil
	}

	sa := &corev1.ServiceAccount{
		ObjectMeta: v1.ObjectMeta{Name: name, Namespace: cluster.Namespace, Labels: standardLabels(cluster, component)},
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(sa), &corev1.ServiceAccount{}); !apierrors.IsNotFound(err) {
		return err
	}
	if err := ctrl.SetControllerReference(cluster, sa, r.Scheme); err != nil {
		return err
	}
	if err := r.Create(ctx, sa); err != nil && !apierrors.IsAlreadyExists(err) {
		return classifyAPIError("ServiceAccountRejected", err)
	}
	return nil
}

// reconcilePolarsNanookClusterServiceAccounts ensures the scheduler's and worker
// pool's ServiceAccounts exist when the cluster spec requests the operator
// create them.
func (r *PolarsNanookClusterReconciler) reconcilePolarsNanookClusterServiceAccounts(ctx context.Context, cluster *nanookv1.PolarsNanookCluster) error {
	schedulerSpec := schedulerServiceAccountSpec(cluster)
	schedulerName := schedulerServiceAccount(cluster)
	if err := r.reconcileServiceAccount(ctx, cluster, componentScheduler, schedulerName, schedulerSpec); err != nil {
		return err
	}

	workerSpec := workerServiceAccountSpec(cluster)
	workerName := resolveServiceAccountName(workerSpec, workerServiceAccountName(cluster))
	if workerName == schedulerName && schedulerSpec != nil && schedulerSpec.Create {
		return nil
	}
	return r.reconcileServiceAccount(ctx, cluster, componentWorker, workerName, workerSpec)
}
