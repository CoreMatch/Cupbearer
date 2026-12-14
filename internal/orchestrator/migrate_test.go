package orchestrator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"HA-Cupbearer/internal/manifest"
)

// legacyEnv 造一个处于 releases/current 布局的单元：active 指向
// activeVersion，另有 extra 个历史版本带字节。返回安装根与在位可执行文件路径。
func legacyEnv(t *testing.T, activeVersion string, extra ...string) (*preflightEnv, *manifest.Manifest, string, string) {
	t.Helper()
	env := newPreflightEnv(t)
	path := filepath.Join(env.scanRoot, "svc-a", manifest.FileName)
	m, err := manifest.LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(env.root, 0o755); err != nil {
		t.Fatal(err)
	}
	seed := func(version string, data []byte) {
		t.Helper()
		dir := releaseDir(env.root, version)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		exe := filepath.Join(dir, filepath.Base(m.Baremetal.Install.BinaryName))
		if err := os.WriteFile(exe, data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, v := range extra {
		seed(v, []byte("live bytes of "+v))
	}
	seed(activeVersion, []byte("live bytes of "+activeVersion))
	if err := switchSymlink(env.root, activeVersion); err != nil {
		t.Fatal(err)
	}
	return env, m, env.root, filepath.Join(releaseDir(env.root, activeVersion),
		filepath.Base(m.Baremetal.Install.BinaryName))
}

func layoutBlocker(report *PreflightReport) *CheckResult {
	for i := range report.Results {
		if report.Results[i].Name == "layout_migration" {
			return &report.Results[i]
		}
	}
	return nil
}

// 计划必须如实描述旧布局、在位版本与要收录的历史版本。
func TestMigrationPlanLegacyShape(t *testing.T) {
	env, m, root, src := legacyEnv(t, "1.2.0", "1.1.0", "1.0.0")
	plan := env.orch.migrationPlan(m)

	if plan.Layout != LayoutLegacyReleasesCurrent || plan.RuntimeDir != root {
		t.Fatalf("plan = %+v", plan)
	}
	if plan.BinaryPath != filepath.Join(root, filepath.Base(m.Baremetal.Install.BinaryName)) {
		t.Fatalf("binary path = %s", plan.BinaryPath)
	}
	if plan.SourceVersion != "1.2.0" || plan.SourceExecutable != src {
		t.Fatalf("source = %s / %s", plan.SourceVersion, plan.SourceExecutable)
	}
	// 盘上版本清单按部署先后（mtime 由新到旧）排序，只断言集合完整。
	if len(plan.Releases) != 3 || !containsStr(plan.Releases, "1.2.0") ||
		!containsStr(plan.Releases, "1.1.0") || !containsStr(plan.Releases, "1.0.0") {
		t.Fatalf("releases = %v", plan.Releases)
	}
	// 在位版本 + 每个仍保有字节的版本都收进 Cupbearer 存储历史。
	if len(plan.RecordedReleases) != 3 {
		t.Fatalf("recorded = %v", plan.RecordedReleases)
	}
	sum := sha256.Sum256([]byte("live bytes of 1.2.0"))
	if plan.SourceSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("sha = %s", plan.SourceSHA256)
	}
	if plan.Preflight == nil || plan.Preflight.Backend != string(BackendOrdinaryDir) || !plan.Preflight.SameVolume ||
		!plan.Preflight.Atomic {
		t.Fatalf("preflight backend block = %+v", plan.Preflight)
	}
	if len(plan.Steps) != 6 || plan.Steps[0] != "detect" || plan.Steps[5] != "unfreeze" {
		t.Fatalf("steps = %v", plan.Steps)
	}
	if !plan.Migratable || len(plan.Blockers) != 0 {
		t.Fatalf("migratable = %v blockers = %+v", plan.Migratable, plan.Blockers)
	}
}

// 扁平单元不需要迁移；悬空 current 的旧布局不能凭空造出源版本。
func TestMigrationPlanBlockers(t *testing.T) {
	env := newPreflightEnv(t)
	path := filepath.Join(env.scanRoot, "svc-a", manifest.FileName)
	m, err := manifest.LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	plan := env.orch.migrationPlan(m)
	if plan.Layout != LayoutFlatRuntimeDir || plan.Migratable || len(plan.Blockers) != 1 ||
		plan.Blockers[0].ReasonCode != "already_flat" {
		t.Fatalf("flat plan = %+v", plan)
	}
	// 只读计划面对扁平单元也照常返回结论（不可迁移），不报错——错误只留给
	// 显式迁移入口。
	flatPlan, perr := env.orch.MigrationPlan("svc-a")
	if perr != nil || flatPlan.Migratable {
		t.Fatalf("MigrationPlan on a flat unit = %+v, %v", flatPlan, perr)
	}

	// releases/ 存在但 current 悬空：布局仍是 legacy，可检视，但不可迁移。
	if err := os.MkdirAll(releaseDir(env.root, "0.9.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(env.root, "releases", "gone"), currentLink(env.root)); err != nil {
		t.Fatal(err)
	}
	dangling := env.orch.migrationPlan(m)
	if dangling.Layout != LayoutLegacyReleasesCurrent || dangling.Migratable {
		t.Fatalf("dangling plan = %+v", dangling)
	}
	found := false
	for _, b := range dangling.Blockers {
		// 悬空/缺失的在位目标：没有可迁移的源版本（两种表述都算如实上报）。
		if b.ReasonCode == "no_active_version" || b.ReasonCode == "source_executable_missing" {
			found = true
		}
	}
	if !found {
		t.Fatalf("dangling blockers = %+v", dangling.Blockers)
	}
	// 未知单元只报错，不静默给出空计划。
	if _, err := env.orch.MigrationPlan("no-such-project"); err == nil {
		t.Fatal("unknown project must not produce a plan")
	}
}

// 冻结是运行面的硬门：preflight 阻断、run 被拒、盘上什么都没动。
func TestLegacyUpdatesFrozenUntilMigrated(t *testing.T) {
	env, _, root, src := legacyEnv(t, "1.0.0")

	report, err := env.orch.PreflightDeploy(context.Background(), []string{"svc-a"}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	blocker := layoutBlocker(report)
	if blocker == nil || blocker.OK || blocker.Level != LevelBlocker ||
		blocker.DetailCode != CodeLayoutMigrationRequired {
		t.Fatalf("layout blocker = %+v", blocker)
	}
	if blocker.DetailParams["project"] != "svc-a" || blocker.DetailParams["layout"] != string(LayoutLegacyReleasesCurrent) ||
		blocker.DetailParams["path"] != root {
		t.Fatalf("layout blocker params = %+v", blocker.DetailParams)
	}
	if !report.HasBlockers() {
		t.Fatal("legacy layout must block the run")
	}
	if _, err := env.orch.StartRun(RunOptions{Projects: []string{"svc-a"}}); !errors.As(err, new(*ErrPreflightBlocked)) {
		t.Fatalf("StartRun = %v", err)
	}
	// 冻结不得留下任何痕迹：旧启动目标原样、无稳定路径文件、无迁移记录。
	if link, lerr := os.Readlink(currentLink(root)); lerr != nil || link != filepath.Join("releases", "1.0.0") {
		t.Fatalf("current link after refusal = %q, %v", link, lerr)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("legacy executable must be untouched: %v", err)
	}
	if rec, err := env.orch.loadMigrationRecord("svc-a"); err != nil || rec != nil {
		t.Fatalf("frozen unit must have no record: %+v, %v", rec, err)
	}

	// 回滚是恢复动作而非常规更新，legacy 软链回滚不被冻结（规格 §5）。
	rollback, err := env.orch.Preflight(context.Background(), []string{"svc-a"}, "", "rollback")
	if err != nil {
		t.Fatal(err)
	}
	if b := layoutBlocker(rollback); b != nil {
		t.Fatalf("rollback must not be blocked by the layout freeze: %+v", b)
	}
}

// dry_run 只出计划：零写入。
func TestMigrateDryRunWritesNothing(t *testing.T) {
	env, _, root, _ := legacyEnv(t, "1.0.0", "0.9.0")

	rec, err := env.orch.MigrateLegacy(context.Background(), "svc-a", true)
	if err != nil {
		t.Fatal(err)
	}
	// 干跑记录是计划快照：单元此刻确实处于冻结中，但什么都没写入。
	if rec.State != MigrationPlanned || !rec.Frozen || rec.MigrationID == "" || rec.TxID != "" {
		t.Fatalf("dry-run record = %+v", rec)
	}
	if len(rec.RecordedReleases) != 2 || rec.LayoutBefore != LayoutLegacyReleasesCurrent {
		t.Fatalf("dry-run record = %+v", rec)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.Base("svc-a"))); err == nil {
		t.Fatal("dry run must not create the stable executable")
	}
	if saved, lerr := env.orch.loadMigrationRecord("svc-a"); lerr != nil || saved != nil {
		t.Fatalf("dry run must not persist a record: %+v, %v", saved, lerr)
	}
}

// 完整迁移：落平铺、收录历史、清退旧布局、解除冻结、可重入。
func TestMigrateLegacyVerified(t *testing.T) {
	env, m, root, src := legacyEnv(t, "1.2.0", "1.1.0")
	live, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	startSvcServer(t, env, true)
	env.stub.setStatus("svc-a", "running")

	rec, err := env.orch.MigrateLegacy(context.Background(), "svc-a", false)
	if err != nil {
		t.Fatalf("migration failed: %v rec=%+v", err, rec)
	}
	if rec.State != MigrationVerified || rec.Frozen {
		t.Fatalf("record = %+v", rec)
	}
	if rec.LayoutBefore != LayoutLegacyReleasesCurrent || rec.LayoutAfter != LayoutFlatRuntimeDir {
		t.Fatalf("layout transition = %s -> %s", rec.LayoutBefore, rec.LayoutAfter)
	}
	// 稳定路径的字节必须与记录的摘要一致（同卷原子落平，不是重新构建）。
	data, err := os.ReadFile(rec.BinaryPath)
	if err != nil {
		t.Fatalf("stable executable missing: %v", err)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != rec.SourceSHA256 {
		t.Fatalf("stable digest != recorded digest")
	}
	if string(data) != string(live) {
		t.Fatalf("stable bytes differ from the live release")
	}
	// 两个版本都收进了 Cupbearer 存储，回滚目标保留。
	// 两个版本都收进存储；回滚目标取迁移前记录的上一版本，否则取盘上紧邻版本。
	if len(rec.RecordedReleases) != 2 || !containsStr(rec.RecordedReleases, "1.2.0") ||
		!containsStr(rec.RecordedReleases, "1.1.0") || rec.RollbackTarget != "1.1.0" {
		t.Fatalf("record = %+v", rec)
	}
	for _, v := range rec.RecordedReleases {
		if _, err := os.Stat(env.orch.storageReleaseDir("svc-a", v)); err != nil {
			t.Fatalf("storage lost %s: %v", v, err)
		}
	}
	// 旧布局文件只在验证通过、确认归属后清退。
	if _, err := os.Stat(currentLink(root)); !os.IsNotExist(err) {
		t.Fatalf("legacy current must be cleared: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "releases")); !os.IsNotExist(err) {
		t.Fatalf("legacy releases must be cleared: %v", err)
	}
	if len(rec.RemovedPaths) != 2 {
		t.Fatalf("removed = %v", rec.RemovedPaths)
	}

	// 迁移后布局判定为扁平，常规更新恢复。
	if env.orch.effective(m).layout != LayoutFlatRuntimeDir || env.orch.layoutFrozen(env.orch.effective(m)) {
		t.Fatal("migrated unit must not stay frozen")
	}
	report, err := env.orch.PreflightDeploy(context.Background(), []string{"svc-a"}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if b := layoutBlocker(report); b != nil {
		t.Fatalf("layout blocker must disappear after migration: %+v", b)
	}
	if _, err := env.orch.StartRun(RunOptions{Projects: []string{"svc-a"}}); err != nil {
		t.Fatalf("updates must resume after migration: %v", err)
	}

	// 幂等：重跑直接返回既有记录，不再改动。
	again, err := env.orch.MigrateLegacy(context.Background(), "svc-a", false)
	if err != nil {
		t.Fatal(err)
	}
	if again.MigrationID != rec.MigrationID || again.State != MigrationVerified {
		t.Fatalf("re-run = %+v", again)
	}
	// 状态视图能看到这条记录。
	all := env.orch.Migrations()
	if len(all) != 1 || all[0].Project != "svc-a" || all[0].State != MigrationVerified {
		t.Fatalf("migrations view = %+v", all)
	}
}

// 复验的重启步：自迁单元已被外部重启带到稳定路径时不再重启（否则守卫强重启
// 会杀掉正在做复验的自己，记录永远停在 failed）。判定必须保守——不是同一路径
// 就照常走重启。端到端的跳过分支由生产复跑取证（restart 步 detail 为
// "skipping guard restart"）验证：测试进程无法真正从某单元的 StablePath 启动，
// 硬链接不是 sameRealPath 认可的同一实路径，软链又会被 target_path_occupied 阻断。
func TestAlreadyRunningFromStablePath(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if !alreadyRunningFromStablePath(exe) {
		t.Fatal("本进程自己的路径必须算「已在稳定路径运行」")
	}
	// 注：复验时稳定路径的 inode 已被落平步骤换掉（/proc/pid/exe 对外显示
	// "…(deleted)"），但 os.Executable() 由标准库剥除该标注，判定照常成立——
	// 该剥离无法在测试里伪造，生产复跑已取证（restart 步为 skipping 文案）。
	dir := t.TempDir()
	link := filepath.Join(dir, "hasd")
	if err := os.Symlink(exe, link); err != nil {
		t.Fatal(err)
	}
	if !alreadyRunningFromStablePath(link) {
		t.Fatal("解析后指向本进程软链同样算落在稳定路径上")
	}
	// 别的服务的稳定路径 / 不存在的路径 / 空值：一律不跳过重启。
	other := filepath.Join(dir, "other-unit")
	if err := os.WriteFile(other, []byte("another unit's bytes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if alreadyRunningFromStablePath(other) {
		t.Fatal("非自迁单元的稳定路径不得跳过重启验证")
	}
	if alreadyRunningFromStablePath(filepath.Join(dir, "missing")) {
		t.Fatal("不存在的稳定路径不得跳过重启验证")
	}
	if alreadyRunningFromStablePath("") {
		t.Fatal("空路径不得跳过重启验证")
	}
}

// 验证不通过：旧启动目标必须还在，冻结继续生效，绝不半迁移。
func TestMigrateFailureKeepsOldLaunchTarget(t *testing.T) {
	env, m, root, src := legacyEnv(t, "1.0.0")
	// 不起服务、面板报停：健康判定必然失败。
	env.stub.setStatus("svc-a", "stopped")

	rec, err := env.orch.MigrateLegacy(context.Background(), "svc-a", false)
	if err == nil {
		t.Fatal("a unit that never becomes healthy must not verify")
	}
	if rec == nil || rec.State != MigrationFailed || !rec.Frozen {
		t.Fatalf("failed record = %+v", rec)
	}
	if rec.FinishedAt == nil || rec.ReasonCode == "" {
		t.Fatalf("failed record must carry a reason and a finish time: %+v", rec)
	}
	// 旧启动目标原样保留：current 仍解析到带字节的旧版本。
	link, lerr := os.Readlink(currentLink(root))
	if lerr != nil || link != filepath.Join("releases", "1.0.0") {
		t.Fatalf("current link = %q, %v", link, lerr)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("legacy executable must survive a failed migration: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "releases")); err != nil {
		t.Fatalf("releases dir must survive a failed migration: %v", err)
	}
	// 冻结依旧：preflight 仍然阻断，运行面仍然拒绝。
	report, err := env.orch.PreflightDeploy(context.Background(), []string{"svc-a"}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if b := layoutBlocker(report); b == nil || b.OK {
		t.Fatalf("unit must stay frozen after a failed migration: %+v", b)
	}
	if env.orch.effective(m).layout != LayoutLegacyReleasesCurrent {
		t.Fatal("layout must stay legacy until a migration verifies")
	}
	// 记录落盘且把失败步骤如实写出来；下一次迁移不被 in-flight 卡死。
	saved, lerr := env.orch.loadMigrationRecord("svc-a")
	if lerr != nil || saved == nil || saved.State != MigrationFailed {
		t.Fatalf("persisted record = %+v, %v", saved, lerr)
	}
	var sawFailure bool
	for _, s := range saved.Steps {
		if !s.OK {
			sawFailure = true
		}
	}
	if !sawFailure {
		t.Fatalf("failed migration must record the failing step: %+v", saved.Steps)
	}
	if plan := env.orch.migrationPlan(m); !plan.Migratable {
		t.Fatalf("a recorded failure must not block a retry: %+v", plan.Blockers)
	}
}
