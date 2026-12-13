// 裸机运行时布局（契约 1.19.0 / 规格 §1、§4、§5）：
// 新单元的运行时目录是扁平布局 <install_root>/<unit>/<binary> 常规文件，
// 由服务启动引用；Cupbearer 自有状态（release 字节、指针、journal、快照、
// merge 账本、迁移记录）全部外置到 Cupbearer 存储目录（编排器 state 目录），
// 绝不落在单元运行时目录内。仍处 releases/current 布局的旧单元按
// legacy_releases_current 继续走旧路径（双布局支持），直到显式迁移。
package orchestrator

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"HA-Cupbearer/internal/manifest"
)

// RuntimeDirLayout 是单元的运行时目录布局（契约 RuntimeDirLayout 枚举）。
type RuntimeDirLayout string

const (
	LayoutLegacyReleasesCurrent RuntimeDirLayout = "legacy_releases_current"
	LayoutFlatRuntimeDir        RuntimeDirLayout = "flat_runtime_dir"
)

// detectLayout 判定单元目录当前布局：存在 releases/ 目录或 current 软链
// 即历史布局；目录不存在或没有这两个标记即扁平布局（新单元默认形态）。
func detectLayout(root string) RuntimeDirLayout {
	if st, err := os.Lstat(filepath.Join(root, "current")); err == nil && st.Mode()&os.ModeSymlink != 0 {
		return LayoutLegacyReleasesCurrent
	}
	if info, err := os.Stat(filepath.Join(root, "releases")); err == nil && info.IsDir() {
		return LayoutLegacyReleasesCurrent
	}
	return LayoutFlatRuntimeDir
}

// isLegacyLayout 报告单元目录是否仍为 releases/current 布局。
// 未显式判定布局的 effective（零值）按 legacy 处理——与 panelExePath 的
// 默认一致，保证旧调用面行为不变；真实流水线一律经 detectLayout 赋值。
func (e effective) isLegacyLayout() bool { return e.layout != LayoutFlatRuntimeDir }

// flatExePath 返回扁平布局在位可执行文件路径 <root>/<binary_name>。
func flatExePath(m *manifest.Manifest, eff effective) string {
	return filepath.Join(eff.root, filepath.Base(m.Baremetal.Install.BinaryName))
}

// exePath 按布局返回进程管理器实际启动的可执行文件路径。
func exePath(m *manifest.Manifest, eff effective) string {
	if eff.isLegacyLayout() {
		return panelExePath(m, eff)
	}
	return flatExePath(m, eff)
}

// --- Cupbearer 存储目录（自有状态的外置位置） ---

func (o *Orchestrator) bmDir(parts ...string) string {
	args := append([]string{o.store.Dir(), "baremetal"}, parts...)
	return filepath.Join(args...)
}

// storageReleaseDir 是 Cupbearer 保存某个版本交付字节的目录（不可变，
// 仅 Cupbearer 可写）：扁平布局下 release 字节与 hook 状态都住在这里，
// 单元运行时目录只留最终激活的可执行文件。
func (o *Orchestrator) storageReleaseDir(project, version string) string {
	return o.bmDir("releases", project, version)
}

// activePointer 是扁平单元的激活指针（Cupbearer 自有状态）。
type activePointer struct {
	Active     string    `json:"active"`
	Previous   string    `json:"previous,omitempty"`
	RunID      string    `json:"run_id,omitempty"`
	UpdatedAt  time.Time `json:"updated_at"`
	Executable string    `json:"executable,omitempty"`
}

func (o *Orchestrator) pointerPath(project string) string {
	return o.bmDir("releases", project, "active.json")
}

func (o *Orchestrator) loadPointer(project string) (activePointer, error) {
	var p activePointer
	data, err := os.ReadFile(o.pointerPath(project))
	if err != nil {
		if os.IsNotExist(err) {
			return p, nil
		}
		return p, err
	}
	err = json.Unmarshal(data, &p)
	return p, err
}

func (o *Orchestrator) savePointer(project string, p activePointer) error {
	if err := os.MkdirAll(filepath.Dir(o.pointerPath(project)), 0o755); err != nil {
		return err
	}
	p.UpdatedAt = time.Now()
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(o.pointerPath(project), data)
}

