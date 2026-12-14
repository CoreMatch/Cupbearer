// legacy 迁移器（规格 §5 / 契约 1.19.0 layout=legacy_releases_current）：
// 仍处 releases/ + current 软链布局的旧单元只做状态检视，常规更新在任何写入
// 之前被冻结，直到一次显式迁移验证通过。迁移绝不自动触发，只有一个显式入口。
//
// 五段（每单元一次，可重入）：
//
//	detect   判定布局、读在位 current 目标与实际可执行文件、枚举盘上版本；
//	plan     给出逐单元计划：迁往的稳定路径、要收录进 Cupbearer 存储历史的
//	         在位版本与合格历史版本、声明的受保护路径、以及任何阻断原因；
//	freeze   登记冻结记录（in-flight 记录本身即冻结标记，运行面按布局门拒绝）；
//	flatten  把当前版本字节同卷原子落到 <runtime_dir>/<binary>，重配启动引用
//	         指向稳定路径，旧 current/releases 原样保留（验证前旧启动目标必须
//	         仍然可用）；
//	verify   重启 + 健康判定 + 回读在位文件摘要与 exe 实况 + 确认回滚目标；
//	unfreeze 验证通过后清退 releases/ 与 current（历史已收进 Cupbearer 存储，
//	         回滚继续可用），布局判定随之变为 flat_runtime_dir。
//
// 任何一步失败：记录留在 failed，旧启动目标不动，常规更新继续冻结——绝不
// 半迁移状态。数据与配置一律保留；清退只删已确认属于旧布局的目录/软链。
package orchestrator

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"HA-Cupbearer/internal/manifest"
)

// CodeLayoutMigrationRequired 是「常规更新被布局冻结」的稳定码（与
// MC-Contract/docs/api/error-codes.md 的 layout_* 组同清单）。
const CodeLayoutMigrationRequired = "layout_migration_required"

// MigrationState 是迁移记录状态。
type MigrationState string

const (
	MigrationPlanned   MigrationState = "planned"
	MigrationFrozen    MigrationState = "frozen"
	MigrationFlattened MigrationState = "flattened"
	MigrationVerifying MigrationState = "verifying"
	MigrationVerified  MigrationState = "verified"
	MigrationFailed    MigrationState = "failed"
)

// MigrationBlocker 是一条迁移阻断（不是失败：单元仍可检视，只是不能迁）。
type MigrationBlocker struct {
	Reason       string         `json:"reason"`
	ReasonCode   string         `json:"reason_code"`
	ReasonParams map[string]any `json:"reason_params,omitempty"`
}

// MigrationPlanView 是显式迁移前的逐单元计划（契约 1.19.0 §5）。
type MigrationPlanView struct {
	Project          string               `json:"project"`
	Target           string               `json:"target"`
	RuntimeDir       string               `json:"runtime_dir"`
	Layout           RuntimeDirLayout     `json:"layout"`
	Migratable       bool                 `json:"migratable"`
	SourceVersion    string               `json:"source_version,omitempty"`
	SourceExecutable string               `json:"source_executable,omitempty"`
	SourceSHA256     string               `json:"source_sha256,omitempty"`
	BinaryPath       string               `json:"binary_path"`
	Releases         []string             `json:"releases,omitempty"`
	RecordedReleases []string             `json:"recorded_releases,omitempty"`
	ProtectedPaths   []string             `json:"protected_paths,omitempty"`
	Steps            []string             `json:"steps"`
	Blockers         []MigrationBlocker   `json:"blockers,omitempty"`
	Preflight        *StorageBackendBlock `json:"preflight,omitempty"`
}

// StorageBackendBlock 汇总迁移落平要用的后端能力结论（同一份探测口径）。
type StorageBackendBlock struct {
	Backend    string `json:"backend"`
	SameVolume bool   `json:"same_volume"`
	Atomic     bool   `json:"atomic_rename"`
}

