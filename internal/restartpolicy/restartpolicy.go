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

// Package restartpolicy는 대상 Pod의 restartPolicy가 Never가 아닐 때 보여 주는 경고의 판정과 문구를 한곳에 둔다.
// 컨트롤러(조건·이벤트)와 웹훅(kubectl 경고)이 같은 규칙과 문구를 써야 하는데, 웹훅 패키지는 컨트롤러를 import하지 않으므로(containerd 의존) 별도 패키지로 뺐다.
package restartpolicy

import (
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MaxListed는 한 경고 묶음에 Pod를 이름으로 나열하는 최대 개수다. 넘는 Pod는 "and N more" 한 줄로 줄인다.
const MaxListed = 5

// Excluded는 경고 대상이 아닌 Pod인지 알려준다: 삭제 중이거나 이미 끝났거나(Succeeded·Failed), 컨트롤러(Deployment·Job 등)가 만든 Pod.
// 컨트롤러가 만든 Pod는 restartPolicy를 Pod에서 못 바꾸므로(예: Deployment는 Always 강제) "Never로 바꾸라"는 안내가 맞지 않다.
// 복원 Pod는 buildRestorePod가 Never로 강제하므로 여기서 따로 거를 필요가 없다.
func Excluded(pod *corev1.Pod) bool {
	if pod.DeletionTimestamp != nil {
		return true
	}
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return true
	}
	return metav1.GetControllerOf(pod) != nil
}

// Policy는 pod의 실효 restartPolicy를 돌려준다. 비어 있으면 API 서버 기본값인 Always다.
func Policy(pod *corev1.Pod) corev1.RestartPolicy {
	if pod.Spec.RestartPolicy == "" {
		return corev1.RestartPolicyAlways
	}
	return pod.Spec.RestartPolicy
}

// Offender는 pod가 경고 대상(Excluded가 아니고 restartPolicy가 Never가 아님)인지 알려준다.
func Offender(pod *corev1.Pod) bool {
	return !Excluded(pod) && Policy(pod) != corev1.RestartPolicyNever
}

// Offenders는 pods 중 경고 대상을 이름순으로 돌려준다.
func Offenders(pods []corev1.Pod) []corev1.Pod {
	var out []corev1.Pod
	for i := range pods {
		if Offender(&pods[i]) {
			out = append(out, pods[i])
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Message는 Pod 하나에 대한 경고 문구다(컨트롤러 이벤트·조건과 웹훅 경고가 모두 이 문구를 쓴다).
func Message(podName string, policy corev1.RestartPolicy) string {
	return fmt.Sprintf("Target Pod '%s' has restartPolicy %s. If only a container dies, the Pod keeps running and is not restored "+
		"(deleting the Pod is still restored). Set restartPolicy: Never.", podName, policy)
}

// MessageWithCheckpoints는 Pod 생성 시점 경고용으로 Message 뒤에 이 Pod를 대상으로 삼는 Checkpoint 이름을 덧붙인다.
func MessageWithCheckpoints(podName string, policy corev1.RestartPolicy, checkpoints []string) string {
	return fmt.Sprintf("%s (selected by Checkpoint %s)", Message(podName, policy), strings.Join(quoteAll(checkpoints), ", "))
}

// Messages는 offenders(이름순)의 문구를 최대 MaxListed개까지 나열하고, 넘으면 개수를 알리는 한 줄을 덧붙인다.
func Messages(offenders []corev1.Pod) []string {
	var out []string
	for i := range offenders {
		if i == MaxListed {
			out = append(out, fmt.Sprintf("... and %d more target Pods have a restartPolicy other than Never.", len(offenders)-MaxListed))
			break
		}
		out = append(out, Message(offenders[i].Name, Policy(&offenders[i])))
	}
	return out
}

func quoteAll(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = "'" + n + "'"
	}
	return out
}
