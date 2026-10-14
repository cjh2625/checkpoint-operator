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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	checkpointv1alpha1 "github.com/cjh2625/checkpoint-operator/api/v1alpha1"
)

var _ = Describe("Checkpoint Controller", func() {
	Context("When reconciling a resource with no matching Pods", func() {
		const (
			resourceName      = "test-resource"
			resourceNamespace = "default"
		)

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: resourceNamespace,
		}
		checkpointed := &checkpointv1alpha1.Checkpoint{}

		BeforeEach(func() {
			By("creating the custom resource for the Kind Checkpoint")
			err := k8sClient.Get(ctx, typeNamespacedName, checkpointed)
			if err != nil && errors.IsNotFound(err) {
				resource := &checkpointv1alpha1.Checkpoint{
					ObjectMeta: metav1.ObjectMeta{
						Name:      resourceName,
						Namespace: resourceNamespace,
					},
					Spec: checkpointv1alpha1.CheckpointSpec{
						TargetPodSelector: metav1.LabelSelector{
							MatchLabels: map[string]string{"app": "does-not-exist"},
						},
					},
				}
				Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			}
		})

		AfterEach(func() {
			resource := &checkpointv1alpha1.Checkpoint{}
			err := k8sClient.Get(ctx, typeNamespacedName, resource)
			Expect(err).NotTo(HaveOccurred())

			By("Cleanup the specific resource instance Checkpoint")
			deleteCR(ctx, resource)
		})

		It("should move to Monitoring without calling the Checkpointer", func() {
			By("Reconciling the created resource")
			// 맞는 Pod가 없으면 Reconcile은 Checkpointer를 부르기 전에 반환해야 한다. 일부러 nil로 둬서 Pod 없음 단락 경로를 확인한다.
			controllerReconciler := &CheckpointReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}

			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, typeNamespacedName, checkpointed)).To(Succeed())
			Expect(checkpointed.Status.Phase).To(Equal(checkpointv1alpha1.PhaseMonitoring))
		})
	})

	// 체크포인트를 재시도하는 중 Pod가 사라지면 마지막 성공 체크포인트로 복원해야 한다. 두 경우 모두 Checkpointer가 nil이므로 부르면 그것이 버그다.
	Context("When in CheckpointRequested and the target Pod is gone", func() {
		ctx := context.Background()
		key := types.NamespacedName{Name: "retrying", Namespace: "default"}

		setup := func(refs []checkpointv1alpha1.ContainerCheckpointRef) {
			cp := &checkpointv1alpha1.Checkpoint{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
				Spec: checkpointv1alpha1.CheckpointSpec{
					TargetPodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "gone"}},
				},
			}
			Expect(k8sClient.Create(ctx, cp)).To(Succeed())
			cp.Status.Phase = checkpointv1alpha1.PhaseCheckpointRequested
			cp.Status.ContainerCheckpoints = refs
			Expect(k8sClient.Status().Update(ctx, cp)).To(Succeed())
		}

		reconcileOnce := func() (*checkpointv1alpha1.Checkpoint, error) {
			r := &CheckpointReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			got := &checkpointv1alpha1.Checkpoint{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			return got, err
		}

		AfterEach(func() {
			cp := &checkpointv1alpha1.Checkpoint{}
			Expect(k8sClient.Get(ctx, key, cp)).To(Succeed())
			deleteCR(ctx, cp)
		})

		It("should move to Restoring when a checkpoint exists", func() {
			setup([]checkpointv1alpha1.ContainerCheckpointRef{{ContainerName: "app", Ref: "checkpoint.local/auto/default-gone-app:1"}})
			got, err := reconcileOnce()
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Status.Phase).To(Equal(checkpointv1alpha1.PhaseRestoring))
		})

		It("should go back to Monitoring without error when no checkpoint exists", func() {
			setup(nil)
			got, err := reconcileOnce()
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Status.Phase).To(Equal(checkpointv1alpha1.PhaseMonitoring))
		})
	})

	Context("Pod watch", func() {
		pod := func(phase corev1.PodPhase, ready corev1.ConditionStatus) *corev1.Pod {
			return &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", Labels: map[string]string{"app": "watched"}},
				Status: corev1.PodStatus{
					Phase:      phase,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: ready}},
				},
			}
		}

		It("should pass only deletions and phase changes", func() {
			p := podLifecyclePredicate()
			Expect(p.Delete(event.DeleteEvent{Object: pod(corev1.PodRunning, corev1.ConditionTrue)})).To(BeTrue())
			Expect(p.Update(event.UpdateEvent{
				ObjectOld: pod(corev1.PodRunning, corev1.ConditionTrue),
				ObjectNew: pod(corev1.PodFailed, corev1.ConditionFalse),
			})).To(BeTrue())
			// 체크포인트 pause 중 readiness가 바뀌어도 큐에 넣으면 안 된다.
			Expect(p.Update(event.UpdateEvent{
				ObjectOld: pod(corev1.PodRunning, corev1.ConditionTrue),
				ObjectNew: pod(corev1.PodRunning, corev1.ConditionFalse),
			})).To(BeFalse())
			Expect(p.Create(event.CreateEvent{Object: pod(corev1.PodPending, corev1.ConditionFalse)})).To(BeFalse())
		})

		It("should map a Pod only to Checkpoints whose selector matches it", func() {
			ctx := context.Background()
			mk := func(name, app string) *checkpointv1alpha1.Checkpoint {
				return &checkpointv1alpha1.Checkpoint{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
					Spec: checkpointv1alpha1.CheckpointSpec{
						TargetPodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": app}},
					},
				}
			}
			match, other := mk("watch-match", "watched"), mk("watch-other", "unrelated")
			Expect(k8sClient.Create(ctx, match)).To(Succeed())
			Expect(k8sClient.Create(ctx, other)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, match)).To(Succeed())
				Expect(k8sClient.Delete(ctx, other)).To(Succeed())
			})

			r := &CheckpointReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			reqs := r.checkpointsForPod(ctx, pod(corev1.PodRunning, corev1.ConditionTrue))
			Expect(reqs).To(ConsistOf(reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "watch-match"}}))
		})
	})
})
