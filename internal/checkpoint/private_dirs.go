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
	"errors"
	"fmt"
	"os"
	"syscall"
)

// 테스트가 "이미 0700이면 chmod하지 않는다"를 확인할 수 있게 바꿔 끼우는 지점.
var fchmod = syscall.Fchmod

// PrivateDirs는 오퍼레이터가 체크포인트 데이터(볼륨 백업·스냅샷·pause 마커)를 두는 호스트 디렉터리다. 모두 hostPath 마운트의 루트다(config/manager/manager.yaml).
// 상위 /var/lib/checkpoint-operator는 넣지 않는다: 이 Pod 안에서는 읽기 전용 루트 파일시스템과 /host(읽기 전용)로만 보여 바꿀 수 없다.
func PrivateDirs() []string {
	return []string{ephemeralVolumeBackupDir, volumeSnapshotDir, pauseMarkerDir}
}

// EnsurePrivateDirs는 PrivateDirs를 소유자만 접근하도록(0700) 맞추고 모드를 바꾼 디렉터리를 돌려준다.
// kubelet이 hostPath(DirectoryOrCreate)를 0755로 만들고, MkdirAll은 이미 있는 디렉터리의 모드를 바꾸지 않아 코드의 0700이 적용되지 않기 때문이다.
func EnsurePrivateDirs() (changed []string, err error) {
	return ensurePrivateDirs(PrivateDirs())
}

func ensurePrivateDirs(dirs []string) (changed []string, err error) {
	var errs []error
	for _, d := range dirs {
		did, e := ensurePrivateDir(d)
		if e != nil {
			errs = append(errs, fmt.Errorf("%s: %w", d, e))
			continue
		}
		if did {
			changed = append(changed, d)
		}
	}
	return changed, errors.Join(errs...)
}

// dir을 없으면 0700으로 만들고, 있으면 모드를 stat으로 확인해 0700이 아닐 때만 chmod한다(멱등).
// 심볼릭 링크를 따라가지 않도록 O_NOFOLLOW로 연 디스크립터에 fchmod한다: 바꿔치기된 링크의 대상 디렉터리 모드를 바꾸지 않는다.
func ensurePrivateDir(dir string) (changed bool, err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return false, fmt.Errorf("opening directory without following symlinks: %w", err)
	}
	defer syscall.Close(fd)

	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return false, err
	}
	if st.Mode&07777 == 0o700 {
		return false, nil
	}
	if err := fchmod(fd, 0o700); err != nil {
		return false, err
	}
	return true, nil
}
