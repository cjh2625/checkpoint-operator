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
	"github.com/cjh2625/checkpoint-operator/internal/checkpoint"
)

var _ = Describe("A failed checkpoint is skipped until the next interval", func() {
	ctx := context.Background()
	key := types.NamespacedName{Name: "ckfail", Namespace: "default"}
	podKey := types.NamespacedName{Name: "ckfail-pod", Namespace: "default"}
	var r *CheckpointReconciler
	var fake *fakeCheckpointer
	var rec *events.FakeRecorder
	const interval = time.Minute

	BeforeEach(func() {
		now := time.Now()
		rec = events.NewFakeRecorder(20)
		fake = &fakeCheckpointer{release: make(chan struct{}), checkpointErr: errors.New("criu dump failed"),
			result: checkpoint.Result{CompletedAt: now, PauseStartedAt: now.Add(-time.Second), PauseDuration: time.Second,
				Pod:        checkpoint.PodIdentity{Name: podKey.Name, Namespace: podKey.Namespace},
				Containers: []checkpoint.ContainerRef{{ContainerName: "c", Ref: "new-ref"}}}}
		r = &CheckpointReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: rec, Checkpointer: fake}
		Expect(k8sClient.Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: podKey.Name, Namespace: podKey.Namespace, Labels: map[string]string{"app": "ckfail"}},
			Spec:       corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "c", Image: "busybox"}}},
		})).To(Succeed())
		cp := &checkpointv1alpha1.Checkpoint{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec: checkpointv1alpha1.CheckpointSpec{TargetPodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "ckfail"}},
				BaseCheckpointInterval: &metav1.Duration{Duration: interval}},
		}
		Expect(k8sClient.Create(ctx, cp)).To(Succeed())
		last := metav1.NewTime(now.Add(-2 * interval)) // 체크포인트가 도래함
		cost := metav1.Duration{Duration: 3 * time.Second}
		cp.Status.Phase = checkpointv1alpha1.PhaseCheckpointRequested
		cp.Status.LastCheckpointTime = &last
		cp.Status.MeasuredCheckpointCost = &cost
		cp.Status.PodName, cp.Status.PodNamespace = podKey.Name, podKey.Namespace
		cp.Status.PodLabels = map[string]string{"app": "ckfail"}
		cp.Status.PodSpec = corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}
		cp.Status.ContainerCheckpoints = []checkpointv1alpha1.ContainerCheckpointRef{{ContainerName: "c", Ref: "old-ref"}}
		cp.Status.CheckpointCount = 1
		Expect(k8sClient.Status().Update(ctx, cp)).To(Succeed())
	})

	AfterEach(func() {
		_ = k8sClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podKey.Name, Namespace: podKey.Namespace}}, client.GracePeriodSeconds(0))
		Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, podKey, &corev1.Pod{})) }).Should(BeTrue())
		deleteCR(ctx, &checkpointv1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}})
	})

	run := func() (reconcile.Result, error) { return r.Reconcile(ctx, reconcile.Request{NamespacedName: key}) }
	get := func() *checkpointv1alpha1.Checkpoint {
		got := &checkpointv1alpha1.Checkpoint{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		return got
	}
	setStatus := func(f func(*checkpointv1alpha1.CheckpointStatus)) {
		got := get()
		f(&got.Status)
		Expect(k8sClient.Status().Update(ctx, got)).To(Succeed())
	}
	ago := func(d time.Duration) *metav1.Time { t := metav1.NewTime(time.Now().Add(-d)); return &t }
	failingCond := func() *metav1.Condition {
		return meta.FindStatusCondition(get().Status.Conditions, checkpointFailingConditionType)
	}

	It("should record the failure and go back to Monitoring without an error", func() {
		res, err := run()
		Expect(err).NotTo(HaveOccurred(), "no error back-off")
		Expect(res.RequeueAfter).To(Equal(failureCheckPollInterval))
		got := get()
		Expect(got.Status.Phase).To(Equal(checkpointv1alpha1.PhaseMonitoring))
		Expect(got.Status.ConsecutiveCheckpointFailures).To(Equal(int32(1)))
		Expect(got.Status.LastFailedCheckpointTime.Time).To(BeTemporally("~", time.Now(), 2*time.Second))
		Expect(got.Status.FirstFailedCheckpointTime).NotTo(BeNil())
		Expect(got.Status.MeasuredCheckpointCost.Duration).To(Equal(3*time.Second), "a failure is not a cost sample")
		Expect(rec.Events).To(Receive(And(HavePrefix("Warning CheckpointFailed"), ContainSubstring("1 in a row"), ContainSubstring("criu dump failed"))))
		Expect(failingCond()).To(BeNil(), "one failure is not yet failing")
	})

	It("should not try again until one interval after the failure", func() {
		_, _ = run()
		for range 3 {
			_, _ = run() // Monitoring: 실패 시각부터 주기를 센다
		}
		Expect(fake.checkpointCalls()).To(Equal(1))
		Expect(get().Status.Phase).To(Equal(checkpointv1alpha1.PhaseMonitoring))

		setStatus(func(st *checkpointv1alpha1.CheckpointStatus) {
			st.LastFailedCheckpointTime = ago(interval + time.Second)
		})
		_, _ = run()
		Expect(get().Status.Phase).To(Equal(checkpointv1alpha1.PhaseCheckpointRequested))
	})

	It("should raise CheckpointFailing from the second failure in a row, and clear everything on success", func() {
		_, _ = run()
		setStatus(func(st *checkpointv1alpha1.CheckpointStatus) {
			st.LastFailedCheckpointTime, st.Phase = ago(interval+time.Second), checkpointv1alpha1.PhaseCheckpointRequested
		})
		_, _ = run()
		Expect(get().Status.ConsecutiveCheckpointFailures).To(Equal(int32(2)))
		c := failingCond()
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionTrue))

		fake.checkpointErr = nil
		setStatus(func(st *checkpointv1alpha1.CheckpointStatus) {
			st.Phase = checkpointv1alpha1.PhaseCheckpointRequested
		})
		_, err := run()
		Expect(err).NotTo(HaveOccurred())
		got := get()
		Expect(got.Status.ConsecutiveCheckpointFailures).To(BeZero())
		Expect(got.Status.LastFailedCheckpointTime).To(BeNil())
		Expect(got.Status.FirstFailedCheckpointTime).To(BeNil())
		Expect(meta.IsStatusConditionFalse(got.Status.Conditions, checkpointFailingConditionType)).To(BeTrue())
	})

	It("should treat a failed background archive the same way", func() {
		fake.checkpointErr = nil
		fake.result.Pending = &checkpoint.PendingBackup{}
		fake.commitErr = errors.New("archive: no space left on device")
		_, _ = run() // 체크포인트를 찍었고 압축은 백그라운드에서 쓴다
		close(fake.release)
		Eventually(func() bool { pc, done := r.commits.get(key); return pc != nil && done }).Should(BeTrue())
		_, err := run()
		Expect(err).NotTo(HaveOccurred())
		got := get()
		Expect(got.Status.Phase).To(Equal(checkpointv1alpha1.PhaseMonitoring))
		Expect(got.Status.ConsecutiveCheckpointFailures).To(Equal(int32(1)))
		Expect(got.Status.ContainerCheckpoints[0].Ref).To(Equal("old-ref"), "the previous checkpoint stays current")
		Expect(rec.Events).To(Receive(ContainSubstring("no space left on device")))
		_, _ = run()
		Expect(fake.checkpointCalls()).To(Equal(1), "not retried right away")
	})

	It("should still restore from the last good checkpoint while checkpoints fail", func() {
		_, _ = run()
		Expect(k8sClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podKey.Name, Namespace: podKey.Namespace}}, client.GracePeriodSeconds(0))).To(Succeed())
		Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, podKey, &corev1.Pod{})) }).Should(BeTrue())
		_, _ = run()
		Expect(get().Status.Phase).To(Equal(checkpointv1alpha1.PhaseRestoring))
	})
})
