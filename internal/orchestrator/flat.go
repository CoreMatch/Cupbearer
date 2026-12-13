// 扁平布局部署/回滚事务（契约 1.19.0 / 规格 §4、§5）：
// 交付物以 <install_root>/<unit>/<binary> 常规文件在位，服务启动直接引用；
// Cupbearer 的 release 字节、激活指针、journal、快照全部位于 Cupbearer 存储
// 目录。激活 = 同目录临时文件 + fsync + rename，失败前 current 语义保持
// （在位文件在 rename 成功前不变）。legacy 单元不受影响，走旧流水线。
package orchestrator

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"HA-Cupbearer/internal/artifact"
	"HA-Cupbearer/internal/config"
	"HA-Cupbearer/internal/manifest"
)

// stageFunc 匹配 artifact.Stage / artifact.StageImmutable / grail selected.Stage。
type stageFunc = func(ctx context.Context, m *manifest.Manifest, destDir string, creds *config.Credentials) (artifact.StageResult, error)

// flatTxID 事务号：运行号 + 单元名（同运行多单元天然区分）。
func flatTxID(runID, project string) string { return runID + "-" + sanitizeUnit(project) }

// sha256Ref 把取包结果里的裸十六进制摘要写成契约形态 sha256:<64hex>；
// 空摘要（本轮未取字节）保持空，由 omitempty 省略掉。
func sha256Ref(sum string) string {
	if sum == "" || strings.HasPrefix(sum, "sha256:") {
		return sum
	}
	return "sha256:" + sum
}

// fileSize 返回文件字节数，读不到（文件不存在等）记 0。
func fileSize(path string) int64 {
	if info, err := os.Stat(path); err == nil {
		return info.Size()
	}
	return 0
}

// artifactSpecKey 给出产物声明的可比较身份（ArtifactSpec 含 map 字段不能直接
// ==，这里按在册字段拼键）。
func artifactSpecKey(a manifest.ArtifactSpec) string {
	return strings.Join([]string{a.Source, a.Unit, a.LocalPath,
		a.Release.Repo, a.Release.Tag, a.Release.Asset, a.Release.ChecksumAsset,
		a.Grail.BaseURL, a.Grail.Project, a.Grail.Channel, a.Grail.Version, a.Grail.Platform}, "\x00")
}

// companionVersion 给出附属条目的版本标记（契约里 version 属 required）：优先它
// 自己声明的上游版本（grail 显式版本 / ci_release tag）；都没声明（local_path
// 交付）时随本轮主单元的 release 版本上报——附属字节本就落进同一个 release 目录，
// 比留空更如实。
func companionVersion(spec manifest.ArtifactSpec, deployVersion string) string {
	if spec.Grail.Version != "" {
		return spec.Grail.Version
	}
	if spec.Release.Tag != "" {
		return spec.Release.Tag
	}
	// 附属条目自己没声明版本（local_path 交付）：随主单元这条 release 的版本上报，
	// 契约的 required version 不留空。
	return deployVersion
}

// stageToStorage 复用既有取包链路，把交付字节与版本记录写入 Cupbearer
// 存储目录（运行时目录之外，字节所有权分离）。
func (o *Orchestrator) stageToStorage(ctx context.Context, m *manifest.Manifest, relDir, version string, stage stageFunc, source string) (artifact.StageResult, error) {
	st, err := stage(ctx, m, relDir, o.creds)
	if err != nil {
		return st, err
	}
	rec := releaseRecord{Version: version, SHA256: st.SHA256, Source: source}
	if info, serr := os.Stat(filepath.Join(relDir, filepath.Base(m.Baremetal.Install.BinaryName))); serr == nil {
		rec.Size = info.Size()
	}
	if rerr := o.saveReleaseRecord(m.Project, rec); rerr != nil {
		return st, fmt.Errorf("record stored release: %w", rerr)
	}
	return st, nil
}