// MigrationRecord 是一次迁移的落盘记录（Cupbearer 存储目录，绝不在单元内）。
type MigrationRecord struct {
	MigrationID      string           `json:"migration_id"`
	Project          string           `json:"project"`
	Target           string           `json:"target"`
	State            MigrationState   `json:"state"`
	Frozen           bool             `json:"frozen"`
	LayoutBefore     RuntimeDirLayout `json:"layout_before"`
	LayoutAfter      RuntimeDirLayout `json:"layout_after,omitempty"`
	RuntimeDir       string           `json:"runtime_dir"`
	SourceVersion    string           `json:"source_version,omitempty"`
	SourceExecutable string           `json:"source_executable,omitempty"`
	SourceSHA256     string           `json:"source_sha256,omitempty"`
	BinaryPath       string           `json:"binary_path"`
	RecordedReleases []string         `json:"recorded_releases,omitempty"`
	RollbackTarget   string           `json:"rollback_target,omitempty"`
	RemovedPaths     []string         `json:"removed_paths,omitempty"`
	TxID             string           `json:"tx_id,omitempty"`
	SnapshotID       string           `json:"snapshot_id,omitempty"`
	Steps            []StepRecord     `json:"steps,omitempty"`
	Reason           string           `json:"reason,omitempty"`
	ReasonCode       string           `json:"reason_code,omitempty"`
	ReasonParams     map[string]any   `json:"reason_params,omitempty"`
	StartedAt        time.Time        `json:"started_at"`
	UpdatedAt        time.Time        `json:"updated_at"`
	FinishedAt       *time.Time       `json:"finished_at,omitempty"`
}

func (o *Orchestrator) migrationPath(project string) string {
	return o.bmDir("migrations", sanitizeUnit(project), "record.json")
}

// loadMigrationRecord 读取该单元最近一次（或正在进行的）迁移记录。
func (o *Orchestrator) loadMigrationRecord(project string) (*MigrationRecord, error) {
	data, err := os.ReadFile(o.migrationPath(project))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var rec MigrationRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func (o *Orchestrator) saveMigrationRecord(rec *MigrationRecord) error {
	if err := os.MkdirAll(filepath.Dir(o.migrationPath(rec.Project)), 0o755); err != nil {
		return err
	}
	rec.UpdatedAt = time.Now().UTC()
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(o.migrationPath(rec.Project), data)
}

// Migrations 返回全部迁移记录（状态面视图，按项目名排序）。
func (o *Orchestrator) Migrations() []MigrationRecord {
	dir := o.bmDir("migrations")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []MigrationRecord
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		rec, err := o.loadMigrationRecord(e.Name())
		if err != nil || rec == nil {
			continue
		}
		out = append(out, *rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Project < out[j].Project })
	return out
}

// layoutFrozen 报告该单元的常规更新是否被布局冻结（规格 §5：legacy 单元在
// 显式迁移验证之前只可检视）。已验证的迁移把布局判为 flat，门自动解除。
func (o *Orchestrator) layoutFrozen(eff effective) bool { return eff.isLegacyLayout() }

// layoutRefusal 给出冻结的结构化拒绝口径（运行/回滚与 preflight 同一份）。
func layoutRefusal(m *manifest.Manifest, eff effective) (string, map[string]any, string) {
	params := map[string]any{
		"project": m.Project,
		"layout":  string(eff.layout),
		"path":    eff.root,
	}
	detail := fmt.Sprintf("runtime dir %s still uses the legacy releases/current layout: "+
		"regular updates are frozen until an explicit migration verifies", eff.root)
	return CodeLayoutMigrationRequired, params, detail
}

// manifestFor 按项目名取已载入并通过校验的清单。
func (o *Orchestrator) manifestFor(project string) (*manifest.Manifest, error) {
	ms, rep := o.Load()
	if project == "" {
		return nil, errors.New("project is required")
	}
	for _, m := range ms {
		if m.Project != project {
			continue
		}
		if rep != nil && !rep.OK() {
			for _, e := range rep.Errors {
				if strings.Contains(e, project) {
					return nil, fmt.Errorf("manifest for %s failed validation: %s", project, e)
				}
			}
		}
		return m, nil
	}
	return nil, fmt.Errorf("no manifest declares project %s", project)
}

// MigrationPlan 给出某单元的显式迁移计划；只读，不做任何改动。
func (o *Orchestrator) MigrationPlan(project string) (*MigrationPlanView, error) {
	m, err := o.manifestFor(project)
	if err != nil {
		return nil, err
	}
	return o.migrationPlan(m), nil
}

