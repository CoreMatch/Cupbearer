// 存储后端能力探测（契约 1.19.0 StorageBackendCapabilities / DeployOrchestrationLimits；
// 规格 §11「存储后端能力」）。
//
// 后端结论只用真实路径、真实挂载与真实执行上下文的探测得到：选中的后端必须在
// 改动任何交付状态之前被验证，不能拿假设值代替。本期只实装普通目录
// （ordinary_dir）这一可移植基线；本机确实支持的挂载/克隆后端如实探测出结果，
// 但按「未实装」阻断并给出受限拷贝兜底候选——绝不静默降级成普通拷贝。
//
// 探测只读：不建目录、不挂载、不在单元运行时目录里写字节（状态视图每次 GET
// 都会跑这里），因此写入能力按属主/权限位判定，文件系统类型按挂载表判定。
package orchestrator

import (
	"bufio"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"

	"HA-Cupbearer/internal/manifest"
)

// mount_probe.result 词表（契约 StorageBackendCapabilities.mount_probe.result）。
const (
	MountProbeNotApplicable = "not_applicable"
	MountProbeOK            = "ok"
	MountProbeDenied        = "denied"
	MountProbeUnsupported   = "unsupported"
	MountProbeError         = "error"
)

// 一致性要求词表（契约 consistency_requirement 示例口径）。
const (
	ConsistencyWritersGated = "writers_gated"
	ConsistencyQuiesce      = "quiesce_required"
	ConsistencyNone         = "none"
)

// probeCopyBytesPerSecond 是拷贝预算的保守吞吐假设，只用于
// expected_duration_seconds 这一预算字段，从不作为门限判定。
const probeCopyBytesPerSecond = int64(64 << 20)

// BackendMountProbe 是挂载/能力探测摘要（契约 mount_probe）。
type BackendMountProbe struct {
	Result       string         `json:"result"`
	Detail       string         `json:"detail,omitempty"`
	DetailCode   string         `json:"detail_code,omitempty"`
	DetailParams map[string]any `json:"detail_params,omitempty"`
}

// BackendBlocker 是 supported=false 时的具体阻断原因（契约 blocker）。
type BackendBlocker struct {
	Reason            string         `json:"reason,omitempty"`
	ReasonCode        string         `json:"reason_code,omitempty"`
	ReasonParams      map[string]any `json:"reason_params,omitempty"`
	FallbackAvailable bool           `json:"fallback_available,omitempty"`
}

// StorageBackendCapabilities 是每部署目标的后端探测结论（契约字段序）。
type StorageBackendCapabilities struct {
	Target                  string             `json:"target"`
	Project                 string             `json:"project,omitempty"`
	Backend                 string             `json:"backend"`
	Supported               bool               `json:"supported"`
	Selected                bool               `json:"selected"`
	SameVolume              bool               `json:"same_volume,omitempty"`
	MountProbe              *BackendMountProbe `json:"mount_probe,omitempty"`
	BackingFilesystem       string             `json:"backing_filesystem,omitempty"`
	AtomicRename            bool               `json:"atomic_rename,omitempty"`
	ExpectedStorageBytes    int64              `json:"expected_storage_bytes,omitempty"`
	ExpectedCopyBytes       int64              `json:"expected_copy_bytes,omitempty"`
	ExpectedDurationSeconds int                `json:"expected_duration_seconds,omitempty"`
	ConsistencyRequirement  string             `json:"consistency_requirement,omitempty"`
	SupportedMetadata       []string           `json:"supported_metadata,omitempty"`
	Blocker                 *BackendBlocker    `json:"blocker,omitempty"`
}

// DeployOrchestrationLimits 是服务端实际执行的部署上限（契约字段序）。
type DeployOrchestrationLimits struct {
	MaxBatch int    `json:"max_batch"`
	Source   string `json:"source,omitempty"`
}

// DefaultMaxBatch 是内置缺省的单次运行目标上限（契约 default 500）。
const DefaultMaxBatch = 500

