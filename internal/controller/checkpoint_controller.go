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
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	checkpointv1alpha1 "github.com/cjh2625/checkpoint-operator/api/v1alpha1"
	"github.com/cjh2625/checkpoint-operator/internal/checkpoint"
)

// 컨테이너 이름 -> 복원할 containerd 체크포인트 이미지 참조(JSON)를 담는 애너테이션.
// 이 컨트롤러와 containerd 복원 패치(hack/containerd-restore-patch) 사이의 유일한 약속이라 양쪽 상수가 같아야 한다.
const restoreRefsAnnotation = "checkpoint.example.com/restore-refs"

// 삭제된 CR은 이 노드의 인스턴스가 체크포인트를 지울 때까지 남겨 둔다(reconcileDelete 참고).
const cleanupFinalizer = "checkpoint.example.com/cleanup"

const (
	// 대상 Pod가 아직 없을 때 다시 확인하는 간격.
	noTargetPodsPollInterval = 15 * time.Second

	// Monitoring이 Pod 장애를 확인하는 최대 간격. 체크포인트 주기가 길어도 장애는 바로 알아챈다.
	failureCheckPollInterval = 5 * time.Second

	// 주기 설정이 전혀 없을 때 쓰는 기본 체크포인트 주기.
	defaultCheckpointInterval = 10 * time.Minute

	// 연속 몇 번 실패해야 CheckpointFailing 조건을 켜는지. 한 번은 일시적일 수 있어 두 번으로 한다.
	// 관찰용일 뿐이며 시도는 주기마다 계속된다.
	checkpointFailingThreshold = 2

	// 연속 실패가 기준에 닿으면 True, 다음 성공 때 False가 되는 조건 이름.
	checkpointFailingConditionType = "CheckpointFailing"

	// 복원된 Pod의 Ready를 다시 확인하는 간격.
	restoreReadyPollInterval = 1 * time.Second

	// 복원된 Pod가 Ready가 되기를 기다리는 최대 시간. 넘으면 Monitoring으로 돌아가며, 그래도 비정상이면 다시 복원한다.
	restoreReadyTimeout = 2 * time.Minute
)

// CheckpointReconciler는 Checkpoint 리소스를 조정한다.
type CheckpointReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	Checkpointer checkpoint.Checkpointer

	// CR에 쿠버네티스 이벤트를 남긴다(nil이면 안 남김, 테스트용).
	Recorder events.EventRecorder

	// Node를 캐시 없이 읽어 RBAC을 nodes get으로 줄인다. nil이면 Client를 쓴다.
	APIReader client.Reader

	// 이 인스턴스가 동시에 조정하는 Checkpoint 수(<=0이면 기본 1). 체크포인트는 멈춘 동안 워커를 붙잡으므로
	// 워커가 1개면 그동안 같은 노드의 다른 Pod 장애를 알아채지 못한다.
	MaxConcurrentReconciles int

	// Pod가 재개된 뒤에도 볼륨 압축이 진행 중인 체크포인트를 추적한다. commitEvents는 압축이 끝나면
	// CR을 다시 조정 대기열에 넣는다(매니저 밖이면 nil).
	commits      commitTracker
	commitEvents chan event.GenericEvent

	// restartPolicy가 Never가 아닌 대상 Pod를 이미 이벤트로 알린 기록(restart_policy.go).
	restartPolicyWarned restartPolicyWarned

	// 멈춘 복원 Pod를 RestoreStuck 이벤트로 알린 시각(restore_stuck_notice.go).
	restoreStuckNotified restoreStuckNotified
}

// +kubebuilder:rbac:groups=checkpoint.example.com,resources=checkpoints,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=checkpoint.example.com,resources=checkpoints/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=checkpoint.example.com,resources=checkpoints/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// 멈춘 복원 Pod의 kubelet 이벤트를 읽는다(restore_stuck_notice.go). list만 준다. RBAC은 네임스페이스·UID 제한을 강제하지 못하므로 코드가 복원 Pod의 네임스페이스와 involvedObject.uid로만 조회한다.
// +kubebuilder:rbac:groups="",resources=events,verbs=list
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get

