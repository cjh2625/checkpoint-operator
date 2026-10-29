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
	"errors"
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	checkpointv1alpha1 "github.com/cjh2625/checkpoint-operator/api/v1alpha1"
	"github.com/cjh2625/checkpoint-operator/internal/checkpoint"
)

// deleteCR은 테스트 정리에서 cp를 지운다. 다음 테스트가 같은 이름을 쓰도록 finalizer를 먼저 뗀다.
func deleteCR(ctx context.Context, cp *checkpointv1alpha1.Checkpoint) {
	key := client.ObjectKeyFromObject(cp)
	got := &checkpointv1alpha1.Checkpoint{}
	if err := k8sClient.Get(ctx, key, got); apierrors.IsNotFound(err) {
		return
	}
	got.Finalizers = nil
	Expect(client.IgnoreNotFound(k8sClient.Update(ctx, got))).To(Succeed())
	Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, got))).To(Succeed())
	Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, key, got)) }).Should(BeTrue())
}

// nodeReader는 Node 읽기를 기록해 캐시를 거치지 않았는지 확인한다(캐시로 읽으면 오퍼레이터에 없는 list/watch RBAC이 필요하다).
type nodeReader struct {
	client.Reader
	nodeGets int
}

func (n *nodeReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Node); ok {
		n.nodeGets++
	}
	return n.Reader.Get(ctx, key, obj, opts...)
}

