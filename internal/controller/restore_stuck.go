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
)

// timeNow는 time.Now다. 테스트는 Pod의 creationTimestamp를 과거로 바꿀 수 없어서, restoreReadyTimeout을 기다리는 대신 이 값을 앞당긴다.
var timeNow = time.Now

// kubelet이 생성·시작에 실패한 컨테이너를 계속 재시도할 때 보이는 waiting 이유. 예: CRIU 복원이 실패한 복원 컨테이너는 restartPolicy가 Never여도
// RunContainerError로 무한 재시도된다. 그런 Pod는 Failed가 되지 않고 Pending(다른 컨테이너는 Running)에 머문다.
// 이미지 pull(ErrImagePull, ImagePullBackOff)과 ContainerCreating은 느린 것이지 고장이 아니므로 제외한다.
var restoreStuckReasons = map[string]bool{
	"RunContainerError":    true,
	"CreateContainerError": true,
	"CrashLoopBackOff":     true,
}

// pod가 복원된 Pod이고, restoreReadyTimeout이 지나도 Ready가 아니며 컨테이너가 restoreStuckReasons 중 하나로 대기 중인지 알려준다.
// 그러면 Failed Pod처럼 장애로 보고 지운 뒤 백오프 후 다시 복원한다(restore_backoff.go). 컨테이너를 만들거나 이미지를 받는 중인 느린 복원은 그대로 둔다.
func restoreStuck(pod *corev1.Pod, now time.Time) bool {
	if _, ours := pod.Annotations[restoreRefsAnnotation]; !ours || podReady(pod) {
		return false
	}
	if pod.Status.Phase != corev1.PodPending && pod.Status.Phase != corev1.PodRunning {
		return false
	}
	return now.Sub(pod.CreationTimestamp.Time) >= restoreReadyTimeout && stuckContainer(pod) != ""
}

// restoreStuckReasons 중 하나로 대기 중인 첫 컨테이너를 "postgres (RunContainerError)" 형태로 돌려준다. 없으면 "".
func stuckContainer(pod *corev1.Pod) string {
	for _, s := range pod.Status.ContainerStatuses {
		if w := s.State.Waiting; w != nil && restoreStuckReasons[w.Reason] {
			return fmt.Sprintf("%s (%s)", s.Name, w.Reason)
		}
	}
	return ""
}