// flatActiveVersion 读取扁平单元的在位版本：优先激活指针；指针缺失时按
// 在位可执行文件的摘要与各 release 记录比对推导（崩溃恢复态）。
func (o *Orchestrator) flatActiveVersion(m *manifest.Manifest, eff effective) string {
	if p, err := o.loadPointer(m.Project); err == nil && p.Active != "" {
		if sha, err := hashFileOnDisk(flatExePath(m, eff)); err == nil {
			if rec, rerr := o.loadReleaseRecord(m.Project, p.Active); rerr == nil && rec.SHA256 == sha {
				return p.Active
			}
		}
	}
	// 指针与在位字节对不上：按摘要推导；推不出即为空（未部署态）。
	sha, err := hashFileOnDisk(flatExePath(m, eff))
	if err != nil {
		return ""
	}
	return o.versionForSHA(m.Project, sha)
}

// releaseRecord 描述 Cupbearer 存储中一个版本的交付字节。
type releaseRecord struct {
	Version  string    `json:"version"`
	SHA256   string    `json:"sha256"`
	Size     int64     `json:"size,omitempty"`
	Source   string    `json:"source,omitempty"`
	StoredAt time.Time `json:"stored_at"`
}

func (o *Orchestrator) releaseRecordPath(project, version string) string {
	return o.storageReleaseDir(project, version+".json")
}

func (o *Orchestrator) loadReleaseRecord(project, version string) (releaseRecord, error) {
	var rec releaseRecord
	data, err := os.ReadFile(o.releaseRecordPath(project, version))
	if err != nil {
		return rec, err
	}
	err = json.Unmarshal(data, &rec)
	return rec, err
}

func (o *Orchestrator) saveReleaseRecord(project string, rec releaseRecord) error {
	if err := os.MkdirAll(filepath.Dir(o.releaseRecordPath(project, rec.Version)), 0o755); err != nil {
		return err
	}
	if rec.StoredAt.IsZero() {
		rec.StoredAt = time.Now()
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(o.releaseRecordPath(project, rec.Version), data)
}

// versionForSHA 在保留的 release 记录里查找摘要对应的版本（最新者优先）。
func (o *Orchestrator) versionForSHA(project, sha string) string {
	dir := o.bmDir("releases", project)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	best, bestTime := "", time.Time{}
	for _, e := range entries {
		name, ok := storageReleaseRecordName(e)
		if !ok {
			continue
		}
		rec, err := o.loadReleaseRecord(project, name)
		if err != nil || rec.Version == "" || rec.SHA256 != sha {
			continue
		}
		if rec.StoredAt.After(bestTime) {
			best, bestTime = rec.Version, rec.StoredAt
		}
	}
	return best
}

// storageReleaseRecordName 判定目录项是否为版本记录文件。release 目录里
// 混有激活指针 active.json 与版本字节目录，必须按名字排除，不能当成版本。
func storageReleaseRecordName(e os.DirEntry) (string, bool) {
	if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
		return "", false
	}
	name := strings.TrimSuffix(e.Name(), ".json")
	if name == "" || name == "active" {
		return "", false
	}
	return name, true
}

// listStorageReleases 按记录时间倒序列出保留的版本名。
func (o *Orchestrator) listStorageReleases(project string) []string {
	dir := o.bmDir("releases", project)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	type item struct {
		name string
		at   time.Time
	}
	var items []item
	for _, e := range entries {
		name, ok := storageReleaseRecordName(e)
		if !ok {
			continue
		}
		rec, err := o.loadReleaseRecord(project, name)
		if err != nil || rec.Version == "" {
			continue
		}
		items = append(items, item{name: rec.Version, at: rec.StoredAt})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].at.After(items[j].at) })
	names := make([]string, 0, len(items))
	for _, it := range items {
		names = append(names, it.name)
	}
	return names
}

// pruneStorageReleases 维持「当前激活 + 一份回滚字节」的保留口径：只清
// 已验证结果之后的多余版本；未完成事务（journal 中未收口）引用的版本与
// 快照目录一律不动——快照字节活在 snapshots/ 下，与本清理物理隔离。
func (o *Orchestrator) pruneStorageReleases(project, active, previous string) error {
	keep := map[string]bool{active: true, previous: true}
	pending, err := o.journal().PendingVersions(project)
	if err != nil {
		return err
	}
	for v := range pending {
		keep[v] = true
	}
	var failures []error
	for _, name := range o.listStorageReleases(project) {
		if name == "" || keep[name] {
			continue
		}
		if err := os.RemoveAll(o.storageReleaseDir(project, name)); err != nil {
			failures = append(failures, fmt.Errorf("remove stored release %s: %w", name, err))
		}
		if err := os.Remove(o.releaseRecordPath(project, name)); err != nil && !os.IsNotExist(err) {
			failures = append(failures, fmt.Errorf("remove release record %s: %w", name, err))
		}
	}
	return joinErrors(failures)
}

