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
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	checkpointv1alpha1 "github.com/cjh2625/checkpoint-operator/api/v1alpha1"
)

const (
	// 같은 복원 Pod에 대해 RestoreStuck 이벤트를 다시 내는 간격. 이벤트는 오래 두면 사라지지만 이 상태는 사용자가 고칠 때까지 계속되므로 반복한다.
	restoreStuckNoticeInterval = 10 * time.Minute

	// 이벤트 문구에 붙이는 kubelet 문장의 최대 길이(룬 단위).
	restoreStuckDetailMax = 300
)

// RestoreStuck 이벤트를 마지막으로 낸 시각을 Checkpoint(UID)별·Pod UID별로 기억한다. 조정이 동시에 돌므로 잠금으로 지킨다.
// 메모리에만 있어 오퍼레이터가 재시작하면 한 번 더 나간다.
type restoreStuckNotified struct {
	mu   sync.Mutex
	last map[types.UID]map[types.UID]time.Time
}

// prune은 cp의 기록 중 current에 없는 Pod UID를 잊는다(풀렸거나 사라진 Pod). 다른 Checkpoint의 기록은 건드리지 않는다.
func (n *restoreStuckNotified) prune(cp types.UID, current map[types.UID]struct{}) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for u := range n.last[cp] {
		if _, ok := current[u]; !ok {
			delete(n.last[cp], u)
		}
	}
	if len(n.last[cp]) == 0 {
		delete(n.last, cp)
	}
}

// due는 cp의 uid에 지금 알려야 하는지 알려주고, 그렇다면 now를 기록한다.
func (n *restoreStuckNotified) due(cp, uid types.UID, now time.Time) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if t, ok := n.last[cp][uid]; ok && now.Sub(t) < restoreStuckNoticeInterval {
		return false
	}
	if n.last == nil {
		n.last = map[types.UID]map[types.UID]time.Time{}
	}
	if n.last[cp] == nil {
		n.last[cp] = map[types.UID]time.Time{}
	}
	n.last[cp][uid] = now
	return true
}

// pod가 알릴 대상(복원 Pod이고, Pending이며 Ready가 아니고, restoreReadyTimeout이 지났고, 기존 restoreStuck가 다루지 않는 대기)인지 알려주고
// 대기 이유(첫 waiting reason, 없으면 "Pending")를 돌려준다. restoreStuck 대상은 지우고 다시 복원하므로 여기서 제외한다.
func restoreStuckNoticeReason(pod *corev1.Pod, now time.Time) (string, bool) {
	if _, ours := pod.Annotations[restoreRefsAnnotation]; !ours || podReady(pod) || pod.Status.Phase != corev1.PodPending {
		return "", false
	}
	if now.Sub(pod.CreationTimestamp.Time) < restoreReadyTimeout || stuckContainer(pod) != "" {
		return "", false
	}
	for _, s := range pod.Status.ContainerStatuses {
		if s.State.Waiting != nil && s.State.Waiting.Reason != "" {
			return s.State.Waiting.Reason, true
		}
	}
	return "Pending", true
}

// pod의 Warning 이벤트 중 가장 최근 것을 돌려준다. 없으면 nil.
func latestWarning(items []corev1.Event) *corev1.Event {
	var best *corev1.Event
	var bestAt time.Time
	for i := range items {
		e := &items[i]
		if e.Type != corev1.EventTypeWarning {
			continue
		}
		at := e.LastTimestamp.Time
		if at.IsZero() {
			at = e.EventTime.Time
		}
		if at.IsZero() {
			at = e.CreationTimestamp.Time
		}
		if best == nil || at.After(bestAt) {
			best, bestAt = e, at
		}
	}
	return best
}

// kubelet 문장을 그대로 쓰되 max룬에서 자른다.
func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}

// 이벤트 문구. detail이 nil이면 Pod 이벤트를 못 읽었거나 없는 경우다.
func restoreStuckMessage(pod *corev1.Pod, waiting string, age time.Duration, detail *corev1.Event) string {
	head := fmt.Sprintf("Restore Pod '%s' is stuck in %s after %s.", pod.Name, waiting, age.Round(time.Second))
	if detail == nil {
		return head + fmt.Sprintf(" See 'kubectl describe pod %s -n %s'.", pod.Name, pod.Namespace)
	}
	return head + fmt.Sprintf(" Reason: %s. %s", detail.Reason, truncateRunes(detail.Message, restoreStuckDetailMax))
}

// 복원 Pod가 restoreReadyTimeout을 넘겨 ContainerCreating 등에서 멈춰 있으면 Checkpoint에 Warning 이벤트 RestoreStuck을 낸다(알림 전용:
// 재복원·백오프·restoreStuckReasons는 그대로). Pod UID당 restoreStuckNoticeInterval마다 한 번이며 kubelet의 최신 Warning 문장을 그대로 붙인다.
func (r *CheckpointReconciler) noteRestoreStuck(ctx context.Context, cp *checkpointv1alpha1.Checkpoint, pods []corev1.Pod) {
	now := timeNow()
	type stuck struct {
		pod     *corev1.Pod
		waiting string
	}
	var found []stuck
	current := map[types.UID]struct{}{}
	for i := range pods {
		if waiting, ok := restoreStuckNoticeReason(&pods[i], now); ok {
			found = append(found, stuck{&pods[i], waiting})
			current[pods[i].UID] = struct{}{}
		}
	}
	r.restoreStuckNotified.prune(cp.UID, current) // 대상이 없으면 current가 비어 이 Checkpoint의 기록이 정리된다
	for _, s := range found {
		if !r.restoreStuckNotified.due(cp.UID, s.pod.UID, now) {
			continue
		}
		r.event(cp, corev1.EventTypeWarning, "RestoreStuck", "Restore", "%s",
			restoreStuckMessage(s.pod, s.waiting, now.Sub(s.pod.CreationTimestamp.Time), r.podWarning(ctx, s.pod)))
	}
}

// 복원 Pod의 최신 Warning 이벤트를 읽는다. 조회는 그 Pod의 네임스페이스와 involvedObject.uid 필드 셀렉터로만 좁힌다.
// RBAC은 UID나 필드 셀렉터를 강제하지 못하므로(core events list는 전 네임스페이스 읽기 권한) 이 제한은 코드가 지킨다. 읽지 못하면 nil이라 일반 문구로 대체한다.
func (r *CheckpointReconciler) podWarning(ctx context.Context, pod *corev1.Pod) *corev1.Event {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	var list corev1.EventList
	if err := reader.List(ctx, &list, client.InNamespace(pod.Namespace),
		client.MatchingFieldsSelector{Selector: fields.OneTermEqualSelector("involvedObject.uid", string(pod.UID))}); err != nil {
		logf.FromContext(ctx).Error(err, "Reading events of the stuck restore Pod", "pod", pod.Namespace+"/"+pod.Name)
		return nil
	}
	return latestWarning(list.Items)
}
