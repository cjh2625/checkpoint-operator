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

package controller

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	checkpointv1alpha1 "github.com/cjh2625/checkpoint-operator/api/v1alpha1"
)

// 모든 네임스페이스(삭제 중인 것 포함)의 Checkpoint가 아직 쥐고 있는 체크포인트 ref(현재 것과 복원 기준 것)의 집합을 돌려준다.
// reader는 캐시 없는 것(mgr.GetAPIReader())을 써서 매니저 시작 전에도 동작하고 오래된 캐시를 반영하지 않게 한다. 에러면 호출한 쪽은 아무것도 지우면 안 된다.
func CheckpointLedger(ctx context.Context, reader client.Reader) (map[string]bool, error) {
	var list checkpointv1alpha1.CheckpointList
	if err := reader.List(ctx, &list); err != nil {
		return nil, err
	}
	ledger := make(map[string]bool)
	for _, cp := range list.Items {
		for _, set := range [][]checkpointv1alpha1.ContainerCheckpointRef{cp.Status.ContainerCheckpoints, cp.Status.RestoredFrom} {
			for _, c := range set {
				ledger[c.Ref] = true
			}
		}
	}
	return ledger, nil
}
