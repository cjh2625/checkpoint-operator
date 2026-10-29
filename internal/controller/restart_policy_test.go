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
	"fmt"
	"strings"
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

var _ = Describe("Warning about target Pods whose restartPolicy is not Never", func() {
	var (
		r   *CheckpointReconciler
		rec *events.FakeRecorder
		cp  *checkpointv1alpha1.Checkpoint
	)
	pod := func(name string, uid string, policy corev1.RestartPolicy) corev1.Pod {
		return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid)}, Spec: corev1.PodSpec{RestartPolicy: policy}}
	}
	cond := func() *metav1.Condition {
		return meta.FindStatusCondition(cp.Status.Conditions, unsupportedRestartPolicyConditionType)
	}

	BeforeEach(func() {
		rec = events.NewFakeRecorder(20)
		r = &CheckpointReconciler{Recorder: rec}
		cp = &checkpointv1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default", UID: "cp-uid"}}
	})

	It("should stay silent when every target Pod is Never or there is no Pod", func() {
		r.noteRestartPolicy(cp, []corev1.Pod{pod("a", "1", corev1.RestartPolicyNever)})
		r.noteRestartPolicy(cp, nil)
		Expect(cond()).To(BeNil())
		Expect(rec.Events).To(BeEmpty())
	})

	It("should set the condition and emit one event per Pod UID, however often it is called", func() {
		pods := []corev1.Pod{pod("web", "1", corev1.RestartPolicyAlways)}
		for i := 0; i < 5; i++ {
			r.noteRestartPolicy(cp, pods)
		}
		Expect(cond()).NotTo(BeNil())
		Expect(cond().Status).To(Equal(metav1.ConditionTrue))
		Expect(cond().Reason).To(Equal("RestartPolicyNotNever"))
		Expect(cond().Message).To(ContainSubstring("Target Pod 'web' has restartPolicy Always."))
		Expect(rec.Events).To(HaveLen(1))
		Expect(<-rec.Events).To(And(HavePrefix("Warning UnsupportedRestartPolicy"), ContainSubstring("Set restartPolicy: Never.")))

		// 같은 이름의 새 Pod(UID가 다르다)는 다시 알린다.
		r.noteRestartPolicy(cp, []corev1.Pod{pod("web", "2", corev1.RestartPolicyOnFailure)})
		Expect(rec.Events).To(HaveLen(1))
		Expect(<-rec.Events).To(ContainSubstring("restartPolicy OnFailure"))
	})

	It("should bundle several new Pods into one event and cap the condition message", func() {
		var pods []corev1.Pod
		for i := 0; i < 7; i++ {
			pods = append(pods, pod(fmt.Sprintf("p%d", i), fmt.Sprintf("u%d", i), corev1.RestartPolicyAlways))
		}
		r.noteRestartPolicy(cp, pods)
		Expect(rec.Events).To(HaveLen(1))
		Expect(<-rec.Events).To(ContainSubstring("(and 6 more target Pods)"))
		Expect(strings.Count(cond().Message, "Target Pod '")).To(Equal(5))
		Expect(cond().Message).To(ContainSubstring("and 2 more target Pods"))
	})

	It("should lower the condition when only Never Pods or no Pod remain, and warn again for a later offender", func() {
		r.noteRestartPolicy(cp, []corev1.Pod{pod("web", "1", corev1.RestartPolicyAlways)})
		Expect(cond().Status).To(Equal(metav1.ConditionTrue))
		<-rec.Events

		r.noteRestartPolicy(cp, []corev1.Pod{pod("web", "9", corev1.RestartPolicyNever)}) // 복원 Pod처럼 Never만 남았다
		Expect(cond().Status).To(Equal(metav1.ConditionFalse))
		Expect(cond().Reason).To(Equal("RestartPolicyNever"))

		r.noteRestartPolicy(cp, nil) // 이미 False면 그대로
		Expect(cond().Status).To(Equal(metav1.ConditionFalse))

		r.noteRestartPolicy(cp, []corev1.Pod{pod("web", "1", corev1.RestartPolicyAlways)}) // 사라졌다가 다시 보이면 다시 알린다
		Expect(cond().Status).To(Equal(metav1.ConditionTrue))
		Expect(rec.Events).To(HaveLen(1))
	})

	It("should forget a Pod that disappeared while others remain, and warn again when it comes back", func() {
		a, b := pod("a", "1", corev1.RestartPolicyAlways), pod("b", "2", corev1.RestartPolicyAlways)
		r.noteRestartPolicy(cp, []corev1.Pod{a, b})
		<-rec.Events
		r.noteRestartPolicy(cp, []corev1.Pod{a}) // b가 사라졌다: a는 이미 알렸으니 조용
		Expect(rec.Events).To(BeEmpty())
		r.noteRestartPolicy(cp, []corev1.Pod{a, b}) // 같은 UID의 b가 다시 보인다: 기록이 지워졌으므로 다시 알린다
		Expect(rec.Events).To(HaveLen(1))
		Expect(<-rec.Events).To(ContainSubstring("Target Pod 'b'"))
	})

	It("should keep a separate memory per Checkpoint", func() {
		other := &checkpointv1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Name: "d", Namespace: "default", UID: "other-uid"}}
		pods := []corev1.Pod{pod("web", "1", corev1.RestartPolicyAlways)}
		r.noteRestartPolicy(cp, pods)
		r.noteRestartPolicy(other, pods)
		Expect(rec.Events).To(HaveLen(2))
	})
})