// Checkpoint 리소스를 생명주기 단계에 따라 진행시킨다:
//
//	Monitoring -> CheckpointRequested -> Checkpointed -> Monitoring
//	                                            |
//	                                      (장애 감지)
//	                                            v
//	                                        Restoring -> Restored -> Monitoring
//
// 한 번 호출은 현재 단계의 일만 하고, 끝나면 다음 단계로 바꾸고 바로 다시 불려 이어서 진행한다.
func (r *CheckpointReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var cp checkpointv1alpha1.Checkpoint
	if err := r.Get(ctx, req.NamespacedName, &cp); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	selector, err := metav1.LabelSelectorAsSelector(&cp.Spec.TargetPodSelector)
	if err != nil {
		log.Error(err, "Invalid targetPodSelector")
		return ctrl.Result{}, err
	}

	var podList corev1.PodList
	if err := r.List(ctx, &podList, client.InNamespace(cp.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return ctrl.Result{}, err
	}
	pods := podList.Items

	// 이 CR의 체크포인트가 있던 노드가 사라졌으면 정리할 인스턴스도 없으므로, 어떤 인스턴스든 CR을 놓아준다.
	if !cp.DeletionTimestamp.IsZero() && cp.Status.NodeName != "" {
		reader := r.APIReader
		if reader == nil {
			reader = r.Client
		}
		if err := reader.Get(ctx, client.ObjectKey{Name: cp.Status.NodeName}, &corev1.Node{}); apierrors.IsNotFound(err) {
			log.Info("Checkpoint node is gone; releasing CR without cleanup", "node", cp.Status.NodeName)
			return ctrl.Result{}, r.removeCleanupFinalizer(ctx, &cp)
		} else if err != nil {
			return ctrl.Result{}, err
		}
	}

	// 이 컨트롤러는 노드마다 하나씩 도는 DaemonSet이고 각자 자기 노드의 containerd와만 통신한다(config/manager/manager.yaml).
	// 그래서 대상 Pod가 있는(있었던) 노드의 인스턴스만 이 CR을 처리하도록 ownsTarget으로 걸러낸다.
	if !r.ownsTarget(&cp, pods) {
		return ctrl.Result{}, nil
	}

	// 삭제 중인 CR은 장애 감지보다 먼저 처리하며 복원하지 않는다.
	if !cp.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, &cp)
	}
	if !controllerutil.ContainsFinalizer(&cp, cleanupFinalizer) {
		patch := client.MergeFrom(cp.DeepCopy())
		controllerutil.AddFinalizer(&cp, cleanupFinalizer)
		if err := r.Patch(ctx, &cp, patch); err != nil {
			return ctrl.Result{}, err
		}
	}

	// 알림 전용: 장애 판정·복원에는 영향이 없다. 조건은 아래 단계가 status를 저장할 때 함께 나간다.
	r.noteRestartPolicy(&cp, pods)
	r.noteRestoreStuck(ctx, &cp, pods)

	phase := cp.Status.Phase
	if phase == "" {
		phase = checkpointv1alpha1.PhaseMonitoring
	}

	switch phase {
	case checkpointv1alpha1.PhaseMonitoring:
		return r.reconcileMonitoring(ctx, &cp, pods)
	case checkpointv1alpha1.PhaseCheckpointRequested:
		return r.reconcileCheckpointRequested(ctx, &cp, pods)
	case checkpointv1alpha1.PhaseCheckpointed:
		return r.reconcileCheckpointed(ctx, &cp, pods)
	case checkpointv1alpha1.PhaseRestoring:
		return r.reconcileRestoring(ctx, &cp)
	case checkpointv1alpha1.PhaseRestored:
		return r.reconcileRestored(ctx, &cp)
	default:
		log.Info("Unknown phase, resetting to Monitoring", "phase", phase)
		return r.setPhase(ctx, &cp, checkpointv1alpha1.PhaseMonitoring)
	}
}

// Pod 장애를 매 호출마다 확인하고(체크포인트 주기가 길어도 failureCheckPollInterval 안에 감지), 따로 체크포인트 주기가 지났는지도 확인한다.
// 장애는 첫 번째만이 아니라 매번 복원한다. 이미 복원된 Pod가 다시 죽어도 가장 최근 체크포인트로 복원한다.
// 복원할 체크포인트가 한 번도 없으면(ContainerCheckpoints가 비어 있으면) 복원하지 않는다.
func (r *CheckpointReconciler) reconcileMonitoring(ctx context.Context, cp *checkpointv1alpha1.Checkpoint, pods []corev1.Pod) (ctrl.Result, error) {
	key := types.NamespacedName{Namespace: cp.Namespace, Name: cp.Name}
	if pc, done := r.commits.get(key); pc != nil {
		switch {
		case done:
			if pc.err == nil {
				// 상태 저장이 실제로 끝난 뒤에만 지운다. 충돌이면 다음 조정에서 같은 commit을 다시 시도하고,
				// 새 체크포인트를 찍어 이전 것을 고아로 만들지 않는다.
				res, persisted, err := r.commitCheckpoint(ctx, cp, pc.result, pc.stats, pc.finishedAt)
				if persisted {
					r.commits.remove(key)
				}
				return res, err
			}
			r.commits.remove(key)
			return r.recordCheckpointFailure(ctx, cp, fmt.Errorf("committing checkpoint: %w", pc.err))
		case !podsIndicateFailure(pods):
			// 압축이 아직 진행 중이면 장애만 계속 확인하고, 이번 체크포인트가 확정되기 전에는 다음 체크포인트를 시작하지 않는다.
			return r.setPhase(ctx, cp, checkpointv1alpha1.PhaseMonitoring, withRequeueAfter(failureCheckPollInterval))
		}
		// 압축 도중 Pod가 죽은 경우: 아래 restoreIfFailed가 압축을 취소하고 직전에 확정된 체크포인트로 복원한다.
	}
	if r.noteTargetCompletion(cp, pods) { // 끝났다: 체크포인트도 복원도 안 한다
		return r.setPhase(ctx, cp, checkpointv1alpha1.PhaseMonitoring, withRequeueAfter(noTargetPodsPollInterval))
	}
	if res, restoring, err := r.restoreIfFailed(ctx, cp, pods); restoring {
		return res, err
	}
	r.noteRestoreHealthy(cp, time.Now()) // 아래 단계 갱신에서 함께 저장된다

	if len(pods) == 0 {
		return r.setPhase(ctx, cp, checkpointv1alpha1.PhaseMonitoring, withRequeueAfter(noTargetPodsPollInterval))
	}

	interval := effectiveCheckpointInterval(cp.Spec, cp.Status).Interval
	baseline := cp.CreationTimestamp.Time
	if cp.Status.LastCheckpointTime != nil {
		baseline = cp.Status.LastCheckpointTime.Time
	}
	// 실패한 시도는 건너뛰므로 다음 시도는 그 시각에서 한 주기 뒤다.
	if f := cp.Status.LastFailedCheckpointTime; f != nil && f.After(baseline) {
		baseline = f.Time
	}
	elapsed := time.Since(baseline)

	if elapsed >= interval {
		return r.setPhase(ctx, cp, checkpointv1alpha1.PhaseCheckpointRequested, withRequeueImmediate())
	}

	wait := interval - elapsed
	if wait > failureCheckPollInterval {
		wait = failureCheckPollInterval
	}
	return r.setPhase(ctx, cp, checkpointv1alpha1.PhaseMonitoring, withRequeueAfter(wait))
}

