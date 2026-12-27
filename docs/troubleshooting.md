# 문제 해결

- [상태 확인](#상태-확인)
- [Conditions](#conditions)
- [Events](#events)
- [로그](#로그)
- [자주 발생하는 문제](#자주-발생하는-문제)

## 상태 확인

```bash
kubectl get pods -n pco-system
kubectl get checkpoints -A
```

오퍼레이터 Pod는 `1/1`이어야 합니다.

```
NAME                        PHASE        CHECKPOINTS   RESTORES
single-counter-checkpoint   Monitoring   12            1
```

```bash
kubectl describe checkpoint <name>
```

## Conditions

| Type | True일 때 |
|---|---|
| `UnsupportedRestartPolicy` | 대상 Pod 중 `restartPolicy`가 `Never`가 아닌 것이 있음(컨트롤러가 만든 Pod, 끝났거나 삭제 중인 Pod는 제외) |
| `CheckpointFailing` | 체크포인트가 2회 이상 연속 실패 |
| `RestoreFailing` | 복원된 Pod가 `restoreHealthyPeriod`(10분) 안에 연속 실패해 복원 백오프 중 |
| `TargetCompleted` | 대상 Pod가 정상 종료(exit 0). 이후 체크포인트·복원을 하지 않음 |

## Events

| Reason | 의미 |
|---|---|
| `CheckpointFailed` | 체크포인트 1회 실패 |
| `VolumeBackupFallback` | 요청한 `snapshot-*` 모드에 필요한 reflink를 노드 파일 시스템이 지원하지 않아, 멈춘 동안 압축하는 방식(`fallback-tar`)으로 대체함. 대체가 시작될 때 한 번 |
| `RestoreStuck` | 복원 Pod가 2분 넘게 시작되지 못함. 메시지에 Pod의 대기 사유와 최근 Warning 이벤트 포함 |
| `RestoringTerminatedPod` | `Failed`로 남은 대상 Pod를 지우고 복원 |
| `RestoringStuckPod` | 컨테이너 오류로 시작하지 못한 복원 Pod를 지우고 재복원 |
| `RestoreFailedAgain` | 복원한 Pod가 `restoreHealthyPeriod` 안에 다시 실패. 다음 복원 시각 포함 |
| `RestoreBlocked` | 같은 이름의 Pod가 실행 중이라 복원하지 못함(오퍼레이터가 만든 Pod가 아니면 지우지 않음) |
| `UnsupportedRestartPolicy` | `restartPolicy`가 `Never`가 아닌 대상 Pod를 처음 발견 |
| `TargetCompleted` | 대상 Pod가 정상 종료 |

## 로그

```bash
kubectl logs -n pco-system -l app.kubernetes.io/name=checkpoint-operator --tail=100
```

로그는 JSON 형식입니다. 복원이 실패하면 containerd 패치가 CRIU 로그를 노드의
`/var/lib/checkpoint-operator/logs`에 보관합니다.

노드에 남은 체크포인트 이미지는 다음으로 확인합니다.

```bash
sudo ctr -n k8s.io images ls | grep checkpoint.local/auto
```

## 자주 발생하는 문제

| 증상 | 확인할 것 |
|---|---|
| 매니저 Pod가 `0/1`(Ready 아님)이고 체크포인트가 만들어지지 않음 | 오퍼레이터가 containerd에 접속하지 못함. 원인은 `kubectl describe checkpoint <이름>`의 `CheckpointFailed` 이벤트에 나옴(`Checkpoint`가 아직 없으면 매니저 로그 `kubectl logs -n pco-system -l app.kubernetes.io/name=checkpoint-operator`). `permission denied`면 `/etc/containerd/config.toml`을 일반 사용자로 만든 경우이므로 `sudo containerd config default`로 다시 만들고 containerd 재시작 |
| 매니저 Pod가 `ContainerCreating`에 머묾 | `pco-system`에 `pco-webhook-server-cert` Secret이 있는지. 없으면 `./hack/install-cluster.sh`를 다시 실행 |
| 체크포인트는 되지만 복원 Pod가 처음부터 시작함 | 패치된 containerd가 설치·활성화됐는지(`systemctl show containerd -p Environment`에 `CONTAINERD_CHECKPOINT_RESTORE_PATCH_ENABLED=true`). 없으면 `sudo ./hack/install-node.sh` 다시 실행 |
| 체크포인트가 매번 실패함 | 매니저 로그의 오류 메시지. 리슨 소켓 관련 오류면 `/etc/criu/runc.conf`에 `skip-in-flight`가 있는지 |
| 다중 컨테이너 Pod 복원이 `File exists`로 실패함 | 패치한 CRIU가 쓰이는지(`criu --version`이 4.2.1, `command -v criu`가 노드 설치 스크립트가 설치한 경로) |
| `lastVolumeBackupMode`가 `fallback-tar` | 노드 파일 시스템이 reflink를 지원하지 않음. 동작은 하지만 멈춤 시간이 길어짐 |
| 복원 Pod 생성이 거부됨 | 매니저가 내려가 있으면 `pod-restore-guard`(`failurePolicy: Fail`)가 응답하지 못해 `restore-refs`가 붙은 Pod가 거부됨. 매니저가 다시 Ready가 되면 복원이 이어짐 |
| 매니저가 Ready인데 응답하지 않을 때 Pod·Checkpoint 생성이 약 3초 느려짐 | 경고용 웹훅(`failurePolicy: Ignore`)의 `timeoutSeconds: 3`에 의한 것으로, 요청 자체는 성공함 |
