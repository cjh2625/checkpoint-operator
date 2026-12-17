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

var _ = Describe("Restore back-off", func() {
	It("should double from 2s and stop at 1000s", func() {
		for n, want := range map[int32]time.Duration{0: 0, 1: 2 * time.Second, 2: 4 * time.Second, 3: 8 * time.Second,
			9: 512 * time.Second, 10: 1000 * time.Second, 50: 1000 * time.Second} {
			Expect(restoreDelay(n)).To(Equal(want), "n=%d", n)
		}
	})

	It("should count a restore as proven only after 10 minutes Ready since that restore", func() {
		now := time.Now()
		at := func(ago time.Duration) *metav1.Time { t := metav1.NewTime(now.Add(-ago)); return &t }
		for _, tc := range []struct {
			restore, ready *metav1.Time
			want           bool
		}{
			{nil, nil, false},
			{at(20 * time.Minute), nil, false},
			{at(20 * time.Minute), at(11 * time.Minute), true},
			{at(20 * time.Minute), at(9 * time.Minute), false},
			{at(5 * time.Minute), at(30 * time.Minute), false}, // Ready 시각이 이전 복원의 것
		} {
			st := checkpointv1alpha1.CheckpointStatus{LastRestoreTime: tc.restore, LastRestoreReadyTime: tc.ready}
			Expect(restoreProven(&st, now)).To(Equal(tc.want), "%+v", tc)
		}
	})

	Context("in the controller", func() {
		ctx := context.Background()
		key := types.NamespacedName{Name: "backoff", Namespace: "default"}
		podKey := types.NamespacedName{Name: "backoff-pod", Namespace: "default"}
		var r *CheckpointReconciler
		var rec *events.FakeRecorder

		BeforeEach(func() {
			rec = events.NewFakeRecorder(20)
			r = &CheckpointReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: rec, Checkpointer: &fakeCheckpointer{release: make(chan struct{})}}
			cp := &checkpointv1alpha1.Checkpoint{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
				Spec: checkpointv1alpha1.CheckpointSpec{TargetPodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "backoff"}},
					BaseCheckpointInterval: &metav1.Duration{Duration: time.Hour}},
			}
			Expect(k8sClient.Create(ctx, cp)).To(Succeed())
			now := metav1.Now()
			cp.Status.Phase = checkpointv1alpha1.PhaseMonitoring
			cp.Status.LastCheckpointTime = &now
			cp.Status.PodName, cp.Status.PodNamespace = podKey.Name, podKey.Namespace
			cp.Status.PodLabels = map[string]string{"app": "backoff"}
			cp.Status.PodSpec = corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}
			cp.Status.ContainerCheckpoints = []checkpointv1alpha1.ContainerCheckpointRef{{ContainerName: "c", Ref: "ref:1"}}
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
		podExists := func() bool { return k8sClient.Get(ctx, podKey, &corev1.Pod{}) == nil }

		It("should not back off when a Pod that was never restored fails", func() {
			_, err := run() // Pod 없음: 실패
			Expect(err).NotTo(HaveOccurred())
			got := get()
			Expect(got.Status.Phase).To(Equal(checkpointv1alpha1.PhaseRestoring))
			Expect(got.Status.ConsecutiveRestoreFailures).To(BeZero())
			_, _ = run()
			Expect(podExists()).To(BeTrue(), "restored right away")
		})

		It("should wait until 2s after the last restore after a restored Pod failed early, and warn", func() {
			// metav1.Time은 초 단위로 잘려서 1초 전이면 2초 안에 들기에 충분하다.
			setStatus(func(st *checkpointv1alpha1.CheckpointStatus) {
				st.LastRestoreTime, st.RestoreCount = ago(0), 1
			})
			_, _ = run()
			got := get()
			Expect(got.Status.ConsecutiveRestoreFailures).To(Equal(int32(1)))
			Expect(nextRestoreTime(&got.Status)).To(Equal(got.Status.LastRestoreTime.Add(2 * time.Second)))
			Expect(rec.Events).To(Receive(And(HavePrefix("Warning RestoreFailedAgain"), ContainSubstring("next restore 2s after the last one"))))
			Expect(meta.FindStatusCondition(got.Status.Conditions, restoreFailingConditionType)).To(BeNil(), "one failure is not yet 'keeps failing'")

			res, err := run() // 아직 백오프 중
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(BeNumerically(">", 0))
			Expect(podExists()).To(BeFalse())

			setStatus(func(st *checkpointv1alpha1.CheckpointStatus) { st.LastRestoreTime = ago(3 * time.Second) })
			_, _ = run()
			Expect(podExists()).To(BeTrue())
		})

		It("should not wait when the restored Pod died later than the back-off", func() {
			setStatus(func(st *checkpointv1alpha1.CheckpointStatus) {
				st.LastRestoreTime, st.RestoreCount = ago(time.Minute), 1
			})
			_, _ = run() // n=1: 1분 전 복원 뒤 2초 - 이미 지남
			Expect(get().Status.ConsecutiveRestoreFailures).To(Equal(int32(1)))
			_, _ = run()
			Expect(podExists()).To(BeTrue())
		})

		It("should double the wait and raise RestoreFailing from the second failure in a row", func() {
			setStatus(func(st *checkpointv1alpha1.CheckpointStatus) {
				st.LastRestoreTime, st.RestoreCount, st.ConsecutiveRestoreFailures = ago(time.Minute), 2, 1
				st.LastRestoreReadyTime = ago(30 * time.Second) // Ready지만 10분은 아님
			})
			_, _ = run()
			got := get()
			Expect(got.Status.ConsecutiveRestoreFailures).To(Equal(int32(2)))
			Expect(nextRestoreTime(&got.Status)).To(Equal(got.Status.LastRestoreTime.Add(4 * time.Second)))
			c := meta.FindStatusCondition(got.Status.Conditions, restoreFailingConditionType)
			Expect(c).NotTo(BeNil())
			Expect(c.Status).To(Equal(metav1.ConditionTrue))
		})

		It("should start over once a restored Pod has been Ready for 10 minutes", func() {
			Expect(k8sClient.Create(ctx, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: podKey.Name, Namespace: podKey.Namespace, Labels: map[string]string{"app": "backoff"}},
				Spec:       corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "c", Image: "busybox"}}},
			})).To(Succeed())
			setStatus(func(st *checkpointv1alpha1.CheckpointStatus) {
				st.LastRestoreTime, st.LastRestoreReadyTime, st.ConsecutiveRestoreFailures = ago(20*time.Minute), ago(11*time.Minute), 3
				meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: restoreFailingConditionType, Status: metav1.ConditionTrue, Reason: "RestoresFailing"})
			})
			_, err := run() // 정상 Pod: Monitoring
			Expect(err).NotTo(HaveOccurred())
			got := get()
			Expect(got.Status.ConsecutiveRestoreFailures).To(BeZero())
			Expect(meta.IsStatusConditionFalse(got.Status.Conditions, restoreFailingConditionType)).To(BeTrue())
		})

		It("should not count a failure after the restored Pod proved itself", func() {
			setStatus(func(st *checkpointv1alpha1.CheckpointStatus) {
				st.LastRestoreTime, st.LastRestoreReadyTime, st.ConsecutiveRestoreFailures = ago(20*time.Minute), ago(11*time.Minute), 4
			})
			_, _ = run() // Pod 없음: 실패
			got := get()
			Expect(got.Status.ConsecutiveRestoreFailures).To(BeZero())
		})

		It("should record when the restored Pod became Ready, and leave Restored early if it fails first", func() {
			Expect(k8sClient.Create(ctx, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: podKey.Name, Namespace: podKey.Namespace, Labels: map[string]string{"app": "backoff"}},
				Spec:       corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "c", Image: "busybox"}}},
			})).To(Succeed())
			setStatus(func(st *checkpointv1alpha1.CheckpointStatus) {
				st.Phase, st.LastRestoreTime = checkpointv1alpha1.PhaseRestored, ago(5*time.Second)
			})
			pod := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
			pod.Status.Phase = corev1.PodFailed
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			_, _ = run()
			Expect(get().Status.Phase).To(Equal(checkpointv1alpha1.PhaseMonitoring), "no 2-minute wait")

			setStatus(func(st *checkpointv1alpha1.CheckpointStatus) { st.Phase = checkpointv1alpha1.PhaseRestored })
			pod.Status.Phase = corev1.PodRunning
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			_, _ = run()
			got := get()
			Expect(got.Status.LastRestoreReadyTime).NotTo(BeNil())
			Expect(got.Status.LastRestoreReadyTime.Time).To(BeTemporally("~", time.Now(), 2*time.Second))
		})
	})
})