// 대상 Pod가 실패했고 복원할 체크포인트가 있으면 Restoring으로 옮기고("failure_detected" 로그) restoring=true를 돌려준다.
// Monitoring과 CheckpointRequested가 함께 쓰므로, 체크포인트가 계속 실패하는 중에 Pod가 죽어도 마지막 성공본으로 복원된다.
func (r *CheckpointReconciler) restoreIfFailed(ctx context.Context, cp *checkpointv1alpha1.Checkpoint, pods []corev1.Pod) (res ctrl.Result, restoring bool, err error) {
	if len(cp.Status.ContainerCheckpoints) == 0 || !podsIndicateFailure(pods) {
		return ctrl.Result{}, false, nil
	}
	detectedAt := time.Now()
	cancelled, unsaved := r.commits.cancel(types.NamespacedName{Namespace: cp.Namespace, Name: cp.Name})
	if cancelled {
		logf.FromContext(ctx).Info("Cancelled uncommitted checkpoint archive; restoring from the last committed checkpoint")
	}
	if unsaved != nil {
		// 찍었지만 현재 체크포인트가 되지 못한 것이다. 복원에는 확정된 것을 쓴다.
		for _, c := range unsaved.result.Containers {
			if err := r.Checkpointer.DeleteCheckpoint(ctx, c.Ref); err != nil {
				logf.FromContext(ctx).Error(err, "Failed to delete uncommitted checkpoint", "ref", c.Ref)
			}
		}
		logf.FromContext(ctx).Info("Deleted uncommitted checkpoint; restoring from the last committed checkpoint")
	}
	logf.FromContext(ctx).Info("failure_detected",
		"checkpointedName", cp.Name,
		"namespace", cp.Namespace,
		"restoreCount", cp.Status.RestoreCount+1,
		"podDiedAt", podDiedAt(pods, detectedAt).Format(time.RFC3339Nano),
		"detectedAt", detectedAt.Format(time.RFC3339Nano),
	)
	r.noteRestoreFailure(cp, detectedAt)
	res, err = r.setPhase(ctx, cp, checkpointv1alpha1.PhaseRestoring, withRequeueImmediate())
	return res, true, err
}

// "checkpoint" 실험 로그 이벤트에 들어가는 컨테이너별 항목. 필드 이름은 로그 스키마를 따른다(checkpoint.ContainerRef의 Go 이름과 다름).
type checkpointContainerLog struct {
	Name                   string `json:"name"`
	CRIUDumpDurationMs     int64  `json:"criuDumpDurationMs"`
	VolumeBackupDurationMs int64  `json:"volumeBackupDurationMs"`
	VolumeBytesRaw         int64  `json:"volumeBytesRaw"`
	VolumeBytesCompressed  int64  `json:"volumeBytesCompressed"`
	SnapshotDurationMs     int64  `json:"snapshotDurationMs"`
	SnapshotMode           string `json:"snapshotMode"`
}

// 실패한 체크포인트 시도(덤프·볼륨 백업·백그라운드 압축)를 건너뛴다. 실패를 기록(이벤트, 횟수, 연속 실패면 CheckpointFailing)하고
// Monitoring으로 돌아가 한 주기 뒤 다시 시도한다. 시도마다 워크로드를 멈추므로 에러 백오프로 곧바로 재시도하지 않는다.
// 상태 저장 자체가 실패한 경우만 에러로 돌려준다(기록이 없으면 다음 조정이 바로 다시 시도하기 때문).
func (r *CheckpointReconciler) recordCheckpointFailure(ctx context.Context, cp *checkpointv1alpha1.Checkpoint, failureErr error) (ctrl.Result, error) {
	now := metav1.Now()
	st := &cp.Status
	if st.FirstFailedCheckpointTime == nil {
		st.FirstFailedCheckpointTime = &now
	}
	st.LastFailedCheckpointTime = &now
	st.ConsecutiveCheckpointFailures++
	logf.FromContext(ctx).Error(failureErr, "Checkpoint failed; skipping until the next interval",
		"consecutiveFailures", st.ConsecutiveCheckpointFailures)
	r.event(cp, corev1.EventTypeWarning, "CheckpointFailed", "Checkpoint",
		"checkpoint failed (%d in a row), next attempt in one interval: %v", st.ConsecutiveCheckpointFailures, failureErr)
	if st.ConsecutiveCheckpointFailures >= checkpointFailingThreshold {
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{
			Type:   checkpointFailingConditionType,
			Status: metav1.ConditionTrue,
			Reason: "CheckpointsFailing",
			Message: fmt.Sprintf("%d checkpoints in a row failed since %s: %v",
				st.ConsecutiveCheckpointFailures, st.FirstFailedCheckpointTime.Format(time.RFC3339), failureErr),
		})
	}
	res, err := r.setPhase(ctx, cp, checkpointv1alpha1.PhaseMonitoring, withRequeueAfter(failureCheckPollInterval))
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("recording checkpoint failure: %w", err)
	}
	return res, nil
}

