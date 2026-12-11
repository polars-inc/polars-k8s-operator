package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	computev1 "github.com/polars-inc/polars-k8s-operator/api/v1"
)

// holdFinalizer keeps an object Terminating after it's deleted, standing in
// for the grace period envtest has no kubelet to observe.
const holdFinalizer = "test.compute.pola.rs/hold"

func hold(ctx context.Context, obj client.Object) {
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
	patch := client.MergeFrom(obj.DeepCopyObject().(client.Object))
	obj.SetFinalizers(append(obj.GetFinalizers(), holdFinalizer))
	Expect(k8sClient.Patch(ctx, obj, patch)).To(Succeed())
}

func release(ctx context.Context, obj client.Object) {
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj); apierrors.IsNotFound(err) {
		return
	}
	patch := client.MergeFrom(obj.DeepCopyObject().(client.Object))
	obj.SetFinalizers(nil)
	Expect(client.IgnoreNotFound(k8sClient.Patch(ctx, obj, patch))).To(Succeed())
}

func isTerminating(ctx context.Context, obj client.Object) bool {
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
	return obj.GetDeletionTimestamp() != nil
}

func newOwnershipTestCluster(name string, workers int32) *computev1.PolarsCluster {
	return &computev1.PolarsCluster{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: validationNamespace},
		Spec: computev1.PolarsClusterSpec{
			License: testLicenseSpec,
			Scheduler: &computev1.SchedulerSpec{
				PodTemplate: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: componentScheduler, Image: testStandInImage}}},
				},
			},
			WorkerPool: computev1.WorkerPoolDeclaration{
				PodTemplate: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: componentWorker, Image: testStandInImage}}},
				},
				Replicas: workers,
			},
		},
	}
}

// workerPods lists the worker pods cluster controls.
func workerPods(ctx context.Context, cluster *computev1.PolarsCluster) []corev1.Pod {
	var pods corev1.PodList
	Expect(k8sClient.List(ctx, &pods, client.InNamespace(cluster.Namespace),
		client.MatchingLabels{clusterLabel: cluster.Name, componentLabel: componentWorker})).To(Succeed())
	var controlled []corev1.Pod
	for _, pod := range pods.Items {
		if metav1.IsControlledBy(&pod, cluster) {
			controlled = append(controlled, pod)
		}
	}
	return controlled
}

func foreignWorker(cluster string) *corev1.Pod {
	return standInPod(cluster+"-worker-previous", validationNamespace,
		map[string]string{clusterLabel: cluster, componentLabel: componentWorker}, foreignControllerRef(cluster))
}

func foreignControllerRef(name string) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: computev1.GroupVersion.String(), Kind: "PolarsCluster", Name: name,
		UID: "previous-cluster-uid", Controller: ptr.To(true),
	}
}

func standInPod(name, namespace string, labels map[string]string, owners ...metav1.OwnerReference) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels, OwnerReferences: owners},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "stand-in", Image: testStandInImage}}},
	}
}

func reconcileOnce(ctx context.Context, name types.NamespacedName) reconcile.Result {
	reconciler := &PolarsClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(20)}
	result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
	Expect(err).NotTo(HaveOccurred())
	return result
}

var _ = Describe("PolarsCluster deletion", func() {
	It("should delete the workers, then the scheduler, then the rest, and leave pods it doesn't control", func() {
		ctx := context.Background()
		name := types.NamespacedName{Name: "deletion-stages", Namespace: validationNamespace}
		cluster := newOwnershipTestCluster(name.Name, 1)
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, cluster) }()
		foreign := foreignWorker(name.Name)
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, foreign) }()

		reconcileOnce(ctx, name)
		workers := workerPods(ctx, cluster)
		Expect(workers).To(HaveLen(1))
		worker := &workers[0]
		scheduler := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name.Name + "-scheduler", Namespace: name.Namespace}}
		service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name.Name + "-scheduler", Namespace: name.Namespace}}
		for _, obj := range []client.Object{worker, scheduler, service} {
			hold(ctx, obj)
			defer release(ctx, obj)
		}

		Expect(k8sClient.Delete(ctx, cluster)).To(Succeed())

		By("deleting the workers first")
		reconcileOnce(ctx, name)
		Expect(isTerminating(ctx, worker)).To(BeTrue())
		Expect(isTerminating(ctx, scheduler)).To(BeFalse())
		Expect(k8sClient.Get(ctx, name, cluster)).To(Succeed())
		cond := meta.FindStatusCondition(cluster.Status.Conditions, conditionReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal("Deleting"))
		Expect(cond.Message).To(Equal("waiting for 1 object to be deleted: Pod " + worker.Name))

		By("deleting the scheduler once the workers are gone")
		release(ctx, worker)
		reconcileOnce(ctx, name)
		Expect(isTerminating(ctx, scheduler)).To(BeTrue())
		Expect(isTerminating(ctx, service)).To(BeFalse())

		By("deleting the Services once the scheduler is gone")
		release(ctx, scheduler)
		reconcileOnce(ctx, name)
		Expect(isTerminating(ctx, service)).To(BeTrue())

		By("letting the cluster go once nothing is left")
		release(ctx, service)
		reconcileOnce(ctx, name)
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, name, cluster))).To(BeTrue())
		Expect(isTerminating(ctx, foreign)).To(BeFalse())
	})
})

