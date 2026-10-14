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
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	checkpointv1alpha1 "github.com/cjh2625/checkpoint-operator/api/v1alpha1"
)

// 모든 대상 Pod가 성공적으로 끝나면(phase Succeeded) True. 체크포인트를 멈추고, 이후 Pod가 사라져도(예: Job TTL) 장애로 보지 않는다.
// 복원하면 끝난 일을 되살리게 되기 때문이다. 끝나지 않은 Pod가 다시 맞으면 해제된다.
const targetCompletedConditionType = "TargetCompleted"

// 대상 Pod가 있고 모두 성공적으로 끝났는지 알려준다.
func allSucceeded(pods []corev1.Pod) bool {
	for _, p := range pods {
		if p.Status.Phase != corev1.PodSucceeded {
			return false
		}
	}
	return len(pods) > 0
}

// cp의 대상이 끝났는지 알려준다(targetCompletedConditionType 참고).
func targetCompleted(cp *checkpointv1alpha1.Checkpoint) bool {
	return meta.IsStatusConditionTrue(cp.Status.Conditions, targetCompletedConditionType)
}

// pods를 보고 TargetCompleted를 갱신하고(status 저장은 호출한 쪽) 대상이 지금 끝났는지 알려준다.
func (r *CheckpointReconciler) noteTargetCompletion(cp *checkpointv1alpha1.Checkpoint, pods []corev1.Pod) bool {
	switch {
	case allSucceeded(pods):
		names := make([]string, len(pods))
		for i, p := range pods {
			names[i] = fmt.Sprintf("%s/%s (%s)", p.Namespace, p.Name, p.UID)
		}
		if meta.SetStatusCondition(&cp.Status.Conditions, metav1.Condition{
			Type: targetCompletedConditionType, Status: metav1.ConditionTrue, Reason: "PodSucceeded",
			Message: "target Pods finished successfully; checkpointing stopped, no restore: " + strings.Join(names, ", "),
		}) {
			r.event(cp, corev1.EventTypeNormal, "TargetCompleted", "Monitor",
				"target Pods finished successfully; no more checkpoints or restores")
		}
		return true
	case len(pods) > 0 && targetCompleted(cp):
		meta.SetStatusCondition(&cp.Status.Conditions, metav1.Condition{
			Type: targetCompletedConditionType, Status: metav1.ConditionFalse, Reason: "TargetRunning",
			Message: "a target Pod that has not finished matches again",
		})
	}
	return targetCompleted(cp)
}