// 주입된 Checkpointer로 체크포인트를 만든다. 성공하면 결과를 기록하고 Checkpointed로 넘어가며,
// 실패하면 기록하고 다음 주기까지 건너뛴다(recordCheckpointFailure).
func (r *CheckpointReconciler) reconcileCheckpointRequested(ctx context.Context, cp *checkpointv1alpha1.Checkpoint, pods []corev1.Pod) (ctrl.Result, error) {
	if r.noteTargetCompletion(cp, pods) { // 그 사이 끝났다: 체크포인트할 것이 없다
		return r.setPhase(ctx, cp, checkpointv1alpha1.PhaseMonitoring, withRequeueAfter(noTargetPodsPollInterval))
	}
	// 재시도 때마다 먼저 확인한다. 안 그러면 체크포인트가 계속 실패하는 동안 죽은 Pod가 복원되지 않는다.
	if res, restoring, err := r.restoreIfFailed(ctx, cp, pods); restoring {
		return res, err
	}
	if len(pods) == 0 {
		// 체크포인트할 것도 복원할 것도 없다.
		return r.setPhase(ctx, cp, checkpointv1alpha1.PhaseMonitoring, withRequeueAfter(noTargetPodsPollInterval))
	}

	key := types.NamespacedName{Namespace: cp.Namespace, Name: cp.Name}
	if pc, _ := r.commits.get(key); pc != nil {
		// 이전 시도가 이미 체크포인트를 찍고 확정 중이다. 그 뒤의 단계 갱신이 상태 충돌로 사라졌을 수 있다.
		return r.setPhase(ctx, cp, checkpointv1alpha1.PhaseMonitoring, withRequeueAfter(failureCheckPollInterval))
	}

	result, err := r.Checkpointer.Checkpoint(ctx, pods, cp.Spec.VolumeBackupMode)
	if err != nil {
		return r.recordCheckpointFailure(ctx, cp, err)
	}
	if result.Pending != nil {
		// Pod는 이미 다시 돌고 있고 압축은 백그라운드에서 쓴다. 압축이 모두 끝나야 체크포인트를 확정한다.
		r.startCommit(ctx, key, result)
		return r.setPhase(ctx, cp, checkpointv1alpha1.PhaseMonitoring, withRequeueAfter(failureCheckPollInterval))
	}
	committedAt := time.Now()
	res, persisted, err := r.commitCheckpoint(ctx, cp, result, nil, committedAt)
	if !persisted {
		// 상태 저장이 안 됨(CR이 바뀌었거나 삭제 중). 체크포인트는 보관해 두었다가 다음 조정에서 저장하거나 지운다.
		r.commits.holdUnsaved(key, result, committedAt)
	}
	return res, err
}