// verifyFlatRuntimeDir 校验/准备单元运行时目录（§2 边界模型）：常规目录
// （绝非软链）、Cupbearer 可写、与存储 staging 同卷（rename 原子性前提）、
// 磁盘余量足够双份字节。
func verifyFlatRuntimeDir(root, srcFile string) error {
	info, err := os.Lstat(root)
	switch {
	case err != nil && !os.IsNotExist(err):
		return fmt.Errorf("inspect runtime dir: %w", err)
	case err == nil && info.Mode()&os.ModeSymlink != 0:
		return fmt.Errorf("runtime dir %s must not be a symlink", root)
	case err == nil && !info.IsDir():
		return fmt.Errorf("runtime dir %s is not a directory", root)
	case err != nil:
		if mkErr := os.MkdirAll(root, 0o755); mkErr != nil {
			return fmt.Errorf("create runtime dir: %w", mkErr)
		}
	}
	probe := filepath.Join(root, ".cupbearer-probe")
	if werr := os.WriteFile(probe, nil, 0o600); werr != nil {
		return fmt.Errorf("runtime dir not writable by cupbearer: %w", werr)
	}
	_ = os.Remove(probe)
	free, ferr := freeBytes(root)
	if ferr != nil {
		return fmt.Errorf("disk probe failed: %w", ferr)
	}
	if srcInfo, serr := os.Stat(srcFile); serr == nil {
		if need := srcInfo.Size()*2 + 16*1024*1024; free < need {
			return fmt.Errorf("insufficient free space on runtime volume: %d < %d bytes", free, need)
		}
	}
	if srcFile != "" {
		same, verr := sameVolume(root, filepath.Dir(srcFile))
		if verr != nil {
			return fmt.Errorf("same-volume probe failed: %w", verr)
		}
		if !same {
			return fmt.Errorf("staging bytes and runtime dir are on different volumes; atomic rename activation unavailable (ordinary_dir backend)")
		}
	}
	return nil
}

