// 部署前基线快照（契约 1.19.0 §9 快照目录面 / 规格 §3、§10 保留规则）：
// 项目声明的受保护路径在交付物替换前完整捕获进 Cupbearer 存储目录
// （<state>/baremetal/snapshots/<unit>/<snapshot-id>/，绝不进单元运行时目录）。
// 目录里只有可检查、可下载、可恢复的基线：清单（条目 + 元数据 + 摘要）与
// 载荷副本。指针、journal、清单、归档一律不落运行时目录。
//
// 保留四规则（§10，D7）：更早启动遗留的已收口历史过期；不受钉住的基线从
// 不再被需要起 24h 过期（重启保留原到期时刻）；每单元至多三个 eligible；
// 字节帽（操作员级 + 项目级）。钉住：失败运行恢复 / 部署或回滚在飞 /
// 下载在飞。清理只删载荷，目录记录与 evicted 原因永久保留——外部工具据此
// 判断是否重建基线，Cupbearer 不自嘲「恢复可用」。
package orchestrator

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"HA-Cupbearer/internal/manifest"
)

// SnapshotStatus 是快照可用性状态（契约 SnapshotAvailability）。
type SnapshotStatus string

const (
	SnapshotAvailable SnapshotStatus = "available"
	SnapshotExpired   SnapshotStatus = "expired"
	SnapshotDeleted   SnapshotStatus = "deleted"
	SnapshotMissing   SnapshotStatus = "missing"
	// SnapshotSkipped：单元没有声明受保护路径，上一版字节仍在盘上。
	SnapshotSkipped SnapshotStatus = "skipped"
)

// protected_by[].kind 词表（契约 DeploymentSnapshotDetail）。
const (
	PinFailedRunRecovery = "failed_run_recovery"
	PinPendingMerge      = "pending_merge"
	PinDeploymentFly     = "deployment_in_flight"
	PinRollbackFly       = "rollback_in_flight"
	PinDownloadFly       = "download_in_flight"
	PinOperation         = "operation"
)

// evicted_reason 词表（契约 RetentionEvictionReason）。
const (
	EvictAge    = "age"
	EvictBoot   = "boot"
	EvictCount  = "count"
	EvictSpace  = "space"
	EvictManual = "manual"
)

// 内置缺省（§10：24h、每单元 3 个 eligible）。
const (
	defaultSnapshotAgeHours = 24
	defaultSnapshotEligible = 3

	snapshotConsistencyLiveCopy = "live_copy"
)

// snapshotOutcome 是一次捕获的结果（进运行记录字段）。
type snapshotOutcome struct {
	ID             string
	Status         SnapshotStatus
	ProtectedPaths []string
	Note           string
	Err            error
}

func (s snapshotOutcome) detailLine() string {
	switch {
	case s.Err != nil:
		return fmt.Sprintf("baseline capture failed: %v", s.Err)
	case s.Status == SnapshotSkipped:
		return "no protected paths declared — baseline stays on disk (snapshot skipped)"
	default:
		return fmt.Sprintf("baseline %s captured from %d protected path(s)", s.ID, len(s.ProtectedPaths))
	}
}

// snapshotEntry 是清单里的一条捕获记录（相对路径，绝不落绝对主机路径）。
type snapshotEntry struct {
	Rel    string `json:"rel"`
	Kind   string `json:"kind"` // file | dir | symlink | special
	Mode   uint32 `json:"mode"`
	Size   int64  `json:"size,omitempty"`
	Digest string `json:"digest,omitempty"`
	Link   string `json:"link,omitempty"`
	Mtime  string `json:"mtime,omitempty"`
	UID    int    `json:"uid,omitempty"`
	GID    int    `json:"gid,omitempty"`
}

type snapshotCaptureMeta struct {
	Consistency      string   `json:"consistency"`
	CapturedEntries  int      `json:"captured_entries"`
	AbsentPaths      []string `json:"absent_paths,omitempty"`
	SymlinksRecorded int      `json:"symlinks_recorded"`
}

type snapshotScopeMeta struct {
	RootLabel         string `json:"root_label"`
	DeclaredStateRoot string `json:"declared_state_root,omitempty"`
}

type snapshotRestoreMeta struct {
	SourcePlatform     string   `json:"source_platform"`
	MetadataPreserved  []string `json:"metadata_preserved,omitempty"`
	RequiresWriterGate bool     `json:"requires_writer_gate"`
}

type snapshotAuditMeta struct {
	LastDownloadAt       *time.Time `json:"last_download_at,omitempty"`
	LastDownloadOutcome  string     `json:"last_download_outcome,omitempty"`
	LastDownloadOperator string     `json:"last_download_operator,omitempty"`
	LastDeleteAt         *time.Time `json:"last_delete_at,omitempty"`
	LastDeleteOutcome    string     `json:"last_delete_outcome,omitempty"`
	LastDeleteOperator   string     `json:"last_delete_operator,omitempty"`
	EvictedAt            *time.Time `json:"evicted_at,omitempty"`
	EvictedReason        string     `json:"evicted_reason,omitempty"`
	// 以下为内部记账（契约 audit 视图不暴露）：驱逐释放的字节与命中的字节帽口径。
	EvictedBytes    int64  `json:"evicted_bytes,omitempty"`
	EvictedCapScope string `json:"evicted_cap_scope,omitempty"`
}

// SnapshotAudit 是详情的 audit 视图（契约 DeploymentSnapshotDetail.audit）。
type SnapshotAudit struct {
	LastDownloadAt       *time.Time `json:"last_download_at,omitempty"`
	LastDownloadOutcome  string     `json:"last_download_outcome,omitempty"`
	LastDownloadOperator string     `json:"last_download_operator,omitempty"`
	LastDeleteAt         *time.Time `json:"last_delete_at,omitempty"`
	LastDeleteOutcome    string     `json:"last_delete_outcome,omitempty"`
	LastDeleteOperator   string     `json:"last_delete_operator,omitempty"`
	EvictedAt            *time.Time `json:"evicted_at,omitempty"`
	EvictedReason        string     `json:"evicted_reason,omitempty"`
}

// snapshotRecord 是目录记录（record.json）：清理只删载荷，记录永久保留。
type snapshotRecord struct {
	SnapshotID              string         `json:"snapshot_id"`
	Project                 string         `json:"project"`
	Target                  string         `json:"target"`
	SourceRun               string         `json:"source_run,omitempty"`
	TxID                    string         `json:"tx_id,omitempty"`
	CreatedAt               time.Time      `json:"created_at"`
	BaselineVersion         string         `json:"baseline_version,omitempty"`
	BaselineDigest          string         `json:"baseline_digest,omitempty"`
	ProtectedPaths          []string       `json:"protected_paths,omitempty"`
	LogicalSize             int64          `json:"logical_size"`
	Backend                 string         `json:"backend"`
	Availability            SnapshotStatus `json:"availability"`
	UnavailableReason       string         `json:"unavailable_reason,omitempty"`
	UnavailableReasonCode   string         `json:"unavailable_reason_code,omitempty"`
	UnavailableReasonParams map[string]any `json:"unavailable_reason_params,omitempty"`
	ExpiresAt               *time.Time     `json:"expires_at,omitempty"`
	// PinnedRecovery：该基线仍是某失败运行的恢复点，不得驱逐。
	PinnedRecovery bool `json:"pinned_recovery,omitempty"`
	// BootID：捕获时的启动标识（跨启动的已收口历史过期）。
	BootID  string              `json:"boot_id,omitempty"`
	Capture snapshotCaptureMeta `json:"capture"`
	Scope   snapshotScopeMeta   `json:"scope"`
	Restore snapshotRestoreMeta `json:"restore"`
	Audit   snapshotAuditMeta   `json:"audit"`

	Entries []snapshotEntry `json:"-"` // 落 listing.json，不塞进 record.json
	dir     string          `json:"-"`
}

