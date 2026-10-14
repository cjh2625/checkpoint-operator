/*
Copyright 2026 cjh2625.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package checkpoint

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/containerd/containerd/v2/client"
	corev1 "k8s.io/api/core/v1"
)

const (
	// 이 Checkpointer가 임시 볼륨 백업을 쓰고, containerd 복원 패치(hack/containerd-restore-patch)가 복원 때 읽어 가는 호스트 디렉터리.
	// 두 프로그램은 import를 공유하지 않으므로 이 경로와 파일 이름 규칙(ephemeralVolumeBackupFileName)을 양쪽에서 같게 맞춰야 한다(restoreRefsAnnotation과 같은 제약).
	ephemeralVolumeBackupDir = "/var/lib/checkpoint-operator/volume-backups"

	// 이 Pod가 노드 루트 파일시스템을 읽기 전용으로 bind-mount하는 위치(config/manager/manager.yaml).
	// mountSourcesFor가 구한 호스트 경로는 이 Pod 안에서는 이 접두어를 붙여야 접근할 수 있다.
	hostRootMountPath = "/host"

	// 모든 Pod의 /dev/shm이 마운트되는 컨테이너 안 경로. emptyDir·익명 볼륨과 같은 백업·복원이 필요하다(ephemeralDestinations 참고).
	defaultShmPath = "/dev/shm"
)

// 컨테이너 체크포인트 이미지 ref에서 파일시스템에 안전한 결정적 압축 파일 이름을 만든다.
// 복원 패치가 같은 ref(restore-refs 애너테이션)로 똑같은 경로를 계산한다.
func ephemeralVolumeBackupFileName(ref string) string {
	safe := strings.NewReplacer("/", "_", ":", "_").Replace(ref)
	return safe + ".ephemeral-volumes.tar"
}

// ephemeralVolumeBackupFileName의 snapshot-keep 버전: 압축 파일 대신 볼륨 복사본과 manifest.json이 든 디렉터리.
// containerd 복원 패치(ephemeralVolumeBackupDirName, restoreFromSnapshotDir)와 같게 맞춰야 한다(형식은 snapshotManifest 참고).
func ephemeralVolumeBackupDirName(ref string) string {
	safe := strings.NewReplacer("/", "_", ":", "_").Replace(ref)
	return safe + ".ephemeral-volumes.d"
}

// ephemeralBackupStats는 컨테이너 하나의 임시 볼륨 백업을 설명한다(오버헤드 측정용). Duration은 압축에 쓴 실제 시간, BytesRaw는 압축 전 크기,
// BytesCompressed는 tar.gz 파일 크기이며, 백업할 것이 없으면 모두 0이다.
type ephemeralBackupStats struct {
	Duration        time.Duration
	BytesRaw        int64
	BytesCompressed int64
}

// wc의 임시 볼륨 중 아직 백업할 것을 돌려준다(destination -> host source). 비어 있으면 백업할 것이 없다. 대상은 Pod보다 오래 살지 못하는 마운트다:
// emptyDir, 이미지 VOLUME이 만든 익명 볼륨, 모든 컨테이너에 있는 /dev/shm. hostPath·PVC는 스스로 남고 ConfigMap·Secret 등은 kubelet이 다시 채우므로 제외한다.
// Pod가 공유하는 마운트(/dev/shm, 여러 컨테이너가 쓰는 emptyDir)는 Pod spec 순서상 첫 컨테이너에서 한 번만 기록한다. 컨테이너마다 복원하면 앞서 복원된 컨테이너가 연 파일을 덮어쓰고,
// /dev/shm에서는 fs.protected_regular 때문에 아예 실패한다. alreadyBackedUp은 같은 체크포인트에서 앞선 컨테이너가 이미 백업한 호스트 경로다.
func (c *ContainerdCheckpointer) resolveBackupSources(ctx context.Context, pod corev1.Pod, wc workloadContainer, alreadyBackedUp map[string]struct{}) (map[string]string, error) {
	podContainer := findPodContainer(pod, wc.name)
	if podContainer == nil {
		return nil, fmt.Errorf("pod %s/%s has no container named %q in its spec", pod.Namespace, pod.Name, wc.name)
	}

	destinations, err := ephemeralDestinations(ctx, c.Client, wc.id, pod, *podContainer)
	if err != nil {
		return nil, fmt.Errorf("determining ephemeral volume destinations: %w", err)
	}
	if len(destinations) == 0 {
		return nil, nil
	}

	sources, err := mountSourcesFor(ctx, c.Client, wc.id, destinations)
	if err != nil {
		return nil, fmt.Errorf("resolving host paths for ephemeral volumes: %w", err)
	}
	if len(sources) == 0 {
		// 감지한 destination이 모두 이 컨테이너의 실제 마운트로 풀리지 않았다. destination은 이 컨테이너의 Pod spec과 이미지 설정에서 구했으므로
		// 실제 Mounts에 있어야 정상이다. 가정이 깨졌을 가능성이 커서 조용히 넘기지 않고 에러로 처리한다.
		return nil, fmt.Errorf("none of the %d detected ephemeral volume destination(s) resolved to a live mount for container %s", len(destinations), wc.name)
	}
	// 이 컨테이너의 마운트가 모두 앞선 컨테이너가 이미 백업한 공유 마운트일 수 있다. 복원 쪽은 압축 파일이 없으면 복원할 것이 없다고 본다.
	return dedupeSharedSources(sources, alreadyBackedUp), nil
}

// 살아 있는 sources에서 바로 ref의 압축 파일을 쓴다(Pod가 아직 멈춘 상태여야 한다). reflink가 안 되는 파일시스템에서 쓰는, 스냅샷 이전 방식이다.
func archiveSources(backupDir, ref string, sources map[string]string) (ephemeralBackupStats, error) {
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return ephemeralBackupStats{}, fmt.Errorf("creating %s: %w", backupDir, err)
	}
	finalPath := filepath.Join(backupDir, ephemeralVolumeBackupFileName(ref))
	tmpPath := finalPath + ".tmp"
	start := time.Now()
	bytesRaw, err := writeTarGz(tmpPath, sources)
	duration := time.Since(start)
	if err != nil {
		os.Remove(tmpPath)
		return ephemeralBackupStats{}, fmt.Errorf("writing ephemeral volume archive: %w", err)
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		os.Remove(tmpPath)
		return ephemeralBackupStats{}, fmt.Errorf("finalizing ephemeral volume archive: %w", err)
	}
	var bytesCompressed int64
	if info, err := os.Stat(finalPath); err == nil {
		bytesCompressed = info.Size()
	}
	return ephemeralBackupStats{Duration: duration, BytesRaw: bytesRaw, BytesCompressed: bytesCompressed}, nil
}

// sources에서 host source가 이미 seen에 있는 항목을 뺀다.
func dedupeSharedSources(sources map[string]string, seen map[string]struct{}) map[string]string {
	out := make(map[string]string, len(sources))
	for dest, source := range sources {
		if _, done := seen[source]; !done {
			out[dest] = source
		}
	}
	return out
}

// wcs를 pod.Spec.Containers 순서로 정렬한다. kubelet이 새 Pod의 컨테이너를 그 순서대로 하나씩 시작하므로,
// 공유 마운트의 백업을 가진 첫 컨테이너(resolveBackupSources)가 복원도 첫 번째가 된다. spec에 없는 컨테이너는 뒤에 상대 순서를 유지한다.
func sortBySpecOrder(wcs []workloadContainer, pod corev1.Pod) []workloadContainer {
	index := make(map[string]int, len(pod.Spec.Containers))
	for i, c := range pod.Spec.Containers {
		index[c.Name] = i
	}
	pos := func(name string) int {
		if i, ok := index[name]; ok {
			return i
		}
		return len(index)
	}
	sorted := append([]workloadContainer(nil), wcs...)
	sort.SliceStable(sorted, func(i, j int) bool { return pos(sorted[i].name) < pos(sorted[j].name) })
	return sorted
}

// pod의 spec에서 이름이 name인 컨테이너를 돌려준다. 없으면 nil.
func findPodContainer(pod corev1.Pod, name string) *corev1.Container {
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == name {
			return &pod.Spec.Containers[i]
		}
	}
	return nil
}

// podContainer에서 resolveBackupSources가 백업할 컨테이너 안 절대 마운트 경로를 돌려준다(대상 세 종류와 제외 이유는 resolveBackupSources 참고).
// 경로당 한 번만 나오므로 집합(map to struct{})으로 돌려준다.
func ephemeralDestinations(ctx context.Context, cl *client.Client, containerID string, pod corev1.Pod, podContainer corev1.Container) (map[string]struct{}, error) {
	volumesByName := make(map[string]corev1.Volume, len(pod.Spec.Volumes))
	for _, v := range pod.Spec.Volumes {
		volumesByName[v.Name] = v
	}

	explicitMountPaths := make(map[string]struct{}, len(podContainer.VolumeMounts))
	destinations := make(map[string]struct{})
	for _, m := range podContainer.VolumeMounts {
		explicitMountPaths[m.MountPath] = struct{}{}
		if v, ok := volumesByName[m.Name]; ok && v.EmptyDir != nil {
			destinations[m.MountPath] = struct{}{}
		}
	}

	anonVolumes, err := imageDeclaredVolumes(ctx, cl, containerID)
	if err != nil {
		return nil, err
	}
	// /dev/shm은 모든 컨테이너에 있고 CRI 플러그인이 sandbox 상태 아래 디렉터리를 bind-mount한 것이다(Pod spec이나 이미지가 요청하지 않는다).
	// 내용이 옛 Pod(sandbox)의 수명에 묶여 있고 체크포인트가 컨테이너 rootfs·task 메모리만 담으므로 emptyDir·익명 볼륨과 같은 공백이다.
	// PostgreSQL이 /dev/shm/PostgreSQL.<key>를 쓰다가 복원 때 "No such file or directory"로 실패해서 알게 되었다.
	if anonVolumes == nil {
		anonVolumes = make(map[string]struct{}, 1)
	}
	anonVolumes[defaultShmPath] = struct{}{}
	for path := range anonVolumes {
		// 겹치거나 중첩된 경로(예: /data는 명시 볼륨, /data/sub는 이미지 선언)는 정확히 일치하는지만 보고 포함 관계는 보지 않는다. containerd가 항상 별도 마운트와 별도 host source로 만들어 안전하다.
		// 각 destination을 자기 source로 푸는 것은 mountSourcesFor의 정확 일치이므로 여기서 포함 관계 검사는 필요도 없고 넣으면 위험하다.
		if _, explicit := explicitMountPaths[path]; !explicit {
			destinations[path] = struct{}{}
		}
	}

	return destinations, nil
}

// containerID의 이미지가 Dockerfile VOLUME으로 선언한 경로(OCI 이미지 설정의 Volumes)를 돌려준다.
// containerd는 이 경로에 컨테이너를 만들 때마다(복원 포함) 빈 익명 볼륨을 새로 만든다.
func imageDeclaredVolumes(ctx context.Context, cl *client.Client, containerID string) (map[string]struct{}, error) {
	container, err := cl.LoadContainer(ctx, containerID)
	if err != nil {
		return nil, fmt.Errorf("loading container %s: %w", containerID, err)
	}
	img, err := container.Image(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolving image for container %s: %w", containerID, err)
	}
	spec, err := img.Spec(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading image config for container %s: %w", containerID, err)
	}
	return spec.Config.Volumes, nil
}

// 각 destination에 지금 bind-mount된 호스트 디렉터리를 containerID의 실제 OCI 런타임 spec에서 읽어 구한다.
// 실제 Mounts에 없는 destination은 에러 없이 뺀다(Pod spec·이미지 설정으로 추정한 값이라 어긋난 하나를 추측해 백업하느니 빼는 편이 안전하다). 전부 못 풀면 resolveBackupSources가 에러를 낸다.
// 반환 경로는 hostRootMountPath 아래 경로다. spec의 Source는 노드의 경로라 이 Pod는 노드 루트를 읽기 전용으로 bind-mount한 곳을 통해서만 닿는다.
func mountSourcesFor(ctx context.Context, cl *client.Client, containerID string, destinations map[string]struct{}) (map[string]string, error) {
	container, err := cl.LoadContainer(ctx, containerID)
	if err != nil {
		return nil, fmt.Errorf("loading container %s: %w", containerID, err)
	}
	spec, err := container.Spec(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading spec for container %s: %w", containerID, err)
	}

	sources := make(map[string]string, len(destinations))
	for _, m := range spec.Mounts {
		if _, wanted := destinations[m.Destination]; wanted {
			sources[m.Destination] = filepath.Join(hostRootMountPath, m.Source)
		}
	}
	return sources, nil
}

// sources의 각 디렉터리(키는 컨테이너 안 destination 경로)를 gzip tar 하나로 path에 쓴다. 항목 이름은 호스트 경로가 아니라 destination(앞 슬래시 제거)으로 한다.
// 복원 쪽은 destination 기준으로 풀어서 노드·Pod UID가 달라도 되고, 호스트 경로는 복원 시도마다 달라 쓸 수 없다. 압축 전 일반 파일 크기 합계(바이트)를 돌려준다(ephemeralBackupStats.BytesRaw).
func writeTarGz(path string, sources map[string]string) (int64, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)

	var bytesRaw int64
	for destination, source := range sources {
		archiveRoot := strings.TrimPrefix(destination, "/")
		n, err := addDirToTar(tw, source, archiveRoot)
		bytesRaw += n
		if err != nil {
			tw.Close()
			gw.Close()
			return bytesRaw, fmt.Errorf("archiving %s (from %s): %w", destination, source, err)
		}
	}

	if err := tw.Close(); err != nil {
		return bytesRaw, err
	}
	return bytesRaw, gw.Close()
}

// dir 아래의 일반 파일·디렉터리·심볼릭 링크를 archiveRoot를 뿌리로 한 이름으로 tw에 쓴다. 쓴 일반 파일의 압축 전 크기 합계를 돌려준다.
func addDirToTar(tw *tar.Writer, dir, archiveRoot string) (int64, error) {
	var bytesRaw int64
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		name := archiveRoot
		if rel != "." {
			name = filepath.Join(archiveRoot, rel)
		}

		var link string
		if info.Mode()&os.ModeSymlink != 0 {
			link, err = os.Readlink(p)
			if err != nil {
				return err
			}
		}
		hdr, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		hdr.Name = name
		if info.IsDir() {
			hdr.Name += "/"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			defer f.Close()
			if _, err := io.Copy(tw, f); err != nil {
				return err
			}
			bytesRaw += info.Size()
		}
		return nil
	})
	return bytesRaw, err
}
