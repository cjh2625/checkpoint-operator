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
)

func TestUnreferenced(t *testing.T) {
	const (
		kept     = "checkpoint.local/auto/default-a-c:1"
		pinned   = "checkpoint.local/auto/default-a-c:0"
		orphan   = "checkpoint.local/auto/default-b-c:5"
		orphanBk = "checkpoint.local_auto_default-gone-c_9"
	)
	ledger := map[string]bool{kept: true, pinned: true}
	images := []string{kept, pinned, orphan, "docker.io/library/busybox:1.36", "checkpoint.local/other:1", "checkpoint.local/autox/y:1"}
	backups := []string{
		ephemeralVolumeBackupFileName(kept), ephemeralVolumeBackupDirName(pinned), // 참조됨
		ephemeralVolumeBackupFileName(orphan),                                  // 고아 이미지의 백업
		orphanBk + ".ephemeral-volumes.tar", orphanBk + ".ephemeral-volumes.d", // 이미지 없는 백업
		orphanBk + ".ephemeral-volumes.tar.tmp", // 임시 파일: CleanupStaleBackups가 지울 것
		"checkpoint.local_other_1.ephemeral-volumes.tar", "notes.txt",
	}
	gotImg, gotBk := unreferenced(images, backups, ledger)
	if want := []string{orphan}; !reflect.DeepEqual(gotImg, want) {
		t.Errorf("images: got %v, want %v", gotImg, want)
	}
	// 고아 이미지의 백업은 이미지와 함께 지워지므로 목록에 없다.
	wantBk := []string{orphanBk + ".ephemeral-volumes.tar", orphanBk + ".ephemeral-volumes.d"}
	if !reflect.DeepEqual(gotBk, wantBk) {
		t.Errorf("backups: got %v, want %v", gotBk, wantBk)
	}

	gotImg, gotBk = unreferenced(images, backups, map[string]bool{})
	if len(gotImg) != 3 || len(gotBk) != 2 {
		t.Errorf("empty ledger: got %v / %v", gotImg, gotBk)
	}
}
