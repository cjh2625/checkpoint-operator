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

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// Checkpoint의 원하는 상태.
type CheckpointSpec struct {
	// 감시·체크포인트·복원할 대상 Pod를 고르는 셀렉터.
	// +required
	TargetPodSelector metav1.LabelSelector `json:"targetPodSelector"`

	// 고정 체크포인트 주기. 없고 assumedMTBF가 있으면 Daly 공식으로 계산한다.
	// +optional
	BaseCheckpointInterval *metav1.Duration `json:"baseCheckpointInterval,omitempty"`

	// 체크포인트 1회가 Pod를 멈추는 예상 시간. 없으면 직전 성공 체크포인트의 측정값을 쓴다.
	// +optional
	CheckpointCostEstimate *metav1.Duration `json:"checkpointCostEstimate,omitempty"`

	// 대상 워크로드의 가정 평균 고장 간격(MTBF). baseCheckpointInterval이 없을 때
	// Daly 고차 근사식(FGCS 22 (2006) 식 37)으로 체크포인트 주기를 계산한다.
	// +optional
	AssumedMTBF *metav1.Duration `json:"assumedMTBF,omitempty"`

	// 볼륨(emptyDir 등) 백업 방식. tar: 멈춘 동안 압축 / snapshot-archive: 멈춘 동안 reflink 스냅샷, 재개 뒤 압축 /
	// snapshot-keep: 스냅샷을 그대로 백업으로 보관. 없으면 오퍼레이터의 --volume-backup-mode를 따르고,
	// reflink가 없으면 tar로 대체된다(status.lastVolumeBackupMode 참고).
	// +optional
	// +kubebuilder:validation:Enum=tar;snapshot-archive;snapshot-keep
	VolumeBackupMode string `json:"volumeBackupMode,omitempty"`
}

// Checkpoint의 생명주기 단계.
// +kubebuilder:validation:Enum=Monitoring;CheckpointRequested;Checkpointed;Restoring;Restored
type CheckpointPhase string

const (
	// 대상 Pod를 지켜보는 중. 진행 중인 체크포인트·복원이 없다.
	PhaseMonitoring CheckpointPhase = "Monitoring"
	// 체크포인트가 요청되어 진행 중이다.
	PhaseCheckpointRequested CheckpointPhase = "CheckpointRequested"
	// 가장 최근 체크포인트가 성공으로 끝났다.
	PhaseCheckpointed CheckpointPhase = "Checkpointed"
	// 장애를 감지해 마지막 체크포인트에서 복원하는 중이다.
	PhaseRestoring CheckpointPhase = "Restoring"
	// 가장 최근 복원이 성공으로 끝났다.
	PhaseRestored CheckpointPhase = "Restored"
)

// 대상 Pod의 컨테이너 하나가 가장 최근에 저장된 체크포인트 이미지. 컨테이너 정의(이미지·명령·환경변수 등)는
// 여기에 중복해 두지 않고 CheckpointStatus.PodSpec에 Pod 단위로 한 번만 저장한다.
type ContainerCheckpointRef struct {
	// 이 체크포인트가 속한 컨테이너의 이름.
	// +required
	ContainerName string `json:"containerName"`

	// 체크포인트가 기록된 containerd 이미지 참조. 복원은 이 참조로 만든다.
	// +required
	Ref string `json:"ref"`
}