var _ = Describe("Deleting a Checkpoint (cleanup finalizer)", func() {
	ctx := context.Background()
	key := types.NamespacedName{Name: "cleanup", Namespace: "default"}
	podKey := types.NamespacedName{Name: "cleanup-pod", Namespace: "default"}
	var fake *fakeCheckpointer
	var r *CheckpointReconciler

	BeforeEach(func() {
		now := time.Now()
		fake = &fakeCheckpointer{
			release: make(chan struct{}),
			result: checkpoint.Result{
				CompletedAt: now, PauseStartedAt: now.Add(-time.Second), PauseDuration: time.Second,
				Pod:        checkpoint.PodIdentity{Name: podKey.Name, Namespace: podKey.Namespace},
				Containers: []checkpoint.ContainerRef{{ContainerName: "app", Ref: "new-ref", SnapshotMode: checkpoint.SnapshotReflink}},
				Pending:    &checkpoint.PendingBackup{},
			},
		}
		r = &CheckpointReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Checkpointer: fake}

		Expect(k8sClient.Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: podKey.Name, Namespace: podKey.Namespace, Labels: map[string]string{"app": "cleanup"}},
			Spec:       corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "app", Image: "busybox"}}},
		})).To(Succeed())
		cp := &checkpointv1alpha1.Checkpoint{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec: checkpointv1alpha1.CheckpointSpec{
				TargetPodSelector:      metav1.LabelSelector{MatchLabels: map[string]string{"app": "cleanup"}},
				BaseCheckpointInterval: &metav1.Duration{Duration: time.Hour},
			},
		}
		Expect(k8sClient.Create(ctx, cp)).To(Succeed())
		cp.Status.Phase = checkpointv1alpha1.PhaseMonitoring
		now2 := metav1.Now()
		cp.Status.LastCheckpointTime = &now2
		cp.Status.PodName, cp.Status.PodNamespace = podKey.Name, podKey.Namespace
		cp.Status.ContainerCheckpoints = []checkpointv1alpha1.ContainerCheckpointRef{{ContainerName: "app", Ref: "old-ref"}}
		cp.Status.RestoredFrom = []checkpointv1alpha1.ContainerCheckpointRef{{ContainerName: "app", Ref: "pinned-ref"}}
		cp.Status.CheckpointCount = 1
		Expect(k8sClient.Status().Update(ctx, cp)).To(Succeed())
	})

	AfterEach(func() {
		_ = k8sClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podKey.Name, Namespace: podKey.Namespace}}, client.GracePeriodSeconds(0))
		Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, podKey, &corev1.Pod{})) }).Should(BeTrue())
		deleteCR(ctx, &checkpointv1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}})
		Expect(os.Unsetenv("NODE_NAME")).To(Succeed())
	})

	run := func() (ctrl.Result, error) { return r.Reconcile(ctx, reconcile.Request{NamespacedName: key}) }
	get := func() (*checkpointv1alpha1.Checkpoint, error) {
		got := &checkpointv1alpha1.Checkpoint{}
		return got, k8sClient.Get(ctx, key, got)
	}
	gone := func() bool { _, err := get(); return apierrors.IsNotFound(err) }
	deleteIt := func() {
		got, err := get()
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Delete(ctx, got)).To(Succeed())
	}
	setStatus := func(f func(*checkpointv1alpha1.Checkpoint)) {
		got, err := get()
		Expect(err).NotTo(HaveOccurred())
		f(got)
		Expect(k8sClient.Status().Update(ctx, got)).To(Succeed())
	}
	finished := func() bool { pc, done := r.commits.get(key); return pc != nil && done }

	It("should add the finalizer on reconcile", func() {
		_, err := run()
		Expect(err).NotTo(HaveOccurred())
		got, _ := get()
		Expect(controllerutil.ContainsFinalizer(got, cleanupFinalizer)).To(BeTrue())
	})

	It("should delete the current and the pinned checkpoint, then release the CR", func() {
		_, _ = run()
		deleteIt()
		_, err := run()
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.deletedRefs()).To(ConsistOf("old-ref", "pinned-ref"))
		Expect(gone()).To(BeTrue())
	})

	It("should release a CR that never checkpointed right away", func() {
		setStatus(func(cp *checkpointv1alpha1.Checkpoint) {
			cp.Status.ContainerCheckpoints, cp.Status.RestoredFrom = nil, nil
		})
		_, _ = run()
		deleteIt()
		_, err := run()
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.deletedRefs()).To(BeEmpty())
		Expect(gone()).To(BeTrue())
	})

	It("should cancel an archive still being written and delete its checkpoint", func() {
		setStatus(func(cp *checkpointv1alpha1.Checkpoint) {
			cp.Status.Phase = checkpointv1alpha1.PhaseCheckpointRequested
		})
		_, _ = run() // 백그라운드 commit을 시작한다
		Expect(r.commits.get(key)).NotTo(BeNil())
		deleteIt()
		_, err := run()
		Expect(err).NotTo(HaveOccurred())
		Eventually(fake.deletedRefs).Should(ConsistOf("old-ref", "pinned-ref", "new-ref"))
		Expect(gone()).To(BeTrue())
	})

	It("should delete a finished but uncommitted checkpoint", func() {
		setStatus(func(cp *checkpointv1alpha1.Checkpoint) {
			cp.Status.Phase = checkpointv1alpha1.PhaseCheckpointRequested
		})
		_, _ = run()
		close(fake.release)
		Eventually(finished).Should(BeTrue())
		deleteIt()
		_, err := run()
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.deletedRefs()).To(ConsistOf("old-ref", "pinned-ref", "new-ref"))
		Expect(r.commits.get(key)).To(BeNil())
		Expect(gone()).To(BeTrue())
	})

	It("should clean up a commit cancelled after its archive finished", func() {
		fake.ignoreCancel = true
		setStatus(func(cp *checkpointv1alpha1.Checkpoint) {
			cp.Status.Phase = checkpointv1alpha1.PhaseCheckpointRequested
		})
		_, _ = run()
		Expect(r.commits.cancel(key)).To(BeTrue()) // restoreIfFailed가 하는 것처럼
		close(fake.release)                        // 그래도 CommitBackup이 성공을 돌려준다
		Eventually(fake.deletedRefs).Should(ConsistOf("new-ref"))
	})

	// 바로 저장되는 체크포인트(백그라운드 압축 없음: tar, snapshot-keep)에서 pause 도중 CR이 바뀌어 status 갱신이 충돌로 지면,
	// 아무도 참조하지 않는 채 버려지면 안 된다.
	Context("when the status update of a checkpoint loses a conflict", func() {
		BeforeEach(func() {
			fake.result.Pending = nil
			_, _ = run() // finalizer
			setStatus(func(cp *checkpointv1alpha1.Checkpoint) {
				cp.Status.Phase = checkpointv1alpha1.PhaseCheckpointRequested
			})
		})
		relabel := func() {
			got, err := get()
			Expect(err).NotTo(HaveOccurred())
			got.Labels = map[string]string{"changed": "during-the-pause"}
			Expect(k8sClient.Update(ctx, got)).To(Succeed())
		}
		current := func() []checkpointv1alpha1.ContainerCheckpointRef {
			got, err := get()
			Expect(err).NotTo(HaveOccurred())
			return got.Status.ContainerCheckpoints
		}

		It("should save that checkpoint on the next reconciles, not take another one", func() {
			fake.onCheckpoint = relabel
			_, err := run()
			Expect(err).NotTo(HaveOccurred())
			Expect(finished()).To(BeTrue(), "kept until saved")
			Expect(current()[0].Ref).To(Equal("old-ref"))
			fake.onCheckpoint = nil
			for i := 0; i < 5 && current()[0].Ref != "new-ref"; i++ {
				_, err = run()
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(current()[0].Ref).To(Equal("new-ref"))
			Expect(fake.checkpointCalls()).To(Equal(1), "no second pause")
			Expect(r.commits.get(key)).To(BeNil())
			Expect(fake.deletedRefs()).To(ConsistOf("old-ref")) // 대체된 것, 평소처럼
		})

		It("should delete that checkpoint when the CR is being deleted", func() {
			fake.onCheckpoint = deleteIt
			_, err := run()
			Expect(err).NotTo(HaveOccurred())
			fake.onCheckpoint = nil
			_, err = run()
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.deletedRefs()).To(ConsistOf("old-ref", "pinned-ref", "new-ref"))
			Expect(r.commits.get(key)).To(BeNil())
			Expect(gone()).To(BeTrue())
		})

		It("should delete that checkpoint when the Pod fails before it is saved", func() {
			fake.onCheckpoint = relabel
			_, err := run()
			Expect(err).NotTo(HaveOccurred())
			fake.onCheckpoint = nil
			pod := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
			pod.Status.Phase = corev1.PodFailed
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			_, err = run()
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.deletedRefs()).To(ConsistOf("new-ref"))
			Expect(r.commits.get(key)).To(BeNil())
			got, err := get()
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Status.Phase).To(Equal(checkpointv1alpha1.PhaseRestoring))
			Expect(got.Status.ContainerCheckpoints[0].Ref).To(Equal("old-ref"), "restores from the committed one")
		})
	})

	It("should keep the finalizer and retry while deleting fails", func() {
		_, _ = run()
		fake.setDeleteErr(errors.New("containerd unavailable"))
		deleteIt()
		_, err := run()
		Expect(err).To(HaveOccurred())
		got, err := get()
		Expect(err).NotTo(HaveOccurred())
		Expect(controllerutil.ContainsFinalizer(got, cleanupFinalizer)).To(BeTrue())
		fake.setDeleteErr(nil)
		_, err = run()
		Expect(err).NotTo(HaveOccurred())
		Expect(gone()).To(BeTrue())
	})

	It("should not restore a CR being deleted whose Pod is gone", func() {
		_, _ = run()
		Expect(k8sClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podKey.Name, Namespace: podKey.Namespace}}, client.GracePeriodSeconds(0))).To(Succeed())
		Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, podKey, &corev1.Pod{})) }).Should(BeTrue())
		deleteIt()
		_, err := run()
		Expect(err).NotTo(HaveOccurred())
		Expect(gone()).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, podKey, &corev1.Pod{}))).To(BeTrue(), "no restore Pod")
	})

	markRestorePod := func() {
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
		pod.Annotations = map[string]string{restoreRefsAnnotation: `{"app":"old-ref"}`}
		Expect(k8sClient.Update(ctx, pod)).To(Succeed())
	}

	for _, phase := range []checkpointv1alpha1.CheckpointPhase{checkpointv1alpha1.PhaseRestored, checkpointv1alpha1.PhaseRestoring} {
		It("should wait for a starting restore Pod before deleting ("+string(phase)+")", func() {
			_, _ = run()
			markRestorePod()
			setStatus(func(cp *checkpointv1alpha1.Checkpoint) { cp.Status.Phase = phase })
			deleteIt()
			res, err := run()
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(BeNumerically(">", 0))
			Expect(fake.deletedRefs()).To(BeEmpty())
			Expect(gone()).To(BeFalse())

			pod := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			_, err = run()
			Expect(err).NotTo(HaveOccurred())
			Expect(gone()).To(BeTrue())
		})
	}

	It("should not wait for a Pod this controller did not create", func() {
		_, _ = run()
		setStatus(func(cp *checkpointv1alpha1.Checkpoint) { cp.Status.Phase = checkpointv1alpha1.PhaseRestored })
		deleteIt()
		_, err := run()
		Expect(err).NotTo(HaveOccurred())
		Expect(gone()).To(BeTrue())
	})

	It("should let any instance release the CR once its node is gone, without cleanup", func() {
		_, _ = run() // 소유 인스턴스가 했을 finalizer 처리
		setStatus(func(cp *checkpointv1alpha1.Checkpoint) { cp.Status.NodeName = "deleted-node" })
		Expect(os.Setenv("NODE_NAME", "other-node")).To(Succeed())
		reader := &nodeReader{Reader: k8sClient}
		r.APIReader = reader
		deleteIt()
		_, err := run()
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.deletedRefs()).To(BeEmpty())
		Expect(gone()).To(BeTrue())
		Expect(reader.nodeGets).To(Equal(1), "Node read through the uncached APIReader")
	})

	It("should leave a CR on another existing node alone", func() {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "live-node"}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, node)).To(Succeed()) })
		_, _ = run()
		setStatus(func(cp *checkpointv1alpha1.Checkpoint) { cp.Status.NodeName = "live-node" })
		Expect(os.Setenv("NODE_NAME", "other-node")).To(Succeed())
		deleteIt()
		_, err := run()
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.deletedRefs()).To(BeEmpty())
		got, err := get()
		Expect(err).NotTo(HaveOccurred())
		Expect(controllerutil.ContainsFinalizer(got, cleanupFinalizer)).To(BeTrue())
	})
})
