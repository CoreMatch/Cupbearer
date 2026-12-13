package orchestrator

// 延迟合并面测试（规格 §10）：间隔优先级、验收封存、独立期限、按状态顺序
// 执行、生产写入保留、漂移阻断、失败保留任务、崩溃重建、窗口门控与钉住。

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"HA-Cupbearer/internal/manifest"
	"HA-Cupbearer/internal/models"
)

// mergeEnv 给出一个声明了受保护路径与暂存状态目录的扁平托管单元。
func mergeEnv(t *testing.T) (*Orchestrator, *manifest.Manifest, string) {
	t.Helper()
	o, m, root, _ := newManagedHookEnv(t, "exit 0\n")
	mustMkdir(t, root)
	m.Baremetal.StateRoot = "data"
	m.Baremetal.ProtectedPaths = []string{"config"}
	m.Baremetal.Merge.StagedState = "incoming"
	return o, m, root
}

// beginApplyTx 开一个模拟部署事务（reconcile 依据它的收口态判断验收是否成立）。
func beginApplyTx(t *testing.T, o *Orchestrator, m *manifest.Manifest, txID, version string) *txHandle {
	t.Helper()
	tx, err := o.journal().BeginTx(JournalEntry{TxID: txID, Project: m.Project,
		Op: JournalApply, Version: version, State: StepStarted, Step: "stage"})
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

// sealFor 封存一个暂存状态（staged 下按受保护路径布好的树）。
func sealFor(t *testing.T, o *Orchestrator, m *manifest.Manifest, tx *txHandle,
	runID, version, snapshotID string, at time.Time) *acceptedStateRecord {
	t.Helper()
	sealed, err := o.sealAcceptedState(m, o.effective(m), tx, runID, version,
		stagedStateRel(m), snapshotID, at)
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

// ---------------------------------------------------------------- 间隔优先级

func TestMergeIntervalPrecedence(t *testing.T) {
	o, m, _ := mergeEnv(t)
	base := o.cfg.Orchestration.Merge
	cases := []struct {
		name       string
		cfg        models.MergeConfig
		projectSec int
		wantSec    int
		wantSource MergeIntervalSource
	}{
		{"five day fallback", models.MergeConfig{}, 0, defaultMergeIntervalSeconds, MergeIntervalDefault},
		{"operator baseline", models.MergeConfig{IntervalSeconds: 3600}, 0, 3600, MergeIntervalUser},
		{"longer project extends", models.MergeConfig{IntervalSeconds: 3600}, 7200, 7200, MergeIntervalProject},
		{"shorter project ignored", models.MergeConfig{IntervalSeconds: 3600}, 1800, 3600, MergeIntervalUser},
		{"shorter allowed", models.MergeConfig{IntervalSeconds: 3600, AllowShorterProjects: true}, 1800, 1800, MergeIntervalProject},
		{"project only", models.MergeConfig{}, 7200, 7200, MergeIntervalProject},
		{"per target override", models.MergeConfig{IntervalSeconds: 3600, Targets: map[string]int{"svc-a": 600}}, 0, 600, MergeIntervalUser},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o.cfg.Orchestration.Merge = tc.cfg
			m.Baremetal.Merge.DelaySeconds = tc.projectSec
			view := o.resolveMergeInterval(m)
			if view.IntervalSeconds != tc.wantSec || view.IntervalSource != tc.wantSource {
				t.Fatalf("interval = %ds/%s, want %ds/%s",
					view.IntervalSeconds, view.IntervalSource, tc.wantSec, tc.wantSource)
			}
			if view.DefaultSeconds != defaultMergeIntervalSeconds {
				t.Fatalf("default_seconds = %d", view.DefaultSeconds)
			}
		})
	}
	o.cfg.Orchestration.Merge = base
}

// ---------------------------------------------------------------- 封存 + 建单 + 到期执行