var _ = Describe("PolarsCluster pod ownership", func() {
	It("should not build on a scheduler pod an earlier cluster of the same name still controls", func() {
		ctx := context.Background()
		name := types.NamespacedName{Name: "ownership-foreign-scheduler", Namespace: validationNamespace}
		previous := standInPod(name.Name+"-scheduler", name.Namespace, nil, foreignControllerRef(name.Name))
		Expect(k8sClient.Create(ctx, previous)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, previous) }()

		cluster := newOwnershipTestCluster(name.Name, 1)
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, cluster) }()

		Expect(reconcileOnce(ctx, name).RequeueAfter).To(Equal(retryInterval))

		Expect(k8sClient.Get(ctx, name, cluster)).To(Succeed())
		cond := meta.FindStatusCondition(cluster.Status.Conditions, conditionSchedulerReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal("SchedulerPodConflict"))
		Expect(cond.Message).To(Equal("Pod " + previous.Name + " is already controlled by another object: PolarsCluster " + name.Name + " (uid previous-cluster-uid)"))

		By("not routing the Services to it or starting workers that would register with it")
		var service corev1.Service
		err := k8sClient.Get(ctx, types.NamespacedName{Name: name.Name + "-scheduler", Namespace: name.Namespace}, &service)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(workerPods(ctx, cluster)).To(BeEmpty())
	})

	It("should adopt an orphaned worker built from its template, and ignore one an earlier cluster controls", func() {
		ctx := context.Background()
		name := types.NamespacedName{Name: "ownership-workers", Namespace: validationNamespace}
		cluster := newOwnershipTestCluster(name.Name, 1)
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, cluster) }()
		foreign := foreignWorker(name.Name)
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, foreign) }()

		orphan, err := BuildWorkerPodTemplate(cluster)
		Expect(err).NotTo(HaveOccurred())
		hash, err := podTemplateHash(&orphan.Spec)
		Expect(err).NotTo(HaveOccurred())
		orphan.Labels[templateHashLabel] = hash
		Expect(k8sClient.Create(ctx, &orphan)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &orphan) }()

		reconcileOnce(ctx, name)

		Expect(workerPods(ctx, cluster)).To(ConsistOf(HaveField("Name", orphan.Name)),
			"the adopted orphan should fill the only replica")
		Expect(isTerminating(ctx, foreign)).To(BeFalse())
	})

	It("should not adopt an orphaned scheduler pod built from a different spec", func() {
		ctx := context.Background()
		name := types.NamespacedName{Name: "ownership-orphan-scheduler", Namespace: validationNamespace}
		orphan := standInPod(name.Name+"-scheduler", name.Namespace, map[string]string{templateHashLabel: "stale"})
		Expect(k8sClient.Create(ctx, orphan)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, orphan) }()

		cluster := newOwnershipTestCluster(name.Name, 0)
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, cluster) }()

		Expect(reconcileOnce(ctx, name).RequeueAfter).To(Equal(retryInterval))

		Expect(k8sClient.Get(ctx, name, cluster)).To(Succeed())
		cond := meta.FindStatusCondition(cluster.Status.Conditions, conditionSchedulerReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Message).To(Equal("Pod " + orphan.Name + " has no controller and can't be adopted: it was created from a different spec; delete it to start a new scheduler"))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(orphan), orphan)).To(Succeed())
		Expect(orphan.OwnerReferences).To(BeEmpty())
	})

	It("should not report its own terminating scheduler pod as Ready", func() {
		ctx := context.Background()
		name := types.NamespacedName{Name: "ownership-terminating-scheduler", Namespace: validationNamespace}
		cluster := newOwnershipTestCluster(name.Name, 0)
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, cluster) }()

		reconcileOnce(ctx, name)

		By("marking the scheduler pod Ready, then deleting it while the kubelet would still report it Ready")
		scheduler := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name.Name + "-scheduler", Namespace: name.Namespace}}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(scheduler), scheduler)).To(Succeed())
		scheduler.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		Expect(k8sClient.Status().Update(ctx, scheduler)).To(Succeed())
		hold(ctx, scheduler)
		defer release(ctx, scheduler)
		Expect(k8sClient.Delete(ctx, scheduler)).To(Succeed())

		reconcileOnce(ctx, name)
		Expect(k8sClient.Get(ctx, name, cluster)).To(Succeed())
		cond := meta.FindStatusCondition(cluster.Status.Conditions, conditionSchedulerReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Message).To(Equal("pod is terminating"))
	})
})
