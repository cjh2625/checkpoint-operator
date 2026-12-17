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
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	checkpointv1alpha1 "github.com/cjh2625/checkpoint-operator/api/v1alpha1"
)

var _ = Describe("Target Pods that finished successfully", func() {
	It("should count as finished only when there are Pods and all Succeeded", func() {
		pod := func(phase corev1.PodPhase) corev1.Pod { return corev1.Pod{Status: corev1.PodStatus{Phase: phase}} }
		Expect(allSucceeded(nil)).To(BeFalse())
		Expect(allSucceeded([]corev1.Pod{pod(corev1.PodSucceeded)})).To(BeTrue())
		Expect(allSucceeded([]corev1.Pod{pod(corev1.PodSucceeded), pod(corev1.PodSucceeded)})).To(BeTrue())
		Expect(allSucceeded([]corev1.Pod{pod(corev1.PodSucceeded), pod(corev1.PodRunning)})).To(BeFalse())
		Expect(allSucceeded([]corev1.Pod{pod(corev1.PodFailed)})).To(BeFalse())
	})

	Context("in the controller", func() {
		ctx := context.Background()
		key := types.NamespacedName{Name: "done", Namespace: "default"}
		podKey := types.NamespacedName{Name: "done-pod", Namespace: "default"}
		var r *CheckpointReconciler
		var fake *fakeCheckpointer
		var rec *events.FakeRecorder

		BeforeEach(func() {
			rec = events.NewFakeRecorder(10)
			fake = &fakeCheckpointer{release: make(chan struct{})}
			r = &CheckpointReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: rec, Checkpointer: fake}
			cp := &checkpointv1alpha1.Checkpoint{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
				Spec: checkpointv1alpha1.CheckpointSpec{TargetPodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "done"}},
					BaseCheckpointInterval: &metav1.Duration{Duration: time.Minute}},
			}
			Expect(k8sClient.Create(ctx, cp)).To(Succeed())
			old := metav1.NewTime(time.Now().Add(-time.Hour)) // 체크포인트가 한참 전에 도래했다
			cp.Status.Phase = checkpointv1alpha1.PhaseMonitoring
			cp.Status.LastCheckpointTime = &old
			cp.Status.PodName, cp.Status.PodNamespace = podKey.Name, podKey.Namespace
			cp.Status.PodLabels = map[string]string{"app": "done"}
			cp.Status.PodSpec = corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}
			cp.Status.ContainerCheckpoints = []checkpointv1alpha1.ContainerCheckpointRef{{ContainerName: "c", Ref: "ref:1"}}
			Expect(k8sClient.Status().Update(ctx, cp)).To(Succeed())
		})

		AfterEach(func() {
			_ = k8sClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podKey.Name, Namespace: podKey.Namespace}}, client.GracePeriodSeconds(0))
			Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, podKey, &corev1.Pod{})) }).Should(BeTrue())
			deleteCR(ctx, &checkpointv1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}})
		})

		run := func() { _, _ = r.Reconcile(ctx, reconcile.Request{NamespacedName: key}) }
		get := func() *checkpointv1alpha1.Checkpoint {
			got := &checkpointv1alpha1.Checkpoint{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			return got
		}
		makePod := func(phase corev1.PodPhase) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: podKey.Name, Namespace: podKey.Namespace, Labels: map[string]string{"app": "done"}},
				Spec:       corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "c", Image: "busybox"}}},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			pod.Status.Phase = phase
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		}
		deletePod := func() {
			Expect(k8sClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podKey.Name, Namespace: podKey.Namespace}}, client.GracePeriodSeconds(0))).To(Succeed())
			Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, podKey, &corev1.Pod{})) }).Should(BeTrue())
		}

		It("should stop checkpointing, mark the target finished and say so once", func() {
			makePod(corev1.PodSucceeded)
			run()
			run()
			got := get()
			Expect(meta.IsStatusConditionTrue(got.Status.Conditions, targetCompletedConditionType)).To(BeTrue())
			Expect(got.Status.Phase).To(Equal(checkpointv1alpha1.PhaseMonitoring))
			Expect(fake.checkpointCalls()).To(BeZero(), "a checkpoint was due, but the target finished")
			Expect(rec.Events).To(HaveLen(1))
			Expect(<-rec.Events).To(HavePrefix("Normal TargetCompleted"))
		})

		It("should not restore a finished target whose Pod is deleted afterwards", func() {
			makePod(corev1.PodSucceeded)
			run()
			deletePod()
			run()
			got := get()
			Expect(got.Status.Phase).To(Equal(checkpointv1alpha1.PhaseMonitoring))
			Expect(got.Status.RestoreCount).To(BeZero())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, podKey, &corev1.Pod{}))).To(BeTrue(), "no restore Pod")
		})

		It("should resume once a Pod that has not finished matches again", func() {
			makePod(corev1.PodSucceeded)
			run()
			deletePod()
			makePod(corev1.PodRunning)
			run()
			got := get()
			Expect(meta.IsStatusConditionFalse(got.Status.Conditions, targetCompletedConditionType)).To(BeTrue())
			Expect(got.Status.Phase).To(Equal(checkpointv1alpha1.PhaseCheckpointRequested), "the overdue checkpoint is taken")
		})

		It("should not checkpoint a target that finished while a checkpoint was requested", func() {
			makePod(corev1.PodSucceeded)
			cp := get()
			cp.Status.Phase = checkpointv1alpha1.PhaseCheckpointRequested
			Expect(k8sClient.Status().Update(ctx, cp)).To(Succeed())
			run()
			Expect(fake.checkpointCalls()).To(BeZero())
			Expect(get().Status.Phase).To(Equal(checkpointv1alpha1.PhaseMonitoring))
		})

		It("should still restore a target that failed", func() {
			makePod(corev1.PodFailed)
			run()
			Expect(get().Status.Phase).To(Equal(checkpointv1alpha1.PhaseRestoring))
		})
	})
})
