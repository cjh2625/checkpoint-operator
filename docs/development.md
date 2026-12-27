# 개발

- [저장소 구조](#저장소-구조)
- [빌드와 테스트](#빌드와-테스트)
- [생성 파일](#생성-파일)

## 저장소 구조

```
.
├── api/v1alpha1/                 # Checkpoint API 타입
├── cmd/main.go                   # 매니저 진입점
├── internal/
│   ├── controller/               # Reconciler: 주기 계산, 장애 감지, 복원, 백오프, 정리
│   ├── checkpoint/               # containerd 체크포인트, 볼륨 백업, pause marker, 작업 디렉터리
│   ├── restartpolicy/            # restartPolicy 판정(컨트롤러·웹훅 공용)
│   └── webhook/                  # Admission webhooks
├── config/
│   ├── crd/                      # CRD (생성 파일)
│   ├── rbac/                     # RBAC (role.yaml은 생성 파일)
│   ├── manager/                  # 매니저 DaemonSet
│   ├── default/                  # CRD + RBAC + 매니저 kustomization
│   ├── webhook/                  # 웹훅 매니페스트 (수동 관리, config/default에 미포함)
│   └── samples/                  # 예제
├── docs/                         # 문서
├── hack/
│   ├── containerd-restore-patch/ # containerd 패치, build.sh, install.sh
│   ├── criu-ipc-patch/           # CRIU 패치, build.sh
│   ├── install-node.sh           # 노드 패치 설치·롤백
│   ├── install-cluster.sh        # 오퍼레이터·웹훅 설치
│   ├── uninstall-cluster.sh      # 오퍼레이터·웹훅 제거
│   └── webhook-cabundle.sh       # 웹훅 caBundle 주입·적용·검증
├── Dockerfile
└── Makefile
```

## 빌드와 테스트

| 명령 | 설명 |
|---|---|
| `make build` | 매니저 바이너리 빌드(`bin/manager`) |
| `make test` | 단위 테스트(envtest) |
| `make manifests generate` | API 타입·마커 변경 후 CRD, RBAC, DeepCopy 재생성 |
| `make lint` | golangci-lint |
| `make run` | 현재 kubeconfig로 매니저 실행. 노드의 containerd와 cgroup에 접근하므로 노드에서 root로 실행해야 동작합니다 |
| `make docker-build IMG=<이미지>` | 매니저 이미지 빌드 |
| `make deploy IMG=<이미지>` | 지정한 이미지로 CRD·매니저 배포(웹훅은 `hack/install-cluster.sh`가 등록) |

`v*` 태그를 푸시하면 GitHub Actions(`.github/workflows/release.yml`)가 `ghcr.io/cjh2625/checkpoint-operator:<태그>` 이미지를 `linux/amd64`로 빌드해 게시합니다.

## 생성 파일

`config/crd/bases/`, `config/rbac/role.yaml`, `zz_generated.*.go`는 생성 파일이므로 직접 수정하지 않습니다.

`config/webhook/manifests.yaml`은 `+kubebuilder:webhook` 마커가 없어 수동으로 관리합니다. `caBundle`에는
자리표시자만 두고 실제 인증서를 넣지 않습니다. 마커를 추가하면 `make manifests`가 이 파일을 덮어쓸 수 있으니
`git diff`로 확인하세요.
