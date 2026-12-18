#!/usr/bin/env bash
# 클러스터 쪽 설치를 한 번에 한다: 웹훅 인증서 Secret, 매니저(CRD 포함), 웹훅 등록·검증, 대상 네임스페이스 라벨.
# 다시 실행해도 안전하다(이미 된 단계는 그대로 두거나 같은 결과로 다시 적용한다). 저장소 파일은 고치지 않는다.
# 노드 쪽(containerd·CRIU 패치)은 이 스크립트가 하지 않는다.
#
# 사용법: hack/install-cluster.sh [--namespace NS]
#   -n, --namespace NS   오퍼레이터가 보호·사용할 네임스페이스(이미 있어야 한다). 첫 버전은 하나만 받는다. pco-system은 안 된다.
#                        생략하면 라벨 단계만 건너뛰고 나머지를 설치한다. 네임스페이스를 만든 뒤 이 옵션으로 다시 실행하거나 직접 라벨을 붙인다.
# 환경변수: KUBECTL(기본 kubectl)
# 범위: 신뢰된 사용자만 쓰는 단일 노드 클러스터. 네임스페이스 라벨은 복원 권한 경계가 아니다.
# 필요: kubectl, openssl, base64
set -euo pipefail

NS=""
KUBECTL=${KUBECTL:-kubectl}
OP_NS=pco-system
SECRET=pco-webhook-server-cert
VWC=validating-webhook-configuration
WEBHOOK_HOST=pco-webhook-service.pco-system.svc
LABEL=checkpoint-operator-enabled
# 설치기가 라벨을 붙인 네임스페이스만 제거 때 되돌리려고 따로 표시한다(hack/uninstall-cluster.sh가 이 라벨로 찾는다).
MARK=checkpoint.example.com/installed-by
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
MANIFEST=$ROOT/config/webhook/manifests.yaml

die() { echo "ERROR: $*" >&2; exit 1; }
k() { "$KUBECTL" "$@"; }
usage() { sed -n '2,/^set -e/p' "$0" | sed '$d' | sed 's/^# \{0,1\}//'; exit 2; }

while [ $# -gt 0 ]; do
	case $1 in
	-n | --namespace) [ $# -ge 2 ] || usage; NS=$2; shift 2 ;;
	-h | --help) usage ;;
	*) echo "unknown option: $1" >&2; usage ;;
	esac
done
if [ -n "$NS" ]; then
	[[ "$NS" =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ ]] || die "올바른 네임스페이스 이름이 아니다: $NS"
	[ "$NS" != "$OP_NS" ] || die "$OP_NS 는 대상 네임스페이스가 될 수 없다: 웹훅(Fail)이 오퍼레이터 자신의 Pod 생성을 막을 수 있다."
fi

# ---------- 1. 사전 확인 ----------
for c in "$KUBECTL" openssl base64; do command -v "$c" > /dev/null || die "$c not found"; done
echo "context   : $(k config current-context 2> /dev/null || echo '(none)')"
cur=""
if [ -n "$NS" ]; then
	k get namespace "$NS" > /dev/null 2>&1 || die "namespace $NS not found (create it first: kubectl create namespace $NS, 또는 --namespace 없이 설치하고 나중에 라벨을 붙인다)"
	# 웹훅은 라벨 값이 true인 네임스페이스만 본다. 다른 값이면 설치가 끝나도 보호되지 않으므로 클러스터를 바꾸기 전에 멈춘다.
	cur=$(k get namespace "$NS" -o "jsonpath={.metadata.labels.$LABEL}")
	{ [ -z "$cur" ] || [ "$cur" = true ]; } || die "namespace $NS 의 $LABEL=$cur 는 웹훅이 인식하는 값(true)이 아니다. 라벨을 고치거나 지우고 다시 실행한다."
fi

T=$(mktemp -d)
trap 'rm -rf "$T"' EXIT
chmod 700 "$T"
umask 077

# ---------- 2. pco-system과 웹훅 인증서 Secret ----------
k get namespace "$OP_NS" > /dev/null 2>&1 || k create namespace "$OP_NS" > /dev/null
# 예전 안내(pco-system에 라벨)로 설치했다면 옛 웹훅(Fail)이 오퍼레이터 자신의 Pod 생성을 막아 아래 rollout이 멈출 수 있다. pco-system은 라벨 대상이 아니다.
k label namespace "$OP_NS" "$LABEL-" > /dev/null
if k get secret "$SECRET" -n "$OP_NS" > /dev/null 2>&1; then
	# 있는 Secret은 바꾸지 않는다. 문제가 있으면 이유만 알리고 멈춘다.
	k get secret "$SECRET" -n "$OP_NS" -o 'jsonpath={.data.tls\.crt}' | base64 -d > "$T/tls.crt" 2> /dev/null || true
	k get secret "$SECRET" -n "$OP_NS" -o 'jsonpath={.data.tls\.key}' | base64 -d > "$T/tls.key" 2> /dev/null || true
	FIX="Secret을 지우고 다시 실행하면 새 인증서를 만든다: kubectl -n $OP_NS delete secret $SECRET"
	openssl x509 -in "$T/tls.crt" -noout > /dev/null 2>&1 || die "Secret $OP_NS/$SECRET 의 tls.crt가 올바른 인증서가 아니다. $FIX"
	[[ "$(openssl x509 -in "$T/tls.crt" -noout -ext subjectAltName 2> /dev/null)" == *"DNS:$WEBHOOK_HOST"* ]] || die "인증서 SAN에 $WEBHOOK_HOST 가 없다. $FIX"
	[ "$(openssl x509 -in "$T/tls.crt" -noout -pubkey | sed 's/ //g')" = "$(openssl pkey -in "$T/tls.key" -pubout 2> /dev/null | sed 's/ //g')" ] || die "tls.key가 tls.crt와 짝이 아니다. $FIX"
	openssl x509 -in "$T/tls.crt" -noout -checkend $((30 * 86400)) > /dev/null || die "인증서가 30일 안에 만료된다($(openssl x509 -in "$T/tls.crt" -noout -enddate)). $FIX"
	echo "cert      : 기존 Secret $OP_NS/$SECRET 재사용 ($(openssl x509 -in "$T/tls.crt" -noout -enddate))"
