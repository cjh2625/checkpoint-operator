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
	"os"
	"path/filepath"
	"testing"
)

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

// 옛 상태(kubelet이 만든 0755)에서 0700으로 올라가고, 안의 내용은 건드리지 않는다.
func TestEnsurePrivateDirsTightensAnOld0755Directory(t *testing.T) {
	root := t.TempDir()
	d := filepath.Join(root, "volume-backups")
	if err := os.Mkdir(d, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(d, 0o755); err != nil { // umask와 무관하게 0755
		t.Fatal(err)
	}
	inner := filepath.Join(d, "x.tar")
	if err := os.WriteFile(inner, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}

	changed, err := ensurePrivateDirs([]string{d})
	if err != nil || len(changed) != 1 || changed[0] != d {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if got := mode(t, d); got != 0o700 {
		t.Fatalf("mode = %v, want 0700", got)
	}
	if got := mode(t, inner); got != 0o600 {
		t.Fatalf("file inside must be untouched, mode = %v", got)
	}
	if b, _ := os.ReadFile(inner); string(b) != "data" {
		t.Fatalf("file content changed: %q", b)
	}
}

// 이미 0700이면 chmod 자체를 부르지 않는다(멱등, 불필요한 변경 없음).
func TestEnsurePrivateDirsSkipsChmodWhenAlready0700(t *testing.T) {
	d := filepath.Join(t.TempDir(), "d")
	if err := os.Mkdir(d, 0o700); err != nil {
		t.Fatal(err)
	}
	calls := 0
	orig := fchmod
	fchmod = func(fd int, m uint32) error { calls++; return orig(fd, m) }
	t.Cleanup(func() { fchmod = orig })

	for i := 0; i < 3; i++ {
		changed, err := ensurePrivateDirs([]string{d})
		if err != nil || len(changed) != 0 {
			t.Fatalf("run %d: changed=%v err=%v", i, changed, err)
		}
	}
	if calls != 0 {
		t.Fatalf("fchmod called %d times on a directory that was already 0700", calls)
	}
}

// 없으면 만들고(상위 포함), 0700이다. 두 번째 호출은 아무것도 바꾸지 않는다.
func TestEnsurePrivateDirsCreatesMissingDirectories(t *testing.T) {
	d := filepath.Join(t.TempDir(), "a", "b", "pause-markers")
	if _, err := ensurePrivateDirs([]string{d}); err != nil {
		t.Fatal(err)
	}
	if got := mode(t, d); got != 0o700 {
		t.Fatalf("mode = %v, want 0700", got)
	}
	if changed, err := ensurePrivateDirs([]string{d}); err != nil || len(changed) != 0 {
		t.Fatalf("second run: changed=%v err=%v", changed, err)
	}
}

// 심볼릭 링크는 따라가지 않는다: 대상 디렉터리 모드를 바꾸지 않고 오류를 돌려준다. 다른 디렉터리는 계속 처리한다.
func TestEnsurePrivateDirsRefusesSymlinks(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "elsewhere")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	ok := filepath.Join(root, "ok")
	if err := os.Mkdir(ok, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ok, 0o755); err != nil {
		t.Fatal(err)
	}

	changed, err := ensurePrivateDirs([]string{link, ok})
	if err == nil {
		t.Fatal("a symlink must be refused with an error")
	}
	if got := mode(t, target); got != 0o755 {
		t.Fatalf("symlink target mode was changed to %v", got)
	}
	if len(changed) != 1 || changed[0] != ok || mode(t, ok) != 0o700 {
		t.Fatalf("the other directory must still be handled: changed=%v mode=%v", changed, mode(t, ok))
	}
}

// 상위 경로를 제외한 세 디렉터리만 대상이다.
func TestPrivateDirsAreTheThreeHostPathRoots(t *testing.T) {
	want := map[string]bool{
		"/var/lib/checkpoint-operator/volume-backups":   true,
		"/var/lib/checkpoint-operator/volume-snapshots": true,
		"/var/lib/checkpoint-operator/pause-markers":    true,
	}
	got := PrivateDirs()
	if len(got) != len(want) {
		t.Fatalf("PrivateDirs = %v", got)
	}
	for _, d := range got {
		if !want[d] {
			t.Fatalf("unexpected directory %s", d)
		}
	}
}