var _ = Describe("Warning about restartPolicy in the controller", func() {
	ctx := context.Background()
	key := types.NamespacedName{Name: "rp-warn", Namespace: "default"}
	podKey := types.NamespacedName{Name: "rp-warn-pod", Namespace: "default"}
	var (
		r   *CheckpointReconciler
		rec *events.FakeRecorder
	)

	BeforeEach(func() {
		rec = events.NewFakeRecorder(20)
		r = &CheckpointReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: rec, Checkpointer: &fakeCheckpointer{release: make(chan struct{})}}
		cp := &checkpointv1alpha1.Checkpoint{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec: checkpointv1alpha1.CheckpointSpec{TargetPodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "rp-warn"}},
				BaseCheckpointInterval: &metav1.Duration{Duration: time.Hour}},
		}
		Expect(k8sClient.Create(ctx, cp)).To(Succeed())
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
	makePod := func(policy corev1.RestartPolicy) {
		Expect(k8sClient.Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: podKey.Name, Namespace: podKey.Namespace, Labels: map[string]string{"app": "rp-warn"}},
			Spec:       corev1.PodSpec{RestartPolicy: policy, Containers: []corev1.Container{{Name: "c", Image: "busybox"}}},
		})).To(Succeed())
	}

	It("should persist the condition and emit one event across repeated reconciles, without touching phase or restores", func() {
		makePod(corev1.RestartPolicyAlways)
		for i := 0; i < 4; i++ {
			run()
		}
		got := get()
		Expect(meta.IsStatusConditionTrue(got.Status.Conditions, unsupportedRestartPolicyConditionType)).To(BeTrue())
		Expect(got.Status.RestoreCount).To(BeZero())
		Expect(got.Status.Phase).NotTo(Equal(checkpointv1alpha1.PhaseRestoring))
		Expect(rec.Events).To(HaveLen(1))
		Expect(<-rec.Events).To(HavePrefix("Warning UnsupportedRestartPolicy"))
	})

	It("should leave a restartPolicy: Never target without condition or event", func() {
		makePod(corev1.RestartPolicyNever)
		run()
		run()
		Expect(meta.FindStatusCondition(get().Status.Conditions, unsupportedRestartPolicyConditionType)).To(BeNil())
		Expect(rec.Events).To(BeEmpty())
	})
})
