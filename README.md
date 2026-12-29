# checkpoint-operator

CRIU 기반 Checkpoint/Restore로 Kubernetes Pod를 자동 장애 복구하는 Operator입니다.
대상 Pod를 주기적으로 체크포인트하고, Pod가 사라지거나 실패하면 마지막 체크포인트에서
같은 정체성의 Pod로 복원합니다.

## 목차

- [소개](#소개)
- [동작 방식](#동작-방식)
- [지원 범위와 제약](#지원-범위와-제약)
- [설치 및 복원 확인](#설치-및-복원-확인)
- [저장소 구조](#저장소-구조)
- [문서](#문서)
- [라이선스](#라이선스)

## 소개

Pod가 실패하거나 삭제되면 메모리에 남아 있던 실행 상태가 사라집니다. checkpoint-operator는
[CRIU](https://criu.org/)를 사용해 대상 Pod의 실행 상태를 주기적으로 저장합니다. Pod가 사라지거나
실패하면 원래 노드에 복원 Pod를 만들고, 마지막 체크포인트부터 실행을 이어갑니다.

애플리케이션 코드에 별도의 저장·복원 로직을 추가할 필요가 없습니다. [복원 예제](docs/installation.md#4-복원-확인)에서는
Pod를 삭제한 뒤에도 카운터가 저장된 시점부터 이어지는 모습을 확인할 수 있습니다.

**주요 기능**

- `Checkpoint` 커스텀 리소스 하나로 대상 Pod를 지정하면 체크포인트, 장애 감지, 복원을 자동으로 수행
- 평균 고장 간격(MTBF)과 측정한 체크포인트 비용으로 체크포인트 주기 자동 계산(Daly 2006)
- `emptyDir`, `/dev/shm` 등 CRIU가 저장하지 않는 볼륨 내용도 백업·복원
- 공유 SysV IPC를 쓰는 다중 컨테이너 Pod 복원
- kubelet 수정 없음

## 동작 방식

![checkpoint-operator architecture](docs/images/architecture.png)

1. **체크포인트**: 오퍼레이터(노드마다 DaemonSet)가 주기마다 대상 Pod를 멈추고, containerd를 통해 CRIU
   체크포인트와 볼륨 백업을 만든 뒤 재개합니다. 체크포인트 참조와 Pod 정의는 `Checkpoint.status`에 기록합니다.
2. **복원 Pod 생성**: 대상 Pod가 사라지거나 `Failed`가 되면, 기록된 Pod 정의로 같은 이름의 복원 Pod를
   만들고 `checkpoint.example.com/restore-refs` 애너테이션을 붙입니다.
3. **스케줄**: 복원 Pod는 체크포인트가 있는 원래 노드에 고정됩니다.
4. **컨테이너 시작**: kubelet은 평소처럼 CRI `StartContainer`를 호출합니다.
5. **복원**: 패치된 containerd가 애너테이션을 보고 새로 시작하는 대신 체크포인트에서 복원합니다.

containerd만으로 CRIU 복원을 하면 kubelet이 모르는 컨테이너가 되어 정리되어 버립니다.
복원을 kubelet이 관리하는 평범한 Pod 생성 경로 안에서 처리하는 것이 이 설계의 핵심입니다.
용어와 상세 흐름은 [개념](docs/concepts.md)을 참고하세요.

## 지원 범위와 제약

| 복원되는 상태 | 비고 |
|---|---|
| 프로세스 메모리와 실행 상태 | CRIU |
| 컨테이너 쓰기 가능 레이어 | |
| `emptyDir`, `/dev/shm`, 이미지의 익명 `VOLUME` | 볼륨 백업으로 복원. 마운트 루트의 mode·owner 포함 |
| hostPath / PVC | 노드에 남아 있는 데이터를 그대로 사용 |
| 다중 컨테이너 Pod(공유 SysV IPC 포함) | CRIU IPC 패치 필요 |
| Service 접근 | 복원 Pod가 같은 라벨을 가지므로 EndpointSlice가 자동 갱신 |

- **대상 Pod는 `restartPolicy: Never`여야 합니다.** 다른 값이면 컨테이너만 종료됐을 때 kubelet이 같은 Pod 안에서
  컨테이너를 처음부터 재시작하므로 복원이 일어나지 않습니다.
- **bare Pod와 `backoffLimit`이 1 이상인 Job만 지원합니다.** 복원 Pod는 원래 라벨을 그대로 가지므로 Job이
  다시 받아들이지만, `backoffLimit: 0`이면 Pod 실패가 곧 Job 실패라 Job이 복원 Pod를 종료시킵니다.
  Deployment/ReplicaSet이 관리하는 Pod는 해당 컨트롤러가 만드는 새 Pod와 복원 Pod가 충돌할 수 있습니다.
- **노드 장애는 범위 밖입니다.** 체크포인트는 해당 노드에만 저장됩니다.
- **단일 노드 클러스터에서만 검증했습니다**(Kubernetes v1.37.1, containerd v2.3.6, CRIU v4.2.1).
  신뢰된 사용자만 쓰는 클러스터를 전제로 합니다.
- **amd64 노드만 지원합니다.** 오퍼레이터 이미지를 amd64용으로만 제공합니다.
- **체크포인트 동안 대상 Pod가 멈춥니다.** 멈춤 시간은 메모리·볼륨 크기에 비례합니다.
- **TCP 연결은 닫힌 상태로 복원됩니다.** 애플리케이션이 재접속해야 합니다.
- **init 컨테이너와 네이티브 사이드카는 체크포인트하지 않습니다.**
- **SysV 세마포어의 `SEM_UNDO`는 복원되지 않습니다.** 프로세스가 죽으면 락이 풀린다고 가정하는 애플리케이션은
  복원 뒤 락이 남을 수 있습니다.
- **GPU(CUDA) 작업은 지원하지 않습니다.** CRIU가 GPU 메모리를 저장하지 못합니다.
- **user namespace(`hostUsers: false`)를 쓰는 Pod는 검증하지 않았습니다.**

## 설치 및 복원 확인

containerd v2.3.6을 쓰는 단일 노드 Kubernetes(v1.30 이상, amd64)에서 저장소를 받아 다음 두 명령으로 설치합니다.

```bash
git clone --branch v0.1.0 https://github.com/cjh2625/checkpoint-operator && cd checkpoint-operator
sudo ./hack/install-node.sh     # 노드: 패치한 containerd·CRIU 설치
./hack/install-cluster.sh       # 클러스터: 오퍼레이터와 웹훅 설치
```

요구 사항, 빈 서버에서 노드를 준비하는 방법, 복원 예제, 그만두기와 제거 방법은 [설치 문서](docs/installation.md)를 참고하세요.

## 저장소 구조

```
.
├── api/v1alpha1/       # Checkpoint API 타입
├── cmd/                # 매니저 진입점
├── internal/
│   ├── controller/     # Reconciler: 주기 계산, 장애 감지, 복원, 정리
│   ├── checkpoint/     # containerd 체크포인트, 볼륨 백업
│   ├── restartpolicy/  # restartPolicy 판정
│   └── webhook/        # Admission webhooks
├── config/             # CRD, RBAC, 매니저, 웹훅 매니페스트와 예제(samples/)
├── hack/               # containerd·CRIU 패치, 노드·클러스터 설치 스크립트
└── docs/               # 문서
```

## 문서

| 문서 | 내용 |
|---|---|
| [개념](docs/concepts.md) | 프로젝트 용어, 체크포인트·복원 상세 흐름, Phase |
| [설치](docs/installation.md) | 노드 준비, 노드 패치·오퍼레이터 설치, 복원 확인, 그만두기와 제거 |
| [설정](docs/configuration.md) | `Checkpoint` 스펙과 상태, 체크포인트 주기, 매니저 옵션 |
| [문제 해결](docs/troubleshooting.md) | Conditions, Events, 로그, 자주 발생하는 문제 |
| [개발](docs/development.md) | 저장소 구조, 빌드·테스트, 생성 파일 |

**참고 자료**

- [CRIU](https://criu.org/Main_Page)
- [KEP-5823: Pod-Level Checkpoint/Restore](https://github.com/kubernetes/enhancements/issues/5823)
- [kubelet Checkpoint API](https://kubernetes.io/docs/reference/node/kubelet-checkpoint-api)
- J. T. Daly, "A higher order estimate of the optimum checkpoint interval for restart dumps",
  *Future Generation Computer Systems* 22 (2006)

## 라이선스

Copyright 2026 cjh2625.

[Apache License 2.0](LICENSE)에 따라 배포됩니다.

단, `hack/criu-ipc-patch/criu-ipc-restore.patch`는 [CRIU](https://criu.org/)(GPL-2.0)를 수정하는 패치이므로
CRIU와 같은 GPL-2.0을 따릅니다.