func (o *Orchestrator) migrationPlan(m *manifest.Manifest) *MigrationPlanView {
	eff := o.effective(m)
	plan := &MigrationPlanView{
		Project:    m.Project,
		Target:     deploymentTarget(),
		RuntimeDir: eff.root,
		Layout:     eff.layout,
		BinaryPath: flatExePath(m, eff),
		Steps:      []string{"detect", "plan", "freeze", "flatten", "verify", "unfreeze"},
	}
	if eff.layout == LayoutFlatRuntimeDir {
		plan.Migratable = false
		plan.Blockers = append(plan.Blockers, MigrationBlocker{
			Reason:     "runtime dir already follows the flat layout",
			ReasonCode: "already_flat",
		})
		return plan
	}
	backend := o.backendFor(m, eff)
	plan.Preflight = &StorageBackendBlock{Backend: backend}
	if dev, derr := statfsDev(eff.root); derr == nil {
		if storeDev, serr := statfsDev(o.store.Dir()); serr == nil {
			plan.Preflight.SameVolume = dev == storeDev
		}
	}
	plan.Preflight.Atomic = plan.Preflight.SameVolume

	// 在位版本与可执行文件实况。
	plan.SourceVersion = readActiveVersion(eff.root)
	releases, rerr := listReleases(eff.root)
	if rerr != nil {
		plan.Blockers = append(plan.Blockers, MigrationBlocker{
			Reason: "releases dir unreadable: " + rerr.Error(), ReasonCode: "releases_unreadable",
		})
	}
	plan.Releases = releases
	if plan.SourceVersion == "" {
		// current 缺失或悬空：没有可迁移的在位版本，只能按声明重新部署。
		plan.Blockers = append(plan.Blockers, MigrationBlocker{
			Reason:     "current link does not resolve to a version directory",
			ReasonCode: "no_active_version",
			ReasonParams: map[string]any{
				"path": currentLink(eff.root), "layout": string(eff.layout),
			},
		})
		return plan
	}
	src := filepath.Join(releaseDir(eff.root, plan.SourceVersion), filepath.Base(m.Baremetal.Install.BinaryName))
	if _, err := os.Stat(src); err != nil {
		plan.Blockers = append(plan.Blockers, MigrationBlocker{
			Reason:       "live executable of the active version is not readable: " + err.Error(),
			ReasonCode:   "source_executable_missing",
			ReasonParams: map[string]any{"path": src},
		})
		return plan
	}
	plan.SourceExecutable = src
	if sha, herr := hashFileOnDisk(src); herr == nil {
		plan.SourceSHA256 = sha
	} else {
		plan.Blockers = append(plan.Blockers, MigrationBlocker{
			Reason:     "live executable digest unreadable: " + herr.Error(),
			ReasonCode: "source_unreadable", ReasonParams: map[string]any{"path": src},
		})
	}
	// 收录进 Cupbearer 存储历史的版本：在位版本 + 其余仍保有字节的版本。
	plan.RecordedReleases = append(plan.RecordedReleases, plan.SourceVersion)
	for _, v := range releases {
		if v == plan.SourceVersion {
			continue
		}
		if _, err := os.Stat(filepath.Join(releaseDir(eff.root, v), filepath.Base(m.Baremetal.Install.BinaryName))); err == nil {
			plan.RecordedReleases = append(plan.RecordedReleases, v)
		}
	}
	if paths, _, perr := o.protectedDeclaration(m, eff); perr == nil {
		plan.ProtectedPaths = paths
	} else {
		plan.Blockers = append(plan.Blockers, MigrationBlocker{
			Reason: "protected declaration invalid: " + perr.Error(), ReasonCode: "protected_declaration",
		})
	}
	if existing, err := os.Lstat(plan.BinaryPath); err == nil && !existing.Mode().IsRegular() {
		plan.Blockers = append(plan.Blockers, MigrationBlocker{
			Reason:       "stable executable path is occupied by a non-regular file",
			ReasonCode:   "target_path_occupied",
			ReasonParams: map[string]any{"path": plan.BinaryPath},
		})
	}
	if rec, lerr := o.loadMigrationRecord(m.Project); lerr == nil && rec != nil &&
		rec.State != MigrationVerified && rec.State != MigrationFailed {
		plan.Blockers = append(plan.Blockers, MigrationBlocker{
			Reason:       "a migration is already in flight (" + string(rec.State) + ")",
			ReasonCode:   "migration_in_flight",
			ReasonParams: map[string]any{"migration_id": rec.MigrationID},
		})
	}
	if o.windowOpen(m, time.Now()) {
		if pending, _ := o.journal().Pending(m.Project); pending != nil {
			plan.Blockers = append(plan.Blockers, MigrationBlocker{
				Reason:     "a transaction for this unit is still in flight",
				ReasonCode: "journal_in_flight",
			})
		}
	}
	plan.Migratable = len(plan.Blockers) == 0
	return plan
}

