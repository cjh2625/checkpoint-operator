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

// Package checkpoint는 Checkpoint 리소스가 감시하는 Pod의 체크포인트를 만든다. 노드의 containerd를 직접 호출한다(`ctr containers checkpoint`로 확인한 방식).
// 쿠버네티스 CRI의 체크포인트 이미지 자동 복원 경로는 cgroup v2 노드에서 동작하지 않아 쓰지 않는다.
// 복원은 이 패키지의 일이 아니다. CheckpointReconciler가 체크포인트 참조를 단 일반 Pod를 만들고, 실제 CRIU 복원은 containerd 복원 패치가 한다.
package checkpoint

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
)

// Pod 안 컨테이너 하나의 체크포인트. ContainerName은 Pod spec의 컨테이너 이름, Ref는 체크포인트가 기록된 containerd 이미지 참조다.
// 컨테이너 정의(이미지·명령·환경변수 등)는 여기 중복하지 않고 Pod 단위로 한 번 Result.Spec에 담는다.
type ContainerRef struct {
	ContainerName string
	Ref           string

	// 이 컨테이너의 CRIU dump(task 메모리 상태와 rootfs diff)에 걸린 시간.
	CRIUDumpDuration time.Duration
	// 이 컨테이너의 임시 볼륨(emptyDir·익명 볼륨·/dev/shm) 압축 파일을 쓰는 데 걸린 시간.
	// SnapshotFallbackTar면 멈춘 동안, 아니면 재개 뒤(CommitBackup의 통계로 채움)다.
	VolumeBackupDuration time.Duration
	// 멈춘 동안 볼륨을 스냅샷으로 복사하는 데 걸린 시간과 방식(Snapshot* 상수, 백업할 것이 없으면 빈 값).
	SnapshotDuration time.Duration
	SnapshotMode     string
	// VolumeBytesRaw는 임시 볼륨 내용의 압축 전 크기, VolumeBytesCompressed는 tar.gz 파일 크기. 백업할 것이 없으면 둘 다 0.
	VolumeBytesRaw        int64
	VolumeBytesCompressed int64
}

// 대체 Pod를 만들 때 필요한 원본 Pod의 정체성. Checkpoint가 원본이 있는 동안 기록해 둔다(대체 Pod는 원본이 사라진 뒤 만든다).
type PodIdentity struct {
	Name      string
	Namespace string
	UID       string

	// NodeName과 Labels는 Checkpoint가 살아 있는 Pod에서 읽어 Status로 넘긴다. 복원 때 같은 노드에 고정하고(체크포인트는 그 노드에 있다)
	// 레이블을 그대로 유지하기 위해서다(CheckpointStatus.NodeName/PodLabels 참고).
	NodeName string
	Labels   map[string]string
}

// Pod의 모든 컨테이너에 걸친 체크포인트 작업의 결과.
type Result struct {
	// 작업이 끝난 시각.
	CompletedAt time.Time

	// 작업 대상 Pod의 정체성. 호출한 쪽이 저장해 두었다가 원본이 사라진 뒤 대체 Pod를 만든다.
	Pod PodIdentity

	// Checkpoint 호출 시점의 Pod spec.containers + spec.volumes(자동 주입된 서비스어카운트 토큰 볼륨·마운트 제외, sanitizePodSpecForCheckpoint).
	// CheckpointReconciler가 CheckpointStatus.PodSpec에 통째로 저장했다가 복원 때 대체 Pod의 spec으로 통째로 쓴다.
	// 필드를 하나씩 골라 옮기던 예전 방식은 시험하지 못한 필드(env, resources, ports, securityContext 등)가 복원에서 사라지는 문제가 있었다.
	Spec corev1.PodSpec

	// 작업이 다룬 컨테이너마다 하나씩.
	Containers []ContainerRef

	// Pod 컨테이너가 실제로 멈춰 있던 시간: 모두 멈춘 순간부터 마지막이 재개될 때까지로, 모든 컨테이너의 CRIU dump와 볼륨 백업을 포함한다.
	// 재개를 그 뒤로 미루는 이유는 Checkpoint 주석 참고.
	PauseDuration time.Duration
	// Pod를 얼린 시각.
	PauseStartedAt time.Time
	// 이 체크포인트가 쓰도록 요청된 볼륨 백업 방식.
	BackupMode string

	// 스냅샷에서 아직 써야 할 압축 파일(CommitBackup 참고). 이것이 끝나야 체크포인트가 완료된다.
	Pending *PendingBackup
}

// 실제로 쓴 백업 방식: 어느 컨테이너든 reflink가 없어 tar로 대체했으면 SnapshotFallbackTar, 아니면 BackupMode.
func (r Result) EffectiveBackupMode() string {
	for _, c := range r.Containers {
		if c.SnapshotMode == SnapshotFallbackTar {
			return SnapshotFallbackTar
		}
	}
	return r.BackupMode
}

// 노드에서 containerd를 직접 호출해 Pod의 컨테이너를 체크포인트한다. 복원 동작은 없다(복원은 패키지 설명 참고).
type Checkpointer interface {
	// 주어진 첫 Pod의 모든 워크로드 컨테이너를 하나의 일관된 묶음으로 체크포인트하고(체크포인트 전에 모두 함께 얼린다) 각각이 기록된 containerd 이미지 참조를 돌려준다.
	// mode는 볼륨 백업 방식(BackupMode* 상수)이며 비면 구현의 기본값을 쓴다.
	Checkpoint(ctx context.Context, pods []corev1.Pod, mode string) (Result, error)

	// ref에 만든 체크포인트(containerd 이미지와 임시 볼륨 백업)를 지운다.
	DeleteCheckpoint(ctx context.Context, ref string) error

	// Checkpoint가 Result.Pending에 남긴 압축 파일을 Pod가 재개된 뒤 쓰고 ref별 통계를 돌려준다.
	// ctx 취소를 따르며 스냅샷과 임시 압축 파일은 항상 지운다.
	CommitBackup(ctx context.Context, p *PendingBackup) (map[string]BackupStats, error)

	// PendingBackup의 스냅샷과 임시 압축 파일을 쓰지 않고 지운다.
	DiscardBackup(p *PendingBackup)
}
