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
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/containerd/containerd/v2/pkg/namespaces"
)

// ephemeralVolumeBackupFileName/DirName이 checkpointRepo로 만드는 이름 접두어. 이것으로 시작하는 백업만 우리 것이다.
var backupNamePrefix = strings.NewReplacer("/", "_", ":", "_").Replace(checkpointRepo) + "_"

// ledger의 어떤 ref로도 뒷받침되지 않는 체크포인트 이미지와 백업 항목을 돌려준다. 이 Checkpointer 형식의 이름만 돌려주며, 노드의 다른 것은 우리가 지울 대상이 아니다.
// 오래된 이미지의 백업은 staleBackups에서 뺀다(DeleteCheckpoint가 이미지와 함께 지운다).
func unreferenced(images, backupNames []string, ledger map[string]bool) (staleImages, staleBackups []string) {
	skip := make(map[string]bool, 2*len(ledger))
	addBackupNames := func(ref string) {
		skip[ephemeralVolumeBackupFileName(ref)] = true
		skip[ephemeralVolumeBackupDirName(ref)] = true
	}
	for ref := range ledger {
		addBackupNames(ref)
	}
	for _, img := range images {
		if strings.HasPrefix(img, checkpointRepo+"/") && !ledger[img] {
			staleImages = append(staleImages, img)
			addBackupNames(img)
		}
	}
	for _, name := range backupNames {
		ours := strings.HasPrefix(name, backupNamePrefix) &&
			(strings.HasSuffix(name, ".ephemeral-volumes.tar") || strings.HasSuffix(name, ".ephemeral-volumes.d"))
		if ours && !skip[name] {
			staleBackups = append(staleBackups, name)
		}
	}
	return staleImages, staleBackups
}

// 어떤 Checkpoint도 참조하지 않는 이 노드의 체크포인트 이미지와 볼륨 백업을 지운다(ledger: 모든 CR의 현재·복원 기준 ref). 예: 체크포인트를 쓰고 status에 저장하기 전에 오퍼레이터가 멈춘 경우.
// 조정이 시작되기 전에 한 번 실행한다. 같은 노드에서 다른 인스턴스가 체크포인트하지 않는다고 가정하며, DaemonSet 기본 RollingUpdate(maxSurge 0: 옛 Pod가 사라진 뒤 새 Pod 시작)에서 성립한다. 지운 것을 돌려준다.
func (c *ContainerdCheckpointer) CleanupUnreferenced(ctx context.Context, ledger map[string]bool) (images, backups []string, err error) {
	ctx = namespaces.WithNamespace(ctx, containerdNamespace)
	imgs, err := c.Client.ImageService().List(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("listing images: %w", err)
	}
	names := make([]string, len(imgs))
	for i, img := range imgs {
		names[i] = img.Name
	}
	var entries []string
	des, err := os.ReadDir(ephemeralVolumeBackupDir)
	if err != nil && !os.IsNotExist(err) {
		return nil, nil, err
	}
	for _, de := range des {
		entries = append(entries, de.Name())
	}
	staleImages, staleBackups := unreferenced(names, entries, ledger)
	for _, ref := range staleImages {
		if err := c.DeleteCheckpoint(ctx, ref); err != nil {
			return images, backups, err
		}
		images = append(images, ref)
	}
	for _, name := range staleBackups {
		if err := os.RemoveAll(filepath.Join(ephemeralVolumeBackupDir, name)); err != nil {
			return images, backups, err
		}
		backups = append(backups, name)
	}
	return images, backups, nil
}