func (r *snapshotRecord) payloadDir() string { return filepath.Join(r.dir, "payload") }

func (r *snapshotRecord) hasPayload() bool {
	info, err := os.Stat(r.payloadDir())
	return err == nil && info.IsDir()
}

// SnapshotProtector 是 protected_by 的一项。
type SnapshotProtector struct {
	Kind              string         `json:"kind"`
	RunID             string         `json:"run_id,omitempty"`
	JobID             string         `json:"job_id,omitempty"`
	RequiredFor       string         `json:"required_for,omitempty"`
	RequiredForCode   string         `json:"required_for_code,omitempty"`
	RequiredForParams map[string]any `json:"required_for_params,omitempty"`
}

// SnapshotSummary 是目录列表项（契约 DeploymentSnapshotSummary）。
type SnapshotSummary struct {
	SnapshotID              string         `json:"snapshot_id"`
	Project                 string         `json:"project"`
	Target                  string         `json:"target"`
	SourceRun               string         `json:"source_run,omitempty"`
	CreatedAt               time.Time      `json:"created_at"`
	BaselineVersion         string         `json:"baseline_version,omitempty"`
	BaselineDigest          string         `json:"baseline_digest,omitempty"`
	ProtectedPaths          []string       `json:"protected_paths,omitempty"`
	LogicalSize             int64          `json:"logical_size"`
	Availability            SnapshotStatus `json:"availability"`
	UnavailableReason       string         `json:"unavailable_reason,omitempty"`
	UnavailableReasonCode   string         `json:"unavailable_reason_code,omitempty"`
	UnavailableReasonParams map[string]any `json:"unavailable_reason_params,omitempty"`
	ExpiresAt               *time.Time     `json:"expires_at,omitempty"`
	DownloadAvailable       bool           `json:"download_available"`
	DeleteAvailable         bool           `json:"delete_available"`
	ActionBlockedReason     string         `json:"action_blocked_reason,omitempty"`
	ActionBlockedReasonCode string         `json:"action_blocked_reason_code,omitempty"`
}

// SnapshotDetail 是单快照详情（契约 DeploymentSnapshotDetail）。
type SnapshotDetail struct {
	SnapshotSummary
	Backend     string              `json:"backend"`
	Capture     snapshotCaptureMeta `json:"capture"`
	ProtectedBy []SnapshotProtector `json:"protected_by,omitempty"`
	Scope       snapshotScopeMeta   `json:"scope"`
	Restore     snapshotRestoreMeta `json:"restore"`
	Audit       SnapshotAudit       `json:"audit"`
}

// SnapshotFilter 是目录列表过滤条件（契约 query 参数）。
type SnapshotFilter struct {
	Project      string
	Target       string
	SourceRun    string
	Availability string
}

// SnapshotRef 定位一个快照；project 必带（契约：防跨项目误删/误下载）。
type SnapshotRef struct {
	Project    string
	SnapshotID string
}

// 目录面错误（server 层映射为契约错误码）。
var (
	ErrSnapshotNotFound = errors.New("snapshot not found")
	ErrSnapshotCursor   = errors.New("invalid cursor")
	ErrSnapshotAvail    = errors.New("invalid availability filter")
)

// SnapshotPinnedError 携带占用者清单（409 snapshot_in_use）。
type SnapshotPinnedError struct {
	Detail *SnapshotDetail
	Reason string
}

func (e *SnapshotPinnedError) Error() string { return "snapshot in use: " + e.Reason }

// SnapshotUnavailableError 携带不可用原因（409 snapshot_payload_unavailable /
// snapshot_download_unsupported / snapshot_backend_unavailable）。
type SnapshotUnavailableError struct {
	Detail       *SnapshotDetail
	Availability SnapshotStatus
	Reason       string
	ReasonCode   string
}

func (e *SnapshotUnavailableError) Error() string {
	return fmt.Sprintf("snapshot unavailable (%s): %s", e.Availability, e.Reason)
}

// SnapshotArchive 是流式归档句柄：调用方必须 Close（释放下载钉住、写审计）。
type SnapshotArchive struct {
	Filename    string
	LogicalSize int64
	Body        io.ReadCloser

	rec *snapshotRecord
	op  string
	o   *Orchestrator
}

// Close 在流读完后释放钉住并记 completed。
func (a *SnapshotArchive) Close() error {
	if a == nil || a.rec == nil {
		return nil
	}
	a.o.dlRelease(a.rec)
	a.o.auditDownload(a.rec, a.op, "completed")
	a.o.applySnapshotRetention(a.rec.Project)
	return nil
}

// Fail 记失败的下载尝试（同样释放钉住）。
func (a *SnapshotArchive) Fail() {
	if a == nil || a.rec == nil {
		return
	}
	a.o.dlRelease(a.rec)
	a.o.auditDownload(a.rec, a.op, "failed")
}

// ---------------------------------------------------------------------------
// 目录存储
// ---------------------------------------------------------------------------

func (o *Orchestrator) snapshotsDir() string { return o.bmDir("snapshots") }

func (o *Orchestrator) snapshotUnitDir(project string) string {
	return filepath.Join(o.snapshotsDir(), sanitizeUnit(project))
}

func (o *Orchestrator) snapshotDir(project, id string) string {
	return filepath.Join(o.snapshotUnitDir(project), sanitizeUnit(id))
}

func (o *Orchestrator) loadSnapshotRecord(unit, id string) (*snapshotRecord, error) {
	dir := o.snapshotDir(unit, id)
	raw, err := os.ReadFile(filepath.Join(dir, "record.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrSnapshotNotFound
		}
		return nil, err
	}
	rec := &snapshotRecord{}
	if err := json.Unmarshal(raw, rec); err != nil {
		return nil, fmt.Errorf("parse snapshot record %s: %w", id, err)
	}
	if rec.SnapshotID == "" {
		rec.SnapshotID = id
	}
	rec.dir = dir
	rec.Entries = loadSnapshotListing(dir)
	return rec, nil
}

func loadSnapshotListing(dir string) []snapshotEntry {
	raw, err := os.ReadFile(filepath.Join(dir, "listing.json"))
	if err != nil {
		return nil
	}
	var out []snapshotEntry
	_ = json.Unmarshal(raw, &out)
	return out
}

func (o *Orchestrator) saveSnapshotRecord(rec *snapshotRecord) error {
	if rec.dir == "" {
		rec.dir = o.snapshotDir(rec.Project, rec.SnapshotID)
	}
	if err := os.MkdirAll(rec.dir, 0o755); err != nil {
		return err
	}
	// 记录小而稳定（保留/审计状态），体量大的条目清单另存 listing.json。
	if rec.Entries != nil {
		lst, err := json.Marshal(rec.Entries)
		if err != nil {
			return err
		}
		if err := atomicWrite(filepath.Join(rec.dir, "listing.json"), lst); err != nil {
			return err
		}
	}
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(filepath.Join(rec.dir, "record.json"), raw)
}

// snapshotRecords 读取目录记录（新→旧）。project 为空时跨全部单元。
func (o *Orchestrator) snapshotRecords(project string) ([]*snapshotRecord, error) {
	base := o.snapshotsDir()
	if project != "" {
		base = o.snapshotUnitDir(project)
	}
	units, err := os.ReadDir(base)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []*snapshotRecord
	appendUnit := func(unit string, dirs []fs.DirEntry) {
		for _, d := range dirs {
			if !d.IsDir() {
				continue
			}
			if rec, lerr := o.loadSnapshotRecord(unit, d.Name()); lerr == nil {
				out = append(out, rec)
			}
		}
	}
	if project != "" {
		dirs, derr := os.ReadDir(base)
		if derr != nil && !os.IsNotExist(derr) {
			return nil, derr
		}
		appendUnit(project, dirs)
	} else {
		for _, u := range units {
			if !u.IsDir() {
				continue
			}
			dirs, derr := os.ReadDir(filepath.Join(base, u.Name()))
			if derr != nil {
				continue
			}
			appendUnit(u.Name(), dirs)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].SnapshotID > out[j].SnapshotID
	})
	return out, nil
}