else
	openssl req -x509 -newkey rsa:2048 -nodes -days 365 -keyout "$T/tls.key" -out "$T/tls.crt" \
		-subj "/CN=$WEBHOOK_HOST" -addext "subjectAltName=DNS:$WEBHOOK_HOST" > /dev/null 2>&1 || die "openssl로 인증서를 만들지 못했다"
	k create secret tls "$SECRET" -n "$OP_NS" --cert="$T/tls.crt" --key="$T/tls.key" > /dev/null
	echo "cert      : 자체 서명 인증서를 만들어 Secret $OP_NS/$SECRET 으로 저장했다(365일)"
fi

# ---------- 3. 매니저 배포(CRD 포함) ----------
k kustomize "$ROOT/config/default" | k apply --server-side -f - > /dev/null
k wait --for=condition=Established --timeout=60s crd/checkpoints.checkpoint.example.com > /dev/null
echo "manager   : 적용 완료, CRD Established"

# ---------- 4. 매니저 준비 대기 ----------
k -n "$OP_NS" rollout status ds/pco-controller-manager --timeout=300s || die "매니저 DaemonSet이 준비되지 않았다(이미지 pull, 노드 자원 확인: kubectl -n $OP_NS describe pod)"
# 웹훅 Service는 웹훅 매니페스트의 첫 문서다. /readyz는 TLS까지 보장하지 않으므로, 웹훅을 등록하기 전에 Service에 Ready 엔드포인트가 생길 때까지 기다린다.
grep -q '^kind: Service' "$MANIFEST" || die "$MANIFEST 에서 Service를 찾지 못했다"
awk '/^---$/ {exit} {print}' "$MANIFEST" | k apply -f - > /dev/null
ready=""
for _ in $(seq 60); do
	ready=$(k -n "$OP_NS" get endpointslices -l kubernetes.io/service-name=pco-webhook-service -o 'jsonpath={.items[*].endpoints[?(@.conditions.ready==true)].addresses[0]}' 2> /dev/null || true)
	[ -z "$ready" ] || break
	sleep 2
done
[ -n "$ready" ] || die "웹훅 Service에 Ready 엔드포인트가 없다(2분 대기)"
echo "service   : Ready 엔드포인트 $ready"

# ---------- 5. 웹훅 등록과 실제 호출 검증 ----------
# 조회 오류(권한 등)는 "없음"으로 보지 않고 멈춘다.
found=$(k get validatingwebhookconfiguration "$VWC" --ignore-not-found -o name)
VWC_EXISTED=0
[ -z "$found" ] || VWC_EXISTED=1
if ! "$ROOT/hack/webhook-cabundle.sh" --apply "$MANIFEST"; then
	# 이번 실행이 만든 설정이면 지워, 깨진 Fail 웹훅이 남지 않게 하고 재실행할 수 있게 한다.
	if [ $VWC_EXISTED -eq 0 ]; then
		k delete validatingwebhookconfiguration "$VWC" --ignore-not-found > /dev/null || die "웹훅 검증에 실패했고 이번에 만든 $VWC 를 지우지도 못했다. 직접 지운다: kubectl delete validatingwebhookconfiguration $VWC"
		die "웹훅 등록·검증에 실패해 이번에 만든 $VWC 를 지웠다. 원인을 고친 뒤 다시 실행하면 된다."
	fi
	die "웹훅 검증에 실패했다. 이미 있던 $VWC 는 그대로 뒀다."
fi

# ---------- 6. 대상 네임스페이스 라벨 ----------
if [ -z "$NS" ]; then
	echo "label     : --namespace가 없어 건너뛴다"
elif [ -z "$cur" ]; then
	k label namespace "$NS" "$LABEL=true" "$MARK=install-cluster" > /dev/null
	echo "label     : $NS 에 $LABEL=true 를 붙였다"
else
	echo "label     : $NS 에 이미 $LABEL=$cur 가 있어 그대로 둔다(제거 때도 건드리지 않는다)"
fi

# ---------- 7. 다음 할 일 ----------
if [ -z "$NS" ]; then
	cat << EOF

설치 완료(네임스페이스 라벨 제외). 복원을 쓸 네임스페이스를 만든 뒤 다음 중 하나를 한다:
  hack/install-cluster.sh --namespace <이름>
  kubectl label namespace <이름> $LABEL=true   (설치기가 붙인 라벨이 아니라 제거 때 그대로 남는다)
그다음 카운터 예제로 복원을 확인한다(Pod가 다시 뜨는 것만이 아니라 카운터 값이 이어지는지까지).
제거: hack/uninstall-cluster.sh --yes   (Checkpoint가 하나라도 남아 있으면 멈춘다)
EOF
else
	cat << EOF

설치 완료. 다음으로 카운터 예제로 복원을 확인한다(Pod가 다시 뜨는 것만이 아니라 카운터 값이 이어지는지까지).
제거: hack/uninstall-cluster.sh --namespace $NS --yes   (Checkpoint 삭제는 노드의 체크포인트 이미지와 볼륨 백업을 실제로 지운다)
EOF
fi
