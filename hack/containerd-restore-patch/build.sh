#!/usr/bin/env bash
# 패치된 containerd 바이너리를 빌드한다: 이 패치가 맞는 정확한 버전의 containerd를 clone하고 containerd-restore.patch를 적용해 빌드한다.
# 결과를 돌릴 노드에서 실행해야 한다(같은 OS/아키텍처로 빌드해야 한다). 다음 단계는 install.sh.
#
# 사용법: build.sh [소스 체크아웃 디렉터리]
set -euo pipefail

CONTAINERD_VERSION="v2.3.6"
SRC_DIR="${1:-$HOME/containerd-restore-build}"
PATCH_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PATCH_FILE="$PATCH_DIR/containerd-restore.patch"

if ! command -v go >/dev/null 2>&1; then
	echo "go is required (this project built/tested with go1.27.1) but was not found on PATH" >&2
	exit 1
fi

if [ ! -d "$SRC_DIR/.git" ]; then
	echo "Cloning containerd $CONTAINERD_VERSION into $SRC_DIR..."
	git clone --branch "$CONTAINERD_VERSION" --depth 1 https://github.com/containerd/containerd "$SRC_DIR"
else
	echo "Reusing existing checkout at $SRC_DIR"
	git -C "$SRC_DIR" fetch --depth 1 origin "$CONTAINERD_VERSION"
	git -C "$SRC_DIR" checkout "$CONTAINERD_VERSION"
fi

cd "$SRC_DIR"

if git apply --reverse --check "$PATCH_FILE" >/dev/null 2>&1; then
	echo "Patch already applied, skipping."
else
	echo "Applying $PATCH_FILE..."
	git apply --check "$PATCH_FILE"
	git apply "$PATCH_FILE"
fi

echo "Building..."
go build -o bin/containerd ./cmd/containerd

echo
echo "Built: $SRC_DIR/bin/containerd"
echo "Next: $PATCH_DIR/install.sh $SRC_DIR/bin/containerd"