// ---------------------------------------------------------------------------
// 声明校验与捕获（规格 §3）
// ---------------------------------------------------------------------------

// protectedDeclaration 校验并归一化声明的受保护路径：必须落在单元授权根内，
// 拒绝绝对路径、越界 `..`、与 Cupbearer 拥有的可执行文件路径重叠。
func (o *Orchestrator) protectedDeclaration(m *manifest.Manifest, eff effective) ([]string, string, error) {
	if m == nil || eff.root == "" {
		return nil, "", nil
	}
	root := filepath.Clean(eff.root)
	binPath := filepath.Clean(filepath.Join(root, filepath.Base(m.Baremetal.Install.BinaryName)))
	declared := make([]string, 0, len(m.Baremetal.ProtectedPaths)+1)
	if sr := strings.TrimSpace(m.Baremetal.StateRoot); sr != "" {
		declared = append(declared, sr)
	}
	declared = append(declared, m.Baremetal.ProtectedPaths...)

	var out []string
	seen := map[string]bool{}
	for _, raw := range declared {
		rel := strings.Trim(strings.TrimSpace(filepath.ToSlash(raw)), "/")
		if rel == "" || rel == "." {
			return nil, "", fmt.Errorf("protected path declaration %q is empty", raw)
		}
		if filepath.IsAbs(raw) || strings.HasPrefix(rel, "../") {
			return nil, "", fmt.Errorf("protected path %q escapes the authorized root %s", raw, root)
		}
		full := filepath.Clean(filepath.Join(root, filepath.FromSlash(rel)))
		inside, werr := pathWithin(root, full)
		if werr != nil || !inside {
			return nil, "", fmt.Errorf("protected path %q escapes the authorized root", raw)
		}
		if overlapsExecutable(full, binPath) {
			return nil, "", fmt.Errorf("protected path %q overlaps the Cupbearer-owned executable %s",
				rel, filepath.Base(binPath))
		}
		if strings.HasPrefix(filepath.Base(full), ".cupbearer") {
			return nil, "", fmt.Errorf("protected path %q is Cupbearer-owned runtime bookkeeping", rel)
		}
		if seen[rel] {
			continue
		}
		// 已被更早的声明整树覆盖（祖先目录在列）：不再重复捕获，避免清单与
		// 逻辑字节双计——同一子树只按最外层的声明记录一次。
		nested := false
		for _, kept := range out {
			if rel == kept || strings.HasPrefix(rel, kept+"/") {
				nested = true
				break
			}
		}
		if nested {
			continue
		}
		seen[rel] = true
		out = append(out, rel)
	}
	stateRoot := strings.Trim(strings.TrimSpace(filepath.ToSlash(m.Baremetal.StateRoot)), "/")
	if stateRoot == "." {
		stateRoot = ""
	}
	return out, stateRoot, nil
}

// overlapsExecutable 报告受保护条目是否与 Cupbearer 拥有的可执行文件重叠。
func overlapsExecutable(entry, exe string) bool {
	return entry == exe || strings.HasPrefix(exe, entry+string(filepath.Separator))
}

// pathWithin 报告 target 是否位于 base 之内（含 base 自身）。
func pathWithin(base, target string) (bool, error) {
	rel, err := filepath.Rel(filepath.Clean(base), filepath.Clean(target))
	if err != nil {
		return false, err
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)), nil
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:10]
}

var (
	bootOnce   sync.Once
	cachedBoot string
)

// currentBootID 返回本机启动标识；读不到时退化为进程启动指纹（同进程内稳定）。
func currentBootID() string {
	bootOnce.Do(func() {
		if raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil {
			cachedBoot = strings.TrimSpace(string(raw))
		}
		if cachedBoot == "" {
			cachedBoot = fmt.Sprintf("pid-%d-%d", os.Getpid(), time.Now().Unix())
		}
	})
	return cachedBoot
}

// deploymentTarget 是部署目标标识（单实例独占本机目标，主机名即目标 id）。
func deploymentTarget() string {
	if h, err := os.Hostname(); err == nil && strings.TrimSpace(h) != "" {
		return strings.TrimSpace(h)
	}
	return "local"
}

func sourcePlatform() string { return runtime.GOOS + "/" + runtime.GOARCH }

// captureSnapshotTx 在激活前捕获受保护路径基线，落 Cupbearer 存储目录。
// 基线建立失败即阻断替换（规格 §3），不静默降级为「无快照部署」。
func (o *Orchestrator) captureSnapshotTx(m *manifest.Manifest, eff effective, tx *txHandle,
	reason, version, baseline, trigger string) snapshotOutcome {
	paths, stateRoot, verr := o.protectedDeclaration(m, eff)
	if verr != nil {
		return snapshotOutcome{Status: SnapshotSkipped,
			Err: fmt.Errorf("snapshot_capture_failed: protected scope rejected: %w", verr)}
	}
	if len(paths) == 0 {
		// 无声明：上一版字节仍在盘上（规格 §3），步骤记为跳过。
		return snapshotOutcome{Status: SnapshotSkipped}
	}
	if trigger == "dry-run" {
		return snapshotOutcome{Status: SnapshotSkipped, ProtectedPaths: paths,
			Note: "dry run: baseline not captured"}
	}
	root := filepath.Clean(eff.root)
	now := time.Now().UTC()
	sourceRun := reason
	if i := strings.Index(reason, ":"); i >= 0 {
		sourceRun = reason[i+1:]
	}
	id := fmt.Sprintf("snap-%s-%s", now.Format("20060102T150405"), shortHash(tx.entry.TxID))
	rec := &snapshotRecord{
		SnapshotID:      id,
		Project:         m.Project,
		Target:          deploymentTarget(),
		SourceRun:       sourceRun,
		TxID:            tx.entry.TxID,
		CreatedAt:       now,
		BaselineVersion: baseline,
		ProtectedPaths:  paths,
		Backend:         o.backendFor(m, eff),
		Availability:    SnapshotAvailable,
		PinnedRecovery:  true, // 事务在飞期间它就是恢复点
		BootID:          currentBootID(),
		Capture:         snapshotCaptureMeta{Consistency: snapshotConsistencyLiveCopy},
		Scope:           snapshotScopeMeta{RootLabel: "runtime_dir", DeclaredStateRoot: stateRoot},
		Restore: snapshotRestoreMeta{SourcePlatform: sourcePlatform(),
			MetadataPreserved:  []string{"mode", "symlinks", "entry_digest", "ownership"},
			RequiresWriterGate: true},
		dir: o.snapshotDir(m.Project, id),
	}
	payload := rec.payloadDir()
	if err := os.MkdirAll(payload, 0o700); err != nil {
		return snapshotOutcome{Status: SnapshotSkipped,
			Err: fmt.Errorf("snapshot_capture_failed: create payload dir: %w", err)}
	}
	var (
		entries []snapshotEntry
		absent  []string
		links   int
		logical int64
		dig     = sha256.New()
	)
	for _, rel := range paths {
		ens, ab, ln, size, cerr := captureProtectedPath(root, payload, rel)
		if cerr != nil {
			_ = os.RemoveAll(rec.dir)
			return snapshotOutcome{Status: SnapshotSkipped,
				Err: fmt.Errorf("snapshot_capture_failed: %s: %w", rel, cerr)}
		}
		for _, e := range ens {
			fmt.Fprintf(dig, "%s\x00%s\x00%o\x00%d\x00%s\x00%s\x00%s\n",
				e.Rel, e.Kind, e.Mode, e.Size, e.Digest, e.Link, e.Mtime)
		}
		entries = append(entries, ens...)
		absent = append(absent, ab...)
		links += ln
		logical += size
	}
	if err := syncDir(payload); err != nil {
		_ = os.RemoveAll(rec.dir)
		return snapshotOutcome{Status: SnapshotSkipped,
			Err: fmt.Errorf("snapshot_capture_failed: fsync payload: %w", err)}
	}
	rec.Entries = entries
	rec.LogicalSize = logical
	rec.BaselineDigest = "sha256:" + hex.EncodeToString(dig.Sum(nil))
	rec.Capture.CapturedEntries = len(entries)
	rec.Capture.AbsentPaths = absent
	rec.Capture.SymlinksRecorded = links
	if err := o.saveSnapshotRecord(rec); err != nil {
		_ = os.RemoveAll(rec.dir)
		return snapshotOutcome{Status: SnapshotSkipped,
			Err: fmt.Errorf("snapshot_capture_failed: persist catalogue: %w", err)}
	}
	tx.SetSnapshot(id)
	_ = tx.Step("snapshot", StepDone, fmt.Sprintf("captured %d entries, %d logical bytes", len(entries), logical))
	o.applySnapshotRetention(m.Project)
	return snapshotOutcome{ID: id, Status: SnapshotAvailable, ProtectedPaths: paths,
		Note: fmt.Sprintf("%d entries, %d absent", len(entries), len(absent))}
}

