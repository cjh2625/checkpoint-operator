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
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func specPod(names ...string) corev1.Pod {
	var pod corev1.Pod
	for _, n := range names {
		pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: n})
	}
	return pod
}

func TestSortBySpecOrder(t *testing.T) {
	pod := specPod("postgres", "loader")
	got := sortBySpecOrder([]workloadContainer{{name: "loader", id: "b"}, {name: "stray", id: "x"}, {name: "postgres", id: "a"}}, pod)
	var names []string
	for _, wc := range got {
		names = append(names, wc.name)
	}
	if want := []string{"postgres", "loader", "stray"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("got %v, want %v", names, want)
	}
}

// Checkpoint의 반복을 그대로 따른다: 컨테이너를 spec 순서로, 각 컨테이너의 소스는 앞선 컨테이너가 이미 압축한 것과 중복을 제거한다.
func TestSharedSourceBackedUpOnlyByFirstContainerInSpecOrder(t *testing.T) {
	const shm = "/host/run/containerd/io.containerd.grpc.v1.cri/sandboxes/s1/shm"
	const shared = "/host/var/lib/kubelet/pods/u1/volumes/kubernetes.io~empty-dir/data"
	perContainer := map[string]map[string]string{
		"postgres": {"/dev/shm": shm, "/var/lib/postgresql/data": shared},
		"loader":   {"/dev/shm": shm, "/data": shared, "/scratch": "/host/var/lib/kubelet/pods/u1/volumes/kubernetes.io~empty-dir/scratch"},
		"sidecar":  {"/dev/shm": shm},
	}
	// containerd가 나열하는 순서이며 일부러 spec 순서가 아니다.
	listed := []workloadContainer{{name: "sidecar"}, {name: "loader"}, {name: "postgres"}}
	ordered := sortBySpecOrder(listed, specPod("postgres", "loader", "sidecar"))

	seen := map[string]struct{}{}
	archived := map[string]map[string]string{}
	for _, wc := range ordered {
		srcs := dedupeSharedSources(perContainer[wc.name], seen)
		archived[wc.name] = srcs
		for _, s := range srcs { // snapshotOrArchive는 백업이 성공한 뒤에만 기록한다
			seen[s] = struct{}{}
		}
	}

	if want := perContainer["postgres"]; !reflect.DeepEqual(archived["postgres"], want) {
		t.Errorf("postgres: got %v, want %v", archived["postgres"], want)
	}
	if want := map[string]string{"/scratch": perContainer["loader"]["/scratch"]}; !reflect.DeepEqual(archived["loader"], want) {
		t.Errorf("loader should keep only its unshared mount: got %v", archived["loader"])
	}
	if len(archived["sidecar"]) != 0 {
		t.Errorf("sidecar has only shared mounts and should archive nothing (no tar written): got %v", archived["sidecar"])
	}
}
