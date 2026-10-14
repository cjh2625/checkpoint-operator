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
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// Checkpoint가 컨테이너를 멈추기 전에 기록을 남기는 노드 로컬 디렉터리.
// 오퍼레이터 프로세스나 containerd가 재시작돼도 멈춰 있던 컨테이너를 찾아 재개할 수 있다(pauseMarker 참고).
const pauseMarkerDir = "/var/lib/checkpoint-operator/pause-markers"

// Checkpoint가 Pod의 어떤 컨테이너를 멈추려 하는지 기록한다. 멈추기 *전에* 쓰고(멈추다 죽으면 기록이 없어지므로),
// 모든 컨테이너가 재개됐거나 이미 없어졌거나 멈춘 적 없음이 확인될 때만 지운다. rename 전에 fsync하지 않는다: 오퍼레이터나 containerd 재시작 중의 멈춤을 막는 것이 목적이고 정전·OS 크래시는 대상이 아니다.
type pauseMarker struct {
	Version      int      `json:"version"`
	CgroupParent string   `json:"cgroupParent"`
	ContainerIDs []string `json:"containerIds"`
}

// 이 Pod의 마커 파일 경로. Pod마다 하나다. 한 Pod에서는 Checkpoint 시도가 하나씩만 돌아(controller-runtime이 같은 리소스의 조정을 직렬화) 두 번째 시도와 부딪힐 일이 없다.
func pauseMarkerPath(podNamespace, podName string) string {
	safe := strings.NewReplacer("/", "_").Replace(podNamespace + "-" + podName)
	return filepath.Join(pauseMarkerDir, safe+".json")
}

// m을 path에 기록한다(임시 파일 후 rename이라 반쯤 쓴 마커를 읽는 일이 없다).
func writePauseMarker(path string, m pauseMarker) error {
	if err := os.MkdirAll(pauseMarkerDir, 0o700); err != nil {
		return fmt.Errorf("creating %s: %w", pauseMarkerDir, err)
	}
	data, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("encoding pause marker: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("writing temporary pause marker %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("renaming pause marker %s: %w", path, err)
	}
	return nil
}

// path를 지운다. 이미 없는 마커는 에러가 아니다(여러 곳에서 같은 마커를 지우려 경쟁할 수 있다).
func removePauseMarker(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// 이 프로세스에서 지금 돌고 있는 체크포인트의 마커 경로. RecoverPauseMarkers가 아직 dump·압축 중인 체크포인트의 컨테이너를 재개하는 일을 막는다.
// 메모리에만 두는 것이 핵심이다: 크래시 뒤에는 비어 있으므로 남은 마커는 모두 고아로 본다. 제로 값으로 바로 쓸 수 있다.
type inFlightMarkers struct {
	mu    sync.Mutex
	paths map[string]struct{}
}

// path를 등록한다. 복구가 마커를 처리하는 동안은 막혀서, 복구의 진행 중 확인과 재개 사이에 새 체크포인트가 시작될 수 없다.
func (s *inFlightMarkers) add(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.paths == nil {
		s.paths = make(map[string]struct{})
	}
	s.paths[path] = struct{}{}
}

func (s *inFlightMarkers) remove(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.paths, path)
}

// path가 진행 중이 아니면 락을 쥔 채 fn을 실행하고, 실행했는지 알려준다.
func (s *inFlightMarkers) processUnlessInFlight(path string, fn func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.paths[path]; ok {
		return false
	}
	fn()
	return true
}

// containerID를 마커로 더 추적할 필요가 없는지 알려준다: 재개됐거나, 멈춘 적 없거나, 완전히 없어졌을 때(container나 task not found).
// false는 재시도할 진짜 Resume 실패이므로 이 ID를 가리키는 마커를 아직 지우면 안 된다.
func (c *ContainerdCheckpointer) resolvePausedContainer(ctx context.Context, containerID string) bool {
	if err := c.resumeTask(ctx, containerID); err != nil {
		return errdefs.IsNotFound(err)
	}
	return true
}