// deployFlat 是扁平布局的完整部署事务：journal 全程落盘，崩溃可对账。
func (o *Orchestrator) deployFlat(ctx context.Context, run *Run, m *manifest.Manifest, eff effective, res *ProjectResult,
	deployVersion string, stage stageFunc) {
	addStep := func(name string, err error, detail string) bool {
		step := StepRecord{Name: name, OK: err == nil, Detail: detail}
		if err != nil {
			step.Detail = fmt.Sprintf("%s: %v", name, err)
			applyErrorDetail(&step, err)
		}
		res.Steps = append(res.Steps, step)
		return err == nil
	}

	bin := filepath.Base(m.Baremetal.Install.BinaryName)
	root := eff.root
	installed := filepath.Join(root, bin)
	txID := flatTxID(run.ID, m.Project)
	backend := o.backendFor(m, eff)
	tx, jerr := o.journal().BeginTx(JournalEntry{TxID: txID, RunID: run.ID, Project: m.Project,
		Op: JournalApply, Unit: m.Project, Root: root, Executable: bin,
		Layout: string(LayoutFlatRuntimeDir), Backend: backend, Version: deployVersion})
	if jerr != nil {
		addStep("journal", jerr, "open deploy journal")
		res.Outcome = OutcomeFailed
		res.Detail = "deploy journal unavailable: " + jerr.Error()
		return
	}
	txOpen := true
	closeTx := func(state JournalState, detail string) {
		if !txOpen {
			return
		}
		txOpen = false
		if err := tx.Close(state, detail); err != nil {
			res.Steps = append(res.Steps, StepRecord{Name: "journal-close", Detail: err.Error()})
		}
		// 收口即更新基线保留态：成功/已回滚 → 转入历史保留（一次验证成功的新
		// 状态取代旧的待恢复基线）；失败 → 钉住待操作员按同一校验重试恢复。
		o.settleSnapshotTx(m.Project, txID, state)
	}
	// merge_before_restart：立即合并登记在部署事务收口之后执行（同单元在飞事务
	// 未收口时绝不并发改动受保护状态），槽位指向 run.merge_jobs 里的那条视图。
	var immediateMerge *mergeJobRecord
	mergedSlot := -1
	// 任何早退路径都必须收口事务（不静默）。
	defer func() {
		if txOpen {
			switch res.Outcome {
			case OutcomeDeployed, OutcomeUpToDate:
				closeTx(TxDone, res.Detail)
			case OutcomeRestarting:
				closeTx(TxDone, "self restart")
			case OutcomeRolledBack:
				closeTx(TxRolledBack, res.Detail)
			default:
				closeTx(TxFailed, res.Detail)
			}
		}
		if immediateMerge == nil || res.Outcome != OutcomeDeployed || !o.windowOpen(m, time.Now()) {
			return
		}
		o.beginWindow(m.Project)
		mErr := o.mergeJobOnce(m, immediateMerge, time.Now())
		o.endWindow(m.Project)
		switch {
		case mErr != nil && mErr != mergeHalt:
			res.MergeOutcome = MergeOutcomeFailed
			addStep("merge_state", mErr, "merge before restart failed")
		case immediateMerge.State == MergeMerged:
			res.MergeOutcome = MergeOutcomeMerged
		default:
			res.MergeOutcome = MergeOutcomeDeferred
		}
		if mergedSlot >= 0 && mergedSlot < len(run.MergeJobs) {
			run.MergeJobs[mergedSlot] = immediateMerge.MergeJob
		}
	}()

	// 运行记录登记后端与事务标识（§11：in-flight run 记录 backend+identifiers）。
	run.Backend = backend
	run.TxID = txID
	res.RuntimeDir = root
	res.Layout = string(LayoutFlatRuntimeDir)

	activeBefore := o.flatActiveVersion(m, eff)
	tx.entry.PrevVer = activeBefore

	// 1. 产物：交付字节落 Cupbearer 存储目录（绝不进单元运行时目录）。
	relDir := o.storageReleaseDir(m.Project, deployVersion)
	staged, err := o.stageToStorage(ctx, m, relDir, deployVersion, stage, m.Baremetal.Artifact.Source)
	if !addStep("artifact", err, fmt.Sprintf("stage %s into cupbearer storage (sha256 %s, changed=%v)",
		m.Baremetal.Artifact.Source, shortSHA(staged.SHA256), staged.Changed)) {
		res.Outcome = OutcomeFailed
		res.Detail = "artifact stage failed"
		return
	}
	srcFile := filepath.Join(relDir, bin)
	// 本轮交付的产物引用（契约 1.19.0 baremetal.artifacts[]）：主单元在前，
	// 附属单元按声明顺序跟随。只有激活成功才写进结果——「本轮没有交付新字节」
	// 的运行（up-to-date）保持空。
	artifactRefs := []ArtifactDeliveryRef{{
		Service:    m.Project,
		Version:    deployVersion,
		Source:     m.Baremetal.Artifact.Source,
		Platform:   m.Baremetal.Artifact.Grail.Platform,
		Digest:     sha256Ref(staged.SHA256),
		SizeBytes:  fileSize(srcFile),
		RuntimeDir: root,
		BinaryPath: exePath(m, eff),
		Channel:    m.Baremetal.Artifact.Grail.Channel,
	}}

	// 1b. 附属单元产物：与主可执行文件同批落进同一个存储侧 release 目录，文件名
	// 按声明推导（见 ArtifactSpec.StageName）。只声明 baremetal.artifact 的清单
	// 在这里一次都不进——单产物路径逐字节不变。附属单元复用主单元的取包链路，
	// 但不参与激活与守卫：契约没有在册的逐单元启动字段，被启动的可执行文件仍
	// 只有主单元。
	for _, spec := range m.Baremetal.Artifacts {
		if artifactSpecKey(spec) == artifactSpecKey(m.Baremetal.Artifact) {
			continue // 归一化后数组首个即主单元声明
		}
		name := spec.StageName()
		if name == "" || name == bin {
			continue
		}
		cres, cErr := stage(ctx, m.ForArtifactUnit(spec, name), relDir, o.creds)
		if !addStep("artifact:"+name, cErr, fmt.Sprintf("stage %s companion artifact into cupbearer storage (sha256 %s)",
			spec.Source, shortSHA(cres.SHA256))) {
			res.Outcome = OutcomeFailed
			res.Detail = "companion artifact stage failed"
			return
		}
		unit := spec.Unit
		if unit == "" {
			unit = name
		}
		artifactRefs = append(artifactRefs, ArtifactDeliveryRef{
			Service:   m.Project,
			Unit:      unit,
			Version:   companionVersion(spec, deployVersion),
			Source:    spec.Source,
			Platform:  spec.Grail.Platform,
			Digest:    sha256Ref(cres.SHA256),
			SizeBytes: fileSize(filepath.Join(relDir, name)),
			Channel:   spec.Grail.Channel,
		})
	}

	// 1.5 共享数据目录：与旧路径同语义，声明时幂等确保存在。
	if shared := m.Baremetal.Install.SharedData; shared != "" {
		sharedDir := filepath.Join(root, shared)
		err = os.MkdirAll(sharedDir, 0o755)
		if !addStep("ensure-shared", err, sharedDir) {
			res.Outcome = OutcomeFailed
			res.Detail = "shared data dir creation failed"
			return
		}
	}

	// 2. 文件更新动作：在存储侧 release 目录执行——hooks 的写入点已迁出
	//    单元目录（§4 末段），失败时 current 字节尚未变化。
	stepsBeforeHooks := len(res.Steps)
	if err = o.runAfterFileUpdate(ctx, m, relDir, deployVersion, staged.SHA256, staged.Changed, res); err != nil {
		if len(res.Steps) == stepsBeforeHooks {
			addStep("after-file-update", err, "run file update actions")
		}
		res.Outcome = OutcomeFailed
		res.Detail = "file update action failed before activation: " + o.redactHookOutput(err.Error())
		return
	}

	// 3. 快照：替换前捕获受保护路径基线（规格 §3/§9）。基线建不起来就阻断
	//    激活——不静默降级为「无快照部署」；快照字节存 Cupbearer 存储目录。
	snap := o.captureSnapshotTx(m, eff, tx, "deploy:"+run.ID, deployVersion, activeBefore, "manual")
	res.SnapshotID = snap.ID
	res.SnapshotStatus = string(snap.Status)
	res.ProtectedPaths = snap.ProtectedPaths
	if snap.ID != "" {
		run.SnapshotIDs = append(run.SnapshotIDs, snap.ID)
	}
	if !addStep("snapshot", snap.Err, snap.detailLine()) {
		res.Outcome = OutcomeFailed
		res.Detail = "snapshot capture failed: " + snap.Err.Error()
		return
	}

	// 3.5 验收封存（规格 §10）：声明了暂存状态的新版本，先把它复制进
	//     Cupbearer 合并库（运行时目录之外的隔离状态目录），封存不依赖激活
	//     成功；合并任务在健康/冒烟验收通过后登记。
	var sealedState *acceptedStateRecord
	if m.DeclaresStagedState() {
		sealedState, err = o.sealAcceptedState(m, eff, tx, run.ID, deployVersion,
			stagedStateRel(m), snap.ID, time.Now())
		if !addStep("merge_state", err, fmt.Sprintf("seal accepted state (project %s, version %s)", m.Project, deployVersion)) {
			res.Outcome = OutcomeFailed
			res.Detail = "sealing the accepted state failed"
			return
		}
	}

	// 4. verify_unit：运行时目录边界 + 同卷 + 磁盘余量。
	if err := verifyFlatRuntimeDir(root, srcFile); !addStep("verify-unit", err, "runtime dir "+root) {
		res.Outcome = OutcomeFailed
		res.Detail = "runtime dir verification failed"
		return
	}

	// 5. activate：同卷原子 rename。失败时清理失败产物（临时文件），
	//    在位文件保持旧字节（current 语义保持）。
	_ = tx.Step("activate", StepStarted, "rename into "+installed)
	err = atomicInstallFile(srcFile, installed, txID)
	if err == nil {
		err = func() error {
			if sha, herr := hashFileOnDisk(installed); herr != nil {
				return herr
			} else if sha != staged.SHA256 {
				return fmt.Errorf("installed digest mismatch after rename: %s != %s", shortSHA(sha), shortSHA(staged.SHA256))
			}
			return nil
		}()
	}
	if err != nil {
		_ = tx.Step("activate", StepFailed, err.Error())
		addStep("activate", err, fmt.Sprintf("atomic rename (previous: %s)", orNone(activeBefore)))
		res.Outcome = OutcomeFailed
		res.Detail = "activation failed; current bytes preserved"
		return
	}
	_ = tx.Step("activate", StepDone, "")
	if !addStep("activate", nil, fmt.Sprintf("%s -> %s (same-volume rename, previous %s)",
		bin, "installed", orNone(activeBefore))) {
		return
	}

	// 激活指针 + 版本落账（Cupbearer 自有状态）。
	previous := activeBefore
	if previous == deployVersion {
		if old, perr := o.loadPointer(m.Project); perr == nil && old.Active == deployVersion {
			previous = old.Previous
		} else {
			previous = ""
		}
	}
	ptr := activePointer{Active: deployVersion, Previous: previous, RunID: run.ID, Executable: bin}
	if err := o.savePointer(m.Project, ptr); err != nil {
		addStep("activate", err, "persist active pointer")
		res.Outcome = OutcomeFailed
		res.Detail = "active pointer write failed after rename"
		return
	}
	res.ActiveVersion = deployVersion

	// 6. 脚本 / 面板：启动引用 ./<binary>（不再有 ./current/）。
	var scriptDrift bool
	var createdPanelID int
	if eff.panelProject == "" {
		scriptDrift, err = o.upsertScript(ctx, m, eff)
		if !addStep("ensure-script", err, fmt.Sprintf("upsert %s (drift=%v)", m.Project, scriptDrift)) {
			res.Outcome = OutcomeFailed
			res.Detail = "tinyvisor script upsert failed"
			o.autoRollbackFlat(ctx, run.ID, m, eff, res, tx, activeBefore)
			return
		}
	} else if spec, ok := o.cfg.Orchestration.PanelGuard.Provision[m.Project]; ok {
		env, provisionErr := o.guard.EnsureProject(ctx, eff.panelProject, exePath(m, eff), spec.Port, spec.Domains, false)
		detail := "register native Go project"
		if provisionErr == nil {
			if id, ok := env.IntField("panel_id"); ok {
				detail = fmt.Sprintf("native Go project (panel id %d)", id)
				if env.Data["action"] == "created" {
					createdPanelID = id
				}
			}
		}
		if !addStep("panel-provision", provisionErr, detail) {
			res.Outcome = OutcomeFailed
			res.Detail = "panel project provisioning failed"
			o.autoRollbackFlat(ctx, run.ID, m, eff, res, tx, activeBefore)
			return
		}
		scriptDrift = env.Data["action"] == "created"
	} else {
		addStep("ensure-script", nil, "skipped (panel guard owns the launcher)")
	}

	rollbackFailedDeploy := func() {
		if createdPanelID != 0 && activeBefore == "" && !o.runAutoRollbackDisabled() {
			_, err := o.guard.RemoveProject(ctx, eff.panelProject, exePath(m, eff), createdPanelID)
			addStep("panel-remove-failed-first-deploy", err, "remove the newly created project and preserve its files")
			if err == nil {
				res.ActiveVersion = ""
			}
			return
		}
		o.autoRollbackFlat(ctx, run.ID, m, eff, res, tx, activeBefore)
	}

	// 7. 激活判定：在位版本未变 + 无漂移 + 字节未变 + 已健康 → 零动作。
	healthyBefore := o.probeOnce(ctx, m, eff.healthPort) == nil
	linkChanged := activeBefore != deployVersion
	if !linkChanged && !scriptDrift && !staged.Changed && healthyBefore {
		res.Outcome = OutcomeUpToDate
		res.Detail = "version active, script aligned, health ok: no action"
		res.MergeOutcome = MergeOutcomeNotApplicable
		o.recordStoragePrune(res, m, deployVersion, ptr.Previous)
		return
	}

	// 自更新：本进程即被重启服务，就地收尾（与旧路径同语义）。
	if o.isSelfProject(m, eff) {
		if sealedState != nil {
			// 旧进程不做验收，不建任务：封存留在合并库，下次运行对账重建。
			res.MergeOutcome = MergeOutcomeSkipped
		}
		o.recordStoragePrune(res, m, deployVersion, ptr.Previous)
		o.finishSelfRestart(ctx, run, m, eff, res, "", staged.SHA256)
		return
	}

	restart := o.restartBaremetal
	if eff.panelProject != "" && scriptDrift {
		restart = o.ensurePanelRunning
	}
	detail, rerr := restart(ctx, run.ID, m, eff, staged.SHA256)
	if !addStep("restart", rerr, detail) {
		res.Outcome = OutcomeFailed
		res.Detail = "restart failed"
		rollbackFailedDeploy()
		return
	}
	if err := o.probeUntilHealthy(ctx, m, eff.healthPort); !addStep("health", err, "probe until healthy") {
		res.Outcome = OutcomeFailed
		res.Detail = "health check failed after restart"
		rollbackFailedDeploy()
		return
	}
	if len(m.Facts.Smoke) > 0 {
		err := o.runSmoke(ctx, m, eff.healthPort)
		if !addStep("smoke", err, fmt.Sprintf("%d smoke check(s)", len(m.Facts.Smoke))) {
			res.Outcome = OutcomeFailed
			res.Detail = "smoke verification failed after health"
			rollbackFailedDeploy()
			return
		}
	}

	// 8. 延迟合并登记（规格 §10）：验收通过后才建任务，每任务独立期限；
	//    merge_before_restart 只在维护窗口可用时立即合并，否则按期等待。
	if sealedState != nil {
		job, jerr := o.planMergeJob(m, sealedState, snap.ID, time.Now())
		if jerr != nil {
			addStep("merge_job", jerr, "record the deferred merge job")
			res.Outcome = OutcomeFailed
			res.Detail = "merge job could not be made durable"
			return
		}
		res.MergeJobIDs = append(res.MergeJobIDs, job.JobID)
		run.MergeJobs = append(run.MergeJobs, job.MergeJob)
		switch {
		case m.Baremetal.Merge.BeforeRestart && o.windowOpen(m, time.Now()):
			// 结论先记 deferred（等不到收口就交给后续对账），事务收口后由 defer 改写。
			immediateMerge, mergedSlot = job, len(run.MergeJobs)-1
			res.MergeOutcome = MergeOutcomeDeferred
		default:
			res.MergeOutcome = MergeOutcomeAccepted
		}
	} else {
		res.MergeOutcome = MergeOutcomeNotApplicable
	}

	o.recordStoragePrune(res, m, deployVersion, ptr.Previous)
	// 多产物才上报：单产物运行的结果 JSON 与契约 1.19.0 之前逐字节一致。
	if len(artifactRefs) > 1 {
		res.Artifacts = artifactRefs
	}
	res.Outcome = OutcomeDeployed
	res.Detail = fmt.Sprintf("version %s active and healthy (flat runtime dir)", deployVersion)
}