// captureProtectedPath 把授权根内的一个声明路径复制进载荷目录：递归捕获目录、
// 记录缺失路径与恢复所需元数据、符号链接原样保留（绝不跟随到授权范围之外）。
func captureProtectedPath(root, payload, rel string) ([]snapshotEntry, []string, int, int64, error) {
	src := filepath.Join(root, filepath.FromSlash(rel))
	info, err := os.Lstat(src)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, []string{rel}, 0, 0, nil // 声明但尚未创建：记录为缺失路径
		}
		return nil, nil, 0, 0, err
	}
	dst := filepath.Join(payload, filepath.FromSlash(rel))
	var (
		entries  []snapshotEntry
		links    int
		logical  int64
		countFor = func(fi os.FileInfo) int64 {
			if fi.Mode().IsRegular() {
				return fi.Size()
			}
			return 0
		}
		record = func(r string, fi os.FileInfo, link string) snapshotEntry {
			e := snapshotEntry{Rel: r, Mtime: fi.ModTime().UTC().Format(time.RFC3339Nano),
				Size: countFor(fi)}
			switch {
			case fi.Mode()&os.ModeSymlink != 0:
				e.Kind, e.Link = "symlink", link
				links++
			case fi.IsDir():
				e.Kind = "dir"
			case fi.Mode().IsRegular():
				e.Kind = "file"
				logical += fi.Size()
			default:
				e.Kind = "special"
			}
			e.Mode = uint32(fi.Mode().Perm())
			if st, ok := fi.Sys().(*syscall.Stat_t); ok {
				e.UID, e.GID = int(st.Uid), int(st.Gid)
			}
			return e
		}
	)
	if info.Mode()&os.ModeSymlink != 0 {
		target, lerr := os.Readlink(src)
		if lerr != nil {
			return nil, nil, 0, 0, lerr
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return nil, nil, 0, 0, err
		}
		_ = os.Remove(dst)
		if serr := os.Symlink(target, dst); serr != nil {
			return nil, nil, 0, 0, serr
		}
		return []snapshotEntry{record(rel, info, target)}, nil, links, logical, nil
	}
	if !info.IsDir() {
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return nil, nil, 0, 0, err
		}
		if info.Mode().IsRegular() {
			if cerr := copyFileBytes(src, dst, info.Mode().Perm()); cerr != nil {
				return nil, nil, 0, 0, cerr
			}
			e := record(rel, info, "")
			if sum, herr := hashFileOnDisk(src); herr == nil {
				e.Digest = sum
			} else {
				return nil, nil, 0, 0, herr
			}
			return []snapshotEntry{e}, nil, links, logical, nil
		}
		e := record(rel, info, "")
		return []snapshotEntry{e}, nil, links, logical, nil
	}
	if err := os.MkdirAll(dst, info.Mode().Perm()); err != nil {
		return nil, nil, 0, 0, err
	}
	// 声明的目录根本身也入清单：恢复时它的存在与元数据同属受保护状态。
	entries = append(entries, record(rel, info, ""))
	werr := filepath.WalkDir(src, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		sub, rerr := filepath.Rel(src, p)
		if rerr != nil {
			return rerr
		}
		if sub == "." {
			return nil
		}
		relPath := filepath.ToSlash(filepath.Join(rel, filepath.ToSlash(sub)))
		fi, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		target := filepath.Join(payload, filepath.FromSlash(relPath))
		switch {
		case fi.Mode()&os.ModeSymlink != 0:
			link, lerr := os.Readlink(p)
			if lerr != nil {
				return lerr
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target)
			if serr := os.Symlink(link, target); serr != nil {
				return serr
			}
			entries = append(entries, record(relPath, fi, link))
		case fi.IsDir():
			if err := os.MkdirAll(target, fi.Mode().Perm()); err != nil {
				return err
			}
			entries = append(entries, record(relPath, fi, ""))
		case fi.Mode().IsRegular():
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if cerr := copyFileBytes(p, target, fi.Mode().Perm()); cerr != nil {
				return cerr
			}
			e := record(relPath, fi, "")
			if sum, herr := hashFileOnDisk(p); herr == nil {
				e.Digest = sum
			} else {
				return herr
			}
			entries = append(entries, e)
		default:
			// 设备/套接字等特殊文件：记录但不复制（不可跨机恢复）。
			entries = append(entries, record(relPath, fi, ""))
		}
		return nil
	})
	if werr != nil {
		return nil, nil, 0, 0, werr
	}
	return entries, nil, links, logical, nil
}

