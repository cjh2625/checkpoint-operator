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
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/containerd/containerd/api/types/runc/options"
	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/errdefs"
	imagespec "github.com/opencontainers/image-spec/specs-go/v1"
	corev1 "k8s.io/api/core/v1"
)

const (
	// 노드의 containerd 소켓. 이 Pod가 접근하려면 호스트의 이 경로를 마운트해야 한다(config/manager/manager.yaml).
	containerdSocket = "/run/containerd/containerd.sock"

	// Pod가 관리하는 모든 컨테이너가 쓰는 containerd 네임스페이스(CRI 플러그인 기준).
	containerdNamespace = "k8s.io"

	// 이 Checkpointer가 만드는 체크포인트 이미지의 접두어. `ctr images ls`로 쉽게 찾는다.
	checkpointRepo = "checkpoint.local/auto"

	// 노드의 cgroup v2 통합 계층 마운트 위치. Pod의 cgroup을 얼리고 녹이려면 호스트의 이 경로를 마운트해야 한다.
	cgroupRoot = "/sys/fs/cgroup"

	// cgroup v2에서 "1"을 쓰면 cgroup과 하위 모든 프로세스를 얼리고 "0"이면 녹이는 제어 파일.
	// containerd/CRIU가 API를 주지 않는 커널 기능이다.
	cgroupFreezeFile = "cgroup.freeze"

	// ServiceAccount 어드미션 플러그인이 모든 Pod에 자동 주입하는 projected 볼륨의 이름 접두어(sanitizePodSpecForCheckpoint 참고).
	kubeAPIAccessVolumeNamePrefix = "kube-api-access-"

	// 같은 플러그인이 주입 여부를 판단할 때 보는 고정 마운트 경로(sanitizePodSpecForCheckpoint 참고).
	serviceAccountTokenMountPath = "/var/run/secrets/kubernetes.io/serviceaccount"
)

// containerd를 노드에서 직접 호출해 Checkpointer를 구현한다. `ctr containers checkpoint`로 확인한 것과 같은 방식이다.
// 쿠버네티스 CRI의 체크포인트 이미지 자동 복원 경로는 cgroup v2 노드에서 동작하지 않아 쓰지 않는다.
// 이 타입은 체크포인트만 한다. 복원은 CheckpointReconciler가 일반 Pod를 만들고, 실제 CRIU 복원은 containerd 복원 패치가 한다.
type ContainerdCheckpointer struct {
	Client *client.Client

	// 지금 진행 중인 체크포인트의 pause 마커. RecoverPauseMarkers가 건드리지 않게 한다(inFlightMarkers 참고).
	inFlight inFlightMarkers

	// 기본 볼륨 백업 방식(BackupMode* 상수). Checkpoint에 지정이 없을 때 쓰며, 비어 있으면 BackupSnapshotKeep.
	BackupMode string
}

// 로컬 소켓으로 containerd에 연결한다.
func NewContainerdCheckpointer(ctx context.Context) (*ContainerdCheckpointer, error) {
	c, err := client.New(containerdSocket, client.WithDefaultNamespace(containerdNamespace))
	if err != nil {
		return nil, fmt.Errorf("connecting to containerd at %s: %w", containerdSocket, err)
	}
	return &ContainerdCheckpointer{Client: c}, nil
}

// 체크포인트의 볼륨 백업 방식을 정한다: mode가 있으면 그것, 없으면 기본값.
func (c *ContainerdCheckpointer) backupMode(mode string) string {
	if mode != "" {
		return mode
	}
	if c.BackupMode != "" {
		return c.BackupMode
	}
	return BackupSnapshotKeep
}

// containerd 연결을 닫는다.
func (c *ContainerdCheckpointer) Close() error {
	return c.Client.Close()
}

// ref의 containerd 이미지와 그 임시 볼륨 백업 tar(ephemeralVolumeBackupFileName)를 지운다(있는 경우).
func (c *ContainerdCheckpointer) DeleteCheckpoint(ctx context.Context, ref string) error {
	if err := c.Client.ImageService().Delete(ctx, ref, images.SynchronousDelete()); err != nil && !errdefs.IsNotFound(err) {
		return fmt.Errorf("deleting checkpoint image %s: %w", ref, err)
	}

	return deleteBackupFiles(ephemeralVolumeBackupDir, ref)
}