// result를 cp의 현재 체크포인트로 확정한다: 상태 기록, 이전 체크포인트 정리, "checkpoint" 로그.
// stats는 재개 뒤 쓴 압축의 ref별 통계(없으면 nil), committedAt은 마지막 압축이 제자리에 놓인 시각이다.
func (r *CheckpointReconciler) commitCheckpoint(ctx context.Context, cp *checkpointv1alpha1.Checkpoint, result checkpoint.Result, stats map[string]checkpoint.BackupStats, committedAt time.Time) (ctrl.Result, bool, error) {
	// 다음 체크포인트는 이번 재개 한 주기 뒤가 예정이다. 확정을 기다리느라 그보다 늦어진 시간을 기록한다.
	due := result.CompletedAt.Add(effectiveCheckpointInterval(cp.Spec, cp.Status).Interval)
	waited := committedAt.Sub(due)
	if waited < 0 {
		waited = 0
	}
	for i, c := range result.Containers {
		if s, ok := stats[c.Ref]; ok {
			result.Containers[i].VolumeBackupDuration = s.Duration
			result.Containers[i].VolumeBytesRaw = s.BytesRaw
			result.Containers[i].VolumeBytesCompressed = s.BytesCompressed
		}
	}

	if cp.Status.FirstFailedCheckpointTime != nil {
		cp.Status.FirstFailedCheckpointTime = nil
		cp.Status.LastFailedCheckpointTime = nil
		cp.Status.ConsecutiveCheckpointFailures = 0
		meta.SetStatusCondition(&cp.Status.Conditions, metav1.Condition{
			Type:    checkpointFailingConditionType,
			Status:  metav1.ConditionFalse,
			Reason:  "CheckpointSucceeded",
			Message: "checkpoint succeeded after a previous failure streak",
		})
	}

	supersededRefs := cp.Status.ContainerCheckpoints

	completedAt := metav1.NewTime(result.CompletedAt)
	cp.Status.LastCheckpointTime = &completedAt
	cp.Status.PodName = result.Pod.Name
	cp.Status.PodNamespace = result.Pod.Namespace
	cp.Status.PodUID = result.Pod.UID
	cp.Status.NodeName = result.Pod.NodeName
	cp.Status.PodLabels = result.Pod.Labels
	cp.Status.PodSpec = result.Spec
	cp.Status.ContainerCheckpoints = make([]checkpointv1alpha1.ContainerCheckpointRef, len(result.Containers))
	for i, c := range result.Containers {
		cp.Status.ContainerCheckpoints[i] = checkpointv1alpha1.ContainerCheckpointRef{
			ContainerName: c.ContainerName,
			Ref:           c.Ref,
		}
	}
	cp.Status.CheckpointCount++
	cp.Status.MeasuredCheckpointCost = &metav1.Duration{Duration: result.PauseDuration}
	prevMode := cp.Status.LastVolumeBackupMode
	cp.Status.LastVolumeBackupMode = result.EffectiveBackupMode()
	res, persisted, err := r.setPhaseResult(ctx, cp, checkpointv1alpha1.PhaseCheckpointed, withRequeueImmediate())
	if err != nil || !persisted {
		return res, false, err
	}
	// 대체가 시작될 때 한 번만 경고한다(이후 체크포인트마다 반복하지 않는다).
	if cp.Status.LastVolumeBackupMode == checkpoint.SnapshotFallbackTar && prevMode != checkpoint.SnapshotFallbackTar && r.Recorder != nil {
		r.Recorder.Eventf(cp, nil, corev1.EventTypeWarning, "VolumeBackupFallback", "Checkpoint",
			"volume backup mode %s needs reflink, which this node's filesystem lacks; archived while paused instead", result.BackupMode)
	}

	containerLogs := make([]checkpointContainerLog, len(result.Containers))
	var snapshotTotal, tarTotal time.Duration
	modes := make([]string, 0, len(result.Containers))
	for i, c := range result.Containers {
		containerLogs[i] = checkpointContainerLog{
			Name:                   c.ContainerName,
			CRIUDumpDurationMs:     c.CRIUDumpDuration.Milliseconds(),
			VolumeBackupDurationMs: c.VolumeBackupDuration.Milliseconds(),
			VolumeBytesRaw:         c.VolumeBytesRaw,
			VolumeBytesCompressed:  c.VolumeBytesCompressed,
			SnapshotDurationMs:     c.SnapshotDuration.Milliseconds(),
			SnapshotMode:           c.SnapshotMode,
		}
		snapshotTotal += c.SnapshotDuration
		tarTotal += c.VolumeBackupDuration
		if c.SnapshotMode != "" {
			modes = append(modes, c.ContainerName+"="+c.SnapshotMode)
		}
	}
	// 로그의 주기는 다음 체크포인트가 기다릴 값으로, 이번에 잰 비용이 이미 반영돼 있다.
	next := effectiveCheckpointInterval(cp.Spec, cp.Status)
	logf.FromContext(ctx).Info("checkpoint",
		"checkpointedName", cp.Name,
		"namespace", cp.Namespace,
		"checkpointCount", cp.Status.CheckpointCount,
		"pauseDurationMs", result.PauseDuration.Milliseconds(),
		"containers", containerLogs,
		"pauseSeconds", result.PauseDuration.Seconds(),
		"snapshotSeconds", snapshotTotal.Seconds(),
		"tarSeconds", tarTotal.Seconds(),
		"commitLatencySeconds", committedAt.Sub(result.PauseStartedAt).Seconds(),
		"waitedForCommitSeconds", waited.Seconds(),
		"snapshotMode", strings.Join(modes, ","),
		"backupMode", result.BackupMode,
		"intervalSeconds", next.Interval.Seconds(),
		"costSeconds", next.Cost.Seconds(),
		"mtbfSeconds", next.MTBF.Seconds(),
		"formula", next.Formula,
	)

	r.deleteCheckpointRefs(ctx, supersededRefs, cp.Status.ContainerCheckpoints, cp.Status.RestoredFrom)
	return res, true, nil
}

// refs 중 protect에 없는 것을 지운다. 실패는 로그만 남긴다(이미지·tar 하나가 새는 것은 재시도할 가치가 없다).
func (r *CheckpointReconciler) deleteCheckpointRefs(ctx context.Context, refs []checkpointv1alpha1.ContainerCheckpointRef, protect ...[]checkpointv1alpha1.ContainerCheckpointRef) {
	if len(refs) == 0 {
		return
	}
	log := logf.FromContext(ctx)
	protected := make(map[string]bool)
	for _, set := range protect {
		for _, c := range set {
			protected[c.Ref] = true
		}
	}
	for _, old := range refs {
		if protected[old.Ref] {
			continue
		}
		if err := r.Checkpointer.DeleteCheckpoint(ctx, old.Ref); err != nil {
			log.Error(err, "Failed to delete checkpoint", "ref", old.Ref, "containerName", old.ContainerName)
		}
	}
}

// 체크포인트 직후 장애를 바로 다시 확인하고(체크포인트 도중 Pod가 죽은 경우) Monitoring으로 돌아간다. RestoreCount와 무관하다.
func (r *CheckpointReconciler) reconcileCheckpointed(ctx context.Context, cp *checkpointv1alpha1.Checkpoint, pods []corev1.Pod) (ctrl.Result, error) {
	if podsIndicateFailure(pods) {
		return r.setPhase(ctx, cp, checkpointv1alpha1.PhaseRestoring, withRequeueImmediate())
	}
	return r.setPhase(ctx, cp, checkpointv1alpha1.PhaseMonitoring, withRequeueImmediate())
}