// alreadyRunningFromStablePath 判定本进程是否就是被迁单元、且已经从稳定路径
// 运行。自迁（编排器迁自己）时守卫强重启会杀掉发起请求的进程本身，复验跑不到
// verified；一旦有人工外部重启把进程带到平面路径，重跑迁移就该承认现状、跳过
// 重启，而不是再自杀一次。判定保守：两侧解析软链后必须同一路径——非自迁单元
// （本进程是编排器，BinaryPath 属于别的服务）不可能相等，自然照旧走重启。
func alreadyRunningFromStablePath(binaryPath string) bool {
	if binaryPath == "" {
		return false
	}
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	// 落平步骤把新字节 rename 到稳定路径后，内核可能在 /proc/self/exe 末尾
	// 标注 " (deleted)"（在位 inode 已被替换，进程还在跑旧 inode）；剥掉标注
	// 才比得出"本进程就是从稳定路径启动的"这一事实。
	exe = strings.TrimSuffix(exe, " (deleted)")
	return sameRealPath(exe, binaryPath)
}

// MigrateLegacy 是显式迁移的唯一入口（per-target）：dryRun 只出计划。
// 幂等：已验证的单元重跑直接返回既有记录，不重复改动。
func (o *Orchestrator) MigrateLegacy(ctx context.Context, project string, dryRun bool) (*MigrationRecord, error) {
	m, err := o.manifestFor(project)
	if err != nil {
		return nil, err
	}
	eff := o.effective(m)
	if eff.layout == LayoutFlatRuntimeDir {
		if rec, lerr := o.loadMigrationRecord(m.Project); lerr == nil && rec != nil {
			return rec, nil
		}
		return nil, fmt.Errorf("project %s already uses the flat runtime layout; nothing to migrate", project)
	}
	plan := o.migrationPlan(m)
	if !plan.Migratable {
		return nil, &ErrMigrationBlocked{Plan: plan}
	}
	if dryRun {
		return &MigrationRecord{
			MigrationID: "migration-plan-" + shortSHA(plan.SourceSHA256), Project: m.Project, Target: plan.Target,
			State: MigrationPlanned, Frozen: true, LayoutBefore: eff.layout, RuntimeDir: eff.root,
			SourceVersion: plan.SourceVersion, SourceExecutable: plan.SourceExecutable,
			SourceSHA256: plan.SourceSHA256, BinaryPath: plan.BinaryPath,
			RecordedReleases: plan.RecordedReleases, Steps: nil,
			Reason: "dry run: plan only, nothing was changed", ReasonCode: "dry_run",
			StartedAt: time.Now().UTC(),
		}, nil
	}
	if !o.windowOpen(m, time.Now()) {
		return nil, fmt.Errorf("project %s: orchestration window is closed; migration refused", project)
	}

	rec := &MigrationRecord{
		MigrationID: newMigrationID(), Project: m.Project, Target: plan.Target,
		State: MigrationPlanned, Frozen: true, LayoutBefore: eff.layout, RuntimeDir: eff.root,
		SourceVersion: plan.SourceVersion, SourceExecutable: plan.SourceExecutable,
		SourceSHA256: plan.SourceSHA256, BinaryPath: plan.BinaryPath,
		RecordedReleases: plan.RecordedReleases,
		StartedAt:        time.Now().UTC(),
	}
	rec.TxID = "tx-" + rec.MigrationID
	addStep := func(name string, err error, detail string) bool {
		step := StepRecord{Name: name, OK: err == nil, Detail: detail}
		if err != nil {
			step.Detail = fmt.Sprintf("%s: %v", name, err)
			applyErrorDetail(&step, err)
		}
		rec.Steps = append(rec.Steps, step)
		return err == nil
	}
	fail := func(err error, code, reason string) (*MigrationRecord, error) {
		rec.State = MigrationFailed
		rec.Frozen = true // 验证未通过：常规更新继续冻结，旧启动目标保持可用。
		rec.Reason = reason
		rec.ReasonCode = code
		rec.ReasonParams = map[string]any{"project": m.Project, "path": eff.root}
		now := time.Now().UTC()
		rec.FinishedAt = &now
		_ = o.saveMigrationRecord(rec)
		return rec, err
	}

	// journal：迁移是一个独立事务（Op=migrate），崩溃后可据记录重入。
	tx, jerr := o.journal().BeginTx(JournalEntry{TxID: rec.TxID, RunID: rec.MigrationID,
		Project: m.Project, Op: JournalMigrate, Unit: m.Project, Root: eff.root,
		Executable: filepath.Base(m.Baremetal.Install.BinaryName),
		Layout:     string(LayoutFlatRuntimeDir), Backend: o.backendFor(m, eff),
		Version: plan.SourceVersion})
	if !addStep("journal", jerr, "open migration journal") {
		return fail(fmt.Errorf("migration journal unavailable: %w", jerr), "journal_unavailable",
			"the transaction journal could not be opened")
	}
	closeTx := func(state JournalState, detail string) {
		if err := tx.Close(state, detail); err != nil {
			rec.Steps = append(rec.Steps, StepRecord{Name: "journal-close", Detail: err.Error()})
		}
	}
	if err := o.saveMigrationRecord(rec); err != nil {
		closeTx(TxFailed, err.Error())
		return fail(err, "record_unwritable", "the frozen migration record could not be persisted")
	}
	rec.State = MigrationFrozen

	// 1. 收录历史：在位版本与其余版本字节复制进 Cupbearer 存储目录。
	recorded, rerr := o.recordLegacyReleases(m, eff, plan.RecordedReleases, tx.Step)
	if !addStep("record-history", rerr,
		fmt.Sprintf("record %d release(s) into cupbearer storage history", len(recorded))) {
		closeTx(TxFailed, rerr.Error())
		return fail(rerr, "history_record_failed", "historical release bytes could not be recorded")
	}

	// 2. 快照：迁移同样先捕获受保护路径基线（规格 §3/§9）。
	snap := o.captureSnapshotTx(m, eff, tx, "migrate:"+rec.MigrationID, plan.SourceVersion,
		plan.SourceVersion, "migration")
	rec.SnapshotID = snap.ID
	if !addStep("snapshot", snap.Err, snap.detailLine()) {
		closeTx(TxFailed, snap.detailLine())
		return fail(snap.Err, "snapshot_failed", "the protected baseline could not be captured")
	}

	// 3. 落平：稳定路径写入同版本字节（同卷暂存 + 原子 rename），旧
	//    current/releases 原样保留，验证前旧启动目标必须仍然可用。
	rec.State = MigrationFlattened
	_ = o.saveMigrationRecord(rec)
	if err := o.flattenExecutable(rec.SourceExecutable, rec.BinaryPath, rec.TxID); err != nil {
		addStep("flatten", err, "atomic rename into the stable path")
		closeTx(TxFailed, err.Error())
		return fail(err, "flatten_failed", "the stable executable path could not be created")
	}
	if !addStep("flatten", nil, rec.BinaryPath+" (same-volume rename, legacy link kept until verify)") {
		return nil, errors.New("unreachable")
	}
	ptr := activePointer{Active: plan.SourceVersion, RunID: rec.MigrationID,
		Executable: filepath.Base(m.Baremetal.Install.BinaryName)}
	preferred := ""
	if ptr, perr := o.loadPointer(m.Project); perr == nil {
		preferred = ptr.Previous
	}
	if prev := legacyPreviousVersion(plan.Releases, plan.SourceVersion, preferred); prev != "" {
		ptr.Previous = prev
		rec.RollbackTarget = prev
	}
	if err := o.savePointer(m.Project, ptr); err != nil {
		addStep("activate-pointer", err, "persist the flat active pointer")
		closeTx(TxFailed, err.Error())
		return fail(err, "pointer_unwritable", "the active pointer could not be persisted")
	}
	addStep("activate-pointer", nil, "active "+plan.SourceVersion+", rollback "+orNone(ptr.Previous))

	// 4. 重配启动引用：脚本 / 面板指向稳定路径（扁平形态）。旧 current 仍在，
	//    重配失败时旧启动目标依旧可用，单元退回「冻结但可检视」。
	flatEff := eff
	flatEff.layout = LayoutFlatRuntimeDir
	if eff.panelProject == "" {
		drift, serr := o.upsertScript(ctx, m, flatEff)
		if !addStep("ensure-script", serr, fmt.Sprintf("repoint the launch unit (drift=%v)", drift)) {
			closeTx(TxFailed, serr.Error())
			return fail(serr, "launch_reconfig_failed", "the process manager could not be repointed")
		}
	} else if spec, ok := o.cfg.Orchestration.PanelGuard.Provision[m.Project]; ok {
		_, gerr := o.guard.EnsureProject(ctx, eff.panelProject, rec.BinaryPath, spec.Port, spec.Domains, false)
		if !addStep("ensure-panel", gerr, "repoint the panel unit to the stable path") {
			closeTx(TxFailed, gerr.Error())
			return fail(gerr, "launch_reconfig_failed", "the panel unit could not be repointed")
		}
	} else {
		addStep("ensure-panel", nil, "skipped (panel guard owns the launcher)")
	}

	// 5. 验证：重启 + 健康 + 在位摘要 + 回滚目标。验证失败绝不解除冻结。
	rec.State = MigrationVerifying
	_ = o.saveMigrationRecord(rec)
	if alreadyRunningFromStablePath(rec.BinaryPath) {
		// 自迁单元已由外部重启落到稳定路径：再发一次守卫强重启只会杀掉正在
		// 做复验的自己，复验永远跑不到 verified。这一步承认现状即可。
		addStep("restart", nil, "self unit already running from the stable path (external restart detected); skipping guard restart")
	} else if _, rerr := o.restartBaremetal(ctx, rec.MigrationID, m, flatEff, rec.SourceSHA256); !addStep("restart", rerr,
		"restart through the stable path") {
		closeTx(TxFailed, rerr.Error())
		return fail(rerr, "restart_failed", "the service did not start from the stable path")
	}
	if herr := o.probeUntilHealthy(ctx, m, eff.healthPort); !addStep("health", herr,
		"health probe after migration") {
		closeTx(TxFailed, herr.Error())
		return fail(herr, "health_failed", "the migrated unit did not become healthy")
	}
	if sha, derr := hashFileOnDisk(rec.BinaryPath); derr != nil || sha != rec.SourceSHA256 {
		err := fmt.Errorf("stable path digest %s != recorded %s", shortSHA(sha), shortSHA(rec.SourceSHA256))
		addStep("verify-bytes", err, "read back the stable executable")
		closeTx(TxFailed, err.Error())
		return fail(err, "readback_mismatch", "the stable executable does not match the recorded bytes")
	}
	addStep("verify-bytes", nil, "digest "+shortSHA(rec.SourceSHA256)+
		", rollback target "+orNone(rec.RollbackTarget))
	if rec.RollbackTarget == "" && len(recorded) < 2 {
		// 没有可回滚的上一版本不是失败，但必须如实记在计划里。
		rec.Steps = append(rec.Steps, StepRecord{Name: "rollback-target",
			Detail: "no previous version retained; rollback needs a fresh deploy"})
	}

	// 6. 解除冻结并清退旧布局文件：只删已确认属于旧布局的 current 与 releases。
	if removed, cerr := o.clearLegacyLayout(eff.root); cerr != nil {
		addStep("clear-legacy", cerr, "obsolete layout files remain; unit is still verified")
	} else if len(removed) > 0 {
		rec.RemovedPaths = removed
		addStep("clear-legacy", nil, fmt.Sprintf("removed %d obsolete layout entr(ies)", len(removed)))
	}
	now := time.Now().UTC()
	rec.State = MigrationVerified
	rec.Frozen = false
	rec.LayoutAfter = detectLayout(eff.root)
	rec.FinishedAt = &now
	rec.Reason, rec.ReasonCode, rec.ReasonParams = "", "", nil
	if err := o.saveMigrationRecord(rec); err != nil {
		closeTx(TxFailed, err.Error())
		return fail(err, "record_unwritable", "the verified migration record could not be persisted")
	}
	closeTx(TxDone, "legacy layout migrated to "+rec.BinaryPath)
	return rec, nil
}