// rollbackFlatManaged 是显式回滚运行在扁平布局下的等价实现：先捕获快照，
// 再用存储保留字节同卷 rename 换回目标版本，重启并验证，收尾同 legacy。
func (o *Orchestrator) rollbackFlatManaged(run *Run, m *manifest.Manifest, eff effective, res *ProjectResult, target string, cascade bool) {
	ctx := context.Background()
	bin := filepath.Base(m.Baremetal.Install.BinaryName)
	txID := flatTxID(run.ID, m.Project+"-rb")
	activeBefore := o.flatActiveVersion(m, eff)
	backend := o.backendFor(m, eff)
	tx, jerr := o.journal().BeginTx(JournalEntry{TxID: txID, RunID: run.ID, Project: m.Project,
		Op: JournalRollback, Unit: m.Project, Root: eff.root, Executable: bin,
		Layout: string(LayoutFlatRuntimeDir), Backend: backend,
		Version: target, PrevVer: activeBefore})
	if jerr != nil {
		res.Outcome = OutcomeFailed
		res.Detail = "open rollback journal: " + jerr.Error()
		res.FinishedAt = time.Now()
		run.Results[m.Project] = res
		o.finishRollbackRun(run)
		return
	}
	run.Backend = backend
	run.TxID = txID
	res.RuntimeDir = eff.root
	res.Layout = string(LayoutFlatRuntimeDir)
	txOpen := true
	closeTx := func(state JournalState, detail string) {
		if txOpen {
			txOpen = false
			_ = tx.Close(state, detail)
			o.settleSnapshotTx(m.Project, txID, state)
		}
	}
	defer func() {
		if txOpen {
			if res.Outcome == OutcomeRolledBack {
				closeTx(TxRolledBack, res.Detail)
			} else {
				closeTx(TxFailed, res.Detail)
			}
		}
	}()

	// 回滚前先捕获受保护状态（替换前捕获原则对回滚同样成立）。
	snap := o.captureSnapshotTx(m, eff, tx, "rollback:"+run.ID, target, activeBefore, "manual")
	res.SnapshotID = snap.ID
	res.SnapshotStatus = string(snap.Status)
	res.ProtectedPaths = snap.ProtectedPaths
	if snap.ID != "" {
		run.SnapshotIDs = append(run.SnapshotIDs, snap.ID)
	}
	res.Steps = append(res.Steps, StepRecord{Name: "snapshot", OK: snap.Err == nil, Detail: snap.detailLine()})
	if snap.Err != nil {
		res.Outcome = OutcomeFailed
		res.Detail = "snapshot capture failed before rollback: " + snap.Err.Error()
		res.FinishedAt = time.Now()
		run.Results[m.Project] = res
		o.finishRollbackRun(run)
		return
	}

	_ = tx.Step("restore", StepStarted, "restore "+target)
	err := o.restoreFlatRelease(ctx, run.ID, m, eff, tx, activeBefore, target)
	if err != nil {
		_ = tx.Step("restore", StepFailed, err.Error())
		res.Steps = append(res.Steps, StepRecord{Name: "restore", Detail: err.Error()})
		res.Outcome = OutcomeFailed
		res.Detail = "restore failed: " + err.Error()
		res.FinishedAt = time.Now()
		run.Results[m.Project] = res
		o.finishRollbackRun(run)
		return
	}
	_ = tx.Step("restore", StepDone, target)
	res.Steps = append(res.Steps, StepRecord{Name: "restore", OK: true,
		Detail: fmt.Sprintf("same-volume rename: %s -> %s", orNone(activeBefore), target)})
	res.ActiveVersion = target

	if o.isSelfProject(m, eff) {
		o.recordStoragePrune(res, m, target, activeBefore)
		closeTx(TxRolledBack, "self restart")
		o.finishSelfRestart(ctx, run, m, eff, res, target, "")
		return
	}

	detail, err := o.restartBaremetal(ctx, run.ID, m, eff, "")
	if err != nil {
		res.Outcome = OutcomeFailed
		res.Detail = "restart failed after rollback: " + err.Error()
	} else {
		res.Steps = append(res.Steps, StepRecord{Name: "restart", OK: true, Detail: detail})
		if err := o.probeUntilHealthy(ctx, m, eff.healthPort); err != nil {
			res.Outcome = OutcomeFailed
			res.Detail = "health check failed after rollback: " + err.Error()
		} else {
			res.Steps = append(res.Steps, StepRecord{Name: "health", OK: true, Detail: "healthy after rollback"})
			if len(m.Facts.Smoke) > 0 {
				if err := o.runSmoke(ctx, m, eff.healthPort); err != nil {
					res.Outcome = OutcomeFailed
					res.Detail = fmt.Sprintf("rolled back %s -> %s, healthy, but smoke failed: %v", orNone(activeBefore), target, err)
				} else {
					res.Steps = append(res.Steps, StepRecord{Name: "smoke", OK: true,
						Detail: fmt.Sprintf("%d smoke check(s) passed after rollback", len(m.Facts.Smoke))})
				}
			}
		}
	}
	if res.Outcome == OutcomeFailed {
		res.FinishedAt = time.Now()
		run.Results[m.Project] = res
		o.finishRollbackRun(run)
		return
	}
	o.recordStoragePrune(res, m, target, activeBefore)
	res.Outcome = OutcomeRolledBack
	res.Detail = fmt.Sprintf("rolled back %s -> %s, healthy (flat runtime dir)", orNone(activeBefore), target)
	res.FinishedAt = time.Now()
	closeTx(TxRolledBack, res.Detail)
	run.Results[m.Project] = res
	if cascade {
		ms, _ := o.Load()
		byProject := indexByProject(ms)
		for _, depName := range run.Order[1:] {
			dep, ok := byProject[depName]
			if !ok {
				continue
			}
			depRes := o.restartDependentAny(ctx, dep)
			run.Results[depName] = depRes
			_ = o.store.SaveRun(run)
		}
	}
	o.finishRollbackRun(run)
}

