# syntax=docker/dockerfile:1
# 매니저 바이너리를 빌드한다.
FROM golang:1.26 AS builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace
# Go 모듈 매니페스트를 복사한다.
COPY go.mod go.mod
COPY go.sum go.sum
# 소스를 복사하기 전에 의존성을 캐시해 다시 받는 일을 줄인다.
RUN --mount=type=cache,target=/go/pkg/mod go mod download

# Go 소스를 복사한다(.dockerignore로 걸러진다).
COPY . .

# 빌드. GOARCH는 기본값이 없어 명령을 실행한 호스트에 맞는 바이너리를 만든다. 비워 두면 컨테이너와 바이너리의 플랫폼이 같아진다.
# -a(모든 패키지 강제 재빌드)는 뺐고, BuildKit 캐시 마운트로 Go 빌드 캐시를 유지한다(buildx 필요: `sudo apt-get install docker-buildx`).
# 바뀐 것만 다시 컴파일돼 작은 VM에서도 한 줄 수정 뒤 빌드가 빠르다.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -o manager cmd/main.go

# 배포 이미지는 최소한의 distroless 기반을 쓴다(https://github.com/GoogleContainerTools/distroless).
FROM gcr.io/distroless/static:nonroot
WORKDIR /
COPY --from=builder /workspace/manager .
USER 65532:65532

ENTRYPOINT ["/manager"]