// copyFileBytes 复制文件字节并落地模式（载荷目录属 Cupbearer 私有）。
func copyFileBytes(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode.Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// ---------------------------------------------------------------------------
// 钉住与保留
// ---------------------------------------------------------------------------

// retention 返回生效的保留策略（operator 配置覆盖内置缺省）。
func (o *Orchestrator) retention() (age time.Duration, maxEligible int,
	projectBytes map[string]int64, operatorBytes int64, source string) {
	age = defaultSnapshotAgeHours * time.Hour
	maxEligible = defaultSnapshotEligible
	source = "default"
	r := o.cfg.Orchestration.Retention
	if r.AgeHours > 0 {
		age = time.Duration(r.AgeHours) * time.Hour
		source = "user"
	}
	if r.MaxEligible > 0 {
		maxEligible = r.MaxEligible
		source = "user"
	}
	if r.OperatorBytes > 0 {
		operatorBytes = r.OperatorBytes
		source = "user"
	}
	if len(r.ProjectBytes) > 0 {
		projectBytes = map[string]int64{}
		for k, v := range r.ProjectBytes {
			if v > 0 {
				projectBytes[k] = v
			}
		}
		// 只设单元字节帽不算改写全局策略：policy.source 上报为 project。
	}
	return
}

// protectors 计算快照当前的占用者（§10：被需要的基线永不驱逐）。
func (o *Orchestrator) protectors(rec *snapshotRecord) []SnapshotProtector {
	var out []SnapshotProtector
	if rec.PinnedRecovery {
		out = append(out, SnapshotProtector{Kind: PinFailedRunRecovery, RunID: rec.SourceRun,
			RequiredFor:       fmt.Sprintf("recovery of the failed run %s", rec.SourceRun),
			RequiredForCode:   "snapshot_in_use",
			RequiredForParams: map[string]any{"consumer": PinFailedRunRecovery, "run_id": rec.SourceRun}})
	}
	if txs, err := o.journal().Pending(rec.Project); err == nil {
		for _, tx := range txs {
			if tx.SnapshotID == "" || tx.SnapshotID != rec.SnapshotID {
				continue
			}
			kind := PinDeploymentFly
			switch tx.Op {
			case JournalRollback:
				kind = PinRollbackFly
			case JournalMigrate:
				kind = PinOperation
			}
			out = append(out, SnapshotProtector{Kind: kind, RunID: tx.TxID,
				RequiredFor:       fmt.Sprintf("%s transaction %s in flight", string(tx.Op), tx.TxID),
				RequiredForCode:   "snapshot_in_use",
				RequiredForParams: map[string]any{"consumer": kind, "tx_id": tx.TxID}})
		}
	}
	// 待合并任务钉住其恢复基线（规格 §10：pending merge 期间基线不被驱逐）。
	if jobs, err := o.loadMergeJobs(rec.Project); err == nil {
		for _, job := range jobs {
			if job.State == MergeMerged {
				continue
			}
			if job.BaselineSnapshotID != rec.SnapshotID && !containsStr(job.PinnedSnapshotIDs, rec.SnapshotID) {
				continue
			}
			out = append(out, SnapshotProtector{Kind: PinPendingMerge, RunID: job.RunID,
				RequiredFor:       fmt.Sprintf("pending merge job %s needs this baseline", job.JobID),
				RequiredForCode:   "snapshot_in_use",
				RequiredForParams: map[string]any{"consumer": PinPendingMerge, "job_id": job.JobID}})
		}
	}
	if n := o.dlCount(rec); n > 0 {
		out = append(out, SnapshotProtector{Kind: PinDownloadFly,
			RequiredFor:       fmt.Sprintf("%d download(s) in flight", n),
			RequiredForCode:   "snapshot_in_use",
			RequiredForParams: map[string]any{"consumer": PinDownloadFly, "count": n}})
	}
	return out
}

func (o *Orchestrator) isPinned(rec *snapshotRecord) bool { return len(o.protectors(rec)) > 0 }

// settleSnapshotTx 在事务收口后更新基线保留状态：
//   - 成功 / 已回滚：该单元不再有「待恢复」基线，转入历史保留（24h 起算）；
//   - 失败：保持钉住，等操作员按同一校验重试恢复（规格 §3）。
func (o *Orchestrator) settleSnapshotTx(project, txID string, state JournalState) {
	recs, err := o.snapshotRecords(project)
	if err != nil {
		return
	}
	age, _, _, _, _ := o.retention()
	now := time.Now().UTC()
	for _, rec := range recs {
		if rec.Availability != SnapshotAvailable && state != TxFailed {
			continue
		}
		changed := false
		switch state {
		case TxDone, TxRolledBack:
			// 一次验证成功的新状态取代旧的恢复基线（§3 末段）。
			if rec.TxID == txID || rec.PinnedRecovery {
				if rec.PinnedRecovery {
					rec.PinnedRecovery = false
					changed = true
				}
				if rec.ExpiresAt == nil {
					exp := now.Add(age)
					rec.ExpiresAt = &exp // 到期时刻固定，重启不改写
					changed = true
				}
			}
		case TxFailed:
			if rec.TxID == txID && !rec.PinnedRecovery {
				rec.PinnedRecovery = true
				rec.ExpiresAt = nil
				changed = true
			}
		}
		if changed {
			_ = o.saveSnapshotRecord(rec)
		}
	}
	o.applySnapshotRetention(project)
}

// reconcileSnapshotsFromJournal 在启动/运行开局对账钉住：journal 已收口而记录
// 仍钉住（崩溃在收口与落状态之间）时补齐，然后套用保留规则。
func (o *Orchestrator) reconcileSnapshotsFromJournal() {
	all, err := o.snapshotRecords("")
	if err != nil {
		return
	}
	seen := map[string]bool{}
	for _, rec := range all {
		if seen[rec.Project] {
			continue
		}
		seen[rec.Project] = true
		pending, perr := o.journal().Pending(rec.Project)
		if perr != nil {
			continue
		}
		open := map[string]bool{}
		for _, tx := range pending {
			open[tx.TxID] = true
		}
		for _, r := range all {
			if r.Project != rec.Project || !r.PinnedRecovery || r.TxID == "" || open[r.TxID] {
				continue
			}
			// journal 里该事务已收口（或已随压缩消失）：按已收口补齐保留态。
			o.settleSnapshotTx(r.Project, r.TxID, TxDone)
		}
		o.applySnapshotRetention(rec.Project)
	}
}

// applySnapshotRetention 套用 §10 的四条保留规则（清理只删载荷，记录保留）。
func (o *Orchestrator) applySnapshotRetention(project string) {
	_, maxEligible, projectBytes, operatorBytes, _ := o.retention()
	now := time.Now().UTC()
	recs, err := o.snapshotRecords(project)
	if err != nil {
		return
	}
	boot := currentBootID()
	var eligible []*snapshotRecord // 旧→新
	for _, rec := range recs {
		o.reconcilePayloadState(rec)
		if rec.Availability != SnapshotAvailable || o.isPinned(rec) {
			continue
		}
		// 规则 1：更早启动遗留的已收口历史过期。
		if rec.BootID != "" && boot != "" && rec.BootID != boot {
			o.evict(rec, EvictBoot, "eligible history from an earlier boot", "")
			continue
		}
		// 规则 2：从不再被需要起超过保留时长（到期时刻在重启后保持不变）。
		if rec.ExpiresAt != nil && now.After(*rec.ExpiresAt) {
			o.evict(rec, EvictAge, "historical retention expired", "")
			continue
		}
		if rec.ExpiresAt == nil {
			exp := now.Add(defaultSnapshotAgeHours * time.Hour)
			rec.ExpiresAt = &exp
			_ = o.saveSnapshotRecord(rec)
		}
		eligible = append([]*snapshotRecord{rec}, eligible...)
	}
	// 规则 3：每单元至多保留 maxEligible 个 eligible（从最旧开始）。
	for len(eligible) > maxEligible {
		victim := eligible[0]
		eligible = eligible[1:]
		o.evict(victim, EvictCount,
			fmt.Sprintf("only %d eligible baselines are retained per unit", maxEligible), "")
	}
	// 规则 4a：项目字节帽。
	if cap := projectBytes[project]; cap > 0 {
		used := eligibleBytes(eligible)
		for used > cap && len(eligible) > 0 {
			victim := eligible[0]
			eligible = eligible[1:]
			o.evict(victim, EvictSpace, fmt.Sprintf("project byte cap %d exceeded", cap), "project")
			used = eligibleBytes(eligible)
		}
	}
	// 规则 4b：操作员字节帽（跨单元，从最旧的 eligible 开始）。
	if operatorBytes > 0 {
		for round := 0; round < 64; round++ {
			all, aerr := o.snapshotRecords("")
			if aerr != nil {
				break
			}
			var total int64
			var victim *snapshotRecord
			for _, rec := range all {
				if rec.Availability != SnapshotAvailable || o.isPinned(rec) {
					continue
				}
				total += rec.LogicalSize
				if victim == nil || rec.CreatedAt.Before(victim.CreatedAt) {
					victim = rec
				}
			}
			if total <= operatorBytes || victim == nil {
				break
			}
			if !o.evict(victim, EvictSpace,
				fmt.Sprintf("operator byte cap %d exceeded", operatorBytes), "operator") {
				break
			}
		}
	}
}

func eligibleBytes(recs []*snapshotRecord) int64 {
	var t int64
	for _, r := range recs {
		t += r.LogicalSize
	}
	return t
}

// reconcilePayloadState 在查看/打开时对账外部删除（§9：绝不静默假装可下载）。
// 返回是否发生变更。
func (o *Orchestrator) reconcilePayloadState(rec *snapshotRecord) bool {
	if rec.Availability != SnapshotAvailable || rec.hasPayload() {
		return false
	}
	rec.Availability = SnapshotMissing
	rec.UnavailableReason = "payload removed outside Cupbearer"
	rec.UnavailableReasonCode = "snapshot_payload_unavailable"
	rec.UnavailableReasonParams = map[string]any{"availability": string(SnapshotMissing)}
	return o.saveSnapshotRecord(rec) == nil
}

// evict 释放载荷并记录原因（目录记录永不清除）。
func (o *Orchestrator) evict(rec *snapshotRecord, reason, detail, capScope string) bool {
	if rec.Availability != SnapshotAvailable {
		return false
	}
	if err := os.RemoveAll(rec.payloadDir()); err != nil {
		return false
	}
	_ = syncDir(rec.dir)
	now := time.Now().UTC()
	rec.Availability = SnapshotExpired
	rec.ExpiresAt = &now
	rec.UnavailableReason = fmt.Sprintf("retention released the baseline: %s", detail)
	rec.UnavailableReasonCode = "snapshot_payload_unavailable"
	params := map[string]any{"reason": reason, "availability": string(SnapshotExpired)}
	if capScope != "" {
		params["cap_scope"] = capScope
	}
	rec.UnavailableReasonParams = params
	rec.Audit.EvictedAt = &now
	rec.Audit.EvictedReason = reason
	rec.Audit.EvictedBytes = rec.LogicalSize
	rec.Audit.EvictedCapScope = capScope
	return o.saveSnapshotRecord(rec) == nil
}

// ---------------------------------------------------------------------------
// 目录面（契约 /api/v1/deploy/snapshots*）
// ---------------------------------------------------------------------------

// viewOf 生成对外视图（实时钉住 + 外部删除对账）。
func (o *Orchestrator) viewOf(rec *snapshotRecord) *SnapshotDetail {
	o.reconcilePayloadState(rec)
	pins := o.protectors(rec)
	summary := SnapshotSummary{
		SnapshotID: rec.SnapshotID, Project: rec.Project, Target: rec.Target,
		SourceRun: rec.SourceRun, CreatedAt: rec.CreatedAt.UTC(),
		BaselineVersion: rec.BaselineVersion, BaselineDigest: rec.BaselineDigest,
		ProtectedPaths: rec.ProtectedPaths, LogicalSize: rec.LogicalSize,
		Availability:      rec.Availability,
		DownloadAvailable: rec.Availability == SnapshotAvailable && implementedBackend(rec.Backend),
		DeleteAvailable:   rec.Availability == SnapshotAvailable && len(pins) == 0,
	}
	switch rec.Availability {
	case SnapshotDeleted:
		summary.UnavailableReason = "payload deleted by an operator"
		summary.UnavailableReasonCode = "snapshot_payload_unavailable"
		summary.UnavailableReasonParams = map[string]any{"availability": string(SnapshotDeleted)}
	case SnapshotExpired:
		summary.UnavailableReason = rec.UnavailableReason
		summary.UnavailableReasonCode = rec.UnavailableReasonCode
		summary.UnavailableReasonParams = rec.UnavailableReasonParams
		if summary.UnavailableReasonCode == "" {
			summary.UnavailableReasonCode = "snapshot_payload_unavailable"
		}
	case SnapshotMissing:
		summary.UnavailableReason = "payload removed outside Cupbearer"
		summary.UnavailableReasonCode = "snapshot_payload_unavailable"
		summary.UnavailableReasonParams = map[string]any{"availability": string(SnapshotMissing)}
	}
	if len(pins) > 0 {
		summary.ActionBlockedReason = fmt.Sprintf("snapshot is in use: %s", pins[0].RequiredFor)
		summary.ActionBlockedReasonCode = "snapshot_in_use"
	}
	return &SnapshotDetail{SnapshotSummary: summary, Backend: rec.Backend,
		Capture: rec.Capture, ProtectedBy: pins, Scope: rec.Scope,
		Restore: rec.Restore,
		Audit: SnapshotAudit{LastDownloadAt: rec.Audit.LastDownloadAt,
			LastDownloadOutcome:  rec.Audit.LastDownloadOutcome,
			LastDownloadOperator: rec.Audit.LastDownloadOperator,
			LastDeleteAt:         rec.Audit.LastDeleteAt,
			LastDeleteOutcome:    rec.Audit.LastDeleteOutcome,
			LastDeleteOperator:   rec.Audit.LastDeleteOperator,
			EvictedAt:            rec.Audit.EvictedAt,
			EvictedReason:        rec.Audit.EvictedReason}}
}

func (o *Orchestrator) snapshotRecordOf(ref SnapshotRef) (*snapshotRecord, error) {
	if strings.TrimSpace(ref.Project) == "" || strings.TrimSpace(ref.SnapshotID) == "" {
		return nil, ErrSnapshotNotFound
	}
	return o.loadSnapshotRecord(ref.Project, ref.SnapshotID)
}

// ListSnapshots 分页列出基线（契约 GET /api/v1/deploy/snapshots）。
func (o *Orchestrator) ListSnapshots(f SnapshotFilter, limit int, cursor string) ([]SnapshotSummary, string, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	if f.Availability != "" {
		switch SnapshotStatus(f.Availability) {
		case SnapshotAvailable, SnapshotExpired, SnapshotDeleted, SnapshotMissing:
		default:
			return nil, "", 0, ErrSnapshotAvail
		}
	}
	offset := 0
	if cursor != "" {
		raw, err := base64.URLEncoding.DecodeString(cursor)
		if err != nil || !strings.HasPrefix(string(raw), "o:") {
			return nil, "", 0, ErrSnapshotCursor
		}
		n, aerr := strconv.Atoi(strings.TrimPrefix(string(raw), "o:"))
		if aerr != nil || n < 0 {
			return nil, "", 0, ErrSnapshotCursor
		}
		offset = n
	}
	o.reconcileSnapshotsFromJournal()
	recs, err := o.snapshotRecords(f.Project)
	if err != nil {
		return nil, "", 0, err
	}
	matched := make([]*snapshotRecord, 0, len(recs))
	for _, rec := range recs {
		if f.Target != "" && rec.Target != f.Target {
			continue
		}
		if f.SourceRun != "" && rec.SourceRun != f.SourceRun {
			continue
		}
		if f.Availability != "" && string(rec.Availability) != f.Availability {
			continue
		}
		matched = append(matched, rec)
	}
	total := len(matched)
	if offset > total {
		return nil, "", total, ErrSnapshotCursor
	}
	end := offset + limit
	next := ""
	if end < total {
		next = base64.URLEncoding.EncodeToString([]byte("o:" + strconv.Itoa(end)))
	} else if end > total {
		end = total
	}
	out := make([]SnapshotSummary, 0, end-offset)
	for _, rec := range matched[offset:end] {
		out = append(out, o.viewOf(rec).SnapshotSummary)
	}
	return out, next, total, nil
}

// GetSnapshot 返回单快照详情（契约 GET /api/v1/deploy/snapshots/{snapshot}）。
func (o *Orchestrator) GetSnapshot(ref SnapshotRef) (*SnapshotDetail, error) {
	rec, err := o.snapshotRecordOf(ref)
	if err != nil {
		return nil, err
	}
	return o.viewOf(rec), nil
}

// DeleteSnapshot 删除载荷、保留记录（契约 DELETE：重复删除返回记录态）。
func (o *Orchestrator) DeleteSnapshot(ref SnapshotRef, operator string) (*SnapshotDetail, error) {
	rec, err := o.snapshotRecordOf(ref)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	view := o.viewOf(rec)
	if len(view.ProtectedBy) > 0 {
		rec.Audit.LastDeleteAt = &now
		rec.Audit.LastDeleteOutcome = "refused_pinned"
		rec.Audit.LastDeleteOperator = operator
		_ = o.saveSnapshotRecord(rec)
		fresh := o.viewOf(rec)
		return fresh, &SnapshotPinnedError{Detail: fresh, Reason: fresh.ProtectedBy[0].RequiredFor}
	}
	outcome := "already_absent"
	if rec.hasPayload() {
		if err := os.RemoveAll(rec.payloadDir()); err != nil {
			return nil, fmt.Errorf("remove payload: %w", err)
		}
		_ = syncDir(rec.dir)
		outcome = "deleted"
		// 操作员删除也是一次驱逐（契约 evicted_reason = manual），记录永不清除。
		rec.Audit.EvictedAt = &now
		rec.Audit.EvictedReason = EvictManual
		rec.Audit.EvictedBytes = rec.LogicalSize
		rec.Audit.EvictedCapScope = ""
	}
	rec.Availability = SnapshotDeleted
	rec.ExpiresAt = nil
	rec.PinnedRecovery = false
	rec.UnavailableReason = "payload deleted by an operator"
	rec.UnavailableReasonCode = "snapshot_payload_unavailable"
	rec.UnavailableReasonParams = map[string]any{"availability": string(SnapshotDeleted)}
	rec.Audit.LastDeleteAt = &now
	rec.Audit.LastDeleteOutcome = outcome
	rec.Audit.LastDeleteOperator = operator
	if err := o.saveSnapshotRecord(rec); err != nil {
		return nil, err
	}
	return o.viewOf(rec), nil
}

// OpenSnapshotArchive 流式导出归档（契约 GET .../download）：tar.gz 现场生成、
// 本地不保留归档文件，期间钉住快照并审计尝试与结果。
func (o *Orchestrator) OpenSnapshotArchive(ref SnapshotRef, operator string) (*SnapshotArchive, error) {
	rec, err := o.snapshotRecordOf(ref)
	if err != nil {
		return nil, err
	}
	view := o.viewOf(rec)
	if rec.Availability != SnapshotAvailable || !rec.hasPayload() {
		code := view.UnavailableReasonCode
		if code == "" {
			code = "snapshot_payload_unavailable"
		}
		return nil, &SnapshotUnavailableError{Detail: view, Availability: rec.Availability,
			Reason: view.UnavailableReason, ReasonCode: code}
	}
	if !implementedBackend(rec.Backend) {
		// 后端流不出归档是「不支持」，不是「元数据库不可达」（契约同一注册表）。
		return nil, &SnapshotUnavailableError{Detail: view, Availability: rec.Availability,
			Reason:     fmt.Sprintf("the %s backend cannot stream this baseline", rec.Backend),
			ReasonCode: "snapshot_download_unsupported"}
	}
	o.dlAcquire(rec)
	rec.Audit.LastDownloadAt = ptrNow()
	rec.Audit.LastDownloadOutcome = "started"
	rec.Audit.LastDownloadOperator = operator
	_ = o.saveSnapshotRecord(rec)
	pr, pw := io.Pipe()
	zw := gzip.NewWriter(pw)
	tw := tar.NewWriter(zw)
	go o.streamArchive(rec, pw, zw, tw)
	return &SnapshotArchive{
		Filename:    fmt.Sprintf("%s-%s.tar.gz", sanitizeUnit(rec.Project), rec.SnapshotID),
		LogicalSize: rec.LogicalSize,
		Body:        pr, rec: rec, op: operator, o: o}, nil
}

func ptrNow() *time.Time {
	t := time.Now().UTC()
	return &t
}

// streamArchive 打包 manifest.json + payload/ 为 tar.gz 流。
func (o *Orchestrator) streamArchive(rec *snapshotRecord, pw *io.PipeWriter, zw *gzip.Writer, tw *tar.Writer) {
	fail := func(err error) {
		if err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		_ = tw.Close()
		_ = zw.Close()
		_ = pw.Close()
	}
	body, merr := json.MarshalIndent(map[string]any{
		"snapshot_id":      rec.SnapshotID,
		"project":          rec.Project,
		"target":           rec.Target,
		"source_run":       rec.SourceRun,
		"created_at":       rec.CreatedAt.UTC().Format(time.RFC3339Nano),
		"baseline_version": rec.BaselineVersion,
		"baseline_digest":  rec.BaselineDigest,
		"backend":          rec.Backend,
		"consistency":      rec.Capture.Consistency,
		"protected_paths":  rec.ProtectedPaths,
		"absent_paths":     rec.Capture.AbsentPaths,
		"scope":            rec.Scope,
		"restore":          rec.Restore,
		"entries":          rec.Entries,
	}, "", "  ")
	if merr != nil {
		fail(merr)
		return
	}
	if err := tw.WriteHeader(&tar.Header{Name: "manifest.json", Mode: 0o600,
		Size: int64(len(body)), Format: tar.FormatPAX}); err != nil {
		fail(err)
		return
	}
	if _, err := tw.Write(body); err != nil {
		fail(err)
		return
	}
	payload := rec.payloadDir()
	err := filepath.WalkDir(payload, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if p == payload {
			return nil
		}
		rel, rerr := filepath.Rel(payload, p)
		if rerr != nil {
			return rerr
		}
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		name := "payload/" + filepath.ToSlash(rel)
		hdr := &tar.Header{Name: name, Mode: int64(info.Mode().Perm()), Format: tar.FormatPAX}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			link, lerr := os.Readlink(p)
			if lerr != nil {
				return lerr
			}
			hdr.Typeflag, hdr.Linkname = tar.TypeSymlink, link
			return tw.WriteHeader(hdr)
		case info.IsDir():
			hdr.Typeflag, hdr.Name = tar.TypeDir, name+"/"
			return tw.WriteHeader(hdr)
		case info.Mode().IsRegular():
			hdr.Typeflag, hdr.Size = tar.TypeReg, info.Size()
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			f, oerr := os.Open(p)
			if oerr != nil {
				return oerr
			}
			defer f.Close()
			_, cerr := io.Copy(tw, f)
			return cerr
		default:
			// 特殊文件只留在 manifest 清单里，不进归档。
			return nil
		}
	})
	fail(err)
}

