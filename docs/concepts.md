# 개념

checkpoint-operator에서 새로 정의했거나 고유한 의미로 쓰는 용어와, 체크포인트·복원이 어떻게 진행되는지를 설명합니다.

- [용어](#용어)
  - [리소스와 메타데이터](#리소스와-메타데이터)
  - [체크포인트와 복원](#체크포인트와-복원)
  - [노드 쪽 구성 요소](#노드-쪽-구성-요소)
  - [웹훅](#웹훅)
- [동작 상세](#동작-상세)
  - [체크포인트](#체크포인트)
  - [장애 감지와 복원](#장애-감지와-복원)
  - [Phase](#phase)
  - [정리](#정리)

## 용어

### 리소스와 메타데이터

| 용어 | 설명 |
|---|---|
| **`Checkpoint`** (CR) | 이 프로젝트가 추가하는 커스텀 리소스(`checkpoint.example.com/v1alpha1`, Namespaced). `spec.targetPodSelector`로 보호할 Pod를 지정하고, `status`에 마지막 체크포인트 정보와 복원에 필요한 Pod 정의를 기록합니다. |
| **복원 Pod** (restore Pod) | 장애 후 오퍼레이터가 `Checkpoint.status`의 Pod 정의로 다시 만드는 Pod. 원래 Pod와 이름·라벨·노드가 같고, `restartPolicy`는 항상 `Never`입니다. |
| **`checkpoint.example.com/restore-refs`** | 복원 Pod에 붙는 애너테이션. 컨테이너 이름별로 복원할 체크포인트 이미지를 JSON으로 담습니다. 오퍼레이터와 containerd 복원 패치 사이의 유일한 인터페이스입니다. |
| **`checkpoint.example.com/cleanup`** | `Checkpoint`에 붙는 finalizer. CR이 삭제되면 노드에 남은 체크포인트 이미지와 볼륨 백업을 정리한 뒤 제거됩니다. |

### 체크포인트와 복원

| 용어 | 설명 |
|---|---|
| **체크포인트 이미지** | containerd에 저장되는 컨테이너별 체크포인트(CRIU 이미지 + 메타데이터). 이름은 `checkpoint.local/auto/...`이며 `ctr -n k8s.io images ls`로 볼 수 있습니다. 노드 로컬에만 존재합니다. |
| **체크포인트 비용** (checkpoint cost) | 체크포인트 한 번 동안 대상 Pod가 멈춰 있는 시간. 매 체크포인트마다 측정해 `status.measuredCheckpointCost`에 기록하고, 주기 계산에 씁니다. |
| **Daly 주기** | `spec.assumedMTBF`(평균 고장 간격)와 체크포인트 비용으로 최적 체크포인트 주기를 계산하는 방식. J. T. Daly(2006)의 고차 근사식(식 37)을 씁니다. |
| **볼륨 백업** | CRIU가 저장하지 않는 `emptyDir`, `/dev/shm`, 이미지의 익명 `VOLUME` 내용을 체크포인트 때 별도로 백업하는 것. 복원 때 containerd 패치가 CRIU 복원 전에 되돌립니다. |
| **볼륨 백업 모드** | `tar`(멈춘 동안 압축), `snapshot-archive`(멈춘 동안 reflink 복사, 재개 후 압축), `snapshot-keep`(reflink 복사본을 그대로 보관, 기본값). reflink를 지원하지 않는 파일 시스템에서는 `fallback-tar`로 동작합니다. |
| **고정본** (pin) | 마지막으로 복원에 사용한 체크포인트(`status.restoredFrom`). 다음 복원을 시작해 새 복원 Pod를 만들 때까지 GC 대상에서 제외됩니다. |
| **복원 백오프** | 복원한 Pod가 `restoreHealthyPeriod`(10분) 동안 Ready를 유지하지 못하고 다시 실패하면, 다음 복원을 2초부터 2배씩(최대 1000초) 늦추는 것. |
| **복원 정체** (restore stuck) | 복원 Pod가 생성 후 2분 안에 Ready가 되지 못한 상태. 컨테이너 오류(`RunContainerError` 등)면 실패로 보고 재복원하고, 그 밖의 원인(`ContainerCreating`에서 멈춤 등)이면 `RestoreStuck` 이벤트로 알립니다. |

### 노드 쪽 구성 요소

| 용어 | 설명 |
|---|---|
| **containerd 복원 패치** | containerd v2.3.6의 CRI 플러그인에 대한 패치(`hack/containerd-restore-patch/`). `StartContainer` 호출 시 `restore-refs` 애너테이션이 있으면 컨테이너를 새로 시작하는 대신 체크포인트에서 복원합니다. containerd 프로세스 환경에 `CONTAINERD_CHECKPOINT_RESTORE_PATCH_ENABLED=true`가 있을 때만 활성화됩니다. |
| **CRIU IPC 패치** | CRIU v4.2.1에 대한 패치(`hack/criu-ipc-patch/`). 같은 Pod의 여러 컨테이너가 하나의 IPC 네임스페이스를 공유할 때, 같은 SysV 공유 메모리 객체를 컨테이너마다 다시 만들려다 실패하는 문제를 해결합니다. |
| **`skip-in-flight`** | `/etc/criu/runc.conf`에 설정하는 CRIU 옵션. 아직 accept되지 않은 연결이 listen 소켓에 있어도 dump가 실패하지 않게 합니다. |
| **TCP 연결 닫기** | 체크포인트는 열린 TCP 연결을 포함해 저장하지만, 복원 시에는 패치가 CRIU `tcp-close`를 지정해 그 연결들을 닫은 상태로 복원합니다. 애플리케이션은 재접속해야 합니다. |
| **pause marker** | 체크포인트를 위해 컨테이너를 멈추기(cgroup freeze) 직전에 남기는 기록(`pause-markers/`). 오퍼레이터나 containerd가 도중에 재시작돼도, 시작 시 이 기록을 보고 멈춘 채 남은 컨테이너를 재개합니다. |
| **장부 대조** (ledger reconciliation) | 오퍼레이터 시작 시 클러스터의 모든 `Checkpoint.status`에서 참조 중인 체크포인트 목록을 만들고, 노드에 남아 있지만 어디서도 참조하지 않는 이미지와 백업을 삭제하는 정리 작업. |
| **작업 디렉터리** | 노드의 `/var/lib/checkpoint-operator/` 아래 디렉터리들(`volume-backups`, `volume-snapshots`, `pause-markers`, `criu`, `logs`). 오퍼레이터는 시작할 때 앞의 셋을 권한 `0700`(root만 접근)으로 맞춥니다. 노드 설치 스크립트는 설치 전 상태를 `node-install`에 기록합니다. |
| **오퍼레이터 권한** | 오퍼레이터는 노드에서 root로 실행되지만 리눅스 권한(capability)은 다른 사용자의 파일을 읽는 `DAC_READ_SEARCH` 하나만 가집니다. containerd 소켓이 있는 `/run/containerd`(읽기 전용), cgroup, 노드 루트(읽기 전용)와 작업 디렉터리를 마운트합니다. containerd 소켓이 root 소유여야 접속할 수 있습니다. |

### 웹훅

| 이름 | 대상 | 동작 |
|---|---|---|
| **`pod-restore-guard`** | Pod 생성·수정(`pods/status` 포함) | `restore-refs` 애너테이션을 오퍼레이터 ServiceAccount만 설정할 수 있게 하고, 그 값이 실제로 이 Pod를 보호하는 `Checkpoint`의 체크포인트인지 검증합니다. 모든 네임스페이스(`kube-system` 제외)에서 이 애너테이션 값이 바뀌는 요청에만 호출되므로, 웹훅이 내려가도 일반 Pod 생성은 막히지 않습니다. `failurePolicy: Fail`. |
| **`checkpoint-restart-policy`** | `Checkpoint` 생성·수정 | 대상 Pod 중 `restartPolicy`가 `Never`가 아닌 것이 있으면 경고를 반환합니다. 거부하지 않습니다. `failurePolicy: Ignore`. |
| **`pod-restart-policy`** | Pod 생성 | 이미 있는 `Checkpoint`의 대상이 되는 Pod가 `restartPolicy: Never`가 아니면 경고를 반환합니다. 거부하지 않습니다. `failurePolicy: Ignore`. |

두 경고 웹훅과 `UnsupportedRestartPolicy` 조건은 Job·Deployment 같은 컨트롤러가 만든 Pod, 이미 끝난(`Succeeded`·`Failed`) Pod,
삭제 중인 Pod에는 경고하지 않습니다. 컨트롤러가 만든 Pod는 Pod에서 `restartPolicy`를 바꿀 수 없기 때문입니다.

## 동작 상세

![architecture](images/architecture.png)

### 체크포인트

1. 오퍼레이터는 노드마다 하나씩 DaemonSet으로 실행되며, 자기 노드에 있는 대상 Pod만 처리합니다.
   containerd에 접속하지 못하면 Ready가 되지 않습니다(`/readyz`).
2. 주기가 되면 pause marker를 남기고, Pod cgroup을 잠깐 얼린(cgroup freeze) 상태에서 모든 컨테이너를
   containerd로 일시 정지한 뒤 cgroup은 다시 풉니다. 모든 컨테이너가 같은 순간에 멈추게 하기 위해서입니다.
3. containerd를 통해 컨테이너별 CRIU 체크포인트 이미지를 만들고, 볼륨 백업을 만듭니다.
   `snapshot-*` 모드에서는 멈춘 동안 reflink 복사만 하고 압축은 재개 후 백그라운드에서 합니다.
4. 컨테이너를 재개하고 pause marker를 지웁니다.
5. 체크포인트 참조, Pod 정의(`spec.containers`, `spec.volumes`), 라벨, 노드, 측정한 체크포인트 비용을
   `Checkpoint.status`에 기록합니다. 이전 체크포인트는 고정본이 아니면 삭제합니다.

체크포인트가 실패하면 재시도하지 않고 다음 주기까지 기다립니다. 연속 2회째부터 `CheckpointFailing`
조건이 True가 됩니다.

### 장애 감지와 복원

1. 대상 Pod가 사라지거나 phase가 `Failed`가 되면 장애로 판단합니다. 대상 Pod가 정상 종료(exit 0)하면
   `TargetCompleted`로 보고 이후 체크포인트와 복원을 멈춥니다.
2. 같은 이름의 Pod가 `Failed`로 남아 있으면 지우고, 오퍼레이터가 만들지 않은 Pod가 실행 중이면 복원하지 않습니다(`RestoreBlocked`).
3. 기록된 Pod 정의로 복원 Pod를 만들어 원래 노드에 고정하고 `restore-refs` 애너테이션을 붙입니다.
4. kubelet이 CRI `StartContainer`를 호출하면, 패치된 containerd가 볼륨 백업을 되돌리고 CRIU 이미지로
   컨테이너를 복원합니다. containerd의 CRI 상태도 같은 호출 안에서 갱신하므로 kubelet은 정상적으로 시작된
   컨테이너로 인식합니다.
5. 복원 Pod가 Ready가 되면 `status.lastRestoreReadyTime`을 기록하고 `Monitoring`으로 돌아갑니다.

containerd만으로 CRIU 복원을 하면 kubelet이 모르는 컨테이너가 되어 orphan으로 정리됩니다.
복원을 kubelet이 관리하는 평범한 Pod 생성 경로 안에서 처리하는 것이 이 설계의 핵심입니다.

### Phase

```
Monitoring → CheckpointRequested → Checkpointed → (장애 감지) → Restoring → Restored → Monitoring
```

| Phase | 의미 |
|---|---|
| `Monitoring` | 다음 체크포인트 시각을 기다리며 대상 Pod를 감시 |
| `CheckpointRequested` | 체크포인트 진행 중 |
| `Checkpointed` | 체크포인트 완료 |
| `Restoring` | 복원 Pod 생성 중 |
| `Restored` | 복원 Pod가 Ready가 되는지 확인 중 |

### 정리

- `Checkpoint`를 삭제하면 `cleanup` finalizer가 노드의 체크포인트 이미지와 볼륨 백업을 지운 뒤 제거됩니다. 대상 Pod는 지우지 않고, 지운 이미지는 되돌릴 수 없습니다.
- 오퍼레이터 시작 시 pause marker로 멈춘 컨테이너를 재개하고, 장부 대조로 참조 없는 이미지와 백업을 삭제합니다.
- 실패한 복원의 CRIU 로그는 `/var/lib/checkpoint-operator/logs`에 보관됩니다.
