#!/usr/bin/env bash
# 노드(서버)에 패치된 containerd와 CRIU를 설치한다. 복원이 동작하려면 노드마다 한 번 필요하다.
# 빌드는 일반 사용자 권한으로 하고, 시스템 파일 교체만 root로 한다. containerd는 한 번만 멈춘다.
#
# 사용법: sudo hack/install-node.sh [--rollback]
#   (없음)      두 바이너리를 먼저 모두 빌드·검증한 뒤 설치한다. 바뀐 것이 없으면 containerd를 멈추지 않는다.
#   --rollback  처음 설치하기 전의 상태(containerd·CRIU 바이너리, /etc/criu/runc.conf, systemd drop-in)로 되돌린다.
# 일반 사용자로 sudo를 거쳐 실행해야 한다(빌드를 그 사용자로 하려고 SUDO_USER를 쓴다).
# 설치 중 containerd가 못 뜨거나 확인에 실패하면 자동으로 원래 상태로 되돌린다.
# 지원 범위: 설치기가 기록한 상태와 깨끗한 노드. 이미 손으로 패치한 노드는 멈춘다.
# 환경변수: WORK_DIR(빌드 작업 폴더, 기본 <사용자 홈>/.cache/checkpoint-operator-node), STATE_DIR(원본 기록)
# 오퍼레이터는 containerd 소켓 폴더를 마운트하므로 containerd가 다시 떠도 재시작 없이 다시 연결한다(소켓 파일만 마운트한 예전 배포는 Pod를 다시 시작한다).
set -euo pipefail

CONTAINERD_VERSION=v2.3.6
CRIU_VERSION=v4.2.1
GO_MIN=1.26.8 # containerd v2.3.6의 go.mod가 요구하는 최소 버전. CONTAINERD_VERSION을 바꾸면 함께 확인한다.
ENV_NAME=CONTAINERD_CHECKPOINT_RESTORE_PATCH_ENABLED
DROPIN=/etc/systemd/system/containerd.service.d/checkpoint-operator.conf
RUNC_CONF=/etc/criu/runc.conf
STATE=${STATE_DIR:-/var/lib/checkpoint-operator/node-install}
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)

die() { echo "ERROR: $*" >&2; exit 1; }
log() { echo "==> $*"; }
has() { [[ "$1" == *"$2"* ]]; } # has 텍스트 부분문자열 (pipefail에서 grep -q 파이프를 피한다)
usage() { sed -n '2,/^set -e/p' "$0" | sed '$d' | sed 's/^# \{0,1\}//'; exit 2; }

