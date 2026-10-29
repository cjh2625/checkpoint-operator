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
	"sync"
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
	"github.com/cjh2625/checkpoint-operator/internal/checkpoint"
)

// fakeCheckpointer는 압축 "commit"이 release가 닫힐 때까지 막히고, 컨텍스트가 취소되면 실패하는 체크포인트를 돌려준다.
type fakeCheckpointer struct {
	result  checkpoint.Result
	release chan struct{}

	// ignoreCancel: 그 사이 취소돼도 release 때 CommitBackup이 성공한다(압축이 끝난 뒤에 취소가 도착한 경우).
	ignoreCancel bool
	// checkpointErr는 Checkpoint를, commitErr는 release 때 CommitBackup을 실패시킨다.
	checkpointErr, commitErr error
	// onCheckpoint는 Checkpoint 안에서(Pod가 멈춘 동안) 실행된다. 예: 그 사이 CR을 바꾼다.
	onCheckpoint func()

	mu        sync.Mutex
	deleted   []string
	calls     int
	modes     []string
	deleteErr error
}

func (f *fakeCheckpointer) setDeleteErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteErr = err
}

func (f *fakeCheckpointer) Checkpoint(_ context.Context, _ []corev1.Pod, mode string) (checkpoint.Result, error) {
	f.mu.Lock()
	f.calls++
	f.modes = append(f.modes, mode)
	f.mu.Unlock()
	if f.onCheckpoint != nil {
		f.onCheckpoint()
	}
	if f.checkpointErr != nil {
		return checkpoint.Result{}, f.checkpointErr
	}
	res := f.result
	res.BackupMode = mode
	if mode == "" {
		res.BackupMode = checkpoint.BackupSnapshotKeep
	}
	return res, nil
}

func (f *fakeCheckpointer) requestedModes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.modes...)
}

func (f *fakeCheckpointer) checkpointCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeCheckpointer) DeleteCheckpoint(_ context.Context, ref string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteErr != nil {
		return f.deleteErr
	}
	f.deleted = append(f.deleted, ref)
	return nil
}