// Checkpoint의 관찰된 상태.
type CheckpointStatus struct {
	// 이 리소스의 현재 단계.
	// +optional
	Phase CheckpointPhase `json:"phase,omitempty"`

	// 가장 최근 성공한 체크포인트의 시각.
	// +optional
	LastCheckpointTime *metav1.Time `json:"lastCheckpointTime,omitempty"`

	// 가장 최근 성공 체크포인트 시점의 대상 Pod 이름. 복원할 때는 원래 Pod가 없으므로
	// podNamespace·podUID와 함께 같은 정체성의 대체 Pod를 만드는 데 쓴다.
	// +optional
	PodName string `json:"podName,omitempty"`

	// 가장 최근 성공 체크포인트 시점의 Pod 네임스페이스.
	// +optional
	PodNamespace string `json:"podNamespace,omitempty"`

	// 가장 최근 성공 체크포인트 시점의 Pod UID.
	// +optional
	PodUID string `json:"podUID,omitempty"`

	// 가장 최근 성공 체크포인트 시점에 Pod가 있던 노드. 체크포인트 이미지는 그 노드의 containerd에만 있으므로
	// 대체 Pod는 스케줄러에 맡기지 않고 같은 노드에 고정한다.
	// +optional
	NodeName string `json:"nodeName,omitempty"`

	// 가장 최근 성공 체크포인트 시점의 Pod 레이블. 대체 Pod에 그대로 옮겨, 이 리소스의 셀렉터와
	// 원래 Service 셀렉터에 계속 맞게 한다(EndpointSlice는 쿠버네티스가 알아서 갱신).
	// +optional
	PodLabels map[string]string `json:"podLabels,omitempty"`

	// 컨테이너별 가장 최근 성공 체크포인트 참조. 복원은 이 참조로 만든다.
	// +optional
	ContainerCheckpoints []ContainerCheckpointRef `json:"containerCheckpoints,omitempty"`

	// 가장 최근 성공 체크포인트 시점의 spec.containers + spec.volumes(자동 주입된 서비스어카운트 토큰 볼륨·마운트 제외).
	// 복원 때 이것을 대체 Pod에 그대로 복사해, 필드를 하나씩 고르지 않고도 컨테이너 정의가 체크포인트 때와 같게 한다.
	// emptyDir의 *데이터*는 여기서 복원되지 않는다. 마운트 구조만 복원하며 데이터는 볼륨 백업이 따로 되살린다.
	// +optional
	PodSpec corev1.PodSpec `json:"podSpec,omitzero"`

	// 지금까지 만든 체크포인트의 총 횟수.
	// +optional
	// +kubebuilder:validation:Minimum=0
	CheckpointCount int32 `json:"checkpointCount,omitempty"`

	// 지금까지 수행한 복원의 총 횟수.
	// +optional
	// +kubebuilder:validation:Minimum=0
	RestoreCount int32 `json:"restoreCount,omitempty"`

	// 가장 최근 복원 시각.
	// +optional
	LastRestoreTime *metav1.Time `json:"lastRestoreTime,omitempty"`

	// 컨테이너별로 가장 최근에 복원한 체크포인트 참조. 다음 복원이 성공해 바뀔 때까지 고정되며 일반 GC에서 제외된다.
	// +optional
	RestoredFrom []ContainerCheckpointRef `json:"restoredFrom,omitempty"`

	// 가장 최근 복원된 Pod가 Ready가 된 시각(된 경우).
	// +optional
	LastRestoreReadyTime *metav1.Time `json:"lastRestoreReadyTime,omitempty"`

	// 복원된 Pod가 restoreHealthyPeriod 동안 Ready를 유지하지 못하고 연속으로 실패한 횟수. 다음 복원은
	// lastRestoreTime + 2초×2^(n-1)(최대 1000초) 뒤에 하며, 그만큼 Ready가 유지되면 0으로 돌아간다.
	// +optional
	// +kubebuilder:validation:Minimum=0
	ConsecutiveRestoreFailures int32 `json:"consecutiveRestoreFailures,omitempty"`

	// 연속 체크포인트 실패가 시작된 시각. 가장 최근 시도가 성공했으면 비어 있고, 다음 성공 때 지워진다.
	// +optional
	FirstFailedCheckpointTime *metav1.Time `json:"firstFailedCheckpointTime,omitempty"`

	// 가장 최근 체크포인트 시도가 실패한 시각. 실패한 시도는 재시도하지 않고 건너뛰며,
	// 다음 시도는 이 시각과 lastCheckpointTime 중 늦은 쪽에서 한 주기 뒤다.
	// +optional
	LastFailedCheckpointTime *metav1.Time `json:"lastFailedCheckpointTime,omitempty"`

	// 연속으로 실패한 체크포인트 시도 횟수. 두 번째 실패부터 CheckpointFailing 조건이 True가 된다.
	// +optional
	// +kubebuilder:validation:Minimum=0
	ConsecutiveCheckpointFailures int32 `json:"consecutiveCheckpointFailures,omitempty"`

	// 가장 최근 성공 체크포인트가 대상 Pod를 멈춘 시간. spec.checkpointCostEstimate가 없으면 주기 공식의 비용으로 쓴다.
	// +optional
	MeasuredCheckpointCost *metav1.Duration `json:"measuredCheckpointCost,omitempty"`

	// 가장 최근 성공 체크포인트가 실제로 쓴 볼륨 백업 방식. snapshot 모드를 요청했지만 reflink가 없으면 fallback-tar.
	// +optional
	LastVolumeBackupMode string `json:"lastVolumeBackupMode,omitempty"`

	// Checkpoint 리소스의 현재 상태를 나타내는 조건.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Checkpoints",type=integer,JSONPath=".status.checkpointCount"
// +kubebuilder:printcolumn:name="Restores",type=integer,JSONPath=".status.restoreCount"

// Checkpoint는 Pod 집합을 주기적으로 체크포인트하고, 장애가 나면 최신 체크포인트로 자동 복원하도록 선언하는 스키마.
type Checkpoint struct {
	metav1.TypeMeta `json:",inline"`

	// metadata는 표준 객체 메타데이터.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec은 원하는 상태.
	// +required
	Spec CheckpointSpec `json:"spec"`

	// status는 관찰된 상태.
	// +optional
	Status CheckpointStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// CheckpointList는 Checkpoint의 목록.
type CheckpointList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []Checkpoint `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &Checkpoint{}, &CheckpointList{})
		return nil
	})
}