// 마지막 성공 체크포인트로 대체 Pod를 만든다. containerd를 직접 쓰지 않고 일반 쿠버네티스 API로 만든다(buildRestorePod 참고).
// 실제 CRIU 복원은 kubelet이 StartContainer를 부를 때 containerd 복원 패치(hack/containerd-restore-patch)가 하며, 이 저장소의 다른 코드는 하지 않는다.
// 성공하면 Restored로, 실패하면 Restoring에 머물며 에러를 돌려 controller-runtime이 백오프로 재시도한다.
func (r *CheckpointReconciler) reconcileRestoring(ctx context.Context, cp *checkpointv1alpha1.Checkpoint) (ctrl.Result, error) {
	if next := nextRestoreTime(&cp.Status); time.Now().Before(next) {
		return ctrl.Result{RequeueAfter: time.Until(next)}, nil // restore_backoff.go 참고
	}
	restorePod, err := buildRestorePod(cp)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("building restore pod: %w", err)
	}

	switch slot, res, err := r.clearRestoreSlot(ctx, cp, restorePod); slot {
	case slotBusy:
		return res, err
	case slotFree:
		if err := r.Create(ctx, restorePod); err != nil {
			return ctrl.Result{}, fmt.Errorf("creating restore pod %s/%s: %w", restorePod.Namespace, restorePod.Name, err)
		}
	case slotOurs:
		// 이전 시도가 만들었지만 상태 갱신이 사라진 경우.
	}

	previouslyPinned := cp.Status.RestoredFrom

	now := metav1.Now()
	cp.Status.LastRestoreTime = &now
	cp.Status.RestoreCount++
	cp.Status.RestoredFrom = append([]checkpointv1alpha1.ContainerCheckpointRef(nil), cp.Status.ContainerCheckpoints...)

	res, persisted, err := r.setPhaseResult(ctx, cp, checkpointv1alpha1.PhaseRestored, withRequeueImmediate())
	if err != nil || !persisted {
		return res, err
	}

	r.deleteCheckpointRefs(ctx, previouslyPinned, cp.Status.RestoredFrom)
	return res, nil
}

// cp의 마지막 성공 체크포인트로 대체 Pod를 만든다. 이름·네임스페이스·레이블은 원래 Pod와 같게 하고(원본은 이미 없다), 체크포인트가 있는 노드에 고정한다.
// restoreRefsAnnotation을 달아 kubelet이 StartContainer를 부를 때 containerd 복원 패치가 각 컨테이너를 체크포인트에서 이어 시작하게 한다.
// containerd를 직접 부르지 않고 일반 Pod 객체로 만드는 이유: kubelet이 처음부터 알고 있어야 모르는 sandbox로 보고 죽이지 않는다.
// 스펙은 CheckpointStatus.PodSpec을 통째로 복사하고 NodeName·RestartPolicy만 강제한다. emptyDir은 마운트 구조만 복원되고 데이터는 볼륨 백업이 따로 되살린다.
func buildRestorePod(cp *checkpointv1alpha1.Checkpoint) (*corev1.Pod, error) {
	refs := make(map[string]string, len(cp.Status.ContainerCheckpoints))
	for _, c := range cp.Status.ContainerCheckpoints {
		refs[c.ContainerName] = c.Ref
	}

	refsJSON, err := json.Marshal(refs)
	if err != nil {
		return nil, fmt.Errorf("encoding %s annotation: %w", restoreRefsAnnotation, err)
	}

	spec := *cp.Status.PodSpec.DeepCopy()
	spec.NodeName = cp.Status.NodeName
	spec.RestartPolicy = corev1.RestartPolicyNever

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        cp.Status.PodName,
			Namespace:   cp.Status.PodNamespace,
			Labels:      cp.Status.PodLabels,
			Annotations: map[string]string{restoreRefsAnnotation: string(refsJSON)},
		},
		Spec: spec,
	}, nil
}

// 복원된 Pod의 Ready 조건을 확인한다(Service가 트래픽을 보낼지는 Ready로 정해지므로 존재나 phase만으로는 부족하다).
// Ready가 되면 "restore_ready" 로그(MTTR용)를 남기고 Monitoring으로 돌아간다.
// restoreReadyTimeout으로 대기를 제한해, 준비 프로브가 없거나 통과하지 못해도 이 리소스가 Restored에 영원히 머물지 않는다.
func (r *CheckpointReconciler) reconcileRestored(ctx context.Context, cp *checkpointv1alpha1.Checkpoint) (ctrl.Result, error) {
	pod := &corev1.Pod{}
	err := r.Get(ctx, client.ObjectKey{Namespace: cp.Status.PodNamespace, Name: cp.Status.PodName}, pod)
	switch {
	case apierrors.IsNotFound(err):
		// Ready 전에 다시 죽었다. Monitoring이 알아채고 최신 체크포인트로 다시 복원한다.
		return r.setPhase(ctx, cp, checkpointv1alpha1.PhaseMonitoring, withRequeueImmediate())
	case err != nil:
		return ctrl.Result{}, err
	case podReady(pod):
		readyAt := metav1.Now()
		logf.FromContext(ctx).Info("restore_ready",
			"checkpointedName", cp.Name,
			"namespace", cp.Namespace,
			"restoreCount", cp.Status.RestoreCount,
			"readyAt", readyAt.Format(time.RFC3339Nano),
		)
		cp.Status.LastRestoreReadyTime = &readyAt
		return r.setPhase(ctx, cp, checkpointv1alpha1.PhaseMonitoring, withRequeueImmediate())
	case pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded:
		// Ready 전에 끝났으니 타임아웃을 기다릴 필요가 없다. Monitoring이 백오프 뒤 다시 복원하거나(Failed) 대상이 끝난 것으로 표시한다(Succeeded).
		return r.setPhase(ctx, cp, checkpointv1alpha1.PhaseMonitoring, withRequeueImmediate())
	}

	if cp.Status.LastRestoreTime != nil && time.Since(cp.Status.LastRestoreTime.Time) > restoreReadyTimeout {
		logf.FromContext(ctx).Info("restore_ready_timeout",
			"checkpointedName", cp.Name,
			"namespace", cp.Namespace,
			"restoreCount", cp.Status.RestoreCount,
		)
		return r.setPhase(ctx, cp, checkpointv1alpha1.PhaseMonitoring, withRequeueImmediate())
	}
	return ctrl.Result{RequeueAfter: restoreReadyPollInterval}, nil
}

