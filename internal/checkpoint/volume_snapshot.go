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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// 체크포인트마다 Pod가 멈춘 동안 뜬 임시 볼륨 복사본을 두는 디렉터리. 느린 압축은 재개 뒤에 쓸 수 있다.
// reflink가 되려면 kubelet/containerd의 볼륨 디렉터리와 같은 파일시스템에 있어야 한다.
const volumeSnapshotDir = "/var/lib/checkpoint-operator/volume-snapshots"

// 스냅샷 디렉터리 안의 이 파일은 그 스냅샷이 속한 체크포인트 ref를 적어 둔다. 재시작한 오퍼레이터가 둘을 함께 정리하기 위해서다.
const refFileName = ".ref"

// 컨테이너별로 보고하는 스냅샷 방식.
const (
	SnapshotReflink     = "reflink"      // 모든 소스를 클론함(FICLONE)
	SnapshotCopy        = "copy"         // 모든 소스가 tmpfs라 복사함
	SnapshotMixed       = "reflink+copy" // 위 둘이 섞임
	SnapshotFallbackTar = "fallback-tar" // reflink 없음: 예전처럼 멈춘 동안 압축
)

// 볼륨 백업 방식(--volume-backup-mode).
const (
	BackupTar             = "tar"              // 멈춘 동안 압축
	BackupSnapshotArchive = "snapshot-archive" // 멈춘 동안 스냅샷, 재개 뒤 압축
	BackupSnapshotKeep    = "snapshot-keep"    // 멈춘 동안 스냅샷, 그 스냅샷이 곧 백업
)

// mode가 BackupMode* 값 중 하나인지 알려준다.
func ValidBackupMode(mode string) bool {
	return mode == BackupTar || mode == BackupSnapshotArchive || mode == BackupSnapshotKeep
}

var errReflinkUnsupported = errors.New("filesystem does not support reflink")

// 압축 항목 하나: 멈춘 시점의 메타데이터(헤더를 이것으로 만들어 살아 있는 볼륨에서 쓴 압축과 똑같게 한다)와,
// 일반 파일이면 내용 복사본이 있는 위치.
type snapEntry struct {
	name     string
	info     os.FileInfo
	link     string
	copyPath string
}

type snapshotItem struct {
	ref      string
	dir      string
	entries  []snapEntry
	bytesRaw int64
}

// Pod 체크포인트 중 Pod 재개 뒤에 할 일: 컨테이너별 볼륨 압축 파일을 스냅샷에서 쓰는 것.
type PendingBackup struct {
	items []snapshotItem
}

// 압축을 아직 기다리는 체크포인트 ref 목록.
func (p *PendingBackup) Refs() []string {
	refs := make([]string, len(p.items))
	for i, it := range p.items {
		refs[i] = it.ref
	}
	return refs
}

// 컨테이너 하나의 압축을 쓴 결과.
type BackupStats struct {
	Duration        time.Duration
	BytesRaw        int64
	BytesCompressed int64
}

func safeRefName(ref string) string {
	return strings.NewReplacer("/", "_", ":", "_").Replace(ref)
}

func isTmpfs(path string) (bool, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return false, err
	}
	return st.Type == unix.TMPFS_MAGIC, nil
}

func reflinkUnsupported(err error) bool {
	return errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EXDEV) ||
		errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOTTY)
}

// src의 내용으로 dst를 만든다: reflink 클론, copyData면(tmpfs 소스) 일반 복사.
func cloneOrCopy(src, dst string, copyData bool) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if copyData {
		_, err = io.Copy(out, in)
	} else if err = unix.IoctlFileClone(int(out.Fd()), int(in.Fd())); err != nil && reflinkUnsupported(err) {
		err = errReflinkUnsupported
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

// 컨테이너 하나의 모든 소스(destination -> host source)를 ref용 새 스냅샷 디렉터리로 복사한다. Pod가 멈춘 동안 실행해야 한다.
// tmpfs가 아닌 소스를 클론할 수 없으면 부분 스냅샷을 지우고 errReflinkUnsupported를 돌려준다.
func snapshotSources(root, ref string, sources map[string]string) (*snapshotItem, string, error) {
	return snapshotSourcesInto(filepath.Join(root, safeRefName(ref)), ref, sources)
}

// snapshotSources를 지정한 디렉터리에 만든다.
func snapshotSourcesInto(dir, ref string, sources map[string]string) (*snapshotItem, string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, "", err
	}
	item := &snapshotItem{ref: ref, dir: dir}
	fail := func(err error) (*snapshotItem, string, error) {
		os.RemoveAll(dir)
		return nil, "", err
	}
	if err := os.WriteFile(filepath.Join(dir, refFileName), []byte(ref), 0o600); err != nil {
		return fail(err)
	}

	dests := make([]string, 0, len(sources))
	for d := range sources {
		dests = append(dests, d)
	}
	sort.Strings(dests)
	var cloned, copied bool
	n := 0
	for _, dest := range dests {
		src := sources[dest]
		tmpfs, err := isTmpfs(src)
		if err != nil {
			return fail(err)
		}
		if tmpfs {
			copied = true
		} else {
			cloned = true
		}
		archiveRoot := strings.TrimPrefix(dest, "/")
		err = filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(src, p)
			if err != nil {
				return err
			}
			e := snapEntry{name: archiveRoot, info: info}
			if rel != "." {
				e.name = filepath.Join(archiveRoot, rel)
			}
			if info.Mode()&os.ModeSymlink != 0 {
				if e.link, err = os.Readlink(p); err != nil {
					return err
				}
			}
			if info.Mode().IsRegular() {
				e.copyPath = filepath.Join(dir, fmt.Sprintf("f%07d", n))
				n++
				if err := cloneOrCopy(p, e.copyPath, tmpfs); err != nil {
					return err
				}
				item.bytesRaw += info.Size()
			}
			item.entries = append(item.entries, e)
			return nil
		})
		if err != nil {
			return fail(err)
		}
	}
	mode := SnapshotReflink
	switch {
	case cloned && copied:
		mode = SnapshotMixed
	case copied:
		mode = SnapshotCopy
	}
	return item, mode, nil
}