func TestMergeSealPlanRunOnce(t *testing.T) {
	o, m, root := mergeEnv(t)
	o.cfg.Orchestration.Merge = models.MergeConfig{IntervalSeconds: 3600}
	// 基线：正式状态 config/app.conf = base。
	writeUnitFile(t, root, "config/app.conf", "base")
	writeUnitFile(t, root, "incoming/config/app.conf", "accepted-v2")
	baseline := mustCapture(t, o, m, "tx-base", "1.0.0", TxDone)

	tx := beginApplyTx(t, o, m, "tx-seal", "2.0.0")
	sealed := sealFor(t, o, m, tx, "run-1", "2.0.0", baseline.SnapshotID, time.Now())
	if err := tx.Close(TxDone, "done"); err != nil {
		t.Fatal(err)
	}
	// 封存落在 Cupbearer 合并库（运行时目录之外）。
	if _, err := os.Stat(filepath.Join(o.mergeStatesDir(m.Project), sealed.StateID, "tree", "config")); err != nil {
		t.Fatalf("sealed tree missing: %v", err)
	}
	// 首次合并之前的正式状态身份 = 最近基线快照指纹合成的 st_ 身份（账本口径）。
	if sealed.TxID != "tx-seal" || sealed.ParentStateID != stateIDOf(baseline.BaselineDigest) {
		t.Fatalf("sealed record fields: %+v, want parent %s", sealed, stateIDOf(baseline.BaselineDigest))
	}

	job, err := o.planMergeJob(m, sealed, baseline.SnapshotID, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !job.Deadline.Equal(job.AcceptanceTime.Add(time.Hour)) {
		t.Fatalf("deadline = %v, want acceptance+1h (%v)", job.Deadline, job.AcceptanceTime)
	}
	if job.State != MergeScheduled || len(job.PinnedSnapshotIDs) != 1 ||
		job.PinnedSnapshotIDs[0] != baseline.SnapshotID {
		t.Fatalf("fresh job: %+v", job)
	}
	if len(o.pendingMergeJobIDs(m.Project)) != 1 {
		t.Fatalf("pending ids must list the job")
	}

	// 未到期：不动。
	if ran := o.RunDueMerges([]*manifest.Manifest{m}, job.Deadline.Add(-time.Minute)); len(ran) != 0 {
		t.Fatalf("must not run before deadline: %+v", ran)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "config", "app.conf")); string(got) == "accepted-v2" {
		t.Fatal("state must stay untouched before the deadline")
	}
	// 到期：合并执行，正式身份前移。
	ran := o.RunDueMerges([]*manifest.Manifest{m}, job.Deadline.Add(time.Minute))
	if len(ran) != 1 || ran[0].State != MergeMerged {
		t.Fatalf("due merges = %+v", ran)
	}
	if got := readUnitFile(t, root, "config/app.conf"); got != "accepted-v2" {
		t.Fatalf("merged content = %q", got)
	}
	if ledger := o.unitLedger(m.Project); ledger.FormalStateID != sealed.StateID {
		t.Fatalf("ledger = %+v, want formal %s", ledger, sealed.StateID)
	}
	if len(o.MergeJobs()) != 0 {
		t.Fatalf("merged job must leave the pending list")
	}
	// 再跑一次不重复合并；新编排器实例（重启语义）同样只认盘上事实。
	if ran := o.RunDueMerges([]*manifest.Manifest{m}, job.Deadline.Add(2*time.Hour)); len(ran) != 0 {
		t.Fatalf("merged job must not run again: %+v", ran)
	}
	o2 := New(o.cfg, o.creds)
	if ran := o2.RunDueMerges([]*manifest.Manifest{m}, job.Deadline.Add(3*time.Hour)); len(ran) != 0 {
		t.Fatalf("restart must not re-run merged job: %+v", ran)
	}
	if jobs := o2.MergeJobsFor(m.Project); len(jobs) != 1 || jobs[0].State != MergeMerged {
		t.Fatalf("jobs after restart = %+v", jobs)
	}
}