// 주어진 첫 Pod의 모든 워크로드 컨테이너를 각자의 새 containerd 이미지로 체크포인트한다(런타임·메모리 상태와 쓰기 레이어 포함). 원본 컨테이너는 계속 돈다.
// 여러 컨테이너를 한 순간의 일관된 묶음으로 얻으려고 Pod cgroup을 잠깐 얼린 채 각 task를 Pause하고, 체크포인트를 시작하기 *전에* 바로 녹인다(containerd#13822의 pausePodCheckpointTasks와 같다).
// cgroup이 얼어 있는 채로 체크포인트를 시작하면 CRIU의 ptrace-seize가 스케줄되지 못해 영원히 멈춘다. 실제 리눅스에서 확인했다.
func (c *ContainerdCheckpointer) Checkpoint(ctx context.Context, pods []corev1.Pod, mode string) (result Result, err error) {
	if len(pods) == 0 {
		return Result{}, fmt.Errorf("checkpoint: no pods given")
	}
	mode = c.backupMode(mode)
	if !ValidBackupMode(mode) {
		return Result{}, fmt.Errorf("checkpoint: invalid volume backup mode %q", mode)
	}
	pod := pods[0]

	workloadContainers, err := c.findWorkloadContainers(ctx, pod)
	if err != nil {
		return Result{}, err
	}
	workloadContainers = sortBySpecOrder(workloadContainers, pod)

	cgroupPath, err := c.podCgroupPath(ctx, workloadContainers[0].id)
	if err != nil {
		return Result{}, fmt.Errorf("resolving cgroup for pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}

	// pause 마커는 컨테이너를 멈추기 전에 쓴다. 일부만 멈춘 채 죽으면 기록이 없어지기 때문이다.
	// 복구(RecoverPauseMarkers)는 각 컨테이너의 실제 상태를 확인하므로 멈추지 못한 ID가 적혀 있어도 해롭지 않다.
	containerIDs := make([]string, len(workloadContainers))
	for i, wc := range workloadContainers {
		containerIDs[i] = wc.id
	}
	markerPath := pauseMarkerPath(pod.Namespace, pod.Name)
	// 마커가 생기기 전에 등록하고 resume defer가 끝난 뒤에 해제한다(defer는 LIFO). 복구가 진행 중인 마커를 보는 일이 없게 한다.
	c.inFlight.add(markerPath)
	defer c.inFlight.remove(markerPath)
	if err := writePauseMarker(markerPath, pauseMarker{Version: 1, CgroupParent: cgroupPath, ContainerIDs: containerIDs}); err != nil {
		return Result{}, fmt.Errorf("writing pause marker for pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}

	pauseStart := time.Now()
	if err := c.pauseAllUnderFreeze(ctx, pod, cgroupPath, workloadContainers); err != nil {
		// pauseAllUnderFreeze가 멈춘 것을 이미 되살리고 에러를 돌려주므로 멈춘 채 남은 것이 없다.
		if rmErr := removePauseMarker(markerPath); rmErr != nil {
			fmt.Printf("removing pause marker %s after a failed pause attempt: %v\n", markerPath, rmErr)
		}
		return Result{}, err
	}
	// 결과와 무관하게 모든 컨테이너는 다시 Running이어야 한다(형제 하나의 실패로 Paused인 채 서비스가 끊기면 안 된다).
	// 마커는 모든 컨테이너의 재개가 확인된 뒤에만 지운다(resolvePauseMarker 참고).
	// PauseDuration과 CompletedAt은 모든 컨테이너의 CRIU dump와 볼륨 백업이 끝난 뒤에 알 수 있어, 이 defer에서 이름 있는 반환값에 채운다.
	defer func() {
		finishPause(&result, pauseStart, func() {
			unresolved := c.resolvePauseMarker(ctx, pauseMarker{ContainerIDs: containerIDs})
			if len(unresolved) == 0 {
				if rmErr := removePauseMarker(markerPath); rmErr != nil {
					fmt.Printf("removing pause marker %s after checkpoint: %v\n", markerPath, rmErr)
				}
			} else {
				fmt.Printf("pause marker %s left in place: containers %v of pod %s/%s failed to resume\n", markerPath, unresolved, pod.Namespace, pod.Name)
			}
		})
	}()

	result = Result{
		Pod: PodIdentity{
			Name: pod.Name, Namespace: pod.Namespace, UID: string(pod.UID),
			NodeName: pod.Spec.NodeName, Labels: pod.Labels,
		},
		Spec:           sanitizePodSpecForCheckpoint(pod.Spec),
		PauseStartedAt: pauseStart,
		BackupMode:     mode,
	}
	pending := &PendingBackup{}
	defer func() {
		if err != nil {
			c.DiscardBackup(pending)
		}
	}()
	backedUpSources := make(map[string]struct{})
	for _, wc := range workloadContainers {
		dumpStart := time.Now()
		ref, err := c.checkpointOne(ctx, pod, wc)
		dumpDuration := time.Since(dumpStart)
		if err != nil {
			return Result{}, err
		}
		cref, item, err := c.snapshotOrArchive(ctx, pod, wc, ref, mode, backedUpSources)
		if err != nil {
			if delErr := c.DeleteCheckpoint(ctx, ref); delErr != nil {
				fmt.Printf("deleting orphaned checkpoint image %s after ephemeral volume backup failure: %v\n", ref, delErr)
			}
			return Result{}, fmt.Errorf("backing up ephemeral volumes for container %s (%s): %w", wc.name, wc.id, err)
		}
		if item != nil {
			pending.items = append(pending.items, *item)
		}
		cref.CRIUDumpDuration = dumpDuration
		result.Containers = append(result.Containers, cref)
	}
	if len(pending.items) > 0 {
		result.Pending = pending
	}
	return result, nil
}

// CheckpointStatus.PodSpec에 저장할 spec을 깊은 복사한다. 원본 Pod가 사라진 뒤 CheckpointReconciler가 이것을 통째로 대체 Pod의 spec으로 쓴다.
// 단 kube-api-access-* 볼륨과 그 마운트는 뺀다. ServiceAccount 어드미션은 해당 경로에 볼륨이 없는 Pod에만 새 토큰을 주입하므로,
// 원본 것을 남기면 대체 Pod가 새 정체성의 토큰을 받지 못한다.
func sanitizePodSpecForCheckpoint(spec corev1.PodSpec) corev1.PodSpec {
	out := *spec.DeepCopy()

	injectedVolumes := make(map[string]bool)
	keptVolumes := make([]corev1.Volume, 0, len(out.Volumes))
	for _, v := range out.Volumes {
		if strings.HasPrefix(v.Name, kubeAPIAccessVolumeNamePrefix) {
			injectedVolumes[v.Name] = true
			continue
		}
		keptVolumes = append(keptVolumes, v)
	}
	out.Volumes = keptVolumes

	// init 컨테이너에도 같은 마운트가 주입된다. 남겨 두면 없는 볼륨을 마운트한다며 대체 Pod가 거부된다.
	for _, cs := range [][]corev1.Container{out.InitContainers, out.Containers} {
		for i, c := range cs {
			keptMounts := make([]corev1.VolumeMount, 0, len(c.VolumeMounts))
			for _, m := range c.VolumeMounts {
				if injectedVolumes[m.Name] || m.MountPath == serviceAccountTokenMountPath {
					continue
				}
				keptMounts = append(keptMounts, m)
			}
			cs[i].VolumeMounts = keptMounts
		}
	}
	// 임시(디버그) 컨테이너는 Pod 생성 때 지정할 수 없어(API 서버가 거부) 체크포인트하지 않는다.
	out.EphemeralContainers = nil
	return out
}

// Pod cgroup을 얼리고 얼린 동안 모든 컨테이너 task를 Pause한 뒤(중간에 어떤 것도 더 실행되지 않게) 반환 전에 녹인다. 녹이는 이유는 Checkpoint 주석 참고.
// 도중에 Pause가 실패하면 지금까지 멈춘 컨테이너를 모두 되살리고 에러를 돌려줘, 실패한 시도가 일부 컨테이너를 멈춘 채 남기지 않는다.
func (c *ContainerdCheckpointer) pauseAllUnderFreeze(ctx context.Context, pod corev1.Pod, cgroupPath string, workloadContainers []workloadContainer) error {
	if err := freezePod(cgroupPath); err != nil {
		return fmt.Errorf("freezing pod %s/%s (cgroup %s): %w", pod.Namespace, pod.Name, cgroupPath, err)
	}

	var paused []workloadContainer
	pauseErr := func() error {
		for _, wc := range workloadContainers {
			if err := c.pauseTask(ctx, wc.id); err != nil {
				return fmt.Errorf("pausing container %s (%s): %w", wc.name, wc.id, err)
			}
			paused = append(paused, wc)
		}
		return nil
	}()

	thawErr := thawPod(cgroupPath)

	if pauseErr != nil {
		for _, wc := range paused {
			if err := c.resumeTask(ctx, wc.id); err != nil {
				fmt.Printf("resuming container %s (%s) after a failed pause attempt: %v\n", wc.name, wc.id, err)
			}
		}
		return fmt.Errorf("pausing pod %s/%s containers before checkpoint: %w", pod.Namespace, pod.Name, pauseErr)
	}
	if thawErr != nil {
		return fmt.Errorf("thawing pod %s/%s (cgroup %s) after pausing containers: %w", pod.Namespace, pod.Name, cgroupPath, thawErr)
	}
	return nil
}

// 컨테이너의 실행 중인 task를 Pause하고 실제로 Paused 상태가 됐는지 확인한다.
func (c *ContainerdCheckpointer) pauseTask(ctx context.Context, containerID string) error {
	task, err := c.loadTask(ctx, containerID)
	if err != nil {
		return err
	}
	if err := task.Pause(ctx); err != nil {
		return fmt.Errorf("pausing task: %w", err)
	}
	status, err := task.Status(ctx)
	if err != nil {
		return fmt.Errorf("checking status after pause: %w", err)
	}
	if status.Status != client.Paused {
		return fmt.Errorf("task has state %s after pause, expected %s", status.Status, client.Paused)
	}
	return nil
}

// 컨테이너 task가 Paused이면 재개한다. 멈춘 적 없거나 이미 재개된 것은 에러로 보지 않는다.
// 정리 때 체크포인트가 어디까지 진행됐는지와 무관하게 무조건 호출하기 때문이다.
func (c *ContainerdCheckpointer) resumeTask(ctx context.Context, containerID string) error {
	task, err := c.loadTask(ctx, containerID)
	if err != nil {
		return err
	}
	status, err := task.Status(ctx)
	if err != nil {
		return fmt.Errorf("checking status before resume: %w", err)
	}
	if status.Status != client.Paused {
		return nil
	}
	if err := task.Resume(ctx); err != nil {
		return fmt.Errorf("resuming task: %w", err)
	}
	return nil
}

// containerd 컨테이너 ID로 실행 중인 task를 불러온다.
func (c *ContainerdCheckpointer) loadTask(ctx context.Context, containerID string) (client.Task, error) {
	container, err := c.Client.LoadContainer(ctx, containerID)
	if err != nil {
		return nil, fmt.Errorf("loading container %s: %w", containerID, err)
	}
	task, err := container.Task(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("loading task for container %s: %w", containerID, err)
	}
	return task, nil
}

// 워크로드 컨테이너 하나를 체크포인트한다.
func (c *ContainerdCheckpointer) checkpointOne(ctx context.Context, pod corev1.Pod, wc workloadContainer) (ref string, err error) {
	container, err := c.Client.LoadContainer(ctx, wc.id)
	if err != nil {
		return "", fmt.Errorf("loading container %s: %w", wc.id, err)
	}

	ref = fmt.Sprintf("%s/%s-%s-%s:%d", checkpointRepo, pod.Namespace, pod.Name, wc.name, time.Now().Unix())
	if _, err := container.Checkpoint(ctx, ref,
		client.WithCheckpointImage,
		withOpenTCP,
		client.WithCheckpointTask,
		client.WithCheckpointRW,
	); err != nil {
		return "", fmt.Errorf("checkpointing container %s (%s): %w", wc.name, wc.id, err)
	}
	return ref, nil
}

// CRIU가 연결된 TCP 소켓도 함께 dump하게 한다(기본은 --tcp-established를 쓰라며 거부한다).
// 다른 곳에서 복원하면 상대 쪽 연결 상태와 어긋날 수 있지만, 우리 복원 대상은 같은 노드의 같은 워크로드라 감수하고 체크포인트가 성공하게 한다.
func withOpenTCP(_ context.Context, _ *client.Client, _ *containers.Container, _ *imagespec.Index, copts *options.CheckpointOptions) error {
	copts.OpenTcp = true
	return nil
}

// Pod 워크로드 컨테이너 하나를 spec 이름과 containerd 컨테이너 ID로 나타낸다.
type workloadContainer struct {
	name string
	id   string
}

// Pod의 spec.containers 각각의 containerd 컨테이너 ID를 spec 순서로 돌려준다. kubelet이 status.containerStatuses에 알려 주는, 그 이름으로 현재 실행 중인 컨테이너다.
// Pod 레이블로 조회하면 끝난 init 컨테이너나 재시작·시작 실패(복원 시도 등)로 남은 죽은 컨테이너까지 나와 Pause가 "no running task"로 실패한다.
// init 컨테이너(네이티브 사이드카 포함)는 체크포인트하지 않는다. 복원된 Pod가 init 컨테이너를 다시 실행한 뒤 복원된 컨테이너를 시작한다. 실행 중이 아닌 spec 컨테이너가 있으면 이번 시도는 실패하고 다음 주기에 다시 한다.
func (c *ContainerdCheckpointer) findWorkloadContainers(_ context.Context, pod corev1.Pod) ([]workloadContainer, error) {
	return workloadContainersFromStatus(pod)
}

func workloadContainersFromStatus(pod corev1.Pod) ([]workloadContainer, error) {
	statuses := make(map[string]corev1.ContainerStatus, len(pod.Status.ContainerStatuses))
	for _, s := range pod.Status.ContainerStatuses {
		statuses[s.Name] = s
	}
	workloadContainers := make([]workloadContainer, 0, len(pod.Spec.Containers))
	for _, sc := range pod.Spec.Containers {
		s, ok := statuses[sc.Name]
		if !ok || s.State.Running == nil {
			return nil, fmt.Errorf("container %s of pod %s/%s is not running", sc.Name, pod.Namespace, pod.Name)
		}
		_, id, found := strings.Cut(s.ContainerID, "://")
		if !found || id == "" {
			return nil, fmt.Errorf("container %s of pod %s/%s has no containerd ID in its status (%q)", sc.Name, pod.Namespace, pod.Name, s.ContainerID)
		}
		workloadContainers = append(workloadContainers, workloadContainer{name: sc.Name, id: id})
	}
	if len(workloadContainers) == 0 {
		return nil, fmt.Errorf("pod %s/%s has no containers", pod.Namespace, pod.Name)
	}
	return workloadContainers, nil
}

// wc의 임시 볼륨을 Pod가 멈춘 동안 백업한다. 파일시스템이 reflink를 지원하면 스냅샷만 만들고(재개 뒤 압축할 item을 돌려줌), 아니면 바로 압축한다.
func (c *ContainerdCheckpointer) snapshotOrArchive(ctx context.Context, pod corev1.Pod, wc workloadContainer, ref, mode string, backedUp map[string]struct{}) (ContainerRef, *snapshotItem, error) {
	cref := ContainerRef{ContainerName: wc.name, Ref: ref}
	sources, err := c.resolveBackupSources(ctx, pod, wc, backedUp)
	if err != nil || len(sources) == 0 {
		return cref, nil, err
	}
	item, err := backupSources(mode, volumeSnapshotDir, ephemeralVolumeBackupDir, ref, sources, &cref)
	if err != nil {
		return cref, nil, err
	}
	for _, s := range sources {
		backedUp[s] = struct{}{}
	}
	return cref, item, nil
}

// 컨테이너 하나의 볼륨을 mode에 따라 백업하고(Pod는 멈춘 상태) cref의 백업 필드를 채운다. BackupSnapshotArchive일 때만 재개 뒤 압축할 스냅샷을 돌려준다.
func backupSources(mode, snapRoot, backupDir, ref string, sources map[string]string, cref *ContainerRef) (*snapshotItem, error) {
	archiveNow := func() error {
		stats, err := archiveSources(backupDir, ref, sources)
		if err != nil {
			return err
		}
		cref.VolumeBackupDuration, cref.VolumeBytesRaw, cref.VolumeBytesCompressed = stats.Duration, stats.BytesRaw, stats.BytesCompressed
		return nil
	}
	if mode == BackupTar {
		return nil, archiveNow()
	}

	start := time.Now()
	var item *snapshotItem
	var smode string
	var err error
	if mode == BackupSnapshotKeep {
		item, smode, err = keepSnapshot(backupDir, ref, sources)
	} else {
		item, smode, err = snapshotSources(snapRoot, ref, sources)
	}
	cref.SnapshotDuration = time.Since(start)
	switch {
	case errors.Is(err, errReflinkUnsupported):
		cref.SnapshotMode = SnapshotFallbackTar
		return nil, archiveNow()
	case err != nil:
		return nil, fmt.Errorf("snapshotting ephemeral volumes: %w", err)
	}
	cref.SnapshotMode = smode
	cref.VolumeBytesRaw = item.bytesRaw
	if mode == BackupSnapshotKeep {
		return nil, nil // 보관한 스냅샷이 곧 백업이라 더 할 일이 없다
	}
	return item, nil
}

// 재개를 실행한 뒤에야 result에 시각을 기록한다. CompletedAt은 다음 주기의 기준(LastCheckpointTime)이 되므로
// 워크로드가 다시 도는 시점이어야 한다. 멈추기 전에 찍으면 긴 pause가 체크포인트 사이의 실행 시간을 깎는다.
func finishPause(result *Result, pauseStart time.Time, resume func()) {
	resume()
	now := time.Now()
	result.PauseDuration = now.Sub(pauseStart)
	result.CompletedAt = now
}

// containerID가 속한 Pod의 cgroup v2 절대 경로를 구한다. 그 컨테이너의 OCI spec CgroupsPath를 cgroupRoot 아래 전체 경로로 풀어서 얻는다.
// systemd cgroup 드라이버에서는 CgroupsPath가 "<PodSlice>:<Prefix>:<Name>"이고 PodSlice가 Pod의 slice다. slice 이름의 하이픈이 상위 slice 체인을 나타내므로 그 체인을 복원한다.
// cgroupfs 드라이버(콜론 없는 일반 경로)면 컨테이너 디렉터리의 부모가 Pod cgroup이다.
func (c *ContainerdCheckpointer) podCgroupPath(ctx context.Context, containerID string) (string, error) {
	container, err := c.Client.LoadContainer(ctx, containerID)
	if err != nil {
		return "", fmt.Errorf("loading container %s: %w", containerID, err)
	}
	spec, err := container.Spec(ctx)
	if err != nil {
		return "", fmt.Errorf("reading spec for container %s: %w", containerID, err)
	}
	if spec.Linux == nil || spec.Linux.CgroupsPath == "" {
		return "", fmt.Errorf("container %s has no Linux.CgroupsPath in its spec", containerID)
	}
	cgroupsPath := spec.Linux.CgroupsPath

	if parts := strings.SplitN(cgroupsPath, ":", 3); len(parts) == 3 {
		return filepath.Join(cgroupRoot, expandSystemdSliceChain(parts[0])), nil
	}
	return filepath.Join(cgroupRoot, filepath.Dir(cgroupsPath)), nil
}

// systemd slice 이름(예: kubepods-burstable-pod123_456.slice)을 상위 slice를 모두 포함한 cgroupfs 상대 경로로 바꾼다.
// 하이픈마다 한 단계씩 더 중첩된다는 systemd 규칙을 따른다.
func expandSystemdSliceChain(slice string) string {
	name := strings.TrimSuffix(slice, ".slice")
	segments := strings.Split(name, "-")

	var chain []string
	for i := range segments {
		chain = append(chain, strings.Join(segments[:i+1], "-")+".slice")
	}
	return filepath.Join(chain...)
}

// Pod cgroup 디렉터리의 freeze 파일에 써서 그 아래 모든 프로세스(Pod의 모든 컨테이너)를 멈춘다.
// Checkpoint가 여러 컨테이너를 한 순간의 묶음으로 dump하게 한다.
func freezePod(cgroupPath string) error {
	return os.WriteFile(filepath.Join(cgroupPath, cgroupFreezeFile), []byte("1"), 0644)
}

// freezePod를 되돌려 Pod cgroup의 모든 프로세스를 다시 돌린다.
func thawPod(cgroupPath string) error {
	return os.WriteFile(filepath.Join(cgroupPath, cgroupFreezeFile), []byte("0"), 0644)
}
