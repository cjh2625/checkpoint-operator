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
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	checkpointv1alpha1 "github.com/cjh2625/checkpoint-operator/api/v1alpha1"
	"github.com/cjh2625/checkpoint-operator/internal/restartpolicy"
)

// 대상 Pod 중 restartPolicy가 Never가 아닌 것이 있으면 True. 그런 Pod는 컨테이너만 죽으면 kubelet이 제자리에서 재시작해 Pod가 Running으로 남으므로
// 장애로 감지되지 않는다(Pod를 지우면 복원은 된다). 거부나 복원 로직 변경 없이 알리기만 한다. 없어지면 False로 내린다.
const unsupportedRestartPolicyConditionType = "UnsupportedRestartPolicy"

// 이벤트를 이미 낸 Pod UID를 Checkpoint(UID)별로 기억한다. 조정이 동시에 돌므로(MaxConcurrentReconciles) 잠금으로 지킨다.
// 메모리에만 있어 오퍼레이터가 재시작하면 같은 Pod에 한 번 더 나간다(조건은 status에 남는다).
type restartPolicyWarned struct {
	mu   sync.Mutex
	seen map[types.UID]map[types.UID]struct{}
}

// fresh는 cp의 offenders 중 아직 이벤트를 내지 않은 Pod를 돌려주고, 기억을 지금 offenders로 바꾼다(사라진 Pod는 잊는다).
func (w *restartPolicyWarned) fresh(cp types.UID, offenders []corev1.Pod) []corev1.Pod {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.seen == nil {
		w.seen = map[types.UID]map[types.UID]struct{}{}
	}
	prev := w.seen[cp]
	cur := make(map[types.UID]struct{}, len(offenders))
	var fresh []corev1.Pod
	for _, p := range offenders {
		cur[p.UID] = struct{}{}
		if _, ok := prev[p.UID]; !ok {
			fresh = append(fresh, p)
		}
	}
	if len(cur) == 0 {
		delete(w.seen, cp)
	} else {
		w.seen[cp] = cur
	}
	return fresh
}

// pods를 보고 UnsupportedRestartPolicy 조건을 갱신하고(status 저장은 호출한 쪽) 새로 보이는 Pod가 있으면 Warning 이벤트를 낸다.
// 새 Pod가 여럿이면 이벤트는 하나로 묶는다. 대상 판정과 문구는 웹훅과 같은 restartpolicy 패키지를 쓴다.
func (r *CheckpointReconciler) noteRestartPolicy(cp *checkpointv1alpha1.Checkpoint, pods []corev1.Pod) {
	offenders := restartpolicy.Offenders(pods)
	fresh := r.restartPolicyWarned.fresh(cp.UID, offenders)

	if len(offenders) == 0 {
		if meta.IsStatusConditionTrue(cp.Status.Conditions, unsupportedRestartPolicyConditionType) {
			meta.SetStatusCondition(&cp.Status.Conditions, metav1.Condition{
				Type: unsupportedRestartPolicyConditionType, Status: metav1.ConditionFalse, Reason: "RestartPolicyNever",
				Message: "no target Pod has a restartPolicy other than Never",
			})
		}
		return
	}

	meta.SetStatusCondition(&cp.Status.Conditions, metav1.Condition{
		Type: unsupportedRestartPolicyConditionType, Status: metav1.ConditionTrue, Reason: "RestartPolicyNotNever",
		Message: strings.Join(restartpolicy.Messages(offenders), " "),
	})
	if len(fresh) == 0 {
		return
	}
	note := restartpolicy.Message(fresh[0].Name, restartpolicy.Policy(&fresh[0]))
	if len(fresh) > 1 {
		note += fmt.Sprintf(" (and %d more target Pods)", len(fresh)-1)
	}
	r.event(cp, corev1.EventTypeWarning, "UnsupportedRestartPolicy", "Monitor", "%s", note)
}