// snapshot-keep 백업 디렉터리 안의 manifest.json(ephemeralVolumeBackupDirName). containerd 복원 패치의 restoreFromSnapshotDir와 같게 맞춰야 한다.
// 항목마다 압축 헤더(멈춘 볼륨의 tar.FileInfoHeader)와 같은 내용을 담아, 디렉터리도 압축 파일과 같은 규칙으로 복원된다.
type snapshotManifest struct {
	Version int             `json:"version"`
	Entries []manifestEntry `json:"entries"`
}

type manifestEntry struct {
	Name string `json:"name"` // 압축 내 이름(destination 기준, 끝 슬래시 없음)
	Type string `json:"type"` // "dir", "reg", "symlink" 중 하나
	Mode int64  `json:"mode"` // tar 헤더 mode
	UID  int    `json:"uid"`
	GID  int    `json:"gid"`
	Size int64  `json:"size"`
	Link string `json:"link,omitempty"`
	File string `json:"file,omitempty"` // 내용 복사본(디렉터리 기준 상대 경로)
}

const manifestFileName = "manifest.json"

func writeManifest(dir string, item *snapshotItem) error {
	m := snapshotManifest{Version: 1}
	for _, e := range item.entries {
		hdr, err := tar.FileInfoHeader(e.info, e.link)
		if err != nil {
			return err
		}
		me := manifestEntry{Name: e.name, Mode: hdr.Mode, UID: hdr.Uid, GID: hdr.Gid, Size: hdr.Size, Link: hdr.Linkname}
		switch hdr.Typeflag {
		case tar.TypeDir:
			me.Type = "dir"
		case tar.TypeSymlink:
			me.Type = "symlink"
		case tar.TypeReg:
			me.Type = "reg"
			me.File = filepath.Base(e.copyPath)
		default:
			continue // 압축 경로와 같다: 디렉터리·파일·심볼릭 링크만 복원한다
		}
		m.Entries = append(m.Entries, me)
	}
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, manifestFileName), data, 0o600)
}

// snapshot-keep 백업: 스냅샷과 manifest.json을 임시 이름으로 만들고 완성된 뒤에만 제자리로 rename해서, 복원이 반쯤 만든 것을 보지 못하게 한다.
func keepSnapshot(backupDir, ref string, sources map[string]string) (*snapshotItem, string, error) {
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return nil, "", err
	}
	final := filepath.Join(backupDir, ephemeralVolumeBackupDirName(ref))
	tmp := final + ".tmp"
	os.RemoveAll(tmp)
	item, mode, err := snapshotSourcesInto(tmp, ref, sources)
	if err != nil {
		return nil, "", err
	}
	if err := writeManifest(tmp, item); err != nil {
		os.RemoveAll(tmp)
		return nil, "", err
	}
	if err := os.Rename(tmp, final); err != nil {
		os.RemoveAll(tmp)
		return nil, "", err
	}
	item.dir = final
	return item, mode, nil
}

// ref의 볼륨 백업을 모든 형태(압축 파일, snapshot-keep 디렉터리, 그 임시 이름)로 지운다.
func deleteBackupFiles(backupDir, ref string) error {
	tarPath := filepath.Join(backupDir, ephemeralVolumeBackupFileName(ref))
	dirPath := filepath.Join(backupDir, ephemeralVolumeBackupDirName(ref))
	for _, p := range []string{tarPath, tarPath + ".tmp"} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("deleting ephemeral-volume backup %s: %w", p, err)
		}
	}
	for _, p := range []string{dirPath, dirPath + ".tmp"} {
		if err := os.RemoveAll(p); err != nil {
			return fmt.Errorf("deleting ephemeral-volume backup %s: %w", p, err)
		}
	}
	return nil
}

