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
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// archiveSummary는 압축 파일을 이름 -> "type mode uid gid size link sha"로 풀어 요약한다.
func archiveSummary(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gr)
	out := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.New()
		if _, err := io.Copy(sum, tr); err != nil {
			t.Fatal(err)
		}
		out[h.Name] = fmt.Sprintf("%c %o %d %d %d %s %x", h.Typeflag, h.Mode, h.Uid, h.Gid, h.Size, h.Linkname, sum.Sum(nil))
	}
}

func makeVolume(t *testing.T, dir string) {
	t.Helper()
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(dir, "sub"), 0o750))
	must(os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha"), 0o640))
	must(os.WriteFile(filepath.Join(dir, "sub", "b.bin"), make([]byte, 70000), 0o600))
	must(os.Symlink("a.txt", filepath.Join(dir, "link")))
}

// tmpfsDir은 tmpfs 위의 새 디렉터리(복사 모드)를 돌려주며, 없으면 테스트를 건너뛴다.
func tmpfsDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/dev/shm", "t30a-")
	if err != nil {
		t.Skip("no /dev/shm:", err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	if ok, _ := isTmpfs(d); !ok {
		t.Skip("/dev/shm is not tmpfs here")
	}
	return d
}

func TestSnapshotArchiveEqualsLiveArchiveAndIgnoresLaterWrites(t *testing.T) {
	src := tmpfsDir(t)
	makeVolume(t, src)
	work := t.TempDir()
	sources := map[string]string{"/data": src}

	livePath := filepath.Join(work, "live.tar")
	if _, err := writeTarGz(livePath, sources); err != nil {
		t.Fatal(err)
	}
	item, mode, err := snapshotSources(filepath.Join(work, "snap"), "repo/x:1", sources)
	if err != nil {
		t.Fatal(err)
	}
	if mode != SnapshotCopy {
		t.Errorf("mode = %q, want %q", mode, SnapshotCopy)
	}
	// 재개 뒤에도 워크로드는 계속 돈다: 압축에 이 변경이 보이면 안 된다.
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("changed after resume"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "new.txt"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}

	backup := filepath.Join(work, "backups")
	stats, err := commitBackup(context.Background(), backup, &PendingBackup{items: []snapshotItem{*item}})
	if err != nil {
		t.Fatal(err)
	}
	got := archiveSummary(t, filepath.Join(backup, ephemeralVolumeBackupFileName("repo/x:1")))
	if want := archiveSummary(t, livePath); !reflect.DeepEqual(got, want) {
		t.Errorf("snapshot archive differs from the archive of the live volume at pause time:\n got %v\nwant %v", got, want)
	}
	if s := stats["repo/x:1"]; s.BytesRaw != 5+70000 || s.BytesCompressed == 0 {
		t.Errorf("stats = %+v", s)
	}
	if _, err := os.Stat(item.dir); !os.IsNotExist(err) {
		t.Errorf("snapshot dir not removed after commit: %v", err)
	}
	if tmps, _ := filepath.Glob(filepath.Join(backup, "*.tmp")); len(tmps) != 0 {
		t.Errorf("temporary archives left: %v", tmps)
	}
}

func TestSnapshotFallsBackWhereReflinkUnsupported(t *testing.T) {
	src := t.TempDir()
	if ok, _ := isTmpfs(src); ok {
		t.Skip("temp dir is tmpfs (copy mode), cannot test the non-reflink path")
	}
	makeVolume(t, src)
	snapRoot := filepath.Join(t.TempDir(), "snap")
	_, _, err := snapshotSources(snapRoot, "repo/x:2", map[string]string{"/data": src})
	if err == nil {
		t.Skip("this filesystem supports reflink; covered by TestSnapshotReflink")
	}
	if !errors.Is(err, errReflinkUnsupported) {
		t.Fatalf("err = %v, want errReflinkUnsupported", err)
	}
	if _, err := os.Stat(filepath.Join(snapRoot, safeRefName("repo/x:2"))); !os.IsNotExist(err) {
		t.Errorf("partial snapshot not removed: %v", err)
	}
}

// T30A_REFLINK_DIR: reflink가 되는 파일시스템(XFS)의 쓰기 가능한 디렉터리.
func TestSnapshotReflink(t *testing.T) {
	base := os.Getenv("T30A_REFLINK_DIR")
	if base == "" {
		t.Skip("T30A_REFLINK_DIR not set")
	}
	d, err := os.MkdirTemp(base, "t30a-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(d)
	src := filepath.Join(d, "src")
	makeVolume(t, src)
	item, mode, err := snapshotSources(filepath.Join(d, "snap"), "repo/x:3", map[string]string{"/data": src})
	if err != nil {
		t.Fatal(err)
	}
	if mode != SnapshotReflink {
		t.Errorf("mode = %q, want %q", mode, SnapshotReflink)
	}
	if _, err := commitBackup(context.Background(), filepath.Join(d, "backups"), &PendingBackup{items: []snapshotItem{*item}}); err != nil {
		t.Fatal(err)
	}
}

func TestCommitCancelledLeavesNothing(t *testing.T) {
	src := tmpfsDir(t)
	makeVolume(t, src)
	work := t.TempDir()
	item, _, err := snapshotSources(filepath.Join(work, "snap"), "repo/x:4", map[string]string{"/data": src})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	backup := filepath.Join(work, "backups")
	if _, err := commitBackup(ctx, backup, &PendingBackup{items: []snapshotItem{*item}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	left, _ := filepath.Glob(filepath.Join(backup, "*"))
	if len(left) != 0 {
		t.Errorf("archives left after cancel: %v", left)
	}
	if _, err := os.Stat(item.dir); !os.IsNotExist(err) {
		t.Errorf("snapshot dir left after cancel: %v", err)
	}
}

// 취소는 큰 파일 압축이 끝나기를 기다리면 안 된다.
func TestCommitCancelledMidFileStopsPromptly(t *testing.T) {
	src := tmpfsDir(t)
	big := make([]byte, 1<<20)
	f, err := os.Create(filepath.Join(src, "big"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 256; i++ { // 256 MiB
		if _, err := f.Write(big); err != nil {
			t.Skip("not enough tmpfs space:", err)
		}
	}
	f.Close()
	work := t.TempDir()
	item, _, err := snapshotSources(filepath.Join(work, "snap"), "repo/x:6", map[string]string{"/data": src})
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(src, "big")) // 스냅샷 복사본이 데이터를 유지한다
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	backup := filepath.Join(work, "backups")
	go func() {
		_, err := commitBackup(ctx, backup, &PendingBackup{items: []snapshotItem{*item}})
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("cancel took %v", d)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("commit did not stop after cancel")
	}
	if left, _ := filepath.Glob(filepath.Join(backup, "*")); len(left) != 0 {
		t.Errorf("archives left: %v", left)
	}
}

func TestBackupModes(t *testing.T) {
	src := tmpfsDir(t)
	makeVolume(t, src)
	sources := map[string]string{"/data": src}
	for _, mode := range []string{BackupTar, BackupSnapshotArchive, BackupSnapshotKeep} {
		t.Run(mode, func(t *testing.T) {
			work := t.TempDir()
			snap, backup, ref := filepath.Join(work, "snap"), filepath.Join(work, "backups"), "repo/m:1"
			tarPath := filepath.Join(backup, ephemeralVolumeBackupFileName(ref))
			dirPath := filepath.Join(backup, ephemeralVolumeBackupDirName(ref))
			var cref ContainerRef
			item, err := backupSources(mode, snap, backup, ref, sources, &cref)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case BackupTar:
				if item != nil || !exists(tarPath) || exists(dirPath) || cref.SnapshotMode != "" || cref.VolumeBytesCompressed == 0 {
					t.Errorf("tar: item=%v tar=%v dir=%v cref=%+v", item, exists(tarPath), exists(dirPath), cref)
				}
			case BackupSnapshotArchive:
				if item == nil || exists(tarPath) || exists(dirPath) || cref.SnapshotMode != SnapshotCopy {
					t.Errorf("archive: item=%v tar=%v dir=%v cref=%+v", item, exists(tarPath), exists(dirPath), cref)
				}
			case BackupSnapshotKeep:
				if item != nil || exists(tarPath) || !exists(filepath.Join(dirPath, manifestFileName)) || exists(dirPath+".tmp") ||
					cref.SnapshotMode != SnapshotCopy || cref.VolumeBytesRaw != 5+70000 {
					t.Errorf("keep: item=%v tar=%v dir=%v tmp=%v cref=%+v", item, exists(tarPath), exists(dirPath), exists(dirPath+".tmp"), cref)
				}
			}
		})
	}
}

func TestSnapshotKeepFallsBackToArchiveWithoutReflink(t *testing.T) {
	src := t.TempDir()
	if ok, _ := isTmpfs(src); ok {
		t.Skip("temp dir is tmpfs")
	}
	makeVolume(t, src)
	work := t.TempDir()
	backup, ref := filepath.Join(work, "backups"), "repo/m:2"
	var cref ContainerRef
	if _, err := backupSources(BackupSnapshotKeep, filepath.Join(work, "snap"), backup, ref, map[string]string{"/data": src}, &cref); err != nil {
		t.Fatal(err)
	}
	if cref.SnapshotMode == SnapshotReflink {
		t.Skip("this filesystem supports reflink")
	}
	dirPath := filepath.Join(backup, ephemeralVolumeBackupDirName(ref))
	if cref.SnapshotMode != SnapshotFallbackTar || !exists(filepath.Join(backup, ephemeralVolumeBackupFileName(ref))) || exists(dirPath) || exists(dirPath+".tmp") {
		t.Errorf("cref=%+v dir=%v tmp=%v", cref, exists(dirPath), exists(dirPath+".tmp"))
	}
}

// manifest에는 멈춘 볼륨의 압축이 담았을 내용이 그대로 있어야 한다.
func TestKeepManifestMatchesArchive(t *testing.T) {
	src := tmpfsDir(t)
	makeVolume(t, src)
	work := t.TempDir()
	sources := map[string]string{"/data": src}
	live := filepath.Join(work, "live.tar")
	if _, err := writeTarGz(live, sources); err != nil {
		t.Fatal(err)
	}
	backup, ref := filepath.Join(work, "backups"), "repo/m:3"
	if _, _, err := keepSnapshot(backup, ref, sources); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(backup, ephemeralVolumeBackupDirName(ref))
	var m snapshotManifest
	data, err := os.ReadFile(filepath.Join(dir, manifestFileName))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range m.Entries {
		sum := sha256.New()
		if e.Type == "reg" {
			b, err := os.ReadFile(filepath.Join(dir, e.File))
			if err != nil {
				t.Fatal(err)
			}
			sum.Write(b)
		}
		typ := map[string]byte{"dir": tar.TypeDir, "reg": tar.TypeReg, "symlink": tar.TypeSymlink}[e.Type]
		name := e.Name
		if e.Type == "dir" {
			name += "/"
		}
		got[name] = fmt.Sprintf("%c %o %d %d %d %s %x", typ, e.Mode, e.UID, e.GID, e.Size, e.Link, sum.Sum(nil))
	}
	if want := archiveSummary(t, live); !reflect.DeepEqual(got, want) {
		t.Errorf("manifest differs from the archive:\n got %v\nwant %v", got, want)
	}
}

func TestDeleteBackupFilesRemovesEveryForm(t *testing.T) {
	backup, ref := t.TempDir(), "repo/m:4"
	tarPath := filepath.Join(backup, ephemeralVolumeBackupFileName(ref))
	dirPath := filepath.Join(backup, ephemeralVolumeBackupDirName(ref))
	for _, d := range []string{dirPath, dirPath + ".tmp"} {
		if err := os.MkdirAll(filepath.Join(d, "x"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{tarPath, tarPath + ".tmp"} {
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := deleteBackupFiles(backup, ref); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{tarPath, tarPath + ".tmp", dirPath, dirPath + ".tmp"} {
		if exists(p) {
			t.Errorf("%s left", p)
		}
	}
}

func TestCleanupStaleBackups(t *testing.T) {
	work := t.TempDir()
	snap, backup := filepath.Join(work, "snap"), filepath.Join(work, "backups")
	for _, d := range []string{filepath.Join(snap, "a"), backup} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(snap, "a", refFileName), []byte("repo/x:5"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backup, "y.tar.tmp"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backup, "z.ephemeral-volumes.tar"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(backup, "w.ephemeral-volumes.d.tmp", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	var deleted []string
	n, err := cleanupStaleBackups(snap, backup, func(ref string) error { deleted = append(deleted, ref); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 || exists(filepath.Join(backup, "w.ephemeral-volumes.d.tmp")) || !reflect.DeepEqual(deleted, []string{"repo/x:5"}) {
		t.Errorf("n=%d deleted=%v", n, deleted)
	}
	if _, err := os.Stat(filepath.Join(snap, "a")); !os.IsNotExist(err) {
		t.Error("stale snapshot dir not removed")
	}
	if _, err := os.Stat(filepath.Join(backup, "z.ephemeral-volumes.tar")); err != nil {
		t.Error("a committed archive was removed")
	}
}

func TestBackupModeResolution(t *testing.T) {
	for _, tc := range []struct{ def, mode, want string }{
		{"", "", BackupSnapshotKeep},
		{BackupTar, "", BackupTar},
		{BackupTar, BackupSnapshotArchive, BackupSnapshotArchive},
		{"", BackupTar, BackupTar},
	} {
		c := &ContainerdCheckpointer{BackupMode: tc.def}
		if got := c.backupMode(tc.mode); got != tc.want {
			t.Errorf("default %q, mode %q: got %q, want %q", tc.def, tc.mode, got, tc.want)
		}
	}
}

func TestEffectiveBackupMode(t *testing.T) {
	for _, tc := range []struct {
		snapModes []string
		want      string
	}{
		{nil, BackupSnapshotKeep},
		{[]string{SnapshotReflink, ""}, BackupSnapshotKeep},
		{[]string{SnapshotReflink, SnapshotFallbackTar}, SnapshotFallbackTar},
	} {
		r := Result{BackupMode: BackupSnapshotKeep}
		for _, m := range tc.snapModes {
			r.Containers = append(r.Containers, ContainerRef{SnapshotMode: m})
		}
		if got := r.EffectiveBackupMode(); got != tc.want {
			t.Errorf("%v: got %q, want %q", tc.snapModes, got, tc.want)
		}
	}
}