func (o *Orchestrator) auditDownload(rec *snapshotRecord, operator, outcome string) {
	now := time.Now().UTC()
	rec.Audit.LastDownloadAt = &now
	rec.Audit.LastDownloadOutcome = outcome
	rec.Audit.LastDownloadOperator = operator
	_ = o.saveSnapshotRecord(rec)
}

// 下载在飞登记：单实例对目标有独占权（规格 §4.1），进程内计数即足够。
func (o *Orchestrator) dlAcquire(rec *snapshotRecord) {
	o.snapMu.Lock()
	if o.snapDownloads == nil {
		o.snapDownloads = map[string]int{}
	}
	o.snapDownloads[snapshotKey(rec)]++
	o.snapMu.Unlock()
}

func (o *Orchestrator) dlRelease(rec *snapshotRecord) {
	o.snapMu.Lock()
	key := snapshotKey(rec)
	if o.snapDownloads[key] > 1 {
		o.snapDownloads[key]--
	} else {
		delete(o.snapDownloads, key)
	}
	o.snapMu.Unlock()
}

func (o *Orchestrator) dlCount(rec *snapshotRecord) int {
	o.snapMu.Lock()
	defer o.snapMu.Unlock()
	return o.snapDownloads[snapshotKey(rec)]
}

func snapshotKey(rec *snapshotRecord) string { return rec.Project + "/" + rec.SnapshotID }