// ErrMigrationBlocked 携带不可迁移的计划（server 层映射为 409）。
type ErrMigrationBlocked struct {
	Plan *MigrationPlanView
}

func (e *ErrMigrationBlocked) Error() string {
	if len(e.Plan.Blockers) == 0 {
		return "migration blocked"
	}
	parts := make([]string, 0, len(e.Plan.Blockers))
	for _, b := range e.Plan.Blockers {
		parts = append(parts, b.ReasonCode+": "+b.Reason)
	}
	return "migration blocked: " + strings.Join(parts, "; ")
}

// recordLegacyReleases 把旧布局里的版本字节与记录复制进 Cupbearer 存储目录
// （历史外置：清退 releases/ 之后回滚仍然可用）。
func (o *Orchestrator) recordLegacyReleases(m *manifest.Manifest, eff effective, versions []string,
	step func(name string, state JournalState, detail string) error) ([]string, error) {
	bin := filepath.Base(m.Baremetal.Install.BinaryName)
	var done []string
	for _, v := range versions {
		src := filepath.Join(releaseDir(eff.root, v), bin)
		info, err := os.Stat(src)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return done, err
		}
		sha, err := hashFileOnDisk(src)
		if err != nil {
			return done, err
		}
		relDir := o.storageReleaseDir(m.Project, v)
		if err := os.MkdirAll(relDir, 0o755); err != nil {
			return done, err
		}
		dst := filepath.Join(relDir, bin)
		if _, err := os.Stat(dst); err != nil {
			if err := copyFileBytes(src, dst, 0o755); err != nil {
				return done, err
			}
		}
		if err := o.saveReleaseRecord(m.Project, releaseRecord{Version: v, SHA256: sha,
			Size: info.Size(), Source: string(m.Baremetal.Artifact.Source)}); err != nil {
			return done, err
		}
		done = append(done, v)
		if step != nil {
			_ = step("record-release:"+v, StepDone, sha)
		}
	}
	if len(done) == 0 {
		return done, errors.New("no release bytes are readable in the legacy layout")
	}
	if len(done) != len(versions) {
		return done, fmt.Errorf("only %d of %d legacy release(s) recorded; refusing to clear the old layout",
			len(done), len(versions))
	}
	return done, nil
}

