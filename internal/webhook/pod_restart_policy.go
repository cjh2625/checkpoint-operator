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

package webhook

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	checkpointv1alpha1 "github.com/cjh2625/checkpoint-operator/api/v1alpha1"
	"github.com/cjh2625/checkpoint-operator/internal/restartpolicy"
)

// Pod가 만들어질 때(Checkpoint가 먼저 있는 순서), restartPolicy가 Never가 아닌데 어떤 Checkpoint의 셀렉터에 맞으면 kubectl에 경고를 보여 준다.
// PodRestoreGuard(보안 경계, Fail)와 별개의 웹훅이다: 안내 전용이라 거부하지 않고, 오류·셀렉터 문제는 조용히 통과시키며 failurePolicy도 Ignore다.
// 모든 Pod 생성이 거치므로 싼 검사(restartPolicy, 컨트롤러가 만든 Pod)를 먼저 하고, Checkpoint 목록은 이미 도는 캐시에서 읽는다.
type PodRestartPolicyWarner struct {
	Client client.Reader
}

var _ admission.Validator[*corev1.Pod] = &PodRestartPolicyWarner{}

// admission.Validator를 구현한다.
func (w *PodRestartPolicyWarner) ValidateCreate(ctx context.Context, pod *corev1.Pod) (admission.Warnings, error) {
	if !restartpolicy.Offender(pod) {
		return nil, nil
	}
	var list checkpointv1alpha1.CheckpointList
	if err := w.Client.List(ctx, &list, client.InNamespace(pod.Namespace)); err != nil {
		logf.FromContext(ctx).Error(err, "Listing Checkpoints for the restartPolicy warning", "namespace", pod.Namespace)
		return nil, nil
	}
	var names []string
	for i := range list.Items {
		selector, err := metav1.LabelSelectorAsSelector(&list.Items[i].Spec.TargetPodSelector)
		if err != nil || !selector.Matches(labels.Set(pod.Labels)) {
			continue
		}
		names = append(names, list.Items[i].Name)
	}
	if len(names) == 0 {
		return nil, nil
	}
	return admission.Warnings{restartpolicy.MessageWithCheckpoints(podDisplayName(pod), restartpolicy.Policy(pod), names)}, nil
}

// 갱신과 삭제는 다루지 않는다: 만들 때 한 번만 알린다.
func (w *PodRestartPolicyWarner) ValidateUpdate(context.Context, *corev1.Pod, *corev1.Pod) (admission.Warnings, error) {
	return nil, nil
}

// admission.Validator를 구현한다.
func (w *PodRestartPolicyWarner) ValidateDelete(context.Context, *corev1.Pod) (admission.Warnings, error) {
	return nil, nil
}

// generateName으로 만드는 Pod는 어드미션 시점에 이름이 아직 없으므로 "<generateName>*"로 보여 준다.
func podDisplayName(pod *corev1.Pod) string {
	if pod.Name == "" && pod.GenerateName != "" {
		return pod.GenerateName + "*"
	}
	return pod.Name
}