// activeVersionOf / candidatesOf 是双布局统一读入口：legacy 单元读
// current 软链与 releases/；扁平单元读激活指针与存储版本记录。
func (o *Orchestrator) activeVersionOf(m *manifest.Manifest, eff effective) string {
	if eff.layout == LayoutFlatRuntimeDir {
		return o.flatActiveVersion(m, eff)
	}
	return readActiveVersion(eff.root)
}

func (o *Orchestrator) candidatesOf(m *manifest.Manifest, eff effective) ([]string, error) {
	if eff.layout == LayoutFlatRuntimeDir {
		return o.listStorageReleases(m.Project), nil
	}
	return listReleases(eff.root)
}

// recordStoragePrune 在已验证结果之后清理存储侧多余版本（保留 active+1，
// 未收口事务引用的除外）；失败以步骤呈现，不静默。
func (o *Orchestrator) recordStoragePrune(res *ProjectResult, m *manifest.Manifest, active, previous string) {
	if err := o.pruneStorageReleases(m.Project, active, previous); err != nil {
		res.Steps = append(res.Steps, StepRecord{Name: "prune-storage-releases", Detail: "prune deferred: " + err.Error()})
		return
	}
	keep := []string{active}
	if previous != "" {
		keep = append(keep, previous)
	}
	res.Steps = append(res.Steps, StepRecord{Name: "prune-storage-releases", OK: true,
		Detail: "cupbearer storage keeps " + strings.Join(keep, ", ")})
}

func joinErrors(errs []error) error {
	if len(errs) == 0 {
		return nil
	}
	out := errs[0].Error()
	for _, e := range errs[1:] {
		out += "; " + e.Error()
	}
	return fmt.Errorf("%s", out)
}

// --- 同卷原子激活 ---

// stagedTempName 是激活过程中的中间文件（带事务号，崩溃后可被清理）：
// 与目标同目录，保证 rename 的同卷原子性。
func stagedTempName(root, txID string) string {
	return filepath.Join(root, ".cupbearer-"+txID+".incoming")
}

// atomicInstallFile 把 src 字节经同目录临时文件原子替换到 dst：
// 复制 → fsync → rename → fsync 目录。失败时 current 语义保持（目标
// 仍是旧字节），临时文件即删即清；崩溃遗留由 journal 恢复扫描清除。
func atomicInstallFile(src, dst, txID string) error {
	dir := filepath.Dir(dst)
	tmp := stagedTempName(dir, txID)
	srcF, err := os.Open(src)
	if err != nil {
		return err
	}
	defer srcF.Close()
	dstF, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dstF, srcF); err != nil {
		dstF.Close()
		os.Remove(tmp)
		return err
	}
	if err := dstF.Sync(); err != nil {
		dstF.Close()
		os.Remove(tmp)
		return err
	}
	if err := dstF.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return syncDir(dir)
}

// syncDir 对目录本身 fsync，保证 rename 落盘。
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// sameVolume 报告两个路径是否位于同一文件系统（rename 原子性前提）。
func sameVolume(a, b string) (bool, error) {
	sa, err := statfsDev(a)
	if err != nil {
		return false, err
	}
	sb, err := statfsDev(b)
	if err != nil {
		return false, err
	}
	return sa == sb, nil
}

// statfsDev 返回路径所在文件系统的设备号：路径不存在时回溯最近存在的
// 父目录（与 rename 的 EXDEV 判定同一口径）。
func statfsDev(path string) (uint64, error) {
	for {
		info, err := os.Stat(path)
		if err == nil {
			st, ok := info.Sys().(*syscall.Stat_t)
			if !ok {
				return 0, fmt.Errorf("stat: unsupported platform stat type")
			}
			return st.Dev, nil
		}
		if !os.IsNotExist(err) {
			return 0, err
		}
		parent := filepath.Dir(path)
		if parent == path {
			return 0, err
		}
		path = parent
	}
}

// freeBytes 返回路径所在文件系统的可用字节。
func freeBytes(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

// copyTree 把 src 树复制到 dst（保留常规文件模式与软链/xattr 摘要信息），
// 供快照捕获与状态恢复使用。symlink 原样复制为 symlink，目录递归。
func copyTree(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		return os.Symlink(target, dst)
	case info.IsDir():
		if err := os.MkdirAll(dst, 0o755); err != nil {
			return err
		}
		entries, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := copyTree(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
				return err
			}
		}
		return nil
	default:
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		in, err := os.Open(src)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	}
}
