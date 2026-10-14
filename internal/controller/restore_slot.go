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

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	checkpointv1alpha1 "github.com/cjh2625/checkpoint-operator/api/v1alpha1"
)

// restoreSlot은 복원 Pod를 만들 자리에 무엇이 있는지를 나타낸다.
type restoreSlot int

const (
	slotFree restoreSlot = iota // 비어 있음: 만든다
	slotOurs                    // 이 복원 Pod가 이미 있음: 이어받는다
	slotBusy                    // 다른 것이 있음: 기다린다(결과·에러를 돌려줌)
)

// 복원 전에 같은 이름의 종료된 Pod를 지울 때의 grace 기간. 0(강제 삭제, 테스트가 크래시를 흉내 내는 데 씀)과 달리 0보다 크면
// kubelet이 컨테이너 정지를 확인한 뒤에야 API 객체가 사라지므로, 사라졌다는 것은 옛 프로세스가 복원된 것 옆에서 공유 볼륨에 쓸 수 없다는 뜻이다.
const failedPodDeleteGrace = int64(1)

// 그 자리의 Pod가 삭제되는 동안 다시 확인하는 간격.
const restoreSlotPollInterval = time.Second

// 이름 아래 복원 Pod(want)가 들어갈 자리를 비운다. 거기 있는 종료된 Pod(Failed/Succeeded, 예: restartPolicy Never인데 컨테이너가 죽은 복원 Pod)는
// 이벤트로 기록하고 지운다. 살아 있는 다른 Pod는 건드리지 않는다.
func (r *CheckpointReconciler) clearRestoreSlot(ctx context.Context, cp *checkpointv1alpha1.Checkpoint, want *corev1.Pod) (restoreSlot, ctrl.Result, error) {
	pod := &corev1.Pod{}
	err := r.Get(ctx, client.ObjectKeyFromObject(want), pod)
	switch {
	case apierrors.IsNotFound(err):
		return slotFree, ctrl.Result{}, nil
	case err != nil:
		return slotBusy, ctrl.Result{}, err
	}
	if !pod.DeletionTimestamp.IsZero() {
		return slotBusy, ctrl.Result{RequeueAfter: restoreSlotPollInterval}, nil
	}
	stuck := restoreStuck(pod, timeNow())
	terminated := pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded || stuck
	if !terminated && pod.Annotations[restoreRefsAnnotation] == want.Annotations[restoreRefsAnnotation] {
		return slotOurs, ctrl.Result{}, nil
	}
	if !terminated {
		r.event(cp, corev1.EventTypeWarning, "RestoreBlocked", "Restore",
			"Pod %s/%s exists and is %s, not a restore of the current checkpoint; not deleting it", pod.Namespace, pod.Name, pod.Status.Phase)
		return slotBusy, ctrl.Result{}, fmt.Errorf("restore blocked: Pod %s/%s exists (%s)", pod.Namespace, pod.Name, pod.Status.Phase)
	}

	// Pod를 지우면 status가 사라지므로 컨테이너가 어떻게 끝났는지 기록해 둔다.
	if stuck {
		r.event(cp, corev1.EventTypeWarning, "RestoringStuckPod", "Restore",
			"restored Pod %s/%s is not Ready after %s (%s); deleting it to restore", pod.Namespace, pod.Name, restoreReadyTimeout, containerEndings(pod))
	} else {
		r.event(cp, corev1.EventTypeWarning, "RestoringTerminatedPod", "Restore",
			"Pod %s/%s is %s (%s); deleting it to restore", pod.Namespace, pod.Name, pod.Status.Phase, containerEndings(pod))
	}
	uid := pod.UID
	if err := r.Delete(ctx, pod, client.GracePeriodSeconds(failedPodDeleteGrace),
		client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) {
		return slotBusy, ctrl.Result{}, fmt.Errorf("deleting terminated Pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	return slotBusy, ctrl.Result{RequeueAfter: restoreSlotPollInterval}, nil
}

// 컨테이너별 상태를 한 줄로 요약한다. 예: "c: exit 137 (Error); d: running".
func containerEndings(pod *corev1.Pod) string {
	parts := make([]string, 0, len(pod.Status.ContainerStatuses))
	for _, s := range pod.Status.ContainerStatuses {
		switch {
		case s.State.Terminated != nil:
			parts = append(parts, fmt.Sprintf("%s: exit %d (%s)", s.Name, s.State.Terminated.ExitCode, s.State.Terminated.Reason))
		case s.State.Running != nil:
			parts = append(parts, s.Name+": running")
		case s.State.Waiting != nil && s.State.Waiting.Reason != "":
			parts = append(parts, fmt.Sprintf("%s: waiting (%s)", s.Name, s.State.Waiting.Reason))
		default:
			parts = append(parts, s.Name+": waiting")
		}
	}
	if len(parts) == 0 {
		return "no container status"
	}
	return strings.Join(parts, "; ")
}

// recorder가 있으면 cp에 쿠버네티스 이벤트를 남긴다.
func (r *CheckpointReconciler) event(cp *checkpointv1alpha1.Checkpoint, eventType, reason, action, note string, args ...any) {
	if r.Recorder != nil {
		r.Recorder.Eventf(cp, nil, eventType, reason, action, note, args...)
	}
}