// OrchestrationLimits 上报实际生效的批量上限与其来源层。
func (o *Orchestrator) OrchestrationLimits() DeployOrchestrationLimits {
	if o.cfg != nil {
		if n := o.cfg.Orchestration.Limits.MaxBatch; n > 0 {
			return DeployOrchestrationLimits{MaxBatch: n, Source: "config"}
		}
	}
	return DeployOrchestrationLimits{MaxBatch: DefaultMaxBatch, Source: "default"}
}

// ErrBatchTooLarge 是范围超过批量上限的运行拒绝（400 run_batch_too_large，
// 发生在生成运行 ID、写日志或改状态之前）。
type ErrBatchTooLarge struct {
	Projects int
	MaxBatch int
}

func (e *ErrBatchTooLarge) Error() string {
	return fmt.Sprintf("deployment scope of %d projects exceeds orchestration.limits.max_batch %d",
		e.Projects, e.MaxBatch)
}

// Code 是稳定码（run_batch_too_large）。
func (e *ErrBatchTooLarge) Code() string { return "run_batch_too_large" }

// RefusalParams 是稳定码参数（projects / max_batch）。
func (e *ErrBatchTooLarge) RefusalParams() map[string]any {
	return map[string]any{"projects": e.Projects, "max_batch": e.MaxBatch}
}

// BatchGuard 在运行副作用之前核对范围大小（运行与回滚入口共用）。
func (o *Orchestrator) BatchGuard(order []string) error {
	limits := o.OrchestrationLimits()
	if len(order) > limits.MaxBatch {
		return &ErrBatchTooLarge{Projects: len(order), MaxBatch: limits.MaxBatch}
	}
	return nil
}

// ------------------------------------------------------------------ 探测入口

// BackendCapabilities 探测范围内裸机单元的存储后端（契约 preflight/status.backends）。
// 容器/插件/external/未声明安装根的单元没有裸机后端可言，不出现在结果里。
func (o *Orchestrator) BackendCapabilities(ms []*manifest.Manifest) []StorageBackendCapabilities {
	out := make([]StorageBackendCapabilities, 0, len(ms))
	for _, m := range ms {
		if m.IsExternal() || m.IsPlugin() || m.IsStaticSite() {
			continue
		}
		eff := o.effective(m)
		if eff.root == "" || eff.runtime == "container" {
			continue
		}
		out = append(out, o.probeBackend(m, eff)...)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Project != out[j].Project {
			return out[i].Project < out[j].Project
		}
		if out[i].Selected != out[j].Selected {
			return out[i].Selected
		}
		return out[i].Backend < out[j].Backend
	})
	return out
}

// probeBackend 给出该单元的后端结论：选中项在前；选中项被阻断时附一条
// ordinary_dir 兜底候选，兜底是否可用由它自己的探测决定（不写乐观值）。
func (o *Orchestrator) probeBackend(m *manifest.Manifest, eff effective) []StorageBackendCapabilities {
	chosen := BackendName(o.backendFor(m, eff))
	primary := o.probeOneBackend(m, eff, chosen)
	primary.Selected = true
	out := []StorageBackendCapabilities{primary}
	if primary.Supported || chosen == BackendOrdinaryDir {
		return out
	}
	fallback := o.probeOneBackend(m, eff, BackendOrdinaryDir)
	out = append(out, fallback)
	if primary.Blocker != nil {
		primary.Blocker.FallbackAvailable = fallback.Supported
	}
	return out
}

