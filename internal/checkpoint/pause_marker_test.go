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
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func writeTestMarker(t *testing.T, dir, name string, ids ...string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	data, err := json.Marshal(pauseMarker{Version: 1, ContainerIDs: ids})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestRecoverSkipsInFlightAndResolvesOrphan(t *testing.T) {
	dir := t.TempDir()
	inFlightPath := writeTestMarker(t, dir, "ns-running.json", "running-a")
	orphanPath := writeTestMarker(t, dir, "ns-orphan.json", "orphan-a", "orphan-b")

	var set inFlightMarkers
	set.add(inFlightPath)

	var resolved [][]string
	err := recoverPauseMarkersIn(context.Background(), dir, &set, func(m pauseMarker) []string {
		resolved = append(resolved, m.ContainerIDs)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(resolved) != 1 || resolved[0][0] != "orphan-a" {
		t.Fatalf("expected only the orphan marker to be resolved, got %v", resolved)
	}
	if !exists(inFlightPath) {
		t.Error("in-flight marker was removed")
	}
	if exists(orphanPath) {
		t.Error("resolved orphan marker was not removed")
	}

	// 체크포인트가 끝나거나(또는 프로세스가 재시작돼 집합이 비면) 같은 마커도 다른 마커처럼 복구된다.
	set.remove(inFlightPath)
	resolved = nil
	if err := recoverPauseMarkersIn(context.Background(), dir, &set, func(m pauseMarker) []string {
		resolved = append(resolved, m.ContainerIDs)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(resolved) != 1 || exists(inFlightPath) {
		t.Fatalf("marker not recovered after leaving the in-flight set: resolved=%v exists=%v", resolved, exists(inFlightPath))
	}
}

func TestRecoverKeepsMarkerWithUnresolvedContainers(t *testing.T) {
	dir := t.TempDir()
	path := writeTestMarker(t, dir, "ns-stuck.json", "a", "b")

	var set inFlightMarkers
	if err := recoverPauseMarkersIn(context.Background(), dir, &set, func(pauseMarker) []string {
		return []string{"b"}
	}); err != nil {
		t.Fatal(err)
	}
	if !exists(path) {
		t.Error("marker with an unresolved container was removed")
	}
}

func TestRecoverMissingDirIsNotAnError(t *testing.T) {
	var set inFlightMarkers
	if err := recoverPauseMarkersIn(context.Background(), filepath.Join(t.TempDir(), "nope"), &set, func(pauseMarker) []string {
		t.Fatal("resolver called")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// 복구가 처리 중인 마커가 끝나기 전에는 체크포인트가 마커를 등록하려고 기다려야 한다. 안 그러면 복구가 곧 재개할 컨테이너를 멈출 수 있다.
func TestAddBlocksWhileRecoveryProcessesMarker(t *testing.T) {
	dir := t.TempDir()
	path := writeTestMarker(t, dir, "ns-pod.json", "a")

	var set inFlightMarkers
	inResolve := make(chan struct{})
	release := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = recoverPauseMarkersIn(context.Background(), dir, &set, func(pauseMarker) []string {
			close(inResolve)
			<-release
			return nil
		})
	}()
	<-inResolve

	added := make(chan struct{})
	go func() {
		set.add(path)
		close(added)
	}()

	select {
	case <-added:
		t.Fatal("add returned while recovery was still processing the marker")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case <-added:
	case <-time.After(5 * time.Second):
		t.Fatal("add never returned after recovery finished")
	}
	wg.Wait()
}
