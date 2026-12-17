/*
Copyright 2026 cjh2625.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	checkpointv1alpha1 "github.com/cjh2625/checkpoint-operator/api/v1alpha1"
)

var _ = Describe("Restoring over a Pod that is still there", func() {
	ctx := context.Background()
	key := types.NamespacedName{Name: "slot", Namespace: "default"}
	podKey := types.NamespacedName{Name: "slot-pod", Namespace: "default"}
	var r *CheckpointReconciler
	var rec *events.FakeRecorder

	BeforeEach(func() {
		rec = events.NewFakeRecorder(10)
		r = &CheckpointReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: rec, Checkpointer: &fakeCheckpointer{release: make(chan struct{})}}
		cp := &checkpointv1alpha1.Checkpoint{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec:       checkpointv1alpha1.CheckpointSpec{TargetPodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "slot"}}},
		}
		Expect(k8sClient.Create(ctx, cp)).To(Succeed())
		cp.Status.Phase = checkpointv1alpha1.PhaseRestoring
		cp.Status.PodName, cp.Status.PodNamespace = podKey.Name, podKey.Namespace
		cp.Status.PodLabels = map[string]string{"app": "slot"}
		cp.Status.PodSpec = corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}
		cp.Status.ContainerCheckpoints = []checkpointv1alpha1.ContainerCheckpointRef{{ContainerName: "c", Ref: "ref:2"}}
		cp.Status.CheckpointCount = 2
		Expect(k8sClient.Status().Update(ctx, cp)).To(Succeed())
	})

	AfterEach(func() {
		pod := &corev1.Pod{}
		if k8sClient.Get(ctx, podKey, pod) == nil {
			pod.Finalizers = nil
			_ = k8sClient.Update(ctx, pod)
			_ = k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0))
		}
		Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, podKey, &corev1.Pod{})) }).Should(BeTrue())
		deleteCR(ctx, &checkpointv1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}})
	})

	run := func() (reconcile.Result, error) { return r.Reconcile(ctx, reconcile.Request{NamespacedName: key}) }
	getCR := func() *checkpointv1alpha1.Checkpoint {
		got := &checkpointv1alpha1.Checkpoint{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		return got
	}
	makePod := func(annotations map[string]string, finalizers []string, phase corev1.PodPhase, statuses []corev1.ContainerStatus) *corev1.Pod {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: podKey.Name, Namespace: podKey.Namespace, Labels: map[string]string{"app": "slot"},
				Annotations: annotations, Finalizers: finalizers},
			Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "c", Image: "busybox"}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		if phase != "" {
			pod.Status.Phase, pod.Status.ContainerStatuses = phase, statuses
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		}
		return pod
	}
	currentRefs := `{"c":"ref:2"}`

	It("should record how a terminated Pod ended, delete it, then create the restore Pod", func() {
		old := makePod(nil, nil, corev1.PodFailed, []corev1.ContainerStatus{{Name: "c",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "Error"}}}})
		res, err := run()
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		Expect(getCR().Status.Phase).To(Equal(checkpointv1alpha1.PhaseRestoring))
		Expect(rec.Events).To(Receive(And(HavePrefix("Warning RestoringTerminatedPod"), ContainSubstring("c: exit 137 (Error)"))))
		Eventually(func() bool {
			p := &corev1.Pod{}
			return apierrors.IsNotFound(k8sClient.Get(ctx, podKey, p)) || p.UID != old.UID
		}).Should(BeTrue())

		_, err = run()
		Expect(err).NotTo(HaveOccurred())
		got := getCR()
		Expect(got.Status.Phase).To(Equal(checkpointv1alpha1.PhaseRestored))
		Expect(got.Status.RestoreCount).To(Equal(int32(1)))
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
		Expect(pod.UID).NotTo(Equal(old.UID))
		Expect(pod.Annotations[restoreRefsAnnotation]).To(Equal(currentRefs))
	})

	It("should wait while the Pod there is being deleted", func() {
		pod := makePod(nil, []string{"test/hold"}, "", nil)
		Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
		res, err := run()
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		Expect(getCR().Status.Phase).To(Equal(checkpointv1alpha1.PhaseRestoring))
		Expect(rec.Events).To(BeEmpty())
	})

	It("should adopt a restore Pod an earlier attempt already created", func() {
		pod := makePod(map[string]string{restoreRefsAnnotation: currentRefs}, nil, corev1.PodPending, nil)
		_, err := run()
		Expect(err).NotTo(HaveOccurred())
		got := getCR()
		Expect(got.Status.Phase).To(Equal(checkpointv1alpha1.PhaseRestored))
		Expect(got.Status.RestoreCount).To(Equal(int32(1)))
		now := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey, now)).To(Succeed())
		Expect(now.UID).To(Equal(pod.UID), "adopted, not replaced")
	})

	for name, ann := range map[string]map[string]string{
		"someone else's live Pod":               nil,
		"a live restore of an older checkpoint": {restoreRefsAnnotation: `{"c":"ref:1"}`},
	} {
		It("should leave "+name+" alone and report it", func() {
			pod := makePod(ann, nil, corev1.PodRunning, nil)
			_, err := run()
			Expect(err).To(HaveOccurred())
			Expect(rec.Events).To(Receive(HavePrefix("Warning RestoreBlocked")))
			now := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, podKey, now)).To(Succeed())
			Expect(now.UID).To(Equal(pod.UID))
			Expect(now.DeletionTimestamp).To(BeNil())
			Expect(getCR().Status.Phase).To(Equal(checkpointv1alpha1.PhaseRestoring))
		})
	}

	It("should summarize container endings", func() {
		pod := &corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
			{Name: "c", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}}},
			{Name: "d", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(time.Now())}}},
			{Name: "e"},
		}}}
		Expect(containerEndings(pod)).To(Equal("c: exit 1 (Error); d: running; e: waiting"))
		Expect(containerEndings(&corev1.Pod{})).To(Equal("no container status"))
	})
})