func (f *fakeCheckpointer) CommitBackup(ctx context.Context, _ *checkpoint.PendingBackup) (map[string]checkpoint.BackupStats, error) {
	if f.ignoreCancel {
		<-f.release
		return map[string]checkpoint.BackupStats{"new-ref": {Duration: time.Second, BytesRaw: 10}}, nil
	}
	select {
	case <-f.release:
		if f.commitErr != nil {
			return nil, f.commitErr
		}
		return map[string]checkpoint.BackupStats{"new-ref": {Duration: time.Second, BytesRaw: 10}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (f *fakeCheckpointer) DiscardBackup(*checkpoint.PendingBackup) {}

func (f *fakeCheckpointer) deletedRefs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deleted...)
}

var _ = Describe("Background archive commit", func() {
	ctx := context.Background()
	key := types.NamespacedName{Name: "commit", Namespace: "default"}
	var fake *fakeCheckpointer
	var r *CheckpointReconciler

	BeforeEach(func() {
		now := time.Now()
		fake = &fakeCheckpointer{
			release: make(chan struct{}),
			result: checkpoint.Result{
				CompletedAt:    now,
				PauseStartedAt: now.Add(-time.Second),
				PauseDuration:  time.Second,
				Pod:            checkpoint.PodIdentity{Name: "commit-pod", Namespace: "default"},
				Containers:     []checkpoint.ContainerRef{{ContainerName: "app", Ref: "new-ref", SnapshotMode: checkpoint.SnapshotReflink}},
				Pending:        &checkpoint.PendingBackup{},
			},
		}
		r = &CheckpointReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Checkpointer: fake}

		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "commit-pod", Namespace: "default", Labels: map[string]string{"app": "commit"}},
			Spec:       corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "app", Image: "busybox"}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		cp := &checkpointv1alpha1.Checkpoint{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec: checkpointv1alpha1.CheckpointSpec{
				TargetPodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "commit"}},
			},
		}
		Expect(k8sClient.Create(ctx, cp)).To(Succeed())
		cp.Status.Phase = checkpointv1alpha1.PhaseCheckpointRequested
		cp.Status.ContainerCheckpoints = []checkpointv1alpha1.ContainerCheckpointRef{{ContainerName: "app", Ref: "old-ref"}}
		cp.Status.CheckpointCount = 1
		Expect(k8sClient.Status().Update(ctx, cp)).To(Succeed())
	})

	AfterEach(func() {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "commit-pod", Namespace: "default"}}
		_ = k8sClient.Delete(ctx, pod)
		cp := &checkpointv1alpha1.Checkpoint{}
		Expect(k8sClient.Get(ctx, key, cp)).To(Succeed())
		deleteCR(ctx, cp)
	})

	reconcileOnce := func() *checkpointv1alpha1.Checkpoint {
		_, _ = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		got := &checkpointv1alpha1.Checkpoint{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		return got
	}
	finished := func() bool { pc, done := r.commits.get(key); return pc != nil && done }

	It("should keep the previous checkpoint until the archive is written", func() {
		got := reconcileOnce()
		Expect(got.Status.Phase).To(Equal(checkpointv1alpha1.PhaseMonitoring))
		Expect(got.Status.ContainerCheckpoints[0].Ref).To(Equal("old-ref"))
		Expect(got.Status.CheckpointCount).To(Equal(int32(1)))
		Expect(fake.deletedRefs()).To(BeEmpty(), "nothing may be GC'd before the commit")

		got = reconcileOnce() // 아직 쓰는 중: 달라지는 것 없음
		Expect(got.Status.ContainerCheckpoints[0].Ref).To(Equal("old-ref"))

		close(fake.release)
		Eventually(finished).Should(BeTrue())
		got = reconcileOnce()
		Expect(got.Status.ContainerCheckpoints[0].Ref).To(Equal("new-ref"))
		Expect(got.Status.CheckpointCount).To(Equal(int32(2)))
		Expect(got.Status.MeasuredCheckpointCost.Duration).To(Equal(time.Second), "cost is the pause only")
		Expect(fake.deletedRefs()).To(ConsistOf("old-ref"))
	})

	It("should not take a second checkpoint while one is still being committed", func() {
		reconcileOnce()
		Expect(fake.checkpointCalls()).To(Equal(1))
		// 첫 체크포인트 뒤의 단계 갱신이 사라진 것처럼.
		cp := &checkpointv1alpha1.Checkpoint{}
		Expect(k8sClient.Get(ctx, key, cp)).To(Succeed())
		cp.Status.Phase = checkpointv1alpha1.PhaseCheckpointRequested
		Expect(k8sClient.Status().Update(ctx, cp)).To(Succeed())

		got := reconcileOnce()
		Expect(fake.checkpointCalls()).To(Equal(1), "no second checkpoint while committing")
		Expect(got.Status.Phase).To(Equal(checkpointv1alpha1.PhaseMonitoring))
		close(fake.release)
		Eventually(finished).Should(BeTrue())
		Expect(reconcileOnce().Status.ContainerCheckpoints[0].Ref).To(Equal("new-ref"))
	})

	It("should retry the same commit if its status update conflicts, not take a new checkpoint", func() {
		reconcileOnce()
		close(fake.release)
		Eventually(finished).Should(BeTrue())

		stale := &checkpointv1alpha1.Checkpoint{}
		Expect(k8sClient.Get(ctx, key, stale)).To(Succeed())
		bump := stale.DeepCopy()
		bump.Status.Conditions = nil
		bump.Status.PodName = "someone-else-wrote-status"
		Expect(k8sClient.Status().Update(ctx, bump)).To(Succeed()) // stale이 이제 오래된 것이 된다

		var pods corev1.PodList
		Expect(k8sClient.List(ctx, &pods, client.InNamespace("default"), client.MatchingLabels{"app": "commit"})).To(Succeed())
		_, err := r.reconcileMonitoring(ctx, stale, pods.Items)
		Expect(err).NotTo(HaveOccurred())
		pc, done := r.commits.get(key)
		Expect(pc).NotTo(BeNil(), "a commit lost to a conflict must be kept for retry")
		Expect(done).To(BeTrue())

		got := reconcileOnce()
		Expect(got.Status.ContainerCheckpoints[0].Ref).To(Equal("new-ref"))
		Expect(fake.checkpointCalls()).To(Equal(1))
		pc, _ = r.commits.get(key)
		Expect(pc).To(BeNil())
	})

	setMode := func(mode string) {
		cp := &checkpointv1alpha1.Checkpoint{}
		Expect(k8sClient.Get(ctx, key, cp)).To(Succeed())
		cp.Spec.VolumeBackupMode = mode
		Expect(k8sClient.Update(ctx, cp)).To(Succeed())
	}

	It("should pass spec.volumeBackupMode to the checkpointer and record the mode used", func() {
		setMode(checkpoint.BackupSnapshotArchive)
		reconcileOnce()
		Expect(fake.requestedModes()).To(Equal([]string{checkpoint.BackupSnapshotArchive}))
		close(fake.release)
		Eventually(finished).Should(BeTrue())
		Expect(reconcileOnce().Status.LastVolumeBackupMode).To(Equal(checkpoint.BackupSnapshotArchive))
	})

	It("should pass an empty mode when spec.volumeBackupMode is unset", func() {
		reconcileOnce()
		Expect(fake.requestedModes()).To(Equal([]string{""}))
		close(fake.release)
		Eventually(finished).Should(BeTrue())
		Expect(reconcileOnce().Status.LastVolumeBackupMode).To(Equal(checkpoint.BackupSnapshotKeep))
	})

	It("should record fallback-tar and emit one Warning event only when falling back starts", func() {
		setMode(checkpoint.BackupSnapshotKeep)
		fake.result.Pending = nil
		fake.result.Containers[0].SnapshotMode = checkpoint.SnapshotFallbackTar
		rec := events.NewFakeRecorder(10)
		r.Recorder = rec
		requestCheckpoint := func() {
			cp := &checkpointv1alpha1.Checkpoint{}
			Expect(k8sClient.Get(ctx, key, cp)).To(Succeed())
			cp.Status.Phase = checkpointv1alpha1.PhaseCheckpointRequested
			Expect(k8sClient.Status().Update(ctx, cp)).To(Succeed())
		}
		Expect(reconcileOnce().Status.LastVolumeBackupMode).To(Equal(checkpoint.SnapshotFallbackTar))
		Expect(rec.Events).To(HaveLen(1))
		Expect(<-rec.Events).To(And(HavePrefix("Warning VolumeBackupFallback"), ContainSubstring(checkpoint.BackupSnapshotKeep)))

		requestCheckpoint() // 아직 대체 중: 새 이벤트 없음
		got := reconcileOnce()
		Expect(got.Status.CheckpointCount).To(Equal(int32(3)))
		Expect(got.Status.LastVolumeBackupMode).To(Equal(checkpoint.SnapshotFallbackTar))
		Expect(rec.Events).To(BeEmpty())

		fake.result.Containers[0].SnapshotMode = checkpoint.SnapshotReflink // 복구됐다가 다시 대체됨
		requestCheckpoint()
		Expect(reconcileOnce().Status.LastVolumeBackupMode).To(Equal(checkpoint.BackupSnapshotKeep))
		fake.result.Containers[0].SnapshotMode = checkpoint.SnapshotFallbackTar
		requestCheckpoint()
		reconcileOnce()
		Expect(rec.Events).To(HaveLen(1))
	})

	It("should reject an invalid spec.volumeBackupMode", func() {
		cp := &checkpointv1alpha1.Checkpoint{}
		Expect(k8sClient.Get(ctx, key, cp)).To(Succeed())
		cp.Spec.VolumeBackupMode = "zip"
		Expect(apierrors.IsInvalid(k8sClient.Update(ctx, cp))).To(BeTrue())
	})

	It("should cancel the archive and restore from the previous checkpoint if the Pod fails meanwhile", func() {
		reconcileOnce()
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "commit-pod", Namespace: "default"}}
		Expect(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0))).To(Succeed())
		Eventually(func() int {
			var pods corev1.PodList
			Expect(k8sClient.List(ctx, &pods, client.InNamespace("default"), client.MatchingLabels{"app": "commit"})).To(Succeed())
			return len(pods.Items)
		}).Should(Equal(0))

		got := reconcileOnce()
		Expect(got.Status.Phase).To(Equal(checkpointv1alpha1.PhaseRestoring))
		Expect(got.Status.ContainerCheckpoints[0].Ref).To(Equal("old-ref"))
		Eventually(fake.deletedRefs).Should(ConsistOf("new-ref"), "the uncommitted checkpoint is cleaned up, the previous one kept")
	})
})
