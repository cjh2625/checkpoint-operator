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

// Package webhook은 쿠버네티스 RBAC이 막지 못하는 이 프로젝트의 신뢰 경계 하나를 지킨다: checkpoint.example.com/restore-refs 애너테이션이다.
// containerd 복원 패치(hack/containerd-restore-patch)는 이 애너테이션 값을 무조건 믿고 어느 체크포인트 이미지로 컨테이너를 되살릴지 정한다. RBAC은 Pod를 만들고 고칠 수 있는지만 정할 뿐 어떤 애너테이션 값을 쓸 수 있는지는 모른다.
// 웹훅이 없으면 같은 네임스페이스의 Pod 작성자가 Checkpoint status에서 알아낸 다른 워크로드의 체크포인트 ref를 자기 Pod에 달아, 그 프로세스 메모리를 자기 컨테이너로 되살릴 수 있다.
package webhook

import (
	"context"
	"encoding/json"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	checkpointv1alpha1 "github.com/cjh2625/checkpoint-operator/api/v1alpha1"
)

const (
	// controller 패키지의 같은 이름 상수와 정확히 같아야 한다. 컨트롤러를 import하지 않는 것은 이 웹훅의 의존을 api/v1alpha1로 한정하기 위해서다(컨트롤러 패키지는 containerd 클라이언트까지 끌어온다).
	restoreRefsAnnotation = "checkpoint.example.com/restore-refs"

	// restoreRefsAnnotation을 추가·변경·삭제할 수 있는 유일한 신원. config/manager/manager.yaml의 serviceAccountName(pco-system 네임스페이스의 pco-controller-manager)이 API 서버에 보이는 이름이다.
	operatorServiceAccountUsername = "system:serviceaccount:pco-system:pco-controller-manager"
)

// 코어 v1 Pod용 ValidatingWebhook. 무엇을 막는지는 패키지 설명 참고.
type PodRestoreGuard struct {
	Client client.Client
}

var _ admission.Validator[*corev1.Pod] = &PodRestoreGuard{}

// admission.Validator를 구현한다.
func (g *PodRestoreGuard) ValidateCreate(ctx context.Context, pod *corev1.Pod) (admission.Warnings, error) {
	return nil, g.validate(ctx, nil, pod)
}

// admission.Validator를 구현한다.
func (g *PodRestoreGuard) ValidateUpdate(ctx context.Context, oldPod, newPod *corev1.Pod) (admission.Warnings, error) {
	return nil, g.validate(ctx, oldPod, newPod)
}

// Pod 삭제로는 원래 얻을 수 없던 복원을 얻을 수 없으므로 지킬 것이 없다.
func (g *PodRestoreGuard) ValidateDelete(ctx context.Context, pod *corev1.Pod) (admission.Warnings, error) {
	return nil, nil
}

// ValidateCreate(oldPod == nil)와 ValidateUpdate가 함께 쓴다.
// 1단계(신원): restoreRefsAnnotation이 추가·변경·삭제되려 하면 요청자가 operatorServiceAccountUsername이어야 한다. 애너테이션이 그대로인 갱신(예: 레이블만 패치)은 건드리지 않아 일반 Pod 갱신은 그대로 동작한다.
// 2단계(소유, 방어 심화): 신원이 맞으면 애너테이션의 각 ref를 같은 네임스페이스의 모든 Checkpoint와 대조한다. 외부 공격이 아니라 오퍼레이터 코드의 실수(ref가 엉뚱한 대상에 붙는 경우)를 잡는다. 소유의 의미는 checkOwnership 참고(Pod UID 비교가 아니다).
func (g *PodRestoreGuard) validate(ctx context.Context, oldPod, newPod *corev1.Pod) error {
	var oldVal string
	var oldOK bool
	if oldPod != nil {
		oldVal, oldOK = oldPod.Annotations[restoreRefsAnnotation]
	}
	newVal, newOK := newPod.Annotations[restoreRefsAnnotation]

	if oldOK == newOK && oldVal == newVal {
		return nil // 변경 없음(양쪽 모두 없는 경우 포함)
	}

	req, err := admission.RequestFromContext(ctx)
	if err != nil {
		return fmt.Errorf("resolving admission request: %w", err)
	}
	if req.UserInfo.Username != operatorServiceAccountUsername {
		return apierrors.NewForbidden(
			schema.GroupResource{Resource: "pods"},
			newPod.Name,
			fmt.Errorf("%s may only be set, changed, or removed by %s", restoreRefsAnnotation, operatorServiceAccountUsername),
		)
	}

	if !newOK {
		return nil // 애너테이션 삭제 중이라 소유 확인할 것이 없다
	}
	return g.checkOwnership(ctx, newPod, newVal)
}

// rawRefs(restore-refs 애너테이션의 JSON 값)의 모든 ref가 pod와 같은 네임스페이스의 Checkpoint 소유이고, 그 Checkpoint의 targetPodSelector가 pod 레이블과 맞는지 확인한다. 아니면 에러.
// Pod UID나 이름을 Checkpoint status의 podUID/podName과 비교하지 않는다: 복원 Pod는 원본이 이미 사라진 뒤 만든 새 Pod(UID는 어드미션 뒤에 부여)라 UID로 비교하면 정상 복원이 전부 거부된다.
// targetPodSelector는 이 Pod가 이 Checkpoint 소속임을 이미 뜻하는 관계이고, buildRestorePod가 원본 레이블을 그대로 복사하므로 정상 복원 Pod는 자기 셀렉터에 자연히 맞는다.
func (g *PodRestoreGuard) checkOwnership(ctx context.Context, pod *corev1.Pod, rawRefs string) error {
	var refs map[string]string
	if err := json.Unmarshal([]byte(rawRefs), &refs); err != nil {
		return fmt.Errorf("decoding %s: %w", restoreRefsAnnotation, err)
	}

	var cpList checkpointv1alpha1.CheckpointList
	if err := g.Client.List(ctx, &cpList, client.InNamespace(pod.Namespace)); err != nil {
		return fmt.Errorf("listing Checkpoint resources in namespace %s: %w", pod.Namespace, err)
	}

	for containerName, ref := range refs {
		owner := findOwningCheckpoint(cpList.Items, ref)
		if owner == nil {
			return fmt.Errorf("restore ref %q (container %q) does not belong to any Checkpoint resource in namespace %q", ref, containerName, pod.Namespace)
		}
		selector, err := metav1.LabelSelectorAsSelector(&owner.Spec.TargetPodSelector)
		if err != nil {
			return fmt.Errorf("Checkpoint %s has an invalid targetPodSelector: %w", owner.Name, err)
		}
		if !selector.Matches(labels.Set(pod.Labels)) {
			return fmt.Errorf("pod %s/%s's labels do not match Checkpoint %s's targetPodSelector, but its restore ref %q is being used anyway", pod.Namespace, pod.Name, owner.Name, ref)
		}
	}
	return nil
}

// status.containerCheckpoints에 ref가 기록된 Checkpoint를 돌려준다. 없으면 nil.
func findOwningCheckpoint(items []checkpointv1alpha1.Checkpoint, ref string) *checkpointv1alpha1.Checkpoint {
	for i := range items {
		for _, c := range items[i].Status.ContainerCheckpoints {
			if c.Ref == ref {
				return &items[i]
			}
		}
	}
	return nil
}
