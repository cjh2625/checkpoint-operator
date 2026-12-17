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
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	checkpointv1alpha1 "github.com/cjh2625/checkpoint-operator/api/v1alpha1"
	"github.com/cjh2625/checkpoint-operator/internal/restartpolicy"
)

// Checkpoint를 만들거나 고칠 때, 셀렉터에 맞는 같은 네임스페이스 Pod 중 restartPolicy가 Never가 아닌 것이 있으면 kubectl에 경고를 보여 준다.
// 안내 전용이다: 어떤 경우에도 요청을 거부하지 않고(오류·셀렉터 문제는 조용히 통과), failurePolicy도 Ignore다(config/webhook/manifests.yaml).
type CheckpointRestartPolicyWarner struct {
	Client client.Reader
}

var _ admission.Validator[*checkpointv1alpha1.Checkpoint] = &CheckpointRestartPolicyWarner{}

// admission.Validator를 구현한다.
func (w *CheckpointRestartPolicyWarner) ValidateCreate(ctx context.Context, cp *checkpointv1alpha1.Checkpoint) (admission.Warnings, error) {
	return w.warnings(ctx, cp), nil
}

// admission.Validator를 구현한다. 삭제 중인 CR의 갱신(finalizer 제거 등)에는 경고하지 않는다.
func (w *CheckpointRestartPolicyWarner) ValidateUpdate(ctx context.Context, _, cp *checkpointv1alpha1.Checkpoint) (admission.Warnings, error) {
	if cp.DeletionTimestamp != nil {
		return nil, nil
	}
	return w.warnings(ctx, cp), nil
}

// admission.Validator를 구현한다.
func (w *CheckpointRestartPolicyWarner) ValidateDelete(context.Context, *checkpointv1alpha1.Checkpoint) (admission.Warnings, error) {
	return nil, nil
}

// cp의 셀렉터에 맞는 Pod 중 경고 대상마다 문구를 만든다. 셀렉터를 못 읽거나 Pod 목록이 실패하면 로그만 남기고 경고 없이 통과시킨다.
func (w *CheckpointRestartPolicyWarner) warnings(ctx context.Context, cp *checkpointv1alpha1.Checkpoint) admission.Warnings {
	selector, err := metav1.LabelSelectorAsSelector(&cp.Spec.TargetPodSelector)
	if err != nil {
		return nil
	}
	var pods corev1.PodList
	if err := w.Client.List(ctx, &pods, client.InNamespace(cp.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		logf.FromContext(ctx).Error(err, "Listing target Pods for the restartPolicy warning", "checkpoint", cp.Namespace+"/"+cp.Name)
		return nil
	}
	return restartpolicy.Messages(restartpolicy.Offenders(pods.Items))
}