// autoRollbackFlat 把在位文件原子换回上一个版本的存储字节并重启验证。
func (o *Orchestrator) autoRollbackFlat(ctx context.Context, runID string, m *manifest.Manifest, eff effective,
	res *ProjectResult, tx *txHandle, activeBefore string) {
	if o.runAutoRollbackDisabled() {
		return
	}
	target := activeBefore
	if target == "" {
		for _, name := range o.listStorageReleases(m.Project) {
			if name != res.ActiveVersion {
				target = name
				break
			}
		}
	}
	if target == "" {
		res.Detail += "; auto-rollback skipped: no previous release bytes in cupbearer storage"
		return
	}
	if err := o.restoreFlatRelease(ctx, runID, m, eff, tx, res.ActiveVersion, target); err != nil {
		res.Detail += "; auto-rollback restore failed: " + err.Error()
		return
	}
	res.ActiveVersion = target
	res.Detail += fmt.Sprintf("; auto-rolled back to %s", target)
	res.Steps = append(res.Steps, StepRecord{Name: "auto-rollback", OK: true, Detail: "restored " + target + " via same-volume rename"})
	if detail, err := o.restartBaremetal(ctx, runID+"/auto-rollback", m, eff, ""); err != nil {
		res.Detail += "; auto-rollback restart failed (" + detail + "): " + err.Error()
		return
	}
	err := o.probeUntilHealthy(ctx, m, eff.healthPort)
	if err == nil && len(m.Facts.Smoke) != 0 {
		err = o.runSmoke(ctx, m, eff.healthPort)
	}
	step := StepRecord{Name: "auto-rollback-verify", OK: err == nil, Detail: "previous release passed health and smoke checks"}
	if err != nil {
		step.Detail = err.Error()
		res.Detail += "; restored release failed verification"
	}
	res.Steps = append(res.Steps, step)
	if err == nil {
		res.Outcome = OutcomeRolledBack
	}
}