// probeOneBackend 在真实路径上探测某个后端能否承载该单元的声明范围。
func (o *Orchestrator) probeOneBackend(m *manifest.Manifest, eff effective, backend BackendName) StorageBackendCapabilities {
	cap := StorageBackendCapabilities{
		Target:                 deploymentTarget(),
		Project:                m.Project,
		Backend:                string(backend),
		ConsistencyRequirement: ConsistencyWritersGated,
	}
	// 声明面读不出来 = 探测本身失败，不猜能力。
	paths, _, perr := o.protectedDeclaration(m, eff)
	if perr != nil {
		cap.Blocker = &BackendBlocker{Reason: "declared state scope is not usable: " + perr.Error(),
			ReasonCode:   BackendProbeFailed,
			ReasonParams: map[string]any{"project": m.Project}}
		return cap
	}

	cap.BackingFilesystem = backingFilesystem(eff.root)
	same, verr := sameVolume(eff.root, o.store.Dir())
	if verr != nil {
		cap.MountProbe = &BackendMountProbe{Result: MountProbeError, Detail: verr.Error(),
			DetailCode: BackendProbeFailed, DetailParams: map[string]any{"project": m.Project}}
		cap.Blocker = &BackendBlocker{Reason: "filesystem probe failed: " + verr.Error(),
			ReasonCode:   BackendProbeFailed,
			ReasonParams: map[string]any{"project": m.Project}}
		return cap
	}
	cap.SameVolume = same
	cap.AtomicRename = same
	free, ferr := freeBytes(nearestExistingDir(eff.root))

	// 预算：基线 + 延迟期间的可写状态，按声明范围的在位字节估算。
	cap.ExpectedCopyBytes = o.protectedBytes(eff.root, paths)
	cap.ExpectedStorageBytes = cap.ExpectedCopyBytes * 2
	cap.ExpectedDurationSeconds = copySeconds(cap.ExpectedCopyBytes)
	cap.SupportedMetadata = supportedMetadata(cap.BackingFilesystem)

	// 后端专属的挂载/克隆探测（只读，不真的挂载）。
	sourceFS := mountFSType(o.store.Dir())
	switch backend {
	case BackendOrdinaryDir:
		cap.MountProbe = &BackendMountProbe{Result: MountProbeNotApplicable,
			Detail: "ordinary-directory deployment needs no mount"}
	case BackendReflink, BackendRefsBlockClone:
		cap.MountProbe = probeCloner(cap.BackingFilesystem, sourceFS)
	case BackendOverlayfs:
		cap.MountProbe = probeKernelFS("overlay")
	case BackendBtrfsSubvolume:
		cap.MountProbe = probeToolFS("btrfs subvolume", cap.BackingFilesystem == string(BackendBtrfsSubvolume), "btrfs")
	case BackendZfsClone:
		cap.MountProbe = probeToolFS("zfs clone", cap.BackingFilesystem == "zfs" || sourceFS == "zfs", "zfs")
	case BackendVSSConsistentSource:
		cap.MountProbe = probePlatform("volume shadow copy", "windows")
	}
	if backend != BackendOrdinaryDir && cap.Blocker == nil {
		cap.Blocker = blockerFromProbe(backend, cap.MountProbe)
	}
	if backend == BackendOrdinaryDir {
		o.gateOrdinaryDir(&cap, m, eff, free, ferr)
	}
	cap.Supported = cap.Blocker == nil
	return cap
}

// blockerFromProbe 把非 ordinary_dir 后端的探测结论转成阻断原因：特权不足报
// mount_denied，其余按「本期该后端不可用」处理；受限拷贝兜底是否可用留给调用方。
func blockerFromProbe(backend BackendName, probe *BackendMountProbe) *BackendBlocker {
	code, reason := BackendCapabilityUnsupported,
		fmt.Sprintf("backend %s is not implemented in this release; a bounded copy must meet the same requirements", backend)
	if probe != nil {
		reason = fmt.Sprintf("backend %s: %s", backend, probe.Detail)
		switch probe.Result {
		case MountProbeDenied:
			code = BackendMountDenied
		case MountProbeError:
			code = BackendProbeFailed
		}
	}
	return &BackendBlocker{Reason: reason,
		ReasonCode:   code,
		ReasonParams: map[string]any{"backend": string(backend)}}
}