// ---------------------------------------------------------------------------
// 状态面：保留用量（契约 RetentionUsage）
// ---------------------------------------------------------------------------

// SnapshotRetentionPolicy 是生效的保留策略（契约 RetentionUsage.policy）。
// source：user = 操作员配置改写；project = 仅该单元有独立字节帽；default = 内置缺省。
type SnapshotRetentionPolicy struct {
	AgeHours         int    `json:"age_hours"`
	MaxEligibleCount int    `json:"max_eligible_count"`
	OperatorBytes    *int64 `json:"operator_bytes"`
	ProjectBytes     *int64 `json:"project_bytes"`
	Source           string `json:"source"`
}

// SnapshotRetentionCounters 是单元当前的快照开销（契约 RetentionUsage.usage）。
// physical_bytes 在后端能如实报告时给出（ordinary_dir 的拷贝＝逻辑字节）；
// available_capacity_bytes 是后端可预留的空闲容量，读不到为 null。
type SnapshotRetentionCounters struct {
	SnapshotsTotal         int    `json:"snapshots_total"`
	EligibleCount          int    `json:"eligible_count"`
	PinnedCount            int    `json:"pinned_count"`
	LogicalBytes           int64  `json:"logical_bytes"`
	PhysicalBytes          *int64 `json:"physical_bytes"`
	PinnedBytes            *int64 `json:"pinned_bytes"`
	AvailableCapacityBytes *int64 `json:"available_capacity_bytes"`
}

