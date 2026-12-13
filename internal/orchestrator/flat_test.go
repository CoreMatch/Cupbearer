// 扁平布局运行时（契约 1.19.0 / 规格 §1、§4、§5、§11）的阶段测试：
// 布局检测、原子激活、指针与版本推导、journal 事务与崩溃对账、
// 扁平部署/回滚流水线与保留口径、后端选择。
package orchestrator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"HA-Cupbearer/internal/manifest"
)

func shaOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestDetectLayout(t *testing.T) {
	empty := t.TempDir()
	if got := detectLayout(empty); got != LayoutFlatRuntimeDir {
		t.Fatalf("fresh dir must be flat, got %s", got)
	}
	withReleases := t.TempDir()
	if err := os.MkdirAll(filepath.Join(withReleases, "releases", "1.0.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := detectLayout(withReleases); got != LayoutLegacyReleasesCurrent {
		t.Fatalf("releases/ marker must be legacy, got %s", got)
	}
	withLink := t.TempDir()
	if err := os.Symlink(filepath.Join(withLink, "releases", "1.0.0"), filepath.Join(withLink, "current")); err != nil {
		t.Fatal(err)
	}
	if got := detectLayout(withLink); got != LayoutLegacyReleasesCurrent {
		t.Fatalf("current symlink marker must be legacy, got %s", got)
	}
}

func TestRenderScript_FlatStablePath(t *testing.T) {
	m := &manifest.Manifest{Project: "svc-a", Baremetal: manifest.Baremetal{
		Install: manifest.InstallSpec{Root: "/opt/svc-a", BinaryName: "svc-a"},
	}}
	flat := renderScript(m, true)
	if !strings.HasSuffix(strings.TrimSpace(flat), "exec ./svc-a") {
		t.Fatalf("flat script must reference ./<binary>, got:\n%s", flat)
	}
	if strings.Contains(flat, "./current/") {
		t.Fatalf("flat script must not reference ./current/: %s", flat)
	}
	legacy := renderScript(m, false)
	if !strings.HasSuffix(strings.TrimSpace(legacy), "exec ./current/svc-a") {
		t.Fatalf("legacy script keeps ./current/<binary>, got:\n%s", legacy)
	}
	// 扁平 + shared_data：basePath 仍指向部署根下的共享目录。
	m.Baremetal.Install.SharedData = "shared"
	shared := renderScript(m, true)
	if !strings.HasSuffix(strings.TrimSpace(shared), `exec env "avalonhelper.basePath=/opt/svc-a/shared" ./svc-a`) {
		t.Fatalf("flat shared exec line wrong:\n%s", shared)
	}
}

func TestAtomicInstallFileAndVerify(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "incoming.bin")
	if err := os.WriteFile(src, []byte("payload-v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "svc-a")
	if err := atomicInstallFile(src, dst, "tx-1"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(dst)
	if err != nil || string(data) != "payload-v1" {
		t.Fatalf("installed bytes = %q, err = %v", data, err)
	}
	// 替换语义：rename 成功后不留任何事务临时文件。
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".cupbearer-tx-1") {
			t.Fatalf("leftover staged temp file: %s", e.Name())
		}
	}
	// 运行时目录边界：软链根拒绝；正常目录通过。
	linkRoot := filepath.Join(dir, "linkroot")
	if err := os.Symlink(t.TempDir(), linkRoot); err != nil {
		t.Fatal(err)
	}
	if err := verifyFlatRuntimeDir(linkRoot, src); err == nil || !strings.Contains(err.Error(), "must not be a symlink") {
		t.Fatalf("symlinked runtime dir must be rejected, got %v", err)
	}
	fresh := filepath.Join(dir, "unit")
	if err := verifyFlatRuntimeDir(fresh, src); err != nil {
		t.Fatalf("fresh dir on same volume must pass: %v", err)
	}
	if _, err := os.Stat(filepath.Join(fresh, ".cupbearer-probe")); !os.IsNotExist(err) {
		t.Fatal("write probe must be removed after verification")
	}
}

// mustMkdir 建单元运行时目录：newManagedHookEnv 的 fixture 只给出路径，
// 真实流水线里由 verifyFlatRuntimeDir 创建，直写文件的用例需要先建好。
func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestFlatPointerAndDerivation(t *testing.T) {
	o, m, root, _ := newManagedHookEnv(t, "exit 0\n")
	mustMkdir(t, root)
	if err := o.savePointer(m.Project, activePointer{Active: "1.0.0", Previous: "0.9.0", Executable: "svc-a"}); err != nil {
		t.Fatal(err)
	}
	ptr, err := o.loadPointer(m.Project)
	if err != nil || ptr.Active != "1.0.0" || ptr.Previous != "0.9.0" {
		t.Fatalf("pointer roundtrip: %+v err=%v", ptr, err)
	}
	payload := []byte("binary-v1")
	if err := os.WriteFile(filepath.Join(root, "svc-a"), payload, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := o.saveReleaseRecord(m.Project, releaseRecord{Version: "1.0.0", SHA256: shaOf(payload)}); err != nil {
		t.Fatal(err)
	}
	if got := o.flatActiveVersion(m, o.effective(m)); got != "1.0.0" {
		t.Fatalf("pointer-backed active = %q, want 1.0.0", got)
	}
	// 指针与在位字节对不上（崩溃恢复态）：按摘要从存储记录推导。
	if err := os.Remove(o.pointerPath(m.Project)); err != nil {
		t.Fatal(err)
	}
	if got := o.flatActiveVersion(m, o.effective(m)); got != "1.0.0" {
		t.Fatalf("sha-derived active = %q, want 1.0.0", got)
	}
	// 在位字节不属于任何记录 → 未部署态（空）。
	if err := os.WriteFile(filepath.Join(root, "svc-a"), []byte("foreign"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := o.flatActiveVersion(m, o.effective(m)); got != "" {
		t.Fatalf("unrecorded bytes must yield empty active, got %q", got)
	}
}

func TestJournalPendingClassifyAndReconcile(t *testing.T) {
	o, m, root, _ := newManagedHookEnv(t, "exit 0\n")
	_ = m
	mustMkdir(t, root)
	j := o.journal()
	tx, err := j.BeginTx(JournalEntry{TxID: "tx-crash", Project: "svc-a", Op: JournalApply,
		Root: root, Executable: "svc-a", Version: "2.0.0", PrevVer: "1.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	// 崩溃在 activate 中：started 无 done，事务未收口。
	_ = tx.Step("activate", StepStarted, "rename into svc-a")
	tmp := stagedTempName(root, "tx-crash")
	if err := os.WriteFile(tmp, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 在位字节已经是 2.0.0（rename 成功、进程在记账前崩溃）。
	v2 := []byte("binary-v2")
	if err := os.WriteFile(filepath.Join(root, "svc-a"), v2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := o.saveReleaseRecord("svc-a", releaseRecord{Version: "2.0.0", SHA256: shaOf(v2)}); err != nil {
		t.Fatal(err)
	}

	pending, err := j.Pending("svc-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].TxID != "tx-crash" || pending[0].LastStep != "activate" {
		t.Fatalf("pending = %+v", pending)
	}
	if pv, err := j.PendingVersions("svc-a"); err != nil || !pv["2.0.0"] {
		t.Fatalf("pending versions must pin 2.0.0: %v err=%v", pv, err)
	}

	findings, err := o.Reconcile()
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 {
		t.Fatalf("findings = %+v", findings)
	}
	f := findings[0]
	if f.Classification != RecoveryApplied || !f.StaleTempRemoved {
		t.Fatalf("reconcile result = %+v", f)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatal("stale incoming temp must be cleaned by reconcile")
	}

	// 收口后的事务不再出现在未收口集合。
	if err := tx.Close(TxDone, "done"); err != nil {
		t.Fatal(err)
	}
	if pending, err := j.Pending("svc-a"); err != nil || len(pending) != 0 {
		t.Fatalf("closed tx must not stay pending: %+v err=%v", pending, err)
	}

	// 分类矩阵（纯函数口径）。
	if got := Classify(PendingTx{}, "", "a", "b", false); got != RecoveryNotActivated {
		t.Fatalf("activate never started must be not_activated, got %s", got)
	}
	if got := Classify(PendingTx{}, "a", "a", "b", true); got != RecoveryApplied {
		t.Fatalf("installed matches new version must be applied, got %s", got)
	}
	if got := Classify(PendingTx{}, "b", "a", "b", true); got != RecoveryReverted {
		t.Fatalf("installed matches previous must be reverted, got %s", got)
	}
	if got := Classify(PendingTx{}, "c", "a", "b", true); got != RecoveryHalfApplied {
		t.Fatalf("installed matches neither must be half_applied, got %s", got)
	}
	if got := Classify(PendingTx{}, "", "a", "b", true); got != RecoveryIndeterminate {
		t.Fatalf("missing installed evidence must be indeterminate, got %s", got)
	}
}

// startFlatHealth 起一个恒健康的探测面（返回关闭函数）。
func startFlatHealth(t *testing.T, m *manifest.Manifest) func() {
	t.Helper()
	return startFlatHealthFn(t, m, func() bool { return true })
}

// startFlatHealthFn 的应答由 healthy 谓词决定——自动回滚用例用它把
// 「服务健康」建模成「在位字节是已知好版本」，探测时序完全确定。
func startFlatHealthFn(t *testing.T, m *manifest.Manifest, healthy func() bool) func() {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if healthy() {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	})}
	go func() { _ = server.Serve(ln) }()
	m.Facts.Ports = []manifest.Port{{Name: "http", Port: port}}
	m.Facts.Health.HTTP = &manifest.HTTPProbe{PortName: "http", Path: "/healthz", ExpectStatus: 200, TimeoutSeconds: 1, IntervalSeconds: 1, Retries: 1}
	return func() { _ = server.Close() }
}

func writeFlatArtifact(t *testing.T, m *manifest.Manifest, payload []byte) {
	t.Helper()
	if err := os.WriteFile(m.Baremetal.Artifact.LocalPath, payload, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.Baremetal.Artifact.LocalPath+".sha256", []byte(shaOf(payload)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDeployFlatLifecycle(t *testing.T) {
	o, m, root, stub := newManagedHookEnv(t, `printf x >> "$HA_RELEASE_DIR/calls"`+"\n")
	stop := startFlatHealth(t, m)
	defer stop()

	// 首部署：扁平激活 + 存储落账 + journal 收口 + 无 legacy 残留。
	v1 := []byte("binary-v1")
	writeFlatArtifact(t, m, v1)
	run1 := &Run{ID: "run-flat-1", Results: map[string]*ProjectResult{}}
	first := &ProjectResult{}
	run1.Results[m.Project] = first
	o.deployManaged(context.Background(), run1, m, o.effective(m), first)
	if first.Outcome != OutcomeDeployed {
		t.Fatalf("first flat deploy failed: %+v", first)
	}
	if first.Layout != string(LayoutFlatRuntimeDir) || first.RuntimeDir != root {
		t.Fatalf("result must carry runtime dir + layout: %+v", first)
	}
	if first.ActiveVersion != "1.0.0" {
		t.Fatalf("active = %q", first.ActiveVersion)
	}
	if run1.Backend != string(BackendOrdinaryDir) || run1.TxID == "" {
		t.Fatalf("run must record backend + tx id: %+v", run1)
	}
	in, err := os.ReadFile(filepath.Join(root, "svc-a"))
	if err != nil || string(in) != string(v1) {
		t.Fatalf("flat runtime exe must hold v1 bytes: %q err=%v", in, err)
	}
	if _, err := os.Lstat(filepath.Join(root, "current")); !os.IsNotExist(err) {
		t.Fatal("flat activation must not create a current symlink")
	}
	if _, err := os.Stat(filepath.Join(root, "releases")); !os.IsNotExist(err) {
		t.Fatal("flat activation must not create releases/ under the unit dir")
	}
	relDir := o.storageReleaseDir(m.Project, "1.0.0")
	if _, err := os.Stat(filepath.Join(relDir, "svc-a")); err != nil {
		t.Fatalf("release bytes must live in cupbearer storage: %v", err)
	}
	if _, err := os.Stat(filepath.Join(relDir, "calls")); err != nil {
		t.Fatalf("hooks must run in the storage release dir: %v", err)
	}
	payload := stub.payloads["svc-a"].Content
	if !strings.Contains(payload, "exec ./svc-a") || strings.Contains(payload, "./current/") {
		t.Fatalf("tinyvisor script must reference the flat stable path:\n%s", payload)
	}
	if stub.restartCount("svc-a") != 1 {
		t.Fatalf("first deploy must restart once, got %d", stub.restartCount("svc-a"))
	}
	jl, err := os.ReadFile(o.journal().path(m.Project))
	if err != nil || !strings.Contains(string(jl), `"state":"tx_done"`) {
		t.Fatalf("journal must be fsynced and closed: %q err=%v", jl, err)
	}

	// 幂等重跑：版本一致、字节未变、脚本无漂移、已健康 → 零动作。
	second := &ProjectResult{}
	o.deployManaged(context.Background(), &Run{ID: "run-flat-2", Results: map[string]*ProjectResult{}}, m, o.effective(m), second)
	if second.Outcome != OutcomeUpToDate {
		t.Fatalf("unchanged re-run must be up-to-date: %+v", second)
	}
	if stub.restartCount("svc-a") != 1 {
		t.Fatalf("up-to-date must not restart, got %d", stub.restartCount("svc-a"))
	}

	// 同版本换字节：hooks 重跑、重启、在位字节更新。
	v2 := []byte("binary-v2-longer")
	writeFlatArtifact(t, m, v2)
	third := &ProjectResult{}
	o.deployManaged(context.Background(), &Run{ID: "run-flat-3", Results: map[string]*ProjectResult{}}, m, o.effective(m), third)
	if third.Outcome != OutcomeDeployed || stub.restartCount("svc-a") != 2 {
		t.Fatalf("same-version byte change must redeploy: %+v restarts=%d", third, stub.restartCount("svc-a"))
	}
	in, _ = os.ReadFile(filepath.Join(root, "svc-a"))
	if string(in) != string(v2) {
		t.Fatalf("runtime exe must hold v2 bytes, got %q", in)
	}
	calls, err := os.ReadFile(filepath.Join(relDir, "calls"))
	// fixture 只有一个动作（after-file-update）：每次真实写追加一个 x。
	if err != nil || string(calls) != "xx" {
		t.Fatalf("file-update action must run once per actual write (2 writes so far): %q err=%v", calls, err)
	}

	// 新版本部署：previous 指针落在上一版本。
	m.ServiceVersion = "1.1.0"
	v3 := []byte("binary-v3")
	writeFlatArtifact(t, m, v3)
	fourth := &ProjectResult{}
	o.deployManaged(context.Background(), &Run{ID: "run-flat-4", Results: map[string]*ProjectResult{}}, m, o.effective(m), fourth)
	if fourth.Outcome != OutcomeDeployed {
		t.Fatalf("v1.1.0 deploy failed: %+v", fourth)
	}
	ptr, err := o.loadPointer(m.Project)
	if err != nil || ptr.Active != "1.1.0" || ptr.Previous != "1.0.0" {
		t.Fatalf("pointer after version bump = %+v err=%v", ptr, err)
	}
}

func TestDeployFlatHookFailureKeepsCurrentBytes(t *testing.T) {
	o, m, root, _ := newManagedHookEnv(t, "exit 9\n")
	stop := startFlatHealth(t, m)
	defer stop()
	mustMkdir(t, root)
	if err := os.WriteFile(filepath.Join(root, "svc-a"), []byte("old-bytes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := o.saveReleaseRecord(m.Project, releaseRecord{Version: "0.9.0", SHA256: shaOf([]byte("old-bytes"))}); err != nil {
		t.Fatal(err)
	}
	if err := o.savePointer(m.Project, activePointer{Active: "0.9.0", Executable: "svc-a"}); err != nil {
		t.Fatal(err)
	}
	res := &ProjectResult{ActiveVersion: "0.9.0"}
	o.deployManaged(context.Background(), &Run{ID: "run-flat-hook", Results: map[string]*ProjectResult{}}, m, o.effective(m), res)
	if res.Outcome != OutcomeFailed {
		t.Fatalf("hook failure must fail the run: %+v", res)
	}
	in, err := os.ReadFile(filepath.Join(root, "svc-a"))
	if err != nil || string(in) != "old-bytes" {
		t.Fatalf("activation must not have happened: %q err=%v", in, err)
	}
	if res.ActiveVersion != "0.9.0" {
		t.Fatalf("active version must stay 0.9.0, got %q", res.ActiveVersion)
	}
	jl, _ := os.ReadFile(o.journal().path(m.Project))
	if !strings.Contains(string(jl), `"state":"tx_failed"`) {
		t.Fatalf("failed tx must be journalised: %s", jl)
	}
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".cupbearer-") {
			t.Fatalf("staged temp must be cleaned on failure: %s", e.Name())
		}
	}
}

func TestDeployFlatHealthFailureAutoRollback(t *testing.T) {
	o, m, root, stub := newManagedHookEnv(t, "exit 0\n")
	v1 := []byte("binary-v1")
	// 健康语义 = 在位字节是已知好版本：坏版本重启后探测必失败，
	// 自动回滚换回好字节后探测又成功——时序确定，无竞态。
	exe := filepath.Join(root, "svc-a")
	stop := startFlatHealthFn(t, m, func() bool {
		data, err := os.ReadFile(exe)
		return err == nil && string(data) == string(v1)
	})
	defer stop()
	writeFlatArtifact(t, m, v1)
	run1 := &Run{ID: "run-ab-1", Results: map[string]*ProjectResult{}}
	first := &ProjectResult{}
	run1.Results[m.Project] = first
	o.deployManaged(context.Background(), run1, m, o.effective(m), first)
	if first.Outcome != OutcomeDeployed {
		t.Fatalf("baseline deploy failed: %+v", first)
	}
	// 新版本坏字节：重启能发出、健康判定必失败 → 自动换回上一版本。
	m.ServiceVersion = "2.0.0"
	writeFlatArtifact(t, m, []byte("broken-v2"))
	run2 := &Run{ID: "run-ab-2", Results: map[string]*ProjectResult{}}
	second := &ProjectResult{}
	run2.Results[m.Project] = second
	o.deployManaged(context.Background(), run2, m, o.effective(m), second)
	if second.Outcome != OutcomeRolledBack {
		t.Fatalf("failed health must auto-rollback: %+v", second)
	}
	if second.ActiveVersion != "1.0.0" {
		t.Fatalf("rollback target must be 1.0.0, got %q", second.ActiveVersion)
	}
	if !strings.Contains(second.Detail, "auto-rolled back to 1.0.0") {
		t.Fatalf("detail must announce the rollback: %q", second.Detail)
	}
	if run2.TxID == "" {
		t.Fatalf("run must record its tx id: %+v", run2)
	}
	in, err := os.ReadFile(exe)
	if err != nil || string(in) != string(v1) {
		t.Fatalf("rolled-back exe must hold v1 bytes: %q err=%v", in, err)
	}
	if stub.restartCount("svc-a") < 3 {
		t.Fatalf("rollback must restart again, got %d", stub.restartCount("svc-a"))
	}
	ptr, _ := o.loadPointer(m.Project)
	if ptr.Active != "1.0.0" || ptr.Previous != "2.0.0" {
		t.Fatalf("pointer after auto-rollback = %+v", ptr)
	}
	jl, _ := os.ReadFile(o.journal().path(m.Project))
	if !strings.Contains(string(jl), `"state":"tx_rolled_back"`) {
		t.Fatalf("auto-rollback must close the tx as rolled_back: %s", jl)
	}
}

func TestRollbackFlatManaged(t *testing.T) {
	o, m, root, stub := newManagedHookEnv(t, "exit 0\n")
	stop := startFlatHealth(t, m)
	defer stop()
	writeFlatArtifact(t, m, []byte("binary-v1"))
	first := &ProjectResult{}
	o.deployManaged(context.Background(), &Run{ID: "run-rb-1", Results: map[string]*ProjectResult{}}, m, o.effective(m), first)
	m.ServiceVersion = "1.1.0"
	writeFlatArtifact(t, m, []byte("binary-v1.1"))
	second := &ProjectResult{}
	o.deployManaged(context.Background(), &Run{ID: "run-rb-2", Results: map[string]*ProjectResult{}}, m, o.effective(m), second)
	if second.Outcome != OutcomeDeployed {
		t.Fatalf("upgrade deploy failed: %+v", second)
	}
	before := stub.restartCount("svc-a")

	candidates, err := o.candidatesOf(m, o.effective(m))
	if err != nil || len(candidates) != 2 {
		t.Fatalf("stored candidates = %v err=%v", candidates, err)
	}
	run := &Run{ID: "run-rb-3", Type: "rollback", Results: map[string]*ProjectResult{}, Order: []string{m.Project}}
	res := &ProjectResult{Project: m.Project, StartedAt: time.Now(), ActiveVersion: "1.1.0"}
	run.Results[m.Project] = res
	o.rollbackFlatManaged(run, m, o.effective(m), res, "1.0.0", false)
	if res.Outcome != OutcomeRolledBack {
		t.Fatalf("explicit rollback failed: %+v", res)
	}
	if res.ActiveVersion != "1.0.0" {
		t.Fatalf("rolled-back active = %q", res.ActiveVersion)
	}
	in, err := os.ReadFile(filepath.Join(root, "svc-a"))
	if err != nil || string(in) != "binary-v1" {
		t.Fatalf("rolled-back bytes must be v1: %q err=%v", in, err)
	}
	if stub.restartCount("svc-a") != before+1 {
		t.Fatalf("rollback must restart exactly once more")
	}
	ptr, _ := o.loadPointer(m.Project)
	if ptr.Active != "1.0.0" || ptr.Previous != "1.1.0" {
		t.Fatalf("pointer after rollback = %+v", ptr)
	}
	if run.State != "done" {
		t.Fatalf("rollback run must be closed: %+v", run)
	}
	jl, _ := os.ReadFile(o.journal().path(m.Project))
	if !strings.Contains(string(jl), `"op":"rollback"`) || !strings.Contains(string(jl), `"state":"tx_rolled_back"`) {
		t.Fatalf("rollback tx must be journalised: %s", jl)
	}
}

func TestPruneStorageReleasesKeepsActivePlusOneAndPending(t *testing.T) {
	o, m, root, _ := newManagedHookEnv(t, "exit 0\n")
	_ = root
	for _, v := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0"} {
		if err := o.saveReleaseRecord(m.Project, releaseRecord{Version: v, SHA256: shaOf([]byte(v)), StoredAt: time.Now().Add(time.Duration(len(v)) * time.Second)}); err != nil {
			t.Fatal(err)
		}
		dir := o.storageReleaseDir(m.Project, v)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "svc-a"), []byte(v), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// 未收口事务引用 1.2.0：即使不在保留窗口也必须钉住。
	tx, err := o.journal().BeginTx(JournalEntry{TxID: "tx-pin", Project: m.Project, Op: JournalApply, Root: root, Version: "1.2.0"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Close(TxDone, "") }()
	if err := o.pruneStorageReleases(m.Project, "1.3.0", "1.0.0"); err != nil {
		t.Fatal(err)
	}
	kept := map[string]bool{}
	for _, v := range o.listStorageReleases(m.Project) {
		kept[v] = true
	}
	if !kept["1.3.0"] || !kept["1.0.0"] || !kept["1.2.0"] {
		t.Fatalf("active/previous/pending must survive prune: %v", kept)
	}
	if kept["1.1.0"] {
		t.Fatalf("out-of-window release must be pruned: %v", kept)
	}
}

func TestBackendForSelection(t *testing.T) {
	o, m, root, _ := newManagedHookEnv(t, "exit 0\n")
	eff := o.effective(m)
	_ = root
	if got := o.backendFor(m, eff); got != string(BackendOrdinaryDir) {
		t.Fatalf("default backend must be ordinary_dir, got %q", got)
	}
	o.cfg.Orchestration.BaremetalBackend = map[string]string{"*": string(BackendOverlayfs)}
	if got := o.backendFor(m, eff); got != string(BackendOverlayfs) {
		t.Fatalf("wildcard selection ignored: %q", got)
	}
	o.cfg.Orchestration.BaremetalBackend["svc-a"] = string(BackendOrdinaryDir)
	if got := o.backendFor(m, eff); got != string(BackendOrdinaryDir) {
		t.Fatalf("per-target selection must beat the wildcard: %q", got)
	}
	if implementedBackend(string(BackendOverlayfs)) || !implementedBackend(string(BackendOrdinaryDir)) {
		t.Fatal("only ordinary_dir is implemented this phase")
	}
	// 词表与契约 StorageBackend 枚举逐一对齐（合同优先于规格措辞）。
	want := map[string]bool{"ordinary_dir": true, "overlayfs": true, "reflink": true,
		"btrfs_subvolume": true, "apfs_clone": true, "refs_block_clone": true,
		"vss_consistent_source": true, "zfs_clone": true}
	got := map[string]bool{}
	for _, b := range knownBackends() {
		got[string(b)] = true
	}
	if len(got) != len(want) {
		t.Fatalf("backend vocabulary size drifted: %v", got)
	}
	for k := range want {
		if !got[k] {
			t.Fatalf("contract backend name %q missing from vocabulary", k)
		}
	}
}

// 契约 1.19.0 多产物：附属单元复用同一条取包链路，与主可执行文件同批落进存储侧
// 同一个 release 目录；运行时目录只放被激活的主单元，附属条目只上报已核实的事实。
func TestDeployFlatCompanionArtifacts(t *testing.T) {
	o, m, root, _ := newManagedHookEnv(t, "")
	stop := startFlatHealth(t, m)
	defer stop()
	writeFlatArtifact(t, m, []byte("binary-v1"))
	worker := m.Baremetal.Artifact.LocalPath + "-worker"
	if err := os.WriteFile(worker, []byte("worker-v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(worker+".sha256", []byte(shaOf([]byte("worker-v1"))+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m.Baremetal.Artifacts = []manifest.ArtifactSpec{
		m.Baremetal.Artifact,
		{Source: "local_path", LocalPath: worker, Unit: "worker"},
	}

	run := &Run{ID: "run-flat-companion", Results: map[string]*ProjectResult{}}
	res := &ProjectResult{}
	run.Results[m.Project] = res
	o.deployManaged(context.Background(), run, m, o.effective(m), res)
	if res.Outcome != OutcomeDeployed {
		t.Fatalf("多产物部署必须成功: %+v", res)
	}
	relDir := o.storageReleaseDir(m.Project, "1.0.0")
	if raw, err := os.ReadFile(filepath.Join(relDir, "worker")); err != nil || string(raw) != "worker-v1" {
		t.Fatalf("附属单元字节必须落进同一个 release 目录: %q err=%v", raw, err)
	}
	if _, err := os.Stat(filepath.Join(root, "worker")); !os.IsNotExist(err) {
		t.Fatal("附属单元不参与激活，不得出现在运行时目录")
	}
	if len(res.Artifacts) != 2 {
		t.Fatalf("artifacts = %+v, want 主单元在前 + 附属单元", res.Artifacts)
	}
	if res.Artifacts[0].Unit != "" || res.Artifacts[0].Version != "1.0.0" || res.Artifacts[0].RuntimeDir != root {
		t.Fatalf("主单元条目 = %+v", res.Artifacts[0])
	}
	comp := res.Artifacts[1]
	if comp.Unit != "worker" || comp.Source != "local_path" ||
		comp.Digest != "sha256:"+shaOf([]byte("worker-v1")) || comp.Version != "1.0.0" {
		t.Fatalf("附属条目 = %+v, want 按自己的声明上报并随本轮 release 版本", comp)
	}
	if comp.RuntimeDir != "" || comp.BinaryPath != "" {
		t.Fatalf("附属条目不得声称自己被激活: %+v", comp)
	}
	// 契约 DeployDeliveryArtifact 的 required 是 [service, unit, version]。
	for i, ref := range res.Artifacts {
		view := jsonKeys(t, ref)
		for _, key := range []string{"service", "unit", "version"} {
			if _, ok := view[key]; !ok {
				t.Fatalf("artifacts[%d] 缺契约 required 键 %q: %v", i, key, view)
			}
		}
	}
}

// 只声明单产物的清单：运行结果不得出现 artifacts 键（旧响应逐字节不变）。
func TestDeployFlatSingleArtifactKeepsShape(t *testing.T) {
	o, m, _, _ := newManagedHookEnv(t, "")
	stop := startFlatHealth(t, m)
	defer stop()
	writeFlatArtifact(t, m, []byte("binary-v2"))
	run := &Run{ID: "run-flat-single", Results: map[string]*ProjectResult{}}
	res := &ProjectResult{}
	run.Results[m.Project] = res
	o.deployManaged(context.Background(), run, m, o.effective(m), res)
	if res.Outcome != OutcomeDeployed {
		t.Fatalf("单产物部署必须成功: %+v", res)
	}
	if len(res.Artifacts) != 0 {
		t.Fatalf("单产物运行不得上报 artifacts: %+v", res.Artifacts)
	}
	if _, ok := jsonKeys(t, res)["artifacts"]; ok {
		t.Fatal("单产物运行的结果 JSON 不得新增 artifacts 键")
	}
}