// gateOrdinaryDir 套用普通目录基线门限：跨卷时暂存必须落在目标卷内、符号链接
// 语义必须可用、目标卷必须装得下预算字节。
func (o *Orchestrator) gateOrdinaryDir(cap *StorageBackendCapabilities, m *manifest.Manifest,
	eff effective, free int64, ferr error) {
	params := func(extra map[string]any) map[string]any {
		out := map[string]any{"project": m.Project, "path": eff.root}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	if !cap.SameVolume && !dirWritable(eff.root) {
		cap.Blocker = &BackendBlocker{
			Reason: "staging and destination are on different filesystems and the destination " +
				"cannot hold a Cupbearer-owned in-place staging copy",
			ReasonCode:   BackendSameVolumeRequired,
			ReasonParams: params(nil)}
		return
	}
	if !containsStr(cap.SupportedMetadata, "symlinks") {
		cap.Blocker = &BackendBlocker{
			Reason: "the declared scope stores symbolic links, which the backing filesystem " +
				"cannot preserve",
			ReasonCode:   BackendMetadataUnsupported,
			ReasonParams: params(map[string]any{"filesystem": cap.BackingFilesystem})}
		return
	}
	if ferr != nil {
		cap.Blocker = &BackendBlocker{Reason: "capacity probe failed: " + ferr.Error(),
			ReasonCode: BackendProbeFailed, ReasonParams: params(nil)}
		return
	}
	if free < cap.ExpectedStorageBytes {
		cap.Blocker = &BackendBlocker{
			Reason: fmt.Sprintf("destination filesystem holds %d free bytes but the plan expects %d",
				free, cap.ExpectedStorageBytes),
			ReasonCode: BackendStorageExhausted,
			ReasonParams: params(map[string]any{"free_bytes": free,
				"expected_storage_bytes": cap.ExpectedStorageBytes})}
	}
}

// protectedBytes 汇总声明范围的在位字节（预算口径，不是钉住字节猜测）。
func (o *Orchestrator) protectedBytes(root string, paths []string) int64 {
	var total int64
	for _, rel := range paths {
		full := filepath.Join(root, filepath.FromSlash(rel))
		info, err := os.Lstat(full)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			if info.Mode().IsRegular() {
				total += info.Size()
			}
			continue
		}
		_ = filepath.WalkDir(full, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if fi, serr := d.Info(); serr == nil && fi.Mode().IsRegular() {
				total += fi.Size()
			}
			return nil
		})
	}
	return total
}

// ------------------------------------------------------------------ 探测助手

// copySeconds 把拷贝字节换算成耗时预算（至少 1 秒，向上取整）。
func copySeconds(n int64) int {
	if n <= 0 {
		return 1
	}
	return int(math.Ceil(float64(n) / float64(probeCopyBytesPerSecond)))
}

// supportedMetadata 如实报告该目标上可保真的元数据种类。
func supportedMetadata(fsType string) []string {
	out := []string{"mode"}
	if fsType == "" || !noSymlinkFS(fsType) {
		out = append(out, "symlinks")
	}
	if privileged() && (fsType == "" || !noOwnershipFS(fsType)) {
		out = append(out, "ownership")
	}
	if xattrFS(fsType) {
		out = append(out, "xattrs")
	}
	return out
}

// nearestExistingDir 返回路径本身或其最近的已存在祖先目录：首次部署之前单元
// 目录尚未创建，容量取样必须落在真正承载它的那个文件系统上。
func nearestExistingDir(path string) string {
	cur := filepath.Clean(path)
	for {
		if info, err := os.Stat(cur); err == nil && info.IsDir() {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(path)
		}
		cur = parent
	}
}

// backingFilesystem 取路径实际所在文件系统类型；读不到挂载表时为空串，
// 调用方按「未知」处理，不假装成某个具体文件系统。
func backingFilesystem(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		resolved = filepath.Clean(path)
	}
	return mountFSType(resolved)
}

// mountFSType 在 /proc/self/mounts 里按最长前缀匹配挂载点取文件系统类型。
func mountFSType(path string) string {
	data, err := os.ReadFile("/proc/self/mounts")
	if err != nil {
		return ""
	}
	best, bestLen, rootType := "", -1, ""
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 3 {
			continue
		}
		mp := fields[1]
		if mp == "/" {
			rootType = fields[2]
			continue
		}
		if (path == mp || strings.HasPrefix(path, mp+"/")) && len(mp) > bestLen {
			best, bestLen = fields[2], len(mp)
		}
	}
	if best != "" {
		return best
	}
	return rootType // 没有更精确的挂载点时落在根挂载上。
}

