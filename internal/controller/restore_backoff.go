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
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	checkpointv1alpha1 "github.com/cjh2625/checkpoint-operator/api/v1alpha1"
)

// 복원된 Pod가 죽은 직후 곧바로 다시 복원하면, 매번 죽는 Pod는 빠른 루프로 복원만 반복한다. kubelet의 crash-loop 백오프처럼,
// restoreHealthyPeriod 동안 Ready를 유지하지 못한 복원 Pod가 연속될 때마다 다음 복원 전 대기를 두 배로 늘린다(reconcileErrorBaseDelay에서 reconcileErrorMaxDelay까지, 복원 횟수 제한은 없다).
// 횟수는 status에 있어 재시작한 오퍼레이터도 백오프를 이어 간다(에러를 돌려주는 방식은 쓸 수 없다: 조정이 한 번 성공하면 controller-runtime이 그 키의 백오프를 잊는데 복원은 조정 여러 번에 걸친다).
const (
	restoreHealthyPeriod = 10 * time.Minute

	// 연속 두 번째 실패부터 True인 조건 이름.
	restoreFailingConditionType = "RestoreFailing"
	restoreFailingThreshold     = 2
)

// 연속 n번 실패한 뒤 다음 복원까지의 대기 시간.
func restoreDelay(n int32) time.Duration {
	d := time.Duration(0)
	if n > 0 {
		d = reconcileErrorBaseDelay
		for i := int32(1); i < n && d < reconcileErrorMaxDelay; i++ {
			d *= 2
		}
	}
	return min(d, reconcileErrorMaxDelay)
}

// 다음 복원을 시작할 수 있는 시각: 마지막 복원 + 연속 실패의 restoreDelay(없으면 zero time).
func nextRestoreTime(st *checkpointv1alpha1.CheckpointStatus) time.Time {
	if st.ConsecutiveRestoreFailures == 0 || st.LastRestoreTime == nil {
		return time.Time{}
	}
	return st.LastRestoreTime.Add(restoreDelay(st.ConsecutiveRestoreFailures))
}

// 가장 최근에 복원된 Pod가 그 복원 뒤 Ready가 되었고 지금까지 restoreHealthyPeriod만큼 유지됐는지 알려준다.
func restoreProven(st *checkpointv1alpha1.CheckpointStatus, now time.Time) bool {
	return st.LastRestoreTime != nil && st.LastRestoreReadyTime != nil &&
		!st.LastRestoreReadyTime.Before(st.LastRestoreTime) &&
		now.Sub(st.LastRestoreReadyTime.Time) >= restoreHealthyPeriod
}

// 복원된 Pod가 안정을 증명하면 실패 횟수를 0으로 되돌린다. 대상 Pod가 정상일 때 호출하며 status 저장은 호출한 쪽이 한다.
func (r *CheckpointReconciler) noteRestoreHealthy(cp *checkpointv1alpha1.Checkpoint, now time.Time) {
	if cp.Status.ConsecutiveRestoreFailures == 0 || !restoreProven(&cp.Status, now) {
		return
	}
	cp.Status.ConsecutiveRestoreFailures = 0
	meta.SetStatusCondition(&cp.Status.Conditions, metav1.Condition{
		Type: restoreFailingConditionType, Status: metav1.ConditionFalse, Reason: "RestoreHealthy",
		Message: fmt.Sprintf("restored Pod has been Ready for %s", restoreHealthyPeriod),
	})
}

// 장애가 감지될 때 호출한다. 안정을 증명하기 전에 복원된 Pod가 실패한 경우만 횟수에 센다(nextRestoreTime 참고).
// 한 번도 복원된 적 없는 Pod나 이미 증명한 Pod의 실패는 세지 않는다. status 저장은 호출한 쪽이 한다.
func (r *CheckpointReconciler) noteRestoreFailure(cp *checkpointv1alpha1.Checkpoint, now time.Time) {
	st := &cp.Status
	if st.LastRestoreTime == nil || restoreProven(st, now) {
		st.ConsecutiveRestoreFailures = 0
		return
	}
	st.ConsecutiveRestoreFailures++
	next := nextRestoreTime(st)
	r.event(cp, corev1.EventTypeWarning, "RestoreFailedAgain", "Restore",
		"restored Pod failed before staying Ready for %s (%d in a row); next restore %s after the last one, at %s",
		restoreHealthyPeriod, st.ConsecutiveRestoreFailures, restoreDelay(st.ConsecutiveRestoreFailures), next.Format(time.RFC3339))
	if st.ConsecutiveRestoreFailures >= restoreFailingThreshold {
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{
			Type: restoreFailingConditionType, Status: metav1.ConditionTrue, Reason: "RestoresFailing",
			Message: fmt.Sprintf("%d restored Pods in a row failed before staying Ready for %s; next restore at %s",
				st.ConsecutiveRestoreFailures, restoreHealthyPeriod, next.Format(time.RFC3339)),
		})
	}
}