// A(day0)+B(day2)、五天间隔：day5 只合 A；B 保留自身期限并等待前置。
// 期限都排在真实当前时间之后，读取视图（用真实 now 刷新）才如实显示 scheduled。
func TestMergeSuccessorKeepsOwnDeadline(t *testing.T) {
	o, m, root := mergeEnv(t)
	writeUnitFile(t, root, "config/app.conf", "base")
	baseline := mustCapture(t, o, m, "tx-base", "1.0.0", TxDone)
	day0 := time.Now().UTC()

	writeUnitFile(t, root, "incoming/config/app.conf", "from-A")
	txA := beginApplyTx(t, o, m, "tx-A", "2.0.0")
	sealedA := sealFor(t, o, m, txA, "run-A", "2.0.0", baseline.SnapshotID, day0)
	_ = txA.Close(TxDone, "done")
	jobA, err := o.planMergeJob(m, sealedA, baseline.SnapshotID, day0)
	if err != nil {
		t.Fatal(err)
	}

	// day2 的新验收：独立期限，不动 A 的期限。
	day2 := day0.Add(48 * time.Hour)
	writeUnitFile(t, root, "incoming/config/app.conf", "from-B")
	tx := beginApplyTx(t, o, m, "tx-seal-B", "2.1.0")
	sealedB := sealFor(t, o, m, tx, "run-B", "2.1.0", baseline.SnapshotID, day2)
	_ = tx.Close(TxDone, "done")
	jobB, err := o.planMergeJob(m, sealedB, baseline.SnapshotID, day2)
	if err != nil {
		t.Fatal(err)
	}
	if !jobB.Deadline.Equal(day2.Add(defaultMergeIntervalDuration())) {
		t.Fatalf("B deadline = %v, want %v", jobB.Deadline, day2.Add(defaultMergeIntervalDuration()))
	}

	// day5：A 到期先合，B 未到期且排在 A 之后。
	day5 := day0.Add(defaultMergeIntervalDuration())
	ran := o.RunDueMerges([]*manifest.Manifest{m}, day5.Add(time.Minute))
	if len(ran) != 1 || ran[0].JobID != jobA.JobID {
		t.Fatalf("day5 ran = %+v", ran)
	}
	jobs := o.MergeJobsFor(m.Project)
	if len(jobs) != 2 {
		t.Fatalf("jobs = %+v", jobs)
	}
	var b MergeJob
	for _, j := range jobs {
		if j.JobID == jobB.JobID {
			b = j
		}
	}
	if !b.Deadline.Equal(day2.Add(defaultMergeIntervalDuration())) {
		t.Fatalf("B deadline must stay: %v", b.Deadline)
	}
	if b.State != MergeScheduled {
		t.Fatalf("B state = %s, want scheduled (A already merged, own deadline ahead)", b.State)
	}
	// day7：B 到期执行。
	ran = o.RunDueMerges([]*manifest.Manifest{m}, b.Deadline.Add(time.Minute))
	if len(ran) != 1 || ran[0].JobID != jobB.JobID {
		t.Fatalf("day7 ran = %+v", ran)
	}
	if got := readUnitFile(t, root, "config/app.conf"); got != "from-B" {
		t.Fatalf("final content = %q", got)
	}
}

func defaultMergeIntervalDuration() time.Duration {
	return time.Duration(defaultMergeIntervalSeconds) * time.Second
}

// ---------------------------------------------------------------- 三方合并语义

// 生产写入必须保留：合并未动的路径让位给生产字节；暂存未覆盖的根不产生删除。
func TestMergePreservesProductionWrites(t *testing.T) {
	o, m, root := mergeEnv(t)
	o.cfg.Orchestration.Merge = models.MergeConfig{IntervalSeconds: 60}
	writeUnitFile(t, root, "config/app.conf", "base")
	writeUnitFile(t, root, "config/legacy.conf", "legacy")
	writeUnitFile(t, root, "data/state.db", "prod-state")
	// 暂存：改 app.conf、新增 extra.conf；不覆盖 data。
	writeUnitFile(t, root, "incoming/config/app.conf", "base") // 与父一致
	writeUnitFile(t, root, "incoming/config/legacy.conf", "legacy")
	writeUnitFile(t, root, "incoming/config/extra.conf", "accepted-new")
	baseline := mustCapture(t, o, m, "tx-base", "1.0.0", TxDone)

	tx := beginApplyTx(t, o, m, "tx-seal", "2.0.0")
	sealed := sealFor(t, o, m, tx, "run-1", "2.0.0", baseline.SnapshotID, time.Now())
	_ = tx.Close(TxDone, "done")
	if _, err := o.planMergeJob(m, sealed, baseline.SnapshotID, time.Now()); err != nil {
		t.Fatal(err)
	}
	// 验收之后生产继续写。
	writeUnitFile(t, root, "config/legacy.conf", "prod-edit")
	writeUnitFile(t, root, "data/state.db", "prod-state-2")

	ran := o.RunDueMerges([]*manifest.Manifest{m}, time.Now().Add(2*time.Minute))
	if len(ran) != 1 || ran[0].State != MergeMerged {
		t.Fatalf("ran = %+v", ran)
	}
	if got := readUnitFile(t, root, "config/extra.conf"); got != "accepted-new" {
		t.Fatalf("accepted addition missing: %q", got)
	}
	if got := readUnitFile(t, root, "config/legacy.conf"); got != "prod-edit" {
		t.Fatalf("production write must survive merge: %q", got)
	}
	if got := readUnitFile(t, root, "data/state.db"); got != "prod-state-2" {
		t.Fatalf("state root outside staging coverage must be untouched: %q", got)
	}
}

