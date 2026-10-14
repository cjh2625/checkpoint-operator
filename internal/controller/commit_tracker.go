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
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	checkpointv1alpha1 "github.com/cjh2625/checkpoint-operator/api/v1alpha1"
	"github.com/cjh2625/checkpoint-operator/internal/checkpoint"
)

// Pod는 이미 재개됐지만 볼륨 압축을 백그라운드에서 쓰고 있는 체크포인트. 압축이 끝나야 CR의 체크포인트(status, GC)가 되며,
// 그 전까지는 직전에 완료된 체크포인트가 복원에 쓰인다.
type pendingCommit struct {
	result checkpoint.Result
	cancel context.CancelFunc

	// 백그라운드 고루틴이 설정하고 commitTracker.mu 아래에서 읽는다.
	done       bool
	stats      map[string]checkpoint.BackupStats
	err        error
	finishedAt time.Time
}

// Checkpoint마다 pendingCommit을 최대 하나 보관한다. 압축을 Reconcile 밖에서 쓰는 이유: 워크큐는 같은 키를 동시에 조정하지 않으므로,
// Reconcile 안에서 쓰면 압축이 끝날 때까지 그 Pod의 장애 감지가 막힌다.
type commitTracker struct {
	mu sync.Mutex
	m  map[types.NamespacedName]*pendingCommit
}

// key의 대기 중 commit과 끝났는지 여부를 돌려준다.
func (t *commitTracker) get(key types.NamespacedName) (*pendingCommit, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	pc := t.m[key]
	if pc == nil {
		return nil, false
	}
	return pc, pc.done
}

func (t *commitTracker) remove(key types.NamespacedName) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.m, key)
}

// key의 압축이 아직 돌고 있으면 멈추고 잊는다(고루틴이 확정되지 못한 체크포인트를 스스로 지운다, cancelled = true).
// 끝났지만 현재 체크포인트가 되지 못한 것도 잊되 unsaved로 돌려줘 호출한 쪽이 지우게 한다. 다른 곳이 그 이미지·백업을 참조하지 않기 때문이다.
func (t *commitTracker) cancel(key types.NamespacedName) (cancelled bool, unsaved *pendingCommit) {
	t.mu.Lock()
	defer t.mu.Unlock()
	pc := t.m[key]
	if pc == nil {
		return false, nil
	}
	delete(t.m, key)
	if !pc.done {
		pc.cancel()
		return true, nil
	}
	if pc.err == nil { // 에러면 고루틴이 이미 지웠다
		return false, pc
	}
	return false, nil
}

// status 갱신이 충돌로 사라진 체크포인트(pause 도중 CR이 바뀌었거나 삭제되기 시작함)를, 백그라운드 압축이 끝난 것처럼 끝난 commit으로 보관한다.
// 다음 조정이 이 체크포인트를 그대로 저장하고(Monitoring) 새로 찍지 않으며, 삭제 중이면 지우고(abandon) Pod가 죽었으면 버린다(cancel).
// 이렇게 두지 않고 버리면 이미지·백업을 참조하는 곳이 없어 고아가 된다.
func (t *commitTracker) holdUnsaved(key types.NamespacedName, result checkpoint.Result, finishedAt time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = make(map[types.NamespacedName]*pendingCommit)
	}
	t.m[key] = &pendingCommit{result: result, cancel: func() {}, done: true, finishedAt: finishedAt}
}

// cancel의 삭제 중인 CR용 버전. 돌고 있는 압축은 취소하고 잊는다(고루틴이 정리한다). 끝난 것은 계속 추적한 채 돌려줘
// 호출한 쪽이 정리한 뒤 제거하게 한다. 정리가 실패해도 다시 시도되어 새지 않는다.
func (t *commitTracker) abandon(key types.NamespacedName) *pendingCommit {
	t.mu.Lock()
	defer t.mu.Unlock()
	pc := t.m[key]
	if pc == nil {
		return nil
	}
	if !pc.done {
		delete(t.m, key)
		pc.cancel()
		return nil
	}
	return pc
}

// result의 대기 중 압축을 백그라운드에서 쓴다. 끝나면 key를 다시 조정 대기열에 넣어 Reconcile이 확정(또는 실패 처리)한다.
// 취소를 포함해 에러가 나면 새 체크포인트의 이미지와 압축을 지운다. 아직 아무도 참조하지 않기 때문이다.
func (r *CheckpointReconciler) startCommit(ctx context.Context, key types.NamespacedName, result checkpoint.Result) {
	cctx, cancel := context.WithCancel(context.Background())
	pc := &pendingCommit{result: result, cancel: cancel}
	r.commits.mu.Lock()
	if r.commits.m == nil {
		r.commits.m = make(map[types.NamespacedName]*pendingCommit)
	}
	r.commits.m[key] = pc
	r.commits.mu.Unlock()

	log := logf.FromContext(ctx)
	go func() {
		defer cancel()
		stats, err := r.Checkpointer.CommitBackup(cctx, result.Pending)
		if err == nil && cctx.Err() != nil {
			// 압축이 끝난 뒤 done 설정 전에 취소됐다: 취소한 쪽이 이미 이 commit을 잊었으므로 여기서 정리한다.
			err = cctx.Err()
		}
		if err != nil {
			for _, c := range result.Containers {
				if derr := r.Checkpointer.DeleteCheckpoint(context.Background(), c.Ref); derr != nil {
					log.Error(derr, "Failed to delete uncommitted checkpoint", "ref", c.Ref)
				}
			}
		}
		r.commits.mu.Lock()
		pc.done, pc.stats, pc.err, pc.finishedAt = true, stats, err, time.Now()
		r.commits.mu.Unlock()
		if r.commitEvents != nil {
			r.commitEvents <- event.GenericEvent{Object: &checkpointv1alpha1.Checkpoint{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}}
		}
	}()
}