// kernelFilesystemSupported 查内核是否声明了该文件系统条目。
func kernelFilesystemSupported(name string) bool {
	data, err := os.ReadFile("/proc/filesystems")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[len(fields)-1] == name {
			return true
		}
	}
	return false
}

// probeKernelFS 探测需要挂载的文件系统类后端（overlayfs）：内核没有就是
// unsupported，有但当前执行上下文没有特权就是 denied。
func probeKernelFS(name string) *BackendMountProbe {
	if !kernelFilesystemSupported(name) {
		return &BackendMountProbe{Result: MountProbeUnsupported,
			Detail:       fmt.Sprintf("kernel does not provide the %s filesystem", name),
			DetailCode:   BackendCapabilityUnsupported,
			DetailParams: map[string]any{"feature": name}}
	}
	if !privileged() {
		return &BackendMountProbe{Result: MountProbeDenied,
			Detail:       fmt.Sprintf("%s needs mount privilege the Cupbearer process does not have", name),
			DetailCode:   BackendMountDenied,
			DetailParams: map[string]any{"feature": name}}
	}
	return &BackendMountProbe{Result: MountProbeOK,
		Detail: fmt.Sprintf("%s is available to the Cupbearer execution context", name)}
}

// probeToolFS 探测依赖文件系统与外部工具的后端（btrfs 子卷、zfs 克隆）。
func probeToolFS(name string, fsPresent bool, feature string) *BackendMountProbe {
	params := map[string]any{"feature": feature}
	if !fsPresent {
		return &BackendMountProbe{Result: MountProbeUnsupported,
			Detail:       fmt.Sprintf("%s requires its native filesystem on the target path", name),
			DetailCode:   BackendCapabilityUnsupported,
			DetailParams: params}
	}
	if !privileged() {
		return &BackendMountProbe{Result: MountProbeDenied,
			Detail:       fmt.Sprintf("%s management needs privileges the Cupbearer process does not have", name),
			DetailCode:   BackendMountDenied,
			DetailParams: params}
	}
	return &BackendMountProbe{Result: MountProbeOK,
		Detail: fmt.Sprintf("%s is present and manageable in this execution context", name)}
}

// probeCloner 探测克隆类后端（reflink、块级共享克隆）：两侧必须落在同一
// 文件系统上，且该文件系统提供克隆语义。
func probeCloner(targetFS, sourceFS string) *BackendMountProbe {
	params := map[string]any{"target_filesystem": targetFS, "source_filesystem": sourceFS}
	if targetFS != sourceFS {
		return &BackendMountProbe{Result: MountProbeUnsupported,
			Detail: fmt.Sprintf("cloning needs both paths on one filesystem, got target %q and source %q",
				targetFS, sourceFS),
			DetailCode: BackendSameVolumeRequired, DetailParams: params}
	}
	if !cloneFS(targetFS) {
		return &BackendMountProbe{Result: MountProbeUnsupported,
			Detail:       fmt.Sprintf("filesystem %q provides no data-cloning primitive", targetFS),
			DetailCode:   BackendCapabilityUnsupported,
			DetailParams: params}
	}
	return &BackendMountProbe{Result: MountProbeOK,
		Detail:       fmt.Sprintf("%s provides data cloning in this execution context", targetFS),
		DetailParams: params}
}

// probePlatform 探测只在特定平台存在的后端（卷影复制）。
func probePlatform(name, want string) *BackendMountProbe {
	if runtime.GOOS != want {
		return &BackendMountProbe{Result: MountProbeUnsupported,
			Detail:       fmt.Sprintf("%s exists only on %s (running on %s)", name, want, runtime.GOOS),
			DetailCode:   BackendCapabilityUnsupported,
			DetailParams: map[string]any{"feature": name}}
	}
	return &BackendMountProbe{Result: MountProbeOK, Detail: name + " is available on this platform"}
}

// privileged 报告当前进程是否能做挂载级操作（探测口径：有效 uid 为 0）。
func privileged() bool { return os.Geteuid() == 0 }

