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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	checkpointv1alpha1 "github.com/cjh2625/checkpoint-operator/api/v1alpha1"
)

// List만 하는 읽기 전용 리더. 조회가 네임스페이스와 involvedObject.uid 필드 셀렉터로만 좁혀지는지 기록한다.
type eventReader struct {
	client.Reader
	items []corev1.Event
	err   error

	namespace string
	selector  string
}

func (e *eventReader) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	lo := &client.ListOptions{}
	lo.ApplyOptions(opts)
	e.namespace = lo.Namespace
	if lo.FieldSelector != nil {
		e.selector = lo.FieldSelector.String()
	}
	if e.err != nil {
		return e.err
	}
	list.(*corev1.EventList).Items = e.items
	return nil
}

var _ = Describe("RestoreStuck notice for a restore Pod stuck before its containers start", func() {
	now := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	old := metav1.NewTime(now.Add(-3 * time.Minute))
	fresh := metav1.NewTime(now.Add(-30 * time.Second))

	stuckPod := func(created metav1.Time, waiting string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "ns", UID: "pod-1", CreationTimestamp: created,
				Annotations: map[string]string{restoreRefsAnnotation: `{"c":"ref:1"}`}},
			Status: corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{
				{Name: "c", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: waiting}}}}},
		}
	}

	Describe("which Pods qualify", func() {
		It("should notice a restore Pod stuck in ContainerCreating after the restore timeout", func() {
			reason, ok := restoreStuckNoticeReason(stuckPod(old, "ContainerCreating"), now)
			Expect(ok).To(BeTrue())
			Expect(reason).To(Equal("ContainerCreating"))
		})

		It("should not notice before the timeout, for ready, running or non-restore Pods, or for what restoreStuck already handles", func() {
			_, ok := restoreStuckNoticeReason(stuckPod(fresh, "ContainerCreating"), now)
			Expect(ok).To(BeFalse(), "too young")

			running := stuckPod(old, "ContainerCreating")
			running.Status.Phase = corev1.PodRunning
			_, ok = restoreStuckNoticeReason(running, now)
			Expect(ok).To(BeFalse(), "not Pending")

			ready := stuckPod(old, "ContainerCreating")
			ready.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			_, ok = restoreStuckNoticeReason(ready, now)
			Expect(ok).To(BeFalse(), "ready")

			plain := stuckPod(old, "ContainerCreating")
			plain.Annotations = nil
			_, ok = restoreStuckNoticeReason(plain, now)
			Expect(ok).To(BeFalse(), "not a restore Pod")

			_, ok = restoreStuckNoticeReason(stuckPod(old, "RunContainerError"), now)
			Expect(ok).To(BeFalse(), "restoreStuck deletes and restores again instead")
		})

		It("should call a Pod without container statuses Pending", func() {
			p := stuckPod(old, "")
			p.Status.ContainerStatuses = nil
			reason, ok := restoreStuckNoticeReason(p, now)
			Expect(ok).To(BeTrue())
			Expect(reason).To(Equal("Pending"))
		})
	})

	Describe("the message", func() {
		It("should pick the latest Warning event and use the kubelet sentence verbatim", func() {
			evs := []corev1.Event{
				{Type: corev1.EventTypeNormal, Reason: "Scheduled", Message: "assigned", LastTimestamp: metav1.NewTime(now)},
				{Type: corev1.EventTypeWarning, Reason: "FailedMount", Message: "older", LastTimestamp: metav1.NewTime(now.Add(-2 * time.Minute))},
				{Type: corev1.EventTypeWarning, Reason: "FailedMount", Message: `MountVolume.SetUp failed for volume "cfg" : configmap "app-config" not found`,
					LastTimestamp: metav1.NewTime(now.Add(-time.Minute))},
			}
			msg := restoreStuckMessage(stuckPod(old, "ContainerCreating"), "ContainerCreating", 3*time.Minute, latestWarning(evs))
			Expect(msg).To(Equal(`Restore Pod 'app' is stuck in ContainerCreating after 3m0s. Reason: FailedMount. ` +
				`MountVolume.SetUp failed for volume "cfg" : configmap "app-config" not found`))
		})

		It("should fall back to EventTime then creation time when LastTimestamp is empty", func() {
			evs := []corev1.Event{
				{Type: corev1.EventTypeWarning, Reason: "A", EventTime: metav1.NewMicroTime(now.Add(-time.Minute))},
				{Type: corev1.EventTypeWarning, Reason: "B", ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(now)}},
			}
			Expect(latestWarning(evs).Reason).To(Equal("B"))
			Expect(latestWarning(nil)).To(BeNil())
			Expect(latestWarning([]corev1.Event{{Type: corev1.EventTypeNormal}})).To(BeNil())
		})

		It("should cut a long kubelet sentence at 300 characters, counting characters not bytes", func() {
			long := strings.Repeat("가", 400)
			msg := restoreStuckMessage(stuckPod(old, "ContainerCreating"), "ContainerCreating", 3*time.Minute,
				&corev1.Event{Reason: "FailedMount", Message: long})
			Expect(msg).To(HaveSuffix(strings.Repeat("가", 300) + "..."))
			Expect(strings.Count(msg, "가")).To(Equal(300))
		})

		It("should point at kubectl describe when no event is available", func() {
			msg := restoreStuckMessage(stuckPod(old, "ContainerCreating"), "ContainerCreating", 3*time.Minute, nil)
			Expect(msg).To(ContainSubstring("See 'kubectl describe pod app -n ns'."))
		})
	})

	Describe("in the controller", func() {
		var (
			r      *CheckpointReconciler
			rec    *events.FakeRecorder
			reader *eventReader
			cp     *checkpointv1alpha1.Checkpoint
			clock  time.Time
		)

		BeforeEach(func() {
			rec = events.NewFakeRecorder(20)
			reader = &eventReader{items: []corev1.Event{{Type: corev1.EventTypeWarning, Reason: "FailedMount", Message: "configmap \"x\" not found",
				LastTimestamp: metav1.NewTime(now)}}}
			r = &CheckpointReconciler{Recorder: rec, APIReader: reader}
			cp = &checkpointv1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns", UID: "cp-1"}}
			clock = now
			orig := timeNow
			timeNow = func() time.Time { return clock }
			DeferCleanup(func() { timeNow = orig })
		})

		It("should emit RestoreStuck once, and again only after the interval, reading events only for that Pod", func() {
			pods := []corev1.Pod{*stuckPod(old, "ContainerCreating")}
			r.noteRestoreStuck(context.Background(), cp, pods)
			r.noteRestoreStuck(context.Background(), cp, pods)
			Expect(rec.Events).To(HaveLen(1))
			Expect(<-rec.Events).To(And(HavePrefix("Warning RestoreStuck"), ContainSubstring("Reason: FailedMount"), ContainSubstring(`configmap "x" not found`)))
			Expect(reader.namespace).To(Equal("ns"))
			Expect(reader.selector).To(Equal("involvedObject.uid=pod-1"))

			clock = now.Add(restoreStuckNoticeInterval - time.Second)
			r.noteRestoreStuck(context.Background(), cp, pods)
			Expect(rec.Events).To(BeEmpty(), "still inside the interval")

			clock = now.Add(restoreStuckNoticeInterval)
			r.noteRestoreStuck(context.Background(), cp, pods)
			Expect(rec.Events).To(HaveLen(1))
		})

		It("should stop once the Pod is unstuck and notice a later stuck Pod again", func() {
			pods := []corev1.Pod{*stuckPod(old, "ContainerCreating")}
			r.noteRestoreStuck(context.Background(), cp, pods)
			<-rec.Events

			ready := stuckPod(old, "ContainerCreating")
			ready.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			clock = now.Add(2 * restoreStuckNoticeInterval)
			r.noteRestoreStuck(context.Background(), cp, []corev1.Pod{*ready})
			Expect(rec.Events).To(BeEmpty())

			clock = now.Add(2*restoreStuckNoticeInterval + time.Second) // 같은 UID가 다시 멈추면, 풀린 사이 기록이 지워졌으므로 곧바로 알린다
			r.noteRestoreStuck(context.Background(), cp, pods)
			Expect(rec.Events).To(HaveLen(1))
		})

		It("should forget a Pod once it is no longer stuck, so a later stuck period inside the interval is reported again", func() {
			pods := []corev1.Pod{*stuckPod(old, "ContainerCreating")}
			r.noteRestoreStuck(context.Background(), cp, pods)
			<-rec.Events

			// 기록이 남아 있다면 간격(10분) 안이라 알리지 못한다. 1분 뒤 Ready로 풀렸다가 2분 뒤 다시 멈춘 경우:
			ready := stuckPod(old, "ContainerCreating")
			ready.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			clock = now.Add(time.Minute)
			r.noteRestoreStuck(context.Background(), cp, []corev1.Pod{*ready})
			Expect(r.restoreStuckNotified.last).NotTo(HaveKey(cp.UID), "the record of an unstuck Pod must be dropped")

			clock = now.Add(2 * time.Minute)
			r.noteRestoreStuck(context.Background(), cp, pods)
			Expect(rec.Events).To(HaveLen(1), "reported again right away: the old record is gone, not waiting out the interval")
		})

		It("should drop records of Pods that disappeared without touching another Checkpoint's records", func() {
			other := &checkpointv1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Name: "d", Namespace: "ns", UID: "cp-2"}}
			otherPod := stuckPod(old, "ContainerCreating")
			otherPod.UID = "pod-2"
			r.noteRestoreStuck(context.Background(), cp, []corev1.Pod{*stuckPod(old, "ContainerCreating")})
			r.noteRestoreStuck(context.Background(), other, []corev1.Pod{*otherPod})
			Expect(r.restoreStuckNotified.last).To(HaveLen(2))

			r.noteRestoreStuck(context.Background(), cp, nil) // 복원 Pod가 사라졌다
			Expect(r.restoreStuckNotified.last).NotTo(HaveKey(cp.UID))
			Expect(r.restoreStuckNotified.last).To(HaveKey(other.UID))
			Expect(r.restoreStuckNotified.last[other.UID]).To(HaveKey(otherPod.UID))
		})

		It("should keep a separate memory per Checkpoint", func() {
			other := &checkpointv1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Name: "d", Namespace: "ns", UID: "cp-2"}}
			pods := []corev1.Pod{*stuckPod(old, "ContainerCreating")}
			r.noteRestoreStuck(context.Background(), cp, pods)
			r.noteRestoreStuck(context.Background(), other, nil) // 다른 CR의 정리가 이 CR의 기록을 지우면 안 된다
			r.noteRestoreStuck(context.Background(), cp, pods)
			Expect(rec.Events).To(HaveLen(1))
		})

		It("should still notify, without detail, when the events cannot be read", func() {
			reader.err = errors.New("events is forbidden")
			r.noteRestoreStuck(context.Background(), cp, []corev1.Pod{*stuckPod(old, "ContainerCreating")})
			Expect(rec.Events).To(HaveLen(1))
			Expect(<-rec.Events).To(ContainSubstring("See 'kubectl describe pod app -n ns'."))
		})
	})
})
