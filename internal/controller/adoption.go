package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	computev1 "github.com/polars-inc/polars-k8s-operator/api/v1"
)

// claimPod reports whether pod is cluster's, adopting it if it's an orphan
// that isn't terminating.
func (r *PolarsClusterReconciler) claimPod(ctx context.Context, cluster *computev1.PolarsCluster, pod *corev1.Pod) (bool, error) {
	if owner := v1.GetControllerOf(pod); owner != nil {
		return owner.UID == cluster.UID, nil
	}
	if !pod.DeletionTimestamp.IsZero() {
		return false, nil
	}
	if err := r.adoptPod(ctx, cluster, pod); err != nil {
		return false, err
	}
	return true, nil
}

func (r *PolarsClusterReconciler) uncachedReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// adoptPod rereads cluster uncached first: the cache can still show a
// cluster that was deleted, or replaced under the same name.
func (r *PolarsClusterReconciler) adoptPod(ctx context.Context, cluster *computev1.PolarsCluster, pod *corev1.Pod) error {
	fresh := &computev1.PolarsCluster{}
	if err := r.uncachedReader().Get(ctx, client.ObjectKeyFromObject(cluster), fresh); err != nil {
		return err
	}
	if fresh.UID != cluster.UID || !fresh.DeletionTimestamp.IsZero() {
		return fmt.Errorf("not adopting pod %s: PolarsCluster %s was replaced or is being deleted", pod.Name, cluster.Name)
	}

	patch := client.MergeFromWithOptions(pod.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if err := controllerutil.SetControllerReference(cluster, pod, r.Scheme); err != nil {
		return err
	}
	if err := r.Patch(ctx, pod, patch); err != nil {
		return err
	}
	r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, "PodAdopted", actionAdoptPod, "Adopted orphaned pod %s", pod.Name)
	return nil
}