// dirWritable 判断目录（或其最近的已存在祖先）对当前进程可写：状态视图每次
// 读取都会跑探测，绝不为探测在单元目录里写字节。
func dirWritable(path string) bool {
	cur := filepath.Clean(path)
	for {
		info, err := os.Stat(cur)
		if err != nil {
			parent := filepath.Dir(cur)
			if parent == cur {
				return false
			}
			cur = parent
			continue
		}
		if !info.IsDir() {
			return false
		}
		if privileged() {
			return true
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		perm := info.Mode().Perm()
		if ok && int(st.Uid) == os.Geteuid() {
			return perm&0o200 != 0
		}
		if ok && groupMatched(st) {
			return perm&0o020 != 0
		}
		return perm&0o002 != 0
	}
}

// groupMatched 判断属主组是否落在当前进程的组列表里。
func groupMatched(st *syscall.Stat_t) bool {
	groups, err := os.Getgroups()
	if err != nil {
		return false
	}
	for _, g := range groups {
		if int(st.Gid) == g {
			return true
		}
	}
	return false
}

// noSymlinkFS 报告文件系统确定不能存符号链接。
func noSymlinkFS(fs string) bool {
	switch fs {
	case "vfat", "msdos", "fat", "exfat", "ntfs", "fuseblk", "cifs", "smb2", "9p":
		return true
	}
	return false
}

// noOwnershipFS 报告文件系统不保存 Unix 属主。
func noOwnershipFS(fs string) bool {
	switch fs {
	case "vfat", "msdos", "fat", "exfat", "ntfs":
		return true
	}
	return false
}

// xattrFS 报告文件系统提供扩展属性（未知类型按不提供处理）。
func xattrFS(fs string) bool {
	switch fs {
	case "ext2", "ext3", "ext4", "xfs", "btrfs", "tmpfs", "zfs", "f2fs", "jfs", "reiserfs":
		return true
	}
	return false
}

// cloneFS 报告文件系统提供数据克隆（reflink / 块级共享）。
func cloneFS(fs string) bool {
	switch fs {
	case "btrfs", "xfs", "ocfs2", "snapshot", "zfs":
		return true
	}
	return false
}

// checkBackendFace 把探测结论接进 preflight：通过项留一条可读结论，阻断项
// 如实报 blocker（含兜底候选是否真的可行）。
func (o *Orchestrator) checkBackendFace(m *manifest.Manifest, eff effective, report *PreflightReport) {
	caps := o.probeBackend(m, eff)
	if len(caps) == 0 {
		return
	}
	primary := caps[0]
	if primary.Supported {
		detail := fmt.Sprintf("backend %s on %s: atomic rename %v, %d bytes expected, consistency %s",
			primary.Backend, orUnknown(primary.BackingFilesystem), primary.AtomicRename,
			primary.ExpectedStorageBytes, primary.ConsistencyRequirement)
		if !primary.SameVolume {
			detail += " (staging copies inside the destination filesystem)"
		}
		report.add(CheckResult{Project: m.Project, Name: "baremetal_backend", OK: true, Detail: detail})
		return
	}
	detail := "backend blocked: " + primary.Backend
	if primary.Blocker != nil {
		detail += " — " + primary.Blocker.Reason
	}
	if len(caps) > 1 {
		if caps[1].Supported {
			detail += " (a bounded copy via ordinary_dir meets the same requirements)"
		} else {
			detail += " (no bounded-copy fallback meets the requirements either)"
		}
	}
	code, params := "", map[string]any(nil)
	if primary.Blocker != nil {
		code, params = primary.Blocker.ReasonCode, primary.Blocker.ReasonParams
	}
	report.add(CheckResult{Project: m.Project, Name: "baremetal_backend", Level: LevelBlocker,
		Detail: detail, DetailCode: code, DetailParams: params})
}

// retentionUsageFor 给出范围内项目的保留用量（preflight 的 retention 视图）。
func (o *Orchestrator) retentionUsageFor(ms []*manifest.Manifest) []SnapshotRetentionUsage {
	if len(ms) == 0 {
		return nil
	}
	names := make(map[string]bool, len(ms))
	for _, m := range ms {
		names[m.Project] = true
	}
	out := make([]SnapshotRetentionUsage, 0, len(names))
	for _, usage := range o.RetentionUsage() {
		if names[usage.Project] {
			out = append(out, usage)
		}
	}
	return out
}

func orUnknown(s string) string {
	if strings.TrimSpace(s) == "" {
		return "unknown filesystem"
	}
	return s
}

// ------------------------------------------------- 清单视图的裸机扩展字段

// BaremetalFace 是 GET /deploy/manifests 每项目的裸机视图扩展（契约 1.19.0
// manifests.projects 的 runtime_dir / binary_path / layout /
// migration_required / protected_paths）。容器、插件与 foreign 单元没有裸机
// 运行目录，字段留空即可（omitempty 后不出现在响应里）。
type BaremetalFace struct {
	RuntimeDir        string   `json:"runtime_dir,omitempty"`
	BinaryPath        string   `json:"binary_path,omitempty"`
	Layout            string   `json:"layout,omitempty"`
	MigrationRequired bool     `json:"migration_required,omitempty"`
	ProtectedPaths    []string `json:"protected_paths,omitempty"`
	// Artifacts 是该单元在册的全部产物声明（契约 1.19.0 DeployArtifactRef）：
	// 顺序即声明顺序，首个即主单元产物；未声明产物时省略。
	Artifacts []ArtifactRef `json:"artifacts,omitempty"`
}

// ArtifactRef 是清单产物声明的对外视图（契约 1.19.0 DeployArtifactRef）：只
// 给出来源与定位所需信息，不含凭据，也不把机器上的绝对布局写进响应。
type ArtifactRef struct {
	Source   string `json:"source"`
	Unit     string `json:"unit,omitempty"`
	Platform string `json:"platform,omitempty"`
	Version  string `json:"version,omitempty"`
	URL      string `json:"url,omitempty"`
}

// ArtifactRefs 把清单里的在册产物声明投影为对外视图（顺序即声明顺序）。
func ArtifactRefs(m *manifest.Manifest) []ArtifactRef {
	if m == nil {
		return nil
	}
	refs := m.Baremetal.ArtifactRefs()
	if len(refs) == 0 {
		return nil
	}
	out := make([]ArtifactRef, 0, len(refs))
	for _, spec := range refs {
		ref := ArtifactRef{Source: spec.Source, Unit: spec.Unit}
		switch spec.Source {
		case "grail":
			ref.Platform = spec.Grail.Platform
			ref.Version = spec.Grail.Version
		case "ci_release":
			// 声明侧没有平台字段（平台取自生效运行形态），版本即 tag。
			ref.Version = spec.Release.Tag
			ref.URL = spec.Release.Asset
		case "local_path":
			// 只报声明值：解析后的绝对路径会把机器布局带进响应。
			ref.URL = spec.LocalPath
		}
		out = append(out, ref)
	}
	return out
}

// ManifestBaremetalFace 按清单实际声明与盘上布局给出上述字段。
func (o *Orchestrator) ManifestBaremetalFace(m *manifest.Manifest) BaremetalFace {
	if m == nil || m.IsExternal() || m.IsPlugin() || m.IsStaticSite() {
		return BaremetalFace{}
	}
	eff := o.effective(m)
	if eff.root == "" || eff.runtime == "container" {
		return BaremetalFace{}
	}
	face := BaremetalFace{
		RuntimeDir:        eff.root,
		BinaryPath:        exePath(m, eff),
		Layout:            string(eff.layout),
		MigrationRequired: eff.isLegacyLayout(),
	}
	if paths, _, err := o.protectedDeclaration(m, eff); err == nil {
		face.ProtectedPaths = paths
	}
	// 契约 1.19.0：在册产物多于一条才上报 artifacts[]，单产物清单的视图逐字节
	// 不变（缺键即「一条产物、无单元、未声明数组」）。
	if declared := ArtifactRefs(m); len(declared) > 1 {
		face.Artifacts = declared
	}
	return face
}