// SnapshotCapacityPressure 报告钉住数据挤占预留空间：此时新操作被拒绝并在此
// 呈现，而不是靠驱逐必需状态腾地方（契约 capacity_pressure）。
type SnapshotCapacityPressure struct {
	Reporting    bool           `json:"reporting"`
	Reason       string         `json:"reason,omitempty"`
	ReasonCode   string         `json:"reason_code,omitempty"`
	ReasonParams map[string]any `json:"reason_params,omitempty"`
}

// SnapshotEviction 是一条已实施的驱逐记录（契约 RetentionUsage.evictions，新→旧）。
type SnapshotEviction struct {
	SnapshotID    string    `json:"snapshot_id"`
	EvictedAt     time.Time `json:"evicted_at"`
	Reason        string    `json:"reason"`
	ReleasedBytes *int64    `json:"released_bytes,omitempty"`
	CapScope      string    `json:"cap_scope,omitempty"`
}

// SnapshotRetentionUsage 是每部署单元的保留用量（契约 RetentionUsage）。
type SnapshotRetentionUsage struct {
	Project          string                    `json:"project"`
	Target           string                    `json:"target,omitempty"`
	Policy           SnapshotRetentionPolicy   `json:"policy"`
	Usage            SnapshotRetentionCounters `json:"usage"`
	CapacityPressure *SnapshotCapacityPressure `json:"capacity_pressure,omitempty"`
	Evictions        []SnapshotEviction        `json:"evictions,omitempty"`
}

// RetentionUsage 汇总目录里的每单元保留用量（进 /api/v1/deploy/status）。
func (o *Orchestrator) RetentionUsage() []SnapshotRetentionUsage {
	age, maxEligible, projectBytes, operatorBytes, baseSource := o.retention()
	all, err := o.snapshotRecords("")
	if err != nil {
		return nil
	}
	var capacity *int64
	if free, ferr := freeBytes(o.snapshotsDir()); ferr == nil && free >= 0 {
		capacity = &free
	}
	out := make([]SnapshotRetentionUsage, 0, len(all))
	index := map[string]int{}
	for _, rec := range all {
		i, ok := index[rec.Project]
		if !ok {
			source := baseSource
			if source == "default" {
				if _, capped := projectBytes[rec.Project]; capped {
					source = "project"
				}
			}
			policy := SnapshotRetentionPolicy{Source: source,
				AgeHours: int(age.Hours()), MaxEligibleCount: maxEligible}
			if operatorBytes > 0 {
				policy.OperatorBytes = &operatorBytes
			}
			if capped := projectBytes[rec.Project]; capped > 0 {
				policy.ProjectBytes = &capped
			}
			out = append(out, SnapshotRetentionUsage{
				Project: rec.Project, Target: rec.Target, Policy: policy})
			i = len(out) - 1
			index[rec.Project] = i
		}
		u := &out[i]
		if rec.Target != "" {
			u.Target = rec.Target
		}
		u.Usage.SnapshotsTotal++
		if rec.Audit.EvictedAt != nil {
			// 驱逐记录永久保留：用量面按新→旧上报近期已实施的驱逐。
			u.Evictions = append(u.Evictions, snapshotEvictionOf(rec))
		}
		if rec.Availability != SnapshotAvailable {
			continue // 已释放载荷的记录不再占空间
		}
		u.Usage.LogicalBytes += rec.LogicalSize
		if implementedBackend(rec.Backend) {
			phys := rec.LogicalSize
			u.Usage.PhysicalBytes = addPtr(u.Usage.PhysicalBytes, phys)
		}
		if o.isPinned(rec) {
			u.Usage.PinnedCount++
			u.Usage.PinnedBytes = addPtr(u.Usage.PinnedBytes, rec.LogicalSize)
		} else {
			u.Usage.EligibleCount++
		}
	}
	var operatorEligible, operatorPinned int64
	for i := range out {
		u := &out[i]
		u.Usage.AvailableCapacityBytes = capacity
		operatorEligible += eligibleOf(u)
		operatorPinned += derefI64(u.Usage.PinnedBytes)
		pinned := derefI64(u.Usage.PinnedBytes)
		if capped := u.Policy.ProjectBytes; capped != nil && *capped > 0 && pinned > *capped {
			// 钉住数据本身就超帽：驱逐 eligible 也腾不出空间，报容量压力。
			u.CapacityPressure = pressureFor("project", *capped, pinned)
		}
		sortEvictions(u.Evictions)
		if len(u.Evictions) > maxReportedEvictions {
			u.Evictions = u.Evictions[:maxReportedEvictions]
		}
	}
	if operatorBytes > 0 && operatorPinned+operatorEligible > operatorBytes && operatorPinned > operatorBytes {
		for i := range out {
			if out[i].CapacityPressure == nil {
				out[i].CapacityPressure = pressureFor("operator", operatorBytes, operatorPinned)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Project < out[j].Project })
	return out
}

// maxReportedEvictions 是每个单元上报的近期驱逐条数上限。
const maxReportedEvictions = 20

func snapshotEvictionOf(rec *snapshotRecord) SnapshotEviction {
	ev := SnapshotEviction{SnapshotID: rec.SnapshotID, EvictedAt: rec.Audit.EvictedAt.UTC(),
		Reason: rec.Audit.EvictedReason, CapScope: rec.Audit.EvictedCapScope}
	if rec.Audit.EvictedBytes > 0 {
		bytes := rec.Audit.EvictedBytes
		ev.ReleasedBytes = &bytes
	}
	return ev
}

func sortEvictions(evs []SnapshotEviction) {
	sort.SliceStable(evs, func(i, j int) bool { return evs[i].EvictedAt.After(evs[j].EvictedAt) })
}

func pressureFor(scope string, capBytes, pinnedBytes int64) *SnapshotCapacityPressure {
	return &SnapshotCapacityPressure{Reporting: true,
		Reason: fmt.Sprintf("pinned baselines (%d bytes) already exceed the %s byte cap (%d bytes); "+
			"nothing further can be reserved without releasing required state", pinnedBytes, scope, capBytes),
		ReasonCode: "retention_capacity_exceeded",
		ReasonParams: map[string]any{"cap_scope": scope, "cap_bytes": capBytes,
			"pinned_bytes": pinnedBytes}}
}

func eligibleOf(u *SnapshotRetentionUsage) int64 {
	return u.Usage.LogicalBytes - derefI64(u.Usage.PinnedBytes)
}

func derefI64(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

func addPtr(cur *int64, delta int64) *int64 {
	sum := derefI64(cur) + delta
	return &sum
}