// 双方都改：blocked-drift + merge_baseline_drift，不静默覆盖。
func TestMergeBlockedDriftOnBothChanged(t *testing.T) {
	o, m, root := mergeEnv(t)
	o.cfg.Orchestration.Merge = models.MergeConfig{IntervalSeconds: 60}
	writeUnitFile(t, root, "config/app.conf", "base")
	writeUnitFile(t, root, "incoming/config/app.conf", "accepted-side")
	baseline := mustCapture(t, o, m, "tx-base", "1.0.0", TxDone)
	tx := beginApplyTx(t, o, m, "tx-seal", "2.0.0")
	sealed := sealFor(t, o, m, tx, "run-1", "2.0.0", baseline.SnapshotID, time.Now())
	_ = tx.Close(TxDone, "done")
	job, err := o.planMergeJob(m, sealed, baseline.SnapshotID, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	writeUnitFile(t, root, "config/app.conf", "production-side")

	ran := o.RunDueMerges([]*manifest.Manifest{m}, time.Now().Add(2*time.Minute))
	if len(ran) != 0 {
		t.Fatalf("drifted job must not report success: %+v", ran)
	}
	jobs := o.MergeJobsFor(m.Project)
	if len(jobs) != 1 {
		t.Fatalf("failed/blocked runs must keep the job: %+v", jobs)
	}
	got := jobs[0]
	if got.State != MergeBlockedDrift || got.RecoveryState != RecoveryBlocked ||
		got.RecoveryStateCode != CodeMergeBaselineDrift {
		t.Fatalf("job = %+v", got)
	}
	if readUnitFile(t, root, "config/app.conf") != "production-side" {
		t.Fatal("blocked merge must not touch the conflicting file")
	}
	// 漂移需运维决断：后续到期也不自动重来。
	if ran := o.RunDueMerges([]*manifest.Manifest{m}, got.Deadline.Add(time.Hour)); len(ran) != 0 {
		t.Fatalf("blocked job must not auto-resume: %+v", ran)
	}
	_ = job
}

// 失败保留任务与原期限（封存树丢失 → merge_state_unavailable）。
func TestMergeFailureKeepsJobAndDeadline(t *testing.T) {
	o, m, root := mergeEnv(t)
	o.cfg.Orchestration.Merge = models.MergeConfig{IntervalSeconds: 120}
	writeUnitFile(t, root, "config/app.conf", "base")
	writeUnitFile(t, root, "incoming/config/app.conf", "accepted")
	baseline := mustCapture(t, o, m, "tx-base", "1.0.0", TxDone)
	tx := beginApplyTx(t, o, m, "tx-seal", "2.0.0")
	sealed := sealFor(t, o, m, tx, "run-1", "2.0.0", baseline.SnapshotID, time.Now())
	_ = tx.Close(TxDone, "done")
	job, err := o.planMergeJob(m, sealed, baseline.SnapshotID, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	deadline := job.Deadline
	// 制造失败：封存树丢失。
	if err := os.RemoveAll(filepath.Join(o.mergeStatesDir(m.Project), sealed.StateID, "tree")); err != nil {
		t.Fatal(err)
	}
	ran := o.RunDueMerges([]*manifest.Manifest{m}, deadline.Add(time.Minute))
	if len(ran) != 0 {
		t.Fatalf("failed merge must not count as ran: %+v", ran)
	}
	jobs := o.MergeJobsFor(m.Project)
	if len(jobs) != 1 || jobs[0].State != MergeFailed || !jobs[0].Deadline.Equal(deadline) {
		t.Fatalf("job after failure = %+v", jobs)
	}
	if jobs[0].RecoveryStateCode != CodeMergeStateUnavailable {
		t.Fatalf("failure code = %q", jobs[0].RecoveryStateCode)
	}
	// 原期限之后的下一次对账自动重试（失败不删任务）。
	writeUnitFile(t, root, "incoming/config/app.conf", "accepted")
	src := filepath.Join(o.mergeStatesDir(m.Project), sealed.StateID, "tree", "config")
	if err := os.MkdirAll(src, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := copyFileBytes(filepath.Join(root, "incoming", "config", "app.conf"),
		filepath.Join(src, "app.conf"), 0o644); err != nil {
		t.Fatal(err)
	}
	ran = o.RunDueMerges([]*manifest.Manifest{m}, deadline.Add(2*time.Minute))
	if len(ran) != 1 || ran[0].State != MergeMerged {
		t.Fatalf("retry after failure = %+v", ran)
	}
}

// ---------------------------------------------------------------- 崩溃重建

// 崩溃在封存与建单之间：事务已收口 done 时按封存状态重建任务；
// 未收口 / 回滚的运行不得建单。
func TestReconcileRebuildsJobBetweenSealAndPlan(t *testing.T) {
	o, m, root := mergeEnv(t)
	writeUnitFile(t, root, "config/app.conf", "base")
	baseline := mustCapture(t, o, m, "tx-base", "1.0.0", TxDone)

	// 情形一：验收成功（tx done）但进程在建单前崩溃。
	writeUnitFile(t, root, "incoming/config/app.conf", "accepted-done")
	tx1 := beginApplyTx(t, o, m, "tx-crash-done", "2.0.0")
	sealed1 := sealFor(t, o, m, tx1, "run-crash", "2.0.0", baseline.SnapshotID, time.Now())
	if err := tx1.Close(TxDone, "deployed"); err != nil {
		t.Fatal(err)
	}
	if len(o.MergeJobsFor(m.Project)) != 0 {
		t.Fatal("precondition: no job yet")
	}
	o.RunDueMerges([]*manifest.Manifest{m}, time.Now())
	jobs := o.MergeJobsFor(m.Project)
	if len(jobs) != 1 || jobs[0].AcceptedStateID != sealed1.StateID {
		t.Fatalf("rebuilt jobs = %+v", jobs)
	}
	if jobs[0].Progress.LastOutcomeCode != CodeMergeJournalRecovered {
		t.Fatalf("rebuild must be reported, code = %q", jobs[0].Progress.LastOutcomeCode)
	}

	// 情形二：回滚的运行（tx rolledback）不得留下任务。
	writeUnitFile(t, root, "incoming/config/app.conf", "accepted-rollback")
	tx2 := beginApplyTx(t, o, m, "tx-crash-rb", "2.1.0")
	sealFor(t, o, m, tx2, "run-rb", "2.1.0", baseline.SnapshotID, time.Now().Add(time.Second))
	if err := tx2.Close(TxRolledBack, "rolled back"); err != nil {
		t.Fatal(err)
	}
	o.reconcileAcceptedStates([]*manifest.Manifest{m}, time.Now())
	if len(o.MergeJobsFor(m.Project)) != 1 {
		t.Fatalf("rolled back acceptance must not create a job")
	}

	// 情形三：事务未收口（在飞）同样不建单。
	writeUnitFile(t, root, "incoming/config/app.conf", "accepted-open")
	tx3 := beginApplyTx(t, o, m, "tx-crash-open", "2.2.0")
	sealFor(t, o, m, tx3, "run-open", "2.2.0", baseline.SnapshotID, time.Now().Add(2*time.Second))
	o.reconcileAcceptedStates([]*manifest.Manifest{m}, time.Now())
	if len(o.MergeJobsFor(m.Project)) != 1 {
		t.Fatalf("open transaction must not create a job")
	}
	_ = tx3
}

// ---------------------------------------------------------------- 窗口门控

func TestMaintenanceWindowGatesMerge(t *testing.T) {
	o, m, root := mergeEnv(t)
	o.cfg.Orchestration.Merge = models.MergeConfig{IntervalSeconds: 60}
	writeUnitFile(t, root, "config/app.conf", "base")
	writeUnitFile(t, root, "incoming/config/app.conf", "accepted")
	baseline := mustCapture(t, o, m, "tx-base", "1.0.0", TxDone)
	tx := beginApplyTx(t, o, m, "tx-seal", "2.0.0")
	sealed := sealFor(t, o, m, tx, "run-1", "2.0.0", baseline.SnapshotID, time.Now())
	_ = tx.Close(TxDone, "done")
	job, err := o.planMergeJob(m, sealed, baseline.SnapshotID, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	now := job.Deadline.Add(time.Minute)

	// 窗口未开：任务保持到期不动，视图如实报告原因码。
	m.Baremetal.MaintenanceWindow = manifest.MaintenanceWindowSpec{
		Enabled: true,
		StartAt: now.Add(time.Hour).Format(time.RFC3339),
		EndAt:   now.Add(2 * time.Hour).Format(time.RFC3339),
	}
	view := o.maintenanceWindow(m, now)
	if view.State != WindowUnavailable || view.ReasonCode != CodeWindowNotOpen {
		t.Fatalf("window view = %+v", view)
	}
	if ran := o.RunDueMerges([]*manifest.Manifest{m}, now); len(ran) != 0 {
		t.Fatalf("merge must wait for the window: %+v", ran)
	}
	// 窗口打开：下一次对账执行。
	m.Baremetal.MaintenanceWindow.StartAt = now.Add(-time.Hour).Format(time.RFC3339)
	m.Baremetal.MaintenanceWindow.EndAt = now.Add(time.Hour).Format(time.RFC3339)
	if ran := o.RunDueMerges([]*manifest.Manifest{m}, now); len(ran) != 1 || ran[0].State != MergeMerged {
		t.Fatalf("merge inside window = %+v", ran)
	}
	// 执行中的窗口占用可被视图看到。
	o.beginWindow(m.Project)
	if v := o.maintenanceWindow(m, now.Add(10*time.Minute)); v.State != WindowInUse {
		t.Fatalf("busy window view = %+v", v)
	}
	o.endWindow(m.Project)
	if o.windowInUse(m.Project) {
		t.Fatal("window must be released")
	}
}

// ---------------------------------------------------------------- 钉住与视图

func TestPendingMergePinsBaselineUntilMerged(t *testing.T) {
	o, m, root := mergeEnv(t)
	o.cfg.Orchestration.Merge = models.MergeConfig{IntervalSeconds: 60}
	writeUnitFile(t, root, "config/app.conf", "base")
	writeUnitFile(t, root, "incoming/config/app.conf", "accepted")
	baseline := mustCapture(t, o, m, "tx-base", "1.0.0", TxDone)
	tx := beginApplyTx(t, o, m, "tx-seal", "2.0.0")
	sealed := sealFor(t, o, m, tx, "run-1", "2.0.0", baseline.SnapshotID, time.Now())
	_ = tx.Close(TxDone, "done")
	if _, err := o.planMergeJob(m, sealed, baseline.SnapshotID, time.Now()); err != nil {
		t.Fatal(err)
	}
	rec, err := o.loadSnapshotRecord(m.Project, baseline.SnapshotID)
	if err != nil {
		t.Fatal(err)
	}
	if !hasProtector(o.protectors(rec), PinPendingMerge) {
		t.Fatalf("pending merge must pin the baseline: %+v", o.protectors(rec))
	}
	if !o.isPinned(rec) {
		t.Fatalf("pinned baseline must not be evictable")
	}
	// 合并完成后钉住解除（保留规则接管）。
	if ran := o.RunDueMerges([]*manifest.Manifest{m}, time.Now().Add(2*time.Minute)); len(ran) != 1 {
		t.Fatalf("ran = %+v", ran)
	}
	if hasProtector(o.protectors(rec), PinPendingMerge) {
		t.Fatalf("merged job must release the pin: %+v", o.protectors(rec))
	}
}

func hasProtector(list []SnapshotProtector, kind string) bool {
	for _, p := range list {
		if p.Kind == kind {
			return true
		}
	}
	return false
}

func readUnitFile(t *testing.T, root, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// ---------------------------------------------------------------- 视图接线

func TestMergeViewsInStatusAndPreflight(t *testing.T) {
	o, m, root := mergeEnv(t)
	o.cfg.Orchestration.Merge = models.MergeConfig{IntervalSeconds: 3600}
	writeUnitFile(t, root, "config/app.conf", "base")
	writeUnitFile(t, root, "incoming/config/app.conf", "accepted")
	baseline := mustCapture(t, o, m, "tx-base", "1.0.0", TxDone)
	tx := beginApplyTx(t, o, m, "tx-seal", "2.0.0")
	sealed := sealFor(t, o, m, tx, "run-1", "2.0.0", baseline.SnapshotID, time.Now())
	_ = tx.Close(TxDone, "done")
	job, err := o.planMergeJob(m, sealed, baseline.SnapshotID, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	// preflight 视图：间隔 + 窗口 + 声明校验。
	m.Baremetal.MaintenanceWindow = manifest.MaintenanceWindowSpec{Enabled: true,
		StartAt: time.Now().Add(-time.Hour).Format(time.RFC3339),
		EndAt:   time.Now().Add(time.Hour).Format(time.RFC3339)}
	if err := o.ValidateMergeDeclarations(m); err != nil {
		t.Fatalf("valid declarations rejected: %v", err)
	}
	report := o.preflightScope(context.Background(), []*manifest.Manifest{m}, []string{m.Project}, "deploy", nil, "")
	if len(report.MergeIntervals) != 1 || report.MergeIntervals[0].IntervalSeconds != 3600 ||
		report.MergeIntervals[0].IntervalSource != MergeIntervalUser {
		t.Fatalf("merge_intervals = %+v", report.MergeIntervals)
	}
	if len(report.MergeIntervals[0].PendingJobIDs) != 1 ||
		report.MergeIntervals[0].PendingJobIDs[0] != job.JobID {
		t.Fatalf("pending_job_ids = %+v", report.MergeIntervals[0].PendingJobIDs)
	}
	if len(report.MaintenanceWindows) != 1 || report.MaintenanceWindows[0].Window.State != WindowAvailable {
		t.Fatalf("maintenance_windows = %+v", report.MaintenanceWindows)
	}
	if o.MergeDelaySeconds(m) != 3600 {
		t.Fatalf("merge_delay view = %d", o.MergeDelaySeconds(m))
	}

	// 非法形状必须被声明校验拦下（倒挂窗口）。
	bad := *m
	bad.Baremetal.MaintenanceWindow = manifest.MaintenanceWindowSpec{Enabled: true,
		StartAt: time.Now().Format(time.RFC3339),
		EndAt:   time.Now().Add(-time.Hour).Format(time.RFC3339)}
	if err := o.ValidateMergeDeclarations(&bad); err == nil {
		t.Fatal("inverted window must be rejected")
	}

	// status 视图：窗口 + 待合并任务 + 后端。
	var view ProjectStatusView
	o.fillBaremetalStatus(&view, m, o.effective(m))
	if view.Backend == "" {
		t.Fatalf("status backend empty")
	}
	if view.MaintenanceWindow.State != WindowAvailable {
		t.Fatalf("status window = %+v", view.MaintenanceWindow)
	}
	if len(view.PendingMergeJobIDs) != 1 || view.PendingMergeJobIDs[0] != job.JobID {
		t.Fatalf("status pending ids = %+v", view.PendingMergeJobIDs)
	}
}

// ---------------------------------------------------------------- 部署接线

// 部署成功即「验收不合并」：任务落盘、期限独立、生产状态原样在服务。
func TestDeployAcceptsStateWithoutMerging(t *testing.T) {
	o, m, root := mergeEnv(t)
	o.cfg.Orchestration.Merge = models.MergeConfig{IntervalSeconds: 7200}
	stop := startFlatHealth(t, m)
	defer stop()
	writeUnitFile(t, root, "config/app.conf", "serving")
	writeUnitFile(t, root, "incoming/config/app.conf", "accepted-v2")
	writeFlatArtifact(t, m, []byte("binary-v1"))
	run := &Run{ID: "run-accept", Results: map[string]*ProjectResult{}}
	res := &ProjectResult{}
	run.Results[m.Project] = res
	o.deployManaged(context.Background(), run, m, o.effective(m), res)
	if res.Outcome != OutcomeDeployed {
		t.Fatalf("deploy failed: %+v (%s)", res.Outcome, res.Detail)
	}
	if res.MergeOutcome != MergeOutcomeAccepted {
		t.Fatalf("merge_outcome = %q, want accepted", res.MergeOutcome)
	}
	if len(res.MergeJobIDs) != 1 || len(run.MergeJobs) != 1 {
		t.Fatalf("merge job ids = %v, run.merge_jobs = %d", res.MergeJobIDs, len(run.MergeJobs))
	}
	if run.MergeJobs[0].BaselineSnapshotID != res.SnapshotID {
		t.Fatalf("job baseline = %q, want %q", run.MergeJobs[0].BaselineSnapshotID, res.SnapshotID)
	}
	// 验收不合并：在位状态仍是生产字节。
	if got := readUnitFile(t, root, "config/app.conf"); got != "serving" {
		t.Fatalf("serving state must survive acceptance: %q", got)
	}
	if len(o.pendingMergeJobIDs(m.Project)) != 1 {
		t.Fatalf("status must show the pending job")
	}
}

// merge_before_restart：无窗口门控时在验收运行内立即完成合并。
func TestDeployMergeBeforeRestart(t *testing.T) {
	o, m, root := mergeEnv(t)
	o.cfg.Orchestration.Merge = models.MergeConfig{IntervalSeconds: 7200}
	m.Baremetal.Merge.BeforeRestart = true
	stop := startFlatHealth(t, m)
	defer stop()
	writeUnitFile(t, root, "config/app.conf", "serving")
	writeUnitFile(t, root, "incoming/config/app.conf", "accepted-v2")
	writeFlatArtifact(t, m, []byte("binary-v1"))
	run := &Run{ID: "run-merge", Results: map[string]*ProjectResult{}}
	res := &ProjectResult{}
	run.Results[m.Project] = res
	o.deployManaged(context.Background(), run, m, o.effective(m), res)
	if res.Outcome != OutcomeDeployed || res.MergeOutcome != MergeOutcomeMerged {
		t.Fatalf("res = %+v (%s)", res.Outcome, res.Detail)
	}
	if got := readUnitFile(t, root, "config/app.conf"); got != "accepted-v2" {
		t.Fatalf("merged content = %q", got)
	}
	if len(o.MergeJobs()) != 0 {
		t.Fatalf("merged job must leave the pending list")
	}
}

// 失败运行不建任务：健康探测失败自动回滚后，封存留在库中但无任务、对账不重建。
func TestFailedDeployLeavesNoMergeJob(t *testing.T) {
	o, m, root := mergeEnv(t)
	m.Baremetal.Merge.BeforeRestart = true
	stop := startFlatHealthFn(t, m, func() bool { return false })
	defer stop()
	writeUnitFile(t, root, "config/app.conf", "serving")
	writeUnitFile(t, root, "incoming/config/app.conf", "accepted-v2")
	writeFlatArtifact(t, m, []byte("binary-v1"))
	run := &Run{ID: "run-fail", Results: map[string]*ProjectResult{}}
	res := &ProjectResult{}
	run.Results[m.Project] = res
	o.deployManaged(context.Background(), run, m, o.effective(m), res)
	if res.Outcome != OutcomeRolledBack && res.Outcome != OutcomeFailed {
		t.Fatalf("expected failure, got %+v (%s)", res.Outcome, res.Detail)
	}
	if len(o.MergeJobsFor(m.Project)) != 0 {
		t.Fatalf("failed deploy must not create a merge job")
	}
	o.reconcileAcceptedStates([]*manifest.Manifest{m}, time.Now())
	if len(o.MergeJobsFor(m.Project)) != 0 {
		t.Fatalf("reconcile must not rebuild a job for a failed run")
	}
}
