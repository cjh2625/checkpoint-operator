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

func waiting(reason string) []corev1.ContainerStatus {
	return []corev1.ContainerStatus{{Name: "c", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}}}}
}

var _ = Describe("A restored Pod stuck failing to start", func() {
	It("should count only a restored, not Ready Pod waiting on an error, after restoreReadyTimeout", func() {
		now := time.Now()
		pod := func(ours bool, age time.Duration, phase corev1.PodPhase, statuses []corev1.ContainerStatus) *corev1.Pod {
			p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(now.Add(-age))},
				Status: corev1.PodStatus{Phase: phase, ContainerStatuses: statuses}}
			if ours {
				p.Annotations = map[string]string{restoreRefsAnnotation: `{"c":"ref:1"}`}
			}
			return p
		}
		long := restoreReadyTimeout + time.Second
		for _, reason := range []string{"RunContainerError", "CreateContainerError", "CrashLoopBackOff"} {
			Expect(restoreStuck(pod(true, long, corev1.PodPending, waiting(reason)), now)).To(BeTrue(), reason)
		}
		for _, reason := range []string{"ContainerCreating", "PodInitializing", "ErrImagePull", "ImagePullBackOff"} {
			Expect(restoreStuck(pod(true, long, corev1.PodPending, waiting(reason)), now)).To(BeFalse(), "slow, not broken: "+reason)
		}
		Expect(restoreStuck(pod(true, restoreReadyTimeout-time.Second, corev1.PodPending, waiting("RunContainerError")), now)).To(BeFalse(), "still within the timeout")
		Expect(restoreStuck(pod(false, long, corev1.PodPending, waiting("RunContainerError")), now)).To(BeFalse(), "not a restored Pod")
		Expect(restoreStuck(pod(true, long, corev1.PodFailed, waiting("RunContainerError")), now)).To(BeFalse(), "Failed is handled as Failed")
		ready := pod(true, long, corev1.PodRunning, waiting("CrashLoopBackOff"))
		ready.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		Expect(restoreStuck(ready, now)).To(BeFalse(), "Ready")
		// Pod의 다른 컨테이너가 실행 중이어도 여전히 멈춘 것이다.
		two := pod(true, long, corev1.PodRunning, append(waiting("RunContainerError"),
			corev1.ContainerStatus{Name: "d", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}))
		Expect(restoreStuck(two, now)).To(BeTrue())
	})

	Context("in the controller", func() {
		ctx := context.Background()
		key := types.NamespacedName{Name: "stuck", Namespace: "default"}
		podKey := types.NamespacedName{Name: "stuck-pod", Namespace: "default"}
		currentRefs := `{"c":"ref:1"}`
		var r *CheckpointReconciler
		var rec *events.FakeRecorder

		BeforeEach(func() {
			rec = events.NewFakeRecorder(20)
			r = &CheckpointReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: rec, Checkpointer: &fakeCheckpointer{release: make(chan struct{})}}
			cp := &checkpointv1alpha1.Checkpoint{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
				Spec: checkpointv1alpha1.CheckpointSpec{TargetPodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "stuck"}},
					BaseCheckpointInterval: &metav1.Duration{Duration: time.Hour}},
			}
			Expect(k8sClient.Create(ctx, cp)).To(Succeed())
			now, restoredAt := metav1.Now(), metav1.NewTime(time.Now().Add(-restoreReadyTimeout-time.Minute))
			cp.Status.Phase = checkpointv1alpha1.PhaseMonitoring
			cp.Status.LastCheckpointTime = &now
			cp.Status.LastRestoreTime, cp.Status.RestoreCount = &restoredAt, 1
			cp.Status.PodName, cp.Status.PodNamespace = podKey.Name, podKey.Namespace
			cp.Status.PodLabels = map[string]string{"app": "stuck"}
			cp.Status.PodSpec = corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}
			cp.Status.ContainerCheckpoints = []checkpointv1alpha1.ContainerCheckpointRef{{ContainerName: "c", Ref: "ref:1"}}
			Expect(k8sClient.Status().Update(ctx, cp)).To(Succeed())
			// 복원된 Pod가 restoreReadyTimeout보다 오래 존재했다.
			timeNow = func() time.Time { return time.Now().Add(restoreReadyTimeout + time.Minute) }
			DeferCleanup(func() { timeNow = time.Now })
		})

		AfterEach(func() {
			_ = k8sClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podKey.Name, Namespace: podKey.Namespace}}, client.GracePeriodSeconds(0))
			Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, podKey, &corev1.Pod{})) }).Should(BeTrue())
			deleteCR(ctx, &checkpointv1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}})
		})

		run := func() (reconcile.Result, error) { return r.Reconcile(ctx, reconcile.Request{NamespacedName: key}) }
		getCR := func() *checkpointv1alpha1.Checkpoint {
			got := &checkpointv1alpha1.Checkpoint{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			return got
		}
		restoredPod := func(statuses []corev1.ContainerStatus) *corev1.Pod {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: podKey.Name, Namespace: podKey.Namespace, Labels: map[string]string{"app": "stuck"},
					Annotations: map[string]string{restoreRefsAnnotation: currentRefs}},
				Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "c", Image: "busybox"}}},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			pod.Status.Phase, pod.Status.ContainerStatuses = corev1.PodPending, statuses
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			return pod
		}

		It("should count it as a failure, delete it and restore again", func() {
			old := restoredPod(waiting("RunContainerError"))
			_, err := run()
			Expect(err).NotTo(HaveOccurred())
			got := getCR()
			Expect(got.Status.Phase).To(Equal(checkpointv1alpha1.PhaseRestoring))
			Expect(got.Status.ConsecutiveRestoreFailures).To(Equal(int32(1)), "counts for the back-off")
			Expect(rec.Events).To(Receive(HavePrefix("Warning RestoreFailedAgain")))

			_, err = run() // 자리에 멈춘 Pod가 있다: 이어받지 않고 지운다
			Expect(err).NotTo(HaveOccurred())
			Expect(rec.Events).To(Receive(And(HavePrefix("Warning RestoringStuckPod"), ContainSubstring("c: waiting (RunContainerError)"))))
			Eventually(func() bool {
				p := &corev1.Pod{}
				return apierrors.IsNotFound(k8sClient.Get(ctx, podKey, p)) || p.UID != old.UID
			}).Should(BeTrue())

			_, err = run()
			Expect(err).NotTo(HaveOccurred())
			got = getCR()
			Expect(got.Status.Phase).To(Equal(checkpointv1alpha1.PhaseRestored))
			Expect(got.Status.RestoreCount).To(Equal(int32(2)))
			pod := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
			Expect(pod.UID).NotTo(Equal(old.UID))
		})

		It("should leave a slow restore alone", func() {
			old := restoredPod(waiting("ContainerCreating"))
			for range 2 {
				_, err := run()
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(getCR().Status.Phase).To(Equal(checkpointv1alpha1.PhaseMonitoring))
			pod := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
			Expect(pod.UID).To(Equal(old.UID))
			Expect(pod.DeletionTimestamp).To(BeNil())
		})

		It("should not judge it before restoreReadyTimeout", func() {
			timeNow = time.Now // Pod가 방금 만들어졌다
			restoredPod(waiting("RunContainerError"))
			_, err := run()
			Expect(err).NotTo(HaveOccurred())
			Expect(getCR().Status.Phase).To(Equal(checkpointv1alpha1.PhaseMonitoring))
		})
	})
})