// ctx가 취소되면 복사를 바로 멈춘다. 큰 파일 하나가 끝나기를 기다리지 않고 압축을 취소할 수 있다.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// item의 압축 파일을 평소 경로·이름으로 쓴다(복원 쪽은 그대로). 임시 이름으로 쓴 뒤 완성되면 rename한다. ctx가 취소되면 일찍 멈춘다.
func writeSnapshotArchive(ctx context.Context, backupDir string, item snapshotItem) (BackupStats, error) {
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return BackupStats{}, err
	}
	finalPath := filepath.Join(backupDir, ephemeralVolumeBackupFileName(item.ref))
	tmpPath := finalPath + ".tmp"
	start := time.Now()
	err := func() error {
		f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		gw := gzip.NewWriter(f)
		tw := tar.NewWriter(gw)
		for _, e := range item.entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			hdr, err := tar.FileInfoHeader(e.info, e.link)
			if err != nil {
				return err
			}
			hdr.Name = e.name
			if e.info.IsDir() {
				hdr.Name += "/"
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			if e.copyPath != "" {
				in, err := os.Open(e.copyPath)
				if err != nil {
					return err
				}
				_, err = io.Copy(tw, ctxReader{ctx, in})
				in.Close()
				if err != nil {
					return fmt.Errorf("archiving %s: %w", e.name, err)
				}
			}
		}
		if err := tw.Close(); err != nil {
			return err
		}
		return gw.Close()
	}()
	if err == nil {
		err = os.Rename(tmpPath, finalPath)
	}
	if err != nil {
		os.Remove(tmpPath)
		return BackupStats{}, err
	}
	stats := BackupStats{Duration: time.Since(start), BytesRaw: item.bytesRaw}
	if fi, err := os.Stat(finalPath); err == nil {
		stats.BytesCompressed = fi.Size()
	}
	return stats, nil
}

// 대기 중인 압축을 스냅샷에서 모두 쓰고 스냅샷을 지운다. ref별 통계를 돌려준다. 에러·취소 시 임시 압축과 스냅샷은 지우고,
// 이미 완성된 압축은 호출한 쪽이 같은 ref로 DeleteCheckpoint할 때까지 남는다.
func (c *ContainerdCheckpointer) CommitBackup(ctx context.Context, p *PendingBackup) (map[string]BackupStats, error) {
	return commitBackup(ctx, ephemeralVolumeBackupDir, p)
}

func commitBackup(ctx context.Context, backupDir string, p *PendingBackup) (map[string]BackupStats, error) {
	defer discardBackup(backupDir, p)
	stats := make(map[string]BackupStats, len(p.items))
	for _, it := range p.items {
		s, err := writeSnapshotArchive(ctx, backupDir, it)
		if err != nil {
			return nil, fmt.Errorf("writing ephemeral volume archive for %s: %w", it.ref, err)
		}
		stats[it.ref] = s
	}
	return stats, nil
}

// p의 스냅샷과 임시 압축 파일을 지운다.
func (c *ContainerdCheckpointer) DiscardBackup(p *PendingBackup) {
	discardBackup(ephemeralVolumeBackupDir, p)
}

func discardBackup(backupDir string, p *PendingBackup) {
	if p == nil {
		return
	}
	for _, it := range p.items {
		os.Remove(filepath.Join(backupDir, ephemeralVolumeBackupFileName(it.ref)) + ".tmp")
		os.RemoveAll(it.dir)
	}
}

// 중간에 멈춘 오퍼레이터가 남긴 것을 지운다: 스냅샷 디렉터리(와 확정되지 못한 체크포인트), 임시 압축 파일. 조정이 시작되기 전에 한 번 실행한다.
func (c *ContainerdCheckpointer) CleanupStaleBackups(ctx context.Context) (int, error) {
	return cleanupStaleBackups(volumeSnapshotDir, ephemeralVolumeBackupDir, func(ref string) error {
		return c.DeleteCheckpoint(ctx, ref)
	})
}

func cleanupStaleBackups(snapDir, backupDir string, deleteRef func(string) error) (int, error) {
	n := 0
	entries, err := os.ReadDir(snapDir)
	if err != nil && !os.IsNotExist(err) {
		return 0, err
	}
	for _, e := range entries {
		d := filepath.Join(snapDir, e.Name())
		if ref, err := os.ReadFile(filepath.Join(d, refFileName)); err == nil {
			if err := deleteRef(string(ref)); err != nil {
				return n, fmt.Errorf("deleting uncommitted checkpoint %s: %w", ref, err)
			}
		}
		if err := os.RemoveAll(d); err != nil {
			return n, err
		}
		n++
	}
	tmps, _ := filepath.Glob(filepath.Join(backupDir, "*.tmp"))
	for _, t := range tmps {
		if os.RemoveAll(t) == nil { // 압축 파일 또는 snapshot-keep 디렉터리
			n++
		}
	}
	return n, nil
}