// pod의 Ready 조건이 True인지 알려준다.
func podReady(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// 이 노드의 오퍼레이터 인스턴스가 cp를 처리해야 하는지 알려준다. NODE_NAME(downward API)이 이 인스턴스의 노드이며, 없으면(envtest처럼 DaemonSet 밖) 항상 true다.
// 체크포인트가 한 번이라도 있으면 cp.Status.NodeName이 기준이다(데이터가 그 노드의 containerd에만 있고 대상 Pod가 지워진 뒤에도 마찬가지).
// 그 전에는 Pod를 보고 판단하며, 아직 스케줄되지 않은 Pod(NodeName 빈 값)는 내 것일 수 있다고 본다.
func (r *CheckpointReconciler) ownsTarget(cp *checkpointv1alpha1.Checkpoint, pods []corev1.Pod) bool {
	myNode := os.Getenv("NODE_NAME")
	if myNode == "" {
		return true
	}
	if cp.Status.NodeName != "" {
		return cp.Status.NodeName == myNode
	}
	if len(pods) == 0 {
		return true
	}
	for _, p := range pods {
		if p.Spec.NodeName == "" || p.Spec.NodeName == myNode {
			return true
		}
	}
	return false
}

// 대상 Pod를 장애로 볼지 알려준다: 셀렉터에 맞는 Pod가 없거나, Failed이거나, 시작하지 못하고 멈춘 복원 Pod(restoreStuck)가 있을 때.
func podsIndicateFailure(pods []corev1.Pod) bool {
	if len(pods) == 0 {
		return true
	}
	now := timeNow()
	for i := range pods {
		if pods[i].Status.Phase == corev1.PodFailed || restoreStuck(&pods[i], now) {
			return true
		}
	}
	return false
}

// pods 중 가장 이른 마지막 종료 시각(MTTR 측정용). 없으면 fallback(호출한 쪽의 감지 시각)을 돌려준다.
// kubectl delete pod으로 시험하면 Pod 객체가 이미 없어 읽을 게 없으므로 죽은 시각과 감지 시각이 같은 관찰이다.
func podDiedAt(pods []corev1.Pod, fallback time.Time) time.Time {
	var earliest time.Time
	for _, pod := range pods {
		for _, cs := range pod.Status.ContainerStatuses {
			terminated := cs.LastTerminationState.Terminated
			if terminated == nil {
				continue
			}
			if earliest.IsZero() || terminated.FinishedAt.Time.Before(earliest) {
				earliest = terminated.FinishedAt.Time
			}
		}
	}
	if earliest.IsZero() {
		return fallback
	}
	return earliest
}

// 체크포인트 사이에 기다릴 실행 시간(이전 pause가 끝난 뒤부터 셈)과 그 계산 방식("checkpoint" 로그용).
type checkpointInterval struct {
	Interval time.Duration
	Formula  string // "fixed", "daly", "default" 중 하나
	Cost     time.Duration
	MTBF     time.Duration
}

// 주기를 우선순위대로 고른다: spec.baseCheckpointInterval(고정) > assumedMTBF와 비용(checkpointCostEstimate, 없으면 직전 측정값)이 있으면 Daly 공식 > defaultCheckpointInterval.
func effectiveCheckpointInterval(spec checkpointv1alpha1.CheckpointSpec, status checkpointv1alpha1.CheckpointStatus) checkpointInterval {
	if spec.BaseCheckpointInterval != nil {
		return checkpointInterval{Interval: spec.BaseCheckpointInterval.Duration, Formula: "fixed"}
	}
	if spec.AssumedMTBF != nil && spec.AssumedMTBF.Duration > 0 {
		var cost time.Duration
		if spec.CheckpointCostEstimate != nil {
			cost = spec.CheckpointCostEstimate.Duration
		} else if status.MeasuredCheckpointCost != nil {
			cost = status.MeasuredCheckpointCost.Duration
		}
		if cost > 0 {
			mtbf := spec.AssumedMTBF.Duration
			return checkpointInterval{Interval: dalyInterval(cost, mtbf), Formula: "daly", Cost: cost, MTBF: mtbf}
		}
	}
	return checkpointInterval{Interval: defaultCheckpointInterval, Formula: "default"}
}

// Daly 고차 근사식(J.T. Daly, FGCS 22 (2006) 303-312, 식 37)으로 구한 체크포인트 사이의 최적 실행 시간. delta는 체크포인트 비용, m은 평균 고장 간격.
//
//	delta < 2m:  sqrt(2*delta*m) * [1 + (1/3)*sqrt(delta/2m) + (1/9)*(delta/2m)] - delta
//	delta >= 2m: m
func dalyInterval(delta, m time.Duration) time.Duration {
	d, M := delta.Seconds(), m.Seconds()
	if d >= 2*M {
		return m
	}
	x := d / (2 * M)
	tau := math.Sqrt(2*d*M)*(1+math.Sqrt(x)/3+x/9) - d
	return time.Duration(tau * float64(time.Second))
}

// setPhase가 돌려줄 ctrl.Result를 조정하는 옵션.
type reconcileResultOption func(*ctrl.Result)

func withRequeueAfter(d time.Duration) reconcileResultOption {
	return func(res *ctrl.Result) {
		if d < 0 {
			d = 0
		}
		res.RequeueAfter = d
	}
}

func withRequeueImmediate() reconcileResultOption {
	return func(res *ctrl.Result) {
		res.Requeue = true
	}
}

// cp.Status.Phase를 바꾸고 status를 저장한 뒤, 옵션대로 만든 ctrl.Result를 돌려준다.
func (r *CheckpointReconciler) setPhase(ctx context.Context, cp *checkpointv1alpha1.Checkpoint, phase checkpointv1alpha1.CheckpointPhase, opts ...reconcileResultOption) (ctrl.Result, error) {
	res, _, err := r.setPhaseResult(ctx, cp, phase, opts...)
	return res, err
}

// setPhase에 persisted 플래그를 더한 것으로, 진짜 성공과 충돌을 구분한다(둘 다 err == nil, Requeue == true).
// 방금 기록한 상태를 근거로 데이터를 지우는 호출자(예: 이전 체크포인트 GC)는 err만이 아니라 persisted도 확인해야 한다.
func (r *CheckpointReconciler) setPhaseResult(ctx context.Context, cp *checkpointv1alpha1.Checkpoint, phase checkpointv1alpha1.CheckpointPhase, opts ...reconcileResultOption) (res ctrl.Result, persisted bool, err error) {
	cp.Status.Phase = phase
	if err := r.Status().Update(ctx, cp); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, false, nil
		}
		return ctrl.Result{}, false, err
	}

	for _, opt := range opts {
		opt(&res)
	}
	return res, true, nil
}