// restoreFlatRelease 用存储里保留的目标版本字节原子替换在位文件并落指针。
func (o *Orchestrator) restoreFlatRelease(ctx context.Context, runID string, m *manifest.Manifest, eff effective,
	tx *txHandle, from, target string) error {
	bin := filepath.Base(m.Baremetal.Install.BinaryName)
	srcFile := filepath.Join(o.storageReleaseDir(m.Project, target), bin)
	if _, err := os.Stat(srcFile); err != nil {
		return fmt.Errorf("previous release bytes not found in cupbearer storage: %w", err)
	}
	txID := flatTxID(runID, m.Project)
	if tx != nil {
		_ = tx.Step("restore", StepStarted, "restore "+target)
	}
	if err := atomicInstallFile(srcFile, filepath.Join(eff.root, bin), txID); err != nil {
		if tx != nil {
			_ = tx.Step("restore", StepFailed, err.Error())
		}
		return err
	}
	if tx != nil {
		_ = tx.Step("restore", StepDone, target)
	}
	if sha, err := hashFileOnDisk(srcFile); err == nil {
		if rec, rerr := o.loadReleaseRecord(m.Project, target); rerr == nil && rec.SHA256 != sha {
			return fmt.Errorf("restored bytes do not match recorded digest of %s", target)
		}
	}
	return o.savePointer(m.Project, activePointer{Active: target, Previous: from, RunID: runID, Executable: bin})
}
