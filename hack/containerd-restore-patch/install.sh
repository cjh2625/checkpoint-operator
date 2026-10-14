#!/usr/bin/env bash
# build.sh로 만든 containerd 바이너리를 노드의 시스템 containerd 자리에 설치한다. 되돌릴 수 있도록 원본을 먼저 백업한다.
# sudo 권한이 있는 사용자로 대상 노드에서 실행해야 한다.
#
# 사용법: install.sh <빌드한 containerd 바이너리 경로>
# 되돌리기: 설치가 끝나면 되돌리는 명령이 그대로 출력된다.
set -euo pipefail

BIN="${1:?usage: install.sh <path-to-built-containerd-binary>}"
if [ ! -x "$BIN" ]; then
	echo "$BIN is not an executable file" >&2
	exit 1
fi

TARGET="$(command -v containerd || true)"
if [ -z "$TARGET" ]; then
	echo "no containerd binary found on PATH to replace" >&2
	exit 1
fi

BACKUP="${TARGET}.orig-$(date +%s)"
echo "Backing up $TARGET to $BACKUP"
sudo cp "$TARGET" "$BACKUP"

echo "Stopping containerd..."
sudo systemctl stop containerd

echo "Installing patched binary..."
sudo cp "$BIN" "$TARGET"

# 모든 컨테이너의 CRIU dump 옵션(컨테이너에 org.criu.config 애너테이션이 없으면 runc가 이 파일을 CRIU에 넘긴다. 복원된 컨테이너는 이 내용의 복사본을 받는다, README 참고).
# skip-in-flight가 없으면 listen 소켓에 아직 accept되지 않은 연결이 있을 때마다 dump가 실패한다.
if [ ! -e /etc/criu/runc.conf ]; then
	echo "Writing /etc/criu/runc.conf (skip-in-flight)"
	sudo mkdir -p /etc/criu && echo skip-in-flight | sudo tee /etc/criu/runc.conf >/dev/null
elif ! grep -qx 'skip-in-flight' /etc/criu/runc.conf; then
	echo "WARNING: /etc/criu/runc.conf exists without skip-in-flight; left as is" >&2
fi

echo "Starting containerd..."
sudo systemctl start containerd
sudo systemctl status --no-pager containerd

echo
echo "Installed. This project's own checkpoint-operator Pod must also be"
echo "restarted after this (it talks to containerd over a socket connection"
echo "that doesn't survive the daemon restart): kubectl -n pco-system delete"
echo "pod -l control-plane=controller-manager"
echo
echo "Rollback if something's wrong:"
echo "  sudo systemctl stop containerd && sudo cp $BACKUP $TARGET && sudo systemctl start containerd"
