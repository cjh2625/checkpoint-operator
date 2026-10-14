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
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	checkpointv1alpha1 "github.com/cjh2625/checkpoint-operator/api/v1alpha1"
)

// 삭제 중인 CR이 가진 체크포인트를 모두 지운 뒤 CR을 놓아준다. 실패는 에러로 돌려줘 평소 백오프로 다시 시도하고,
// 정리가 성공할 때까지 finalizer를 유지한다.
func (r *CheckpointReconciler) reconcileDelete(ctx context.Context, cp *checkpointv1alpha1.Checkpoint) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(cp, cleanupFinalizer) {
		return ctrl.Result{}, nil
	}
	if wait, err := r.restoreInFlight(ctx, cp); err != nil {
		return ctrl.Result{}, err
	} else if wait {
		return ctrl.Result{RequeueAfter: restoreReadyPollInterval}, nil
	}

	key := types.NamespacedName{Namespace: cp.Namespace, Name: cp.Name}
	if pc := r.commits.abandon(key); pc != nil {
		// 압축은 끝났지만 현재 체크포인트가 되지 못한 것: 다른 곳이 지우지 않는다(에러 때는 고루틴이 이미 지웠다).
		if pc.err == nil {
			for _, c := range pc.result.Containers {
				if err := r.Checkpointer.DeleteCheckpoint(ctx, c.Ref); err != nil {
					return ctrl.Result{}, fmt.Errorf("deleting uncommitted checkpoint %s: %w", c.Ref, err)
				}
			}
		}
		r.commits.remove(key)
	}

	seen := make(map[string]bool)
	deleted := 0
	for _, set := range [][]checkpointv1alpha1.ContainerCheckpointRef{cp.Status.ContainerCheckpoints, cp.Status.RestoredFrom} {
		for _, c := range set {
			if seen[c.Ref] {
				continue
			}
			seen[c.Ref] = true
			if err := r.Checkpointer.DeleteCheckpoint(ctx, c.Ref); err != nil {
				return ctrl.Result{}, fmt.Errorf("deleting checkpoint %s: %w", c.Ref, err)
			}
			deleted++
		}
	}
	logf.FromContext(ctx).Info("cleanup", "checkpointedName", cp.Name, "namespace", cp.Namespace, "deletedRefs", deleted)
	return ctrl.Result{}, r.removeCleanupFinalizer(ctx, cp)
}

// 이 컨트롤러가 만든 복원 Pod가 아직 시작 중인지 알려준다: containerd가 지금 체크포인트를 읽고 있을 수 있다.
// Pod는 만들었지만 단계 변경을 저장하기 전인 경우를 위해 Restoring도 포함한다.
func (r *CheckpointReconciler) restoreInFlight(ctx context.Context, cp *checkpointv1alpha1.Checkpoint) (bool, error) {
	if cp.Status.Phase != checkpointv1alpha1.PhaseRestoring && cp.Status.Phase != checkpointv1alpha1.PhaseRestored {
		return false, nil
	}
	pod := &corev1.Pod{}
	err := r.Get(ctx, client.ObjectKey{Namespace: cp.Status.PodNamespace, Name: cp.Status.PodName}, pod)
	switch {
	case apierrors.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, err
	}
	if _, ours := pod.Annotations[restoreRefsAnnotation]; !ours {
		return false, nil
	}
	if pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded || podReady(pod) {
		return false, nil
	}
	return time.Since(pod.CreationTimestamp.Time) < restoreReadyTimeout, nil
}

func (r *CheckpointReconciler) removeCleanupFinalizer(ctx context.Context, cp *checkpointv1alpha1.Checkpoint) error {
	if !controllerutil.ContainsFinalizer(cp, cleanupFinalizer) {
		return nil
	}
	patch := client.MergeFrom(cp.DeepCopy())
	controllerutil.RemoveFinalizer(cp, cleanupFinalizer)
	return client.IgnoreNotFound(r.Patch(ctx, cp, patch))
}