MODE=install
case ${1:-} in
"") ;;
--rollback) MODE=rollback ;;
-h | --help) usage ;;
*) echo "unknown option: $1" >&2; usage ;;
esac
[ $# -le 1 ] || usage

[ "$(id -u)" -eq 0 ] || die "root 권한이 필요하다: sudo $0 ${1:-}"
command -v systemctl > /dev/null || die "systemd(systemctl)가 필요하다"
# 두 실행이 겹치면 한쪽이 패치본을 원본으로 기록할 수 있으므로 노드 전체에서 하나만 돈다.
exec 9> /run/checkpoint-operator-node.lock
flock -n 9 || die "다른 install-node.sh가 실행 중이다"

# 원본 기록은 root 소유의 실제 디렉터리여야 한다(일반 사용자가 바꿀 수 있으면 복원 때 root가 그 내용을 쓴다).
ensure_state() {
	mkdir -p "$STATE"
	{ [ ! -L "$STATE" ] && [ "$(stat -c %u "$STATE")" -eq 0 ]; } || die "$STATE 는 root 소유의 실제 디렉터리여야 한다"
	chmod 700 "$STATE"
}

# ---------- containerd가 실제로 실행되는 파일 ----------
unit_binary() {
	local p
	p=$(systemctl show containerd -p ExecStart --value | sed -n 's/^{ path=\([^ ;]*\) ;.*/\1/p' | head -1)
	[ -n "$p" ] || die "systemd containerd 유닛의 ExecStart 경로를 찾지 못했다"
	readlink -f "$p"
}

# ---------- 원본 복원(--rollback과 설치 실패 때 같이 쓴다) ----------
restore_originals() {
	[ -f "$STATE/recorded" ] || die "기록된 원본이 없다($STATE). 설치기로 설치한 적이 없는 노드다."
	# containerd를 멈추기 전에 기록이 온전한지 본다.
	{ [ -s "$STATE/containerd.path" ] && [ -s "$STATE/criu.path" ] && [ -f "$STATE/containerd.orig" ] && { [ -f "$STATE/criu.orig" ] || [ -f "$STATE/criu.absent" ]; }; } || { echo "원본 기록이 온전하지 않다($STATE)" >&2; return 1; }
	local ct crt rc=0
	ct=$(cat "$STATE/containerd.path"); crt=$(cat "$STATE/criu.path")
	# 호출하는 쪽이 '||'로 받으므로 set -e가 꺼져 있다. 실패해도 끝까지 가서 containerd를 다시 시작해 본다.
	rm -f "$STATE/installed"
	systemctl stop containerd || rc=1
	{ cp -a "$STATE/containerd.orig" "$ct.restore" && mv -f "$ct.restore" "$ct"; } || rc=1
	if [ -f "$STATE/criu.orig" ]; then { cp -a "$STATE/criu.orig" "$crt.restore" && mv -f "$crt.restore" "$crt"; } || rc=1; else rm -f "$crt" || rc=1; fi
	if [ -f "$STATE/runc.conf.orig" ]; then cp -a "$STATE/runc.conf.orig" "$RUNC_CONF" || rc=1; else rm -f "$RUNC_CONF" || rc=1; fi
	if [ -f "$STATE/dropin.orig" ]; then cp -a "$STATE/dropin.orig" "$DROPIN" || rc=1; else rm -f "$DROPIN" || rc=1; fi
	systemctl daemon-reload || rc=1
	systemctl reset-failed containerd 2> /dev/null || true # 기동 실패가 쌓인 start-limit 때문에 다시 시작이 거부되지 않게 한다
	systemctl start containerd || rc=1
	[ $rc -eq 0 ] && systemctl is-active --quiet containerd
}

if [ "$MODE" = rollback ]; then
	[ -d "$STATE" ] || die "기록된 원본이 없다($STATE). 설치기로 설치한 적이 없는 노드다."
	ensure_state
	log "처음 설치하기 전 상태로 되돌린다"
	restore_originals || die "되돌리기에 실패했다. 원본은 $STATE 에 있다. 손으로 복사한 뒤 'systemctl daemon-reload && systemctl start containerd' 를 실행한다."
	log "되돌렸다. 오퍼레이터가 계속 연결이 안 되면(소켓 파일을 마운트한 예전 배포): kubectl -n pco-system delete pod -l control-plane=controller-manager"
	exit 0
fi

# ---------- 1. 사전 확인(여기서 빠진 것이 있으면 아무것도 바꾸지 않고 멈춘다) ----------
[ "$(uname -s)" = Linux ] && [ "$(uname -m)" = x86_64 ] || die "Linux x86_64(amd64)만 지원한다"
[ "$(stat -fc %T /sys/fs/cgroup)" = cgroup2fs ] || die "cgroup v2 노드가 필요하다"
[ -n "${SUDO_USER:-}" ] && [ "$SUDO_USER" != root ] || die "일반 사용자로 sudo를 거쳐 실행한다(빌드를 root로 하지 않으려는 것): sudo $0"
USER_HOME=$(getent passwd "$SUDO_USER" | cut -d: -f6)
WORK=$(realpath -m "${WORK_DIR:-$USER_HOME/.cache/checkpoint-operator-node}")

# containerd를 멈추면 shim과 컨테이너까지 죽는 설정이면(KillMode가 process가 아님) 실행 중인 Pod가 사라지므로 시작하지 않는다.
[ "$(systemctl show containerd -p KillMode --value)" = process ] || die "containerd 유닛의 KillMode가 process가 아니다. 멈추면 실행 중인 컨테이너가 죽을 수 있어 중단한다."
CT_TARGET=$(unit_binary)
[ -x "$CT_TARGET" ] || die "containerd 실행 파일 $CT_TARGET 이 없다"
# 예전 hack/containerd-restore-patch/install.sh는 원본을 <경로>.orig-<시각>으로 백업하고 환경변수 없이 바이너리만 바꾼다.
if [ ! -f "$STATE/recorded" ] && compgen -G "$CT_TARGET.orig-*" > /dev/null; then
	die "예전 install.sh로 containerd를 교체한 흔적($CT_TARGET.orig-*)이 있다. 패치본을 원본으로 기록하지 않도록 멈춘다. 이 설치기는 깨끗한 노드만 지원한다."
fi
has "$("$CT_TARGET" --version)" "${CONTAINERD_VERSION#v}" || die "노드의 containerd가 $CONTAINERD_VERSION 이 아니다: $("$CT_TARGET" --version)"
# 이미 있는 criu는 그 자리에서 교체하고, 없는 노드(예: Ubuntu 24.04)에는 /usr/local/sbin에 둔다(systemd의 기본 PATH에 있다).
CRIU_TARGET=$(command -v criu || true)
if [ -n "$CRIU_TARGET" ]; then CRIU_TARGET=$(readlink -f "$CRIU_TARGET"); else CRIU_TARGET=/usr/local/sbin/criu; fi
if [ ! -f "$STATE/recorded" ] && has "$(systemctl cat containerd 2> /dev/null)" "$ENV_NAME"; then
	die "이미 $ENV_NAME 가 설정된 containerd다(손으로 패치한 노드로 보인다). 이 설치기는 깨끗한 노드와 자기가 기록한 상태만 지원한다."
fi

# 빌드 도구는 자동으로 설치하지 않는다. 없으면 필요한 명령을 알리고 멈춘다.
APT_PKGS="build-essential git pkg-config libprotobuf-dev libprotobuf-c-dev protobuf-c-compiler protobuf-compiler python3-protobuf libcap-dev libnl-3-dev uuid-dev libnet1-dev libbsd-dev libgnutls28-dev libnftables-dev"
missing=""
for c in git make gcc pkg-config protoc protoc-c; do command -v "$c" > /dev/null || missing="$missing $c"; done
for m in libprotobuf-c libcap libnl-3.0 uuid libbsd gnutls libnftables; do pkg-config --exists "$m" 2> /dev/null || missing="$missing pkg:$m"; done
[ -z "$missing" ] || die "CRIU 빌드 도구가 없다:$missing
  sudo apt-get install -y $APT_PKGS"
as_user() { runuser -l "$SUDO_USER" -c "$*"; }
# 로그인 셸이 인사말 같은 것을 함께 출력할 수 있으므로 go version 줄만 읽고, 실행이 실패하면 없는 것으로 본다.
GO_VERSION=$(as_user 'go version' 2> /dev/null) || GO_VERSION=""
GO_VERSION=$(grep '^go version go' <<< "$GO_VERSION" | tail -n 1 || true)
ver=${GO_VERSION#go version go}
ver=${ver%% *}
# 버전 순 정렬에서 최소 버전이 먼저 오면 그 이상이다. 숫자로 시작하지 않는 값(go 없음, devel)은 거부한다.
[[ "$ver" =~ ^[0-9]+\.[0-9]+ ]] && [ "$(printf '%s\n%s\n' "$GO_MIN" "$ver" | sort -V | head -1)" = "$GO_MIN" ] ||
	die "containerd $CONTAINERD_VERSION 빌드에는 Go $GO_MIN 이상이 필요하다(이 사용자의 PATH: ${GO_VERSION:-go 없음}). https://go.dev/dl/ 에서 받아 PATH에 둔다."
echo "node      : $(uname -m), cgroup v2, containerd $CT_TARGET, criu $CRIU_TARGET, $GO_VERSION, 빌드 사용자 $SUDO_USER"

# ---------- 2. 두 바이너리를 먼저 모두 빌드·검증(아직 시스템은 그대로) ----------
log "빌드(일반 사용자 $SUDO_USER, 작업 폴더 $WORK)"
as_user "mkdir -p '$WORK'"
as_user "'$ROOT/hack/containerd-restore-patch/build.sh' '$WORK/containerd'"
as_user "'$ROOT/hack/criu-ipc-patch/build.sh' '$WORK/criu'"
# 일반 사용자가 쓸 수 있는 빌드 폴더의 파일을 root가 검사하고 설치하면 그 사이에 바뀔 수 있으므로, root 소유 임시 폴더로 한 번 복사해 거기서 검사·설치한다.
ensure_state
STAGE=$STATE/stage
mkdir -p "$STAGE"
for f in "$WORK/containerd/bin/containerd:$STAGE/containerd" "$WORK/criu/criu/criu:$STAGE/criu"; do
	src=${f%%:*}
	{ [ -f "$src" ] && [ ! -L "$src" ]; } || die "빌드 결과 $src 가 일반 파일이 아니다"
	cp -f "$src" "${f#*:}" && chmod 755 "${f#*:}"
done
NEW_CT=$STAGE/containerd
NEW_CRIU=$STAGE/criu
has "$("$NEW_CT" --version)" "${CONTAINERD_VERSION#v}" || die "빌드한 containerd 버전이 $CONTAINERD_VERSION 이 아니다: $("$NEW_CT" --version)"
[ "$(as_user "git -C '$WORK/criu' describe --tags --exact-match" 2> /dev/null)" = "$CRIU_VERSION" ] || die "CRIU 체크아웃이 $CRIU_VERSION 이 아니다($WORK/criu). 그 폴더를 지우고 다시 실행한다."
has "$("$NEW_CRIU" --version)" "${CRIU_VERSION#v}" || die "빌드한 criu 버전이 ${CRIU_VERSION#v} 이 아니다: $("$NEW_CRIU" --version | head -1)"
echo "built     : $("$NEW_CT" --version | head -1) / $("$NEW_CRIU" --version | head -1)"

# ---------- 3. 처음 상태를 한 번만 기록(재실행 때 패치본을 원본으로 다시 백업하지 않는다) ----------
if [ ! -f "$STATE/recorded" ]; then
	rm -f "$STATE/criu.orig" "$STATE/criu.absent" "$STATE/runc.conf.orig" "$STATE/dropin.orig"
	cp -a "$CT_TARGET" "$STATE/containerd.orig"; echo "$CT_TARGET" > "$STATE/containerd.path"
	if [ -e "$CRIU_TARGET" ]; then cp -a "$CRIU_TARGET" "$STATE/criu.orig"; else touch "$STATE/criu.absent"; fi # 없던 노드는 되돌릴 때 설치한 파일을 지운다
	echo "$CRIU_TARGET" > "$STATE/criu.path"
	[ ! -f "$RUNC_CONF" ] || cp -a "$RUNC_CONF" "$STATE/runc.conf.orig"
	[ ! -f "$DROPIN" ] || cp -a "$DROPIN" "$STATE/dropin.orig"
	touch "$STATE/recorded" # 마지막에 만들어 기록이 다 된 뒤에만 유효하다
	log "처음 상태를 $STATE 에 기록했다(--rollback으로 되돌린다)"
fi
[ "$(cat "$STATE/containerd.path")" = "$CT_TARGET" ] && [ "$(cat "$STATE/criu.path")" = "$CRIU_TARGET" ] || die "containerd·criu 경로가 처음 설치 때와 다르다. 설치기가 기록한 상태만 지원한다."

# ---------- 4. 필요한 설정 파일 내용을 만들고, 바뀐 것이 있을 때만 containerd를 한 번 멈춘다 ----------
printf '[Service]\nEnvironment=%s=true\n' "$ENV_NAME" > "$STATE/dropin.new"
if [ -f "$RUNC_CONF" ] && grep -qx 'skip-in-flight' "$RUNC_CONF"; then cp "$RUNC_CONF" "$STATE/runc.conf.new"
else
	{
		# 끝 줄바꿈이 없으면 붙여 쓴 skip-in-flight가 앞 줄(주석 등)의 일부가 된다.
		if [ -f "$RUNC_CONF" ]; then cat "$RUNC_CONF"; [ -z "$(tail -c1 "$RUNC_CONF")" ] || echo; fi
		echo skip-in-flight
	} > "$STATE/runc.conf.new"
fi
CHANGED=0
if cmp -s "$NEW_CT" "$CT_TARGET" && cmp -s "$NEW_CRIU" "$CRIU_TARGET" && cmp -s "$STATE/dropin.new" "$DROPIN" 2> /dev/null && cmp -s "$STATE/runc.conf.new" "$RUNC_CONF" 2> /dev/null; then
	log "바뀐 것이 없다. containerd를 멈추지 않았다."
else
	apply_new() {
		# '||'로 받으므로 set -e가 꺼져 있다. 각 단계의 실패를 직접 돌려준다.
		systemctl stop containerd || return 1
		cp -f "$NEW_CT" "$CT_TARGET.new" && chmod 755 "$CT_TARGET.new" && mv -f "$CT_TARGET.new" "$CT_TARGET" || return 1
		mkdir -p "$(dirname "$CRIU_TARGET")" || return 1
		cp -f "$NEW_CRIU" "$CRIU_TARGET.new" && chmod 755 "$CRIU_TARGET.new" && mv -f "$CRIU_TARGET.new" "$CRIU_TARGET" || return 1
		mkdir -p "$(dirname "$RUNC_CONF")" "$(dirname "$DROPIN")" || return 1
		cp -f "$STATE/runc.conf.new" "$RUNC_CONF" || return 1
		cp -f "$STATE/dropin.new" "$DROPIN" || return 1
		systemctl daemon-reload || return 1
		systemctl start containerd
	}
	CHANGED=1
	log "containerd를 멈추고 바이너리·설정을 교체한다"
	apply_new || { echo "설치 중 실패했다. 원래 상태로 되돌린다." >&2; restore_originals || die "자동 복원도 실패했다. 원본은 $STATE 에 있다."; die "설치에 실패해 원래 상태로 되돌렸다."; }
fi

# ---------- 5. 확인(실패하면 원래 상태로 되돌린다) ----------
verify() {
	local pid
	systemctl is-active --quiet containerd || { echo "containerd가 active가 아니다" >&2; return 1; }
	pid=$(systemctl show containerd -p MainPID --value)
	env=$(tr '\0' '\n' < "/proc/$pid/environ")
	has $'\n'"$env"$'\n' $'\n'"$ENV_NAME=true"$'\n' || { echo "실행 중인 containerd에 $ENV_NAME=true 가 없다" >&2; return 1; }
	cmp -s "$NEW_CT" "/proc/$pid/exe" || { echo "실행 중인 containerd가 방금 설치한 바이너리가 아니다" >&2; return 1; }
	has "$("$CRIU_TARGET" --version)" "${CRIU_VERSION#v}" || { echo "설치된 criu 버전이 다르다" >&2; return 1; }
	if command -v crictl > /dev/null; then
		crictl --runtime-endpoint unix:///run/containerd/containerd.sock info > /dev/null 2>&1 || { echo "crictl info가 응답하지 않는다" >&2; return 1; }
	else
		echo "NOTE: crictl이 없어 CRI 응답 확인을 건너뛴다" >&2
	fi
}
for _ in $(seq 15); do verify 2> "$STATE/verify.err" && ok=1 || ok=0; [ "$ok" -eq 1 ] && break; sleep 2; done
if [ "$ok" -ne 1 ]; then
	cat "$STATE/verify.err" >&2
	# 이번 실행이 아무것도 바꾸지 않았다면 동작 중인 기존 설치를 되돌리지 않고 알리기만 한다.
	[ "$CHANGED" -eq 1 ] || die "변경 없이 확인만 했는데 실패했다. 위 이유를 확인한다(설치는 그대로 뒀다)."
	restore_originals || die "확인에 실패했고 자동 복원도 실패했다. 원본은 $STATE 에 있다."
	die "확인에 실패해 원래 상태로 되돌렸다."
fi
touch "$STATE/installed"
echo "verify    : containerd active(패치 환경변수 적용), criu $("$CRIU_TARGET" --version | head -1)"

# 노드 Ready와 매니저 재연결은 kubectl이 되는 곳에서 확인한다.
cat << EOF

노드 설치 완료. 이미 떠 있는 오퍼레이터는 새 containerd 소켓에 다시 연결한다. 계속 연결이 안 되면(소켓 파일을 마운트한 예전 배포):
  kubectl -n pco-system delete pod -l control-plane=controller-manager
노드 상태 확인: kubectl get nodes
되돌리기: sudo $0 --rollback
EOF