// flattenExecutable 同卷暂存 + 原子 rename 落稳定路径（§11 边界：字节来源
// 是已验收的在位版本，不是新的交付物）。
func (o *Orchestrator) flattenExecutable(src, dst, txID string) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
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
		_ = os.Remove(tmp)
		return err
	}
	if err := dstF.Sync(); err != nil {
		dstF.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := dstF.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncDir(dir)
}

// legacyPreviousVersion 选一个回滚目标：优先用 Cupbearer 自己记录的上一版本
// （迁移前它可能来自更早的部署），否则退回盘上版本清单里紧邻在位版本的那个
// （listReleases 按修改时间由新到旧排序，即部署先后顺序）。
func legacyPreviousVersion(releases []string, active, preferred string) string {
	if preferred != "" && preferred != active && containsStr(releases, preferred) {
		return preferred
	}
	idx := -1
	for i, v := range releases {
		if v == active {
			idx = i
			break
		}
	}
	if idx < 0 || idx+1 >= len(releases) {
		return ""
	}
	return releases[idx+1]
}

// clearLegacyLayout 只清退已确认属于旧布局的条目（current 软链与 releases/）。
func (o *Orchestrator) clearLegacyLayout(root string) ([]string, error) {
	var removed []string
	var errs []string
	if st, err := os.Lstat(currentLink(root)); err == nil && st.Mode()&os.ModeSymlink != 0 {
		if rerr := os.Remove(currentLink(root)); rerr != nil {
			errs = append(errs, rerr.Error())
		} else {
			removed = append(removed, "current")
		}
	}
	if info, err := os.Stat(filepath.Join(root, "releases")); err == nil && info.IsDir() {
		if rerr := os.RemoveAll(filepath.Join(root, "releases")); rerr != nil {
			errs = append(errs, rerr.Error())
		} else {
			removed = append(removed, "releases")
		}
	}
	if len(errs) > 0 {
		return removed, errors.New(strings.Join(errs, "; "))
	}
	return removed, nil
}

func newMigrationID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("migration-%d", time.Now().UnixNano())
	}
	return "migration-" + hex.EncodeToString(buf)
}

// checkLayoutFace 把布局冻结如实反映到 preflight（阻断，不是失败）。回滚是
// 恢复动作而非「常规更新」（规格 §5），legacy 软链回滚仍然可用，因此只在
// deploy 作用域上报阻断。
func (o *Orchestrator) checkLayoutFace(m *manifest.Manifest, eff effective, mode string, report *PreflightReport) {
	if eff.layout != LayoutLegacyReleasesCurrent || mode == "rollback" {
		return
	}
	code, params, detail := layoutRefusal(m, eff)
	report.add(CheckResult{Project: m.Project, Name: "layout_migration", Level: LevelBlocker,
		OK: false, Detail: detail, DetailCode: code, DetailParams: params})
}