// marker의 모든 컨테이너 ID를 확인해 아직 Paused인 것을 재개하고, 이후 재시도가 필요한 ID를 돌려준다(모두 처리됐으면 비어 있고 호출한 쪽이 마커를 지운다).
func (c *ContainerdCheckpointer) resolvePauseMarker(ctx context.Context, marker pauseMarker) []string {
	var unresolved []string
	for _, id := range marker.ContainerIDs {
		if !c.resolvePausedContainer(ctx, id) {
			unresolved = append(unresolved, id)
		}
	}
	return unresolved
}

// pauseMarkerDir을 한 번 훑어, 이 프로세스에서 도는 체크포인트의 것이 아닌 마커마다 참조된 컨테이너 중 아직 Paused인 것을 재개한다.
// 모두 처리된 마커는 지우고, 하나라도 못 푼 것(진짜 Resume 실패)이 있으면 다음 호출로 남긴다. PauseMarkerRecoverer가 주기적으로 불러 일반 체크포인트 주기와 무관하게 재시도한다.
func (c *ContainerdCheckpointer) RecoverPauseMarkers(ctx context.Context) error {
	return recoverPauseMarkersIn(ctx, pauseMarkerDir, &c.inFlight, func(m pauseMarker) []string {
		return c.resolvePauseMarker(ctx, m)
	})
}

// RecoverPauseMarkers에서 디렉터리와 마커별 처리 함수를 주입받게 한 것. containerd 없이 시험하기 위해서다.
func recoverPauseMarkersIn(ctx context.Context, dir string, inFlight *inFlightMarkers, resolve func(pauseMarker) []string) error {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("listing %s: %w", dir, err)
	}

	log := logf.FromContext(ctx)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		inFlight.processUnlessInFlight(path, func() {
			data, err := os.ReadFile(path)
			if os.IsNotExist(err) {
				return // ReadDir 뒤 체크포인트가 끝나 마커를 지웠다
			}
			if err != nil {
				log.Error(err, "Failed to read pause marker", "path", path)
				return
			}
			var marker pauseMarker
			if err := json.Unmarshal(data, &marker); err != nil {
				log.Error(err, "Failed to decode pause marker", "path", path)
				return
			}
			unresolved := resolve(marker)
			if len(unresolved) == 0 {
				if err := removePauseMarker(path); err != nil {
					log.Error(err, "Failed to remove resolved pause marker", "path", path)
				} else {
					log.Info("Resumed containers left paused by an interrupted checkpoint", "path", path, "containerIds", marker.ContainerIDs)
				}
			} else {
				log.Info("Pause marker still has unresolved containers, will retry", "path", path, "unresolvedContainerIds", unresolved)
			}
		})
	}
	return nil
}

// PauseMarkerRecoverer는 RecoverPauseMarkers를 즉시 한 번, 이후 Interval마다 매니저가 도는 동안 부르는 manager.Runnable이다(cmd/main.go).
// 시작 때 한 번만 훑으면 그 순간의 일시적 containerd 오류로 못 푼 마커를 놓치므로, 일반 체크포인트 주기와 별개로 계속 재시도한다.
type PauseMarkerRecoverer struct {
	Checkpointer *ContainerdCheckpointer
	Interval     time.Duration
}

// manager.Runnable을 구현한다.
func (p *PauseMarkerRecoverer) Start(ctx context.Context) error {
	interval := p.Interval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	p.recoverOnce(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			p.recoverOnce(ctx)
		}
	}
}

func (p *PauseMarkerRecoverer) recoverOnce(ctx context.Context) {
	if err := p.Checkpointer.RecoverPauseMarkers(ctx); err != nil {
		logf.FromContext(ctx).Error(err, "Failed to scan pause markers")
	}
}
