# 설치

- [요구 사항](#요구-사항)
- [1. 노드 준비](#1-노드-준비)
- [2. 노드 패치 설치](#2-노드-패치-설치)
- [3. 오퍼레이터 설치](#3-오퍼레이터-설치)
- [4. 복원 확인](#4-복원-확인)
- [그만두기와 제거](#그만두기와-제거)

## 요구 사항

| 항목 | 값 | 비고 |
|---|---|---|
| 노드 | 단일 노드, **amd64**, cgroup v2, systemd | 오퍼레이터 이미지는 amd64용만 제공합니다 |
| containerd | **v2.3.6** | 복원 패치가 이 버전에 맞춰져 있어 다른 버전에서는 노드 패치 설치가 멈춥니다 |
| CRIU | v4.2.1 | 노드 패치 설치 스크립트가 직접 빌드하므로 따로 설치하지 않아도 됩니다 |
| Kubernetes | v1.37.1에서 검증 | 웹훅 조건(`matchConditions`)을 쓰므로 v1.30 이상이 필요합니다 |
| OS | Ubuntu 24.04 LTS에서 검증 | 다른 배포판은 아래 패키지 이름이 다를 수 있습니다 |
| 빌드 도구 | Go 1.26.8 이상, CRIU 빌드 패키지 | 노드 패치를 노드에서 소스로 빌드합니다 |

이 문서는 클러스터를 신뢰된 사용자만 쓰는 단일 노드 환경을 전제로 합니다.

## 1. 노드 준비

이미 위 조건(특히 containerd v2.3.6)에 맞는 Kubernetes 클러스터가 있으면 [2단계](#2-노드-패치-설치)로 넘어갑니다.

빈 서버에서 시작한다면 Kubernetes 공식 문서대로 kubeadm 단일 노드 클러스터를 만듭니다.

- [kubeadm 설치](https://kubernetes.io/docs/setup/production-environment/tools/kubeadm/install-kubeadm/): swap, 포트 등 서버 요구 사항
- [컨테이너 런타임](https://kubernetes.io/docs/setup/production-environment/container-runtimes/): 커널 모듈, sysctl, cgroup 드라이버
- [kubeadm으로 클러스터 만들기](https://kubernetes.io/docs/setup/production-environment/tools/kubeadm/create-cluster-kubeadm/)
- [Pod 네트워크 플러그인](https://kubernetes.io/docs/concepts/cluster-administration/addons/): 하나를 골라 설치해야 합니다. 검증은 [Flannel](https://github.com/flannel-io/flannel)로 했습니다.

이 프로젝트에 맞추려면 그 과정에서 아래 값만 지키면 됩니다. 명령은 Ubuntu 24.04 amd64에서 검증한 것입니다.

### containerd는 v2.3.6으로

Docker의 apt 저장소에서 `containerd.io` 패키지를 정확한 버전으로 설치하고 업데이트를 보류합니다.

```bash
sudo install -m 0755 -d /etc/apt/keyrings
curl -fsSL https://download.docker.com/linux/ubuntu/gpg | sudo gpg --dearmor -o /etc/apt/keyrings/docker.gpg
echo "deb [arch=amd64 signed-by=/etc/apt/keyrings/docker.gpg] https://download.docker.com/linux/ubuntu noble stable" | sudo tee /etc/apt/sources.list.d/docker.list
sudo apt-get update
sudo apt-get install -y 'containerd.io=2.3.6-1~ubuntu.24.04~noble'
sudo apt-mark hold containerd.io
```

이 패키지의 기본 설정은 Kubernetes가 쓰는 CRI 기능이 꺼져 있으므로 기본 설정을 새로 만들고 systemd cgroup 드라이버를 켭니다.
`containerd config default`는 반드시 `sudo`로 실행합니다. 일반 사용자로 실행하면 그 사용자가 containerd 소켓의 소유자로 설정되어,
오퍼레이터가 소켓에 접근하지 못해 체크포인트가 만들어지지 않습니다.

```bash
sudo containerd config default | sed 's/SystemdCgroup = false/SystemdCgroup = true/' | sudo tee /etc/containerd/config.toml > /dev/null
sudo systemctl restart containerd
```

### Kubernetes는 v1.37.1로

```bash
curl -fsSL https://pkgs.k8s.io/core:/stable:/v1.37/deb/Release.key | sudo gpg --dearmor -o /etc/apt/keyrings/kubernetes-apt-keyring.gpg
echo 'deb [signed-by=/etc/apt/keyrings/kubernetes-apt-keyring.gpg] https://pkgs.k8s.io/core:/stable:/v1.37/deb/ /' | sudo tee /etc/apt/sources.list.d/kubernetes.list
sudo apt-get update
sudo apt-get install -y kubelet=1.37.1-1.1 kubeadm=1.37.1-1.1 kubectl=1.37.1-1.1
sudo apt-mark hold kubelet kubeadm kubectl
```

Flannel을 쓰면 `kubeadm init`에 Flannel의 기본 Pod 대역을 줍니다. 이 대역이 서버의 기존 네트워크와 겹치지 않아야 합니다.

```bash
sudo kubeadm init --kubernetes-version v1.37.1 --pod-network-cidr=10.244.0.0/16
```

kubeconfig 설정과 Flannel 설치는 공식 문서대로 합니다. 단일 노드이므로 컨트롤 플레인 노드에도 Pod가 뜨도록 제한(taint)을 풉니다.

```bash
kubectl taint nodes --all node-role.kubernetes.io/control-plane-
```

### 노드 패치 빌드 도구

2단계에서 패치한 containerd와 CRIU를 노드에서 빌드하므로 Go와 CRIU 빌드 패키지가 필요합니다.
Go는 containerd v2.3.6이 요구하는 1.26.8 이상을 [go.dev](https://go.dev/dl/)에서 설치합니다(검증은 1.27.1).

```bash
sudo apt-get install -y build-essential git pkg-config libprotobuf-dev libprotobuf-c-dev protobuf-c-compiler protobuf-compiler python3-protobuf libcap-dev libnl-3-dev uuid-dev libnet1-dev libbsd-dev libgnutls28-dev libnftables-dev
```

## 2. 노드 패치 설치

저장소를 받아 그 루트에서 실행합니다. `--branch v0.1.0`은 설치 스크립트와 설정을 오퍼레이터 이미지(`v0.1.0`)와 같은 버전으로 받기 위한 것입니다.

```bash
git clone --branch v0.1.0 https://github.com/cjh2625/checkpoint-operator && cd checkpoint-operator
```

```bash
sudo ./hack/install-node.sh
```

containerd v2.3.6과 CRIU v4.2.1 소스를 받아 이 저장소의 패치를 적용해 빌드하고, 노드의 containerd와 CRIU를 교체합니다. 설치 전 상태는 따로 기록해 두며, 설치 도중 containerd가 뜨지 않으면 자동으로 원래대로 되돌립니다. 빌드 도구가 없으면 아무것도 바꾸지 않고 필요한 설치 명령을 출력합니다. 다시 실행해도 안전합니다.

## 3. 오퍼레이터 설치

`kubectl`이 이 클러스터를 가리키는 곳에서 실행합니다.

```bash
./hack/install-cluster.sh
```

웹훅 인증서, CRD와 오퍼레이터, 웹훅을 차례로 설치하고 웹훅이 실제로 응답하는지까지 확인합니다. 다시 실행해도 안전합니다.
오퍼레이터가 containerd에 접속하지 못하면 원인을 보여 주고 실패합니다.

```bash
kubectl get pods -n pco-system    # READY가 1/1
```

## 4. 복원 확인

1초마다 카운터를 출력하는 Pod와, 그 Pod를 15초마다 체크포인트하는 `Checkpoint`를 만듭니다. 대상 Pod는 `restartPolicy: Never`여야 합니다.

```bash
kubectl apply -f config/samples/single_counter_pod.yaml
kubectl apply -f config/samples/checkpoint_v1alpha1_single_counter.yaml
```

`CHECKPOINTS`가 1 이상이 될 때까지 기다린 뒤 카운터를 확인하고 Pod를 강제로 지웁니다.

```bash
kubectl get checkpoints -w
```

```bash
kubectl logs single-counter-pod --tail=3
kubectl delete pod single-counter-pod --force --grace-period=0
```

같은 이름의 Pod가 몇 초 안에 다시 뜨고 `RESTORES`가 1이 됩니다. 카운터가 `a=0`이 아니라 마지막 체크포인트 시점의 값부터 이어지면 복원된 것입니다.

```bash
kubectl logs single-counter-pod --tail=3
```

`Checkpoint`의 필드는 [설정 문서](configuration.md)를 참고하세요.

## 그만두기와 제거

`Checkpoint`는 Pod가 아니라 "이 라벨의 Pod를 체크포인트하라"는 설정 객체입니다. 지금 있는 `Checkpoint`는 다음으로 봅니다.

```bash
kubectl get checkpoints -A
```

> **`Checkpoint`를 지우면 그 `Checkpoint`가 노드에 저장한 체크포인트 이미지와 볼륨 백업도 함께 지워지며 되돌릴 수 없습니다.**
> 어떤 방법으로 지우든(아래 세 경우 모두) 같습니다. 대상 Pod는 지우지 않습니다.

정리는 **`Checkpoint` → 대상 Pod → 오퍼레이터** 순서로 합니다.

- `Checkpoint`가 있는 상태에서 대상 Pod를 먼저 지우면, 오퍼레이터가 장애로 보고 Pod를 다시 복원합니다.
- 오퍼레이터를 먼저 지우면, 노드의 체크포인트 파일을 정리할 주체가 없어 `Checkpoint` 삭제가 끝나지 않습니다.
- 오퍼레이터 Pod만 지우면 DaemonSet이 곧바로 다시 만듭니다. 오퍼레이터를 멈추려면 아래 제거 스크립트를 씁니다.

### 체크포인트만 그만두기

```bash
kubectl delete checkpoint single-counter-checkpoint
```

대상 Pod는 그대로 계속 실행되고, 이후에는 Pod가 사라져도 복원되지 않습니다. 여러 개를 지울 때는 이름을 이어서 쓰거나,
한 네임스페이스의 전부는 `kubectl delete checkpoints --all -n <네임스페이스>`, 클러스터 전체는 `kubectl delete checkpoints --all -A`를 씁니다.

### 대상 Pod까지 정리

`Checkpoint`를 지운 뒤 Pod를 지웁니다.

```bash
kubectl delete checkpoint single-counter-checkpoint
kubectl delete pod single-counter-pod
```

### 오퍼레이터 제거

남은 `Checkpoint`를 모두 지운 뒤 제거 스크립트를 실행합니다.

```bash
kubectl delete checkpoints --all -A
./hack/uninstall-cluster.sh --yes
```

웹훅, 오퍼레이터, CRD, `pco-system` 네임스페이스를 지웁니다. `Checkpoint`가 하나라도 남아 있으면 그 목록을 보여 주고 아무것도 지우지 않은 채 멈춥니다.

### 노드를 원래대로

```bash
sudo ./hack/install-node.sh --rollback
```

노드 패치 설치 전의 containerd·CRIU 바이너리와 설정으로 되돌립니다. 1단계에서 만든 클러스터까지 지우려면 `sudo kubeadm reset -f`를 실행합니다.