// 조정 에러(API 실패, 재시도해야 하는 정리, 아직 시작할 수 없는 복원)의 재큐 백오프를 controller-runtime 기본(5ms~1000초) 대신 이 값으로 늦춘다.
// 복원 백오프(restore_backoff.go)도 이 값을 쓴다. 실패한 체크포인트는 시도마다 워크로드를 멈추므로 이 백오프 대신 다음 주기까지 건너뛴다.
const (
	reconcileErrorBaseDelay = 2 * time.Second
	reconcileErrorMaxDelay  = 1000 * time.Second
)

// Pod 삭제와 phase 변경만 통과시켜 장애를 바로 알아채게 한다. 그 밖의 Pod 갱신은 버린다:
// 체크포인트로 Pod가 멈춘 동안 프로브가 실패해 readiness가 바뀌는데, 그때마다 조정하는 것은 낭비다.
func podLifecyclePredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldPod, okOld := e.ObjectOld.(*corev1.Pod)
			newPod, okNew := e.ObjectNew.(*corev1.Pod)
			return okOld && okNew && oldPod.Status.Phase != newPod.Status.Phase
		},
	}
}

// Pod 이벤트를, 같은 네임스페이스에서 targetPodSelector가 그 Pod의 레이블과 맞는 모든 Checkpoint로 연결한다.
func (r *CheckpointReconciler) checkpointsForPod(ctx context.Context, obj client.Object) []reconcile.Request {
	var list checkpointv1alpha1.CheckpointList
	if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
		logf.FromContext(ctx).Error(err, "Listing Checkpoint resources for Pod event", "pod", obj.GetName())
		return nil
	}
	var reqs []reconcile.Request
	for _, cp := range list.Items {
		selector, err := metav1.LabelSelectorAsSelector(&cp.Spec.TargetPodSelector)
		if err != nil || !selector.Matches(labels.Set(obj.GetLabels())) {
			continue
		}
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: cp.Namespace, Name: cp.Name}})
	}
	return reqs
}

// 매니저에 컨트롤러를 등록한다.
func (r *CheckpointReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.commitEvents = make(chan event.GenericEvent, 64)
	return ctrl.NewControllerManagedBy(mgr).
		For(&checkpointv1alpha1.Checkpoint{}).
		Watches(&corev1.Pod{},
			handler.EnqueueRequestsFromMapFunc(r.checkpointsForPod),
			builder.WithPredicates(podLifecyclePredicate())).
		WatchesRawSource(source.Channel(r.commitEvents, &handler.EnqueueRequestForObject{})).
		Named("checkpoint").
		WithOptions(controller.Options{
			RateLimiter:             workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](reconcileErrorBaseDelay, reconcileErrorMaxDelay),
			MaxConcurrentReconciles: r.MaxConcurrentReconciles,
		}).
		Complete(r)
}
