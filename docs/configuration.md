# 설정

- [Checkpoint 스펙](#checkpoint-스펙)
- [체크포인트 주기](#체크포인트-주기)
- [Checkpoint 상태](#checkpoint-상태)
- [매니저 옵션](#매니저-옵션)

## Checkpoint 스펙

```yaml
apiVersion: checkpoint.example.com/v1alpha1
kind: Checkpoint
metadata:
  name: my-checkpoint
spec:
  targetPodSelector:
    matchLabels:
      app: my-app
  assumedMTBF: 6h
```

| 필드 | 필수 | 설명 |
|---|---|---|
| `targetPodSelector` | ✅ | 같은 네임스페이스에서 대상 Pod를 고르는 라벨 셀렉터 |
| `baseCheckpointInterval` | | 고정 체크포인트 주기 |
| `assumedMTBF` | | 가정 평균 고장 간격. `baseCheckpointInterval`이 없으면 Daly 주기를 계산 |
| `checkpointCostEstimate` | | 체크포인트 비용 추정값. 없으면 측정값(`status.measuredCheckpointCost`) 사용 |
| `volumeBackupMode` | | `tar` / `snapshot-archive` / `snapshot-keep`. 없으면 매니저의 `--volume-backup-mode` |

대상 Pod는 `restartPolicy: Never`여야 합니다. 이유는 [README의 지원 범위와 제약](../README.md#지원-범위와-제약)을 참고하세요.

## 체크포인트 주기

다음 순서로 정해집니다.

1. `baseCheckpointInterval`
2. `assumedMTBF`와 체크포인트 비용(`checkpointCostEstimate`, 없으면 직전 측정값)으로 계산한 Daly 주기
3. 기본값 10분

주기는 직전 체크포인트가 끝나고 대상 Pod가 재개된 시각부터 셉니다. 첫 체크포인트는 `Checkpoint`를 만든 시각부터
셉니다. `assumedMTBF`만 지정하고 `checkpointCostEstimate`가 없으면 아직 측정한 비용이 없으므로 첫 주기는 기본값
10분이고, 첫 체크포인트 뒤부터 Daly 주기를 씁니다. 체크포인트가 실패하면 재시도하지 않고
다음 주기까지 기다립니다.

## Checkpoint 상태

`kubectl get checkpoints`는 `PHASE`, `CHECKPOINTS`(누적 체크포인트 수), `RESTORES`(누적 복원 수)를 보여 줍니다.
주요 `status` 필드는 다음과 같습니다.

| 필드 | 설명 |
|---|---|
| `phase` | 현재 단계([개념 문서의 Phase](concepts.md#phase)) |
| `lastCheckpointTime` | 마지막 성공 체크포인트 시각 |
| `podName`, `podNamespace`, `podUID`, `nodeName`, `podLabels`, `podSpec` | 마지막 체크포인트 시점의 대상 Pod 정보. 복원 Pod를 만들 때 사용 |
| `containerCheckpoints` | 컨테이너별 마지막 체크포인트 참조 |
| `restoredFrom` | 마지막 복원에 사용한 체크포인트(고정본) |
| `lastRestoreTime`, `lastRestoreReadyTime` | 마지막 복원 시각, 복원 Pod가 Ready가 된 시각 |
| `measuredCheckpointCost` | 마지막 체크포인트 동안 대상 Pod가 멈춘 시간 |
| `lastVolumeBackupMode` | 마지막 체크포인트에 실제로 쓰인 볼륨 백업 방식(`fallback-tar` 포함) |
| `consecutiveCheckpointFailures`, `consecutiveRestoreFailures` | 연속 실패 횟수 |
| `conditions` | [문제 해결 문서의 Conditions](troubleshooting.md#conditions) |

## 매니저 옵션

`config/manager/manager.yaml`의 `args`로 설정합니다.

| 옵션 | 기본값 | 설명 |
|---|---|---|
| `--volume-backup-mode` | `snapshot-keep` | `spec.volumeBackupMode`가 없는 `Checkpoint`의 볼륨 백업 방식 |
| `--max-concurrent-reconciles` | `4` | 동시에 처리하는 `Checkpoint` 수. 한 Pod의 체크포인트가 길어져도 다른 Pod의 장애 감지가 지연되지 않게 합니다 |
| `--webhook-cert-path` | (없음) | 웹훅 서버 인증서 디렉터리. 매니페스트는 `/tmp/k8s-webhook-server/serving-certs` |
| `--health-probe-bind-address` | `:8081` | `/healthz`, `/readyz` 주소. `/readyz`는 containerd에 접속할 수 있을 때만 성공합니다 |
