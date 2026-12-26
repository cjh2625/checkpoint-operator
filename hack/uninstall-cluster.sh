#!/usr/bin/env bash
# install-cluster.sh가 설치한 것을 순서대로 제거한다: Checkpoint → 웹훅 → 매니저·CRD(pco-system 포함).
# ⚠ Checkpoint를 지우면 오퍼레이터가 그 노드의 체크포인트 이미지와 볼륨 백업을 실제로 지운다. 되돌릴 수 없어 --yes가 있어야 진행한다.
# 노드 쪽(containerd·CRIU 패치)은 건드리지 않는다. pco-system과 함께 웹훅 인증서 Secret도 지워진다.
#
# 사용법: hack/uninstall-cluster.sh [--namespace NS] --yes
#   -n, --namespace NS   이 네임스페이스의 Checkpoint만 지운다. 다른 네임스페이스에 Checkpoint가 남아 있으면 아무것도 지우지 않고 멈춘다.
#                        생략하면 Checkpoint는 하나도 지우지 않고, 하나라도 남아 있으면 멈춘다(없을 때만 제거한다).
#       --yes            위 경고를 이해하고 진행한다
# 예전 설치기가 네임스페이스에 붙인 라벨(checkpoint-operator-enabled)은 되돌린다. 직접 붙인 라벨은 그대로 둔다.
# 환경변수: KUBECTL(기본 kubectl)
set -euo pipefail

NS="" YES=0
KUBECTL=${KUBECTL:-kubectl}
OP_NS=pco-system
LABEL=checkpoint-operator-enabled
MARK=checkpoint.example.com/installed-by
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)

die() { echo "ERROR: $*" >&2; exit 1; }
k() { "$KUBECTL" "$@"; }
usage() { sed -n '2,/^set -e/p' "$0" | sed '$d' | sed 's/^# \{0,1\}//'; exit 2; }

while [ $# -gt 0 ]; do
	case $1 in
	-n | --namespace) [ $# -ge 2 ] || usage; NS=$2; shift 2 ;;
	--yes) YES=1; shift ;;
	-h | --help) usage ;;
	*) echo "unknown option: $1" >&2; usage ;;
	esac
done
[ -z "$NS" ] || [[ "$NS" =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ ]] || die "올바른 네임스페이스 이름이 아니다: $NS"
command -v "$KUBECTL" > /dev/null || die "$KUBECTL not found"
echo "context   : $(k config current-context 2> /dev/null || echo '(none)')"

# ---------- 1. 남은 Checkpoint 확인(아무것도 지우기 전에) ----------
CRD=checkpoints.checkpoint.example.com
# 조회 오류(권한 등)는 "CRD 없음"으로 보지 않고 멈춘다(그러면 아래 안전 확인을 건너뛰게 된다).
found=$(k get crd "$CRD" --ignore-not-found -o name)
HAVE_CRD=0
[ -z "$found" ] || HAVE_CRD=1
OTHERS="" MINE=""
if [ $HAVE_CRD -eq 1 ]; then
	ALL=$(k get checkpoints -A -o 'jsonpath={range .items[*]}{.metadata.namespace}/{.metadata.name}{"\n"}{end}')
	if [ -n "$NS" ]; then
		OTHERS=$(printf '%s\n' "$ALL" | grep -v "^$NS/" | grep -v '^$' || true)
		MINE=$(printf '%s\n' "$ALL" | grep "^$NS/" || true)
	else
		OTHERS=$(printf '%s\n' "$ALL" | grep -v '^$' || true)
	fi
fi
[ -z "$OTHERS" ] || die "Checkpoint가 남아 있어 아무것도 지우지 않고 멈춘다. 지워도 되면 직접 지운다(예: kubectl delete checkpoints --all -n <네임스페이스>). 한 네임스페이스뿐이면 --namespace 로 이 스크립트가 지우게 할 수도 있다.
모두 지우려면: kubectl delete checkpoints --all -A   (노드의 체크포인트 이미지와 볼륨 백업도 함께 지워지며 되돌릴 수 없다)
남아 있는 Checkpoint:
$OTHERS"

if [ -n "$MINE" ]; then
	echo "삭제할 Checkpoint:"; printf '%s\n' "$MINE" | sed 's/^/  /'
fi
if [ $YES -ne 1 ]; then
	echo "Checkpoint 삭제는 노드의 체크포인트 이미지와 볼륨 백업을 실제로 지운다. 이해하고 진행하려면 --yes를 붙여 다시 실행한다." >&2
	exit 1
fi

# ---------- 2. Checkpoint 삭제(매니저가 살아 있어야 finalizer가 끝난다) ----------
if [ -n "$MINE" ]; then
	k -n "$OP_NS" rollout status ds/pco-controller-manager --timeout=30s > /dev/null 2>&1 || die "매니저가 준비되지 않아 Checkpoint의 finalizer를 끝낼 수 없다. 매니저를 복구한 뒤 다시 실행한다."
	k delete checkpoints --all -n "$NS" --wait=true --timeout=300s || die "Checkpoint 삭제(finalizer 포함)가 끝나지 않았다. 아무것도 더 지우지 않고 멈춘다."
	echo "checkpoint: $NS 의 Checkpoint 삭제 완료"
fi

# ---------- 3. 웹훅 → 예전 설치의 라벨 → 매니저·CRD ----------
# Service보다 Fail 웹훅 설정을 먼저 지운다(Service만 없으면 restore-refs를 바꾸는 요청이 막힌다).
k delete validatingwebhookconfiguration validating-webhook-configuration --ignore-not-found > /dev/null
k delete -f "$ROOT/config/webhook/manifests.yaml" --ignore-not-found > /dev/null
echo "webhook   : 삭제"
# 예전 설치기가 붙인 라벨만 되돌린다. 그 뒤 사용자가 값을 바꿨으면 표시만 지운다.
for n in $(k get namespace -l "$MARK=install-cluster" -o 'jsonpath={.items[*].metadata.name}'); do
	if [ "$(k get namespace "$n" -o "jsonpath={.metadata.labels.$LABEL}")" = true ]; then
		k label namespace "$n" "$LABEL-" "$MARK-" > /dev/null
		echo "label     : $n 의 $LABEL 라벨을 제거했다"
	else
		k label namespace "$n" "$MARK-" > /dev/null
		echo "label     : $n 은 라벨 값이 바뀌어 있어 설치기 표시만 지웠다"
	fi
done
k kustomize "$ROOT/config/default" | k delete --ignore-not-found --timeout=180s -f - > /dev/null || die "매니저·CRD 삭제가 끝나지 않았다(네임스페이스 $OP_NS 종료 대기?). kubectl get ns $OP_NS 를 확인하고 다시 실행한다."
echo "manager   : 삭제(CRD, $OP_NS 와 안의 Secret 포함)"
echo "done"
