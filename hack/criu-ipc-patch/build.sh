#!/usr/bin/env bash
# criu-ipc-restore.patch를 적용한 CRIU를 빌드한다: 이 패치가 맞는 정확한 버전의 CRIU를 clone해 적용하고 criu 바이너리를 만든다. 실행할 노드에서 빌드한다.
# 설치(/usr/sbin/criu 교체)는 별도의 수동 단계다(README.md 참고).
#
# 사용법: build.sh [소스 체크아웃 디렉터리]
set -euo pipefail

CRIU_VERSION="v4.2.1"
SRC_DIR="${1:-$HOME/criu-ipc-build}"
PATCH_FILE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/criu-ipc-restore.patch"

if [ ! -d "$SRC_DIR/.git" ]; then
	git clone --branch "$CRIU_VERSION" --depth 1 https://github.com/checkpoint-restore/criu.git "$SRC_DIR"
fi
cd "$SRC_DIR"

if git apply --reverse --check "$PATCH_FILE" >/dev/null 2>&1; then
	echo "Patch already applied, skipping."
else
	git apply --check "$PATCH_FILE"
	git apply "$PATCH_FILE"
fi

make -j"$(nproc)" criu
echo
echo "Built: $SRC_DIR/criu/criu ($(./criu/criu --version | head -1))"
