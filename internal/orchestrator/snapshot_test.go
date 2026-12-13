package orchestrator

// 快照面测试（规格 §3 受保护路径捕获、§9 目录与可用性、§10 保留规则与钉住）。
// 单元目录用 newManagedHookEnv 的 legacy 托管 fixture，声明 state_root 即进入
// 快照语义；直写文件的用例先 mustMkdir 建运行时目录。

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"HA-Cupbearer/internal/manifest"
	"HA-Cupbearer/internal/models"
)

// snapEnv 给出一个声明了受保护路径的扁平托管单元。state_root 是相对安装根的
// 受保护状态目录（契约 declared_state_root），声明即整棵树纳入恢复范围。
func snapEnv(t *testing.T, declared ...string) (*Orchestrator, *manifest.Manifest, string) {
	t.Helper()
	o, m, root, _ := newManagedHookEnv(t, "exit 0\n")
	mustMkdir(t, root)
	m.Baremetal.StateRoot = "data"
	m.Baremetal.ProtectedPaths = declared
	return o, m, root
}

// writeUnitFile 在单元根下写一个受保护文件。
func writeUnitFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	mustMkdir(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// mustCapture 走 journal 事务捕获一个基线，并按 state 收口（模拟 closeTx）。
func mustCapture(t *testing.T, o *Orchestrator, m *manifest.Manifest, txID string, version string, state JournalState) *snapshotRecord {
	t.Helper()
	tx, err := o.journal().BeginTx(JournalEntry{TxID: txID, Project: m.Project,
		Op: JournalApply, Version: version, State: StepStarted, Step: "stage"})
	if err != nil {
		t.Fatal(err)
	}
	out := o.captureSnapshotTx(m, o.effective(m), tx, "deploy:run-"+txID, version, "", "manual")
	if out.Err != nil {
		t.Fatalf("capture %s: %v", txID, out.Err)
	}
	if err := tx.Close(state, "closed"); err != nil {
		t.Fatal(err)
	}
	o.settleSnapshotTx(m.Project, txID, state)
	rec, err := o.loadSnapshotRecord(m.Project, out.ID)
	if err != nil {
		t.Fatalf("record %s: %v", out.ID, err)
	}
	return rec
}

func entryOf(t *testing.T, rec *snapshotRecord, rel string) snapshotEntry {
	t.Helper()
	for _, e := range rec.Entries {
		if e.Rel == rel {
			return e
		}
	}
	t.Fatalf("listing has no entry %q (have %d entries)", rel, len(rec.Entries))
	return snapshotEntry{}
}

// TestSnapshotCaptureRecordsProtectedTree 覆盖 §3 的捕获要求：目录递归、符号链接
// 不跟随、缺失路径记录、文件摘要，以及载荷落进 Cupbearer 存储而非单元目录。
func TestSnapshotCaptureRecordsProtectedTree(t *testing.T) {
	o, m, root := snapEnv(t, "config", "latest", "never/created")
	stop := startFlatHealth(t, m)
	defer stop()
	writeUnitFile(t, root, "data/app.db", "state-v1")
	writeUnitFile(t, root, "config/app.toml", "k = 1")
	mustMkdir(t, filepath.Join(root, "config", "empty"))
	if err := os.Symlink("data/app.db", filepath.Join(root, "latest")); err != nil {
		t.Fatal(err)
	}

	v1 := []byte("binary-v1")
	writeFlatArtifact(t, m, v1)
	run := &Run{ID: "run-snap", Results: map[string]*ProjectResult{}}
	res := &ProjectResult{}
	run.Results[m.Project] = res
	o.deployManaged(context.Background(), run, m, o.effective(m), res)
	if res.Outcome != OutcomeDeployed {
		t.Fatalf("deploy failed: %+v (%s)", res.Outcome, res.Detail)
	}
	if res.SnapshotID == "" || res.SnapshotStatus != string(SnapshotAvailable) {
		t.Fatalf("snapshot fields missing: id=%q status=%q", res.SnapshotID, res.SnapshotStatus)
	}
	if len(run.SnapshotIDs) != 1 || run.SnapshotIDs[0] != res.SnapshotID {
		t.Fatalf("run.snapshot_ids = %v", run.SnapshotIDs)
	}
	rec, err := o.loadSnapshotRecord(m.Project, res.SnapshotID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Availability != SnapshotAvailable || rec.PinnedRecovery || rec.ExpiresAt == nil {
		t.Fatalf("收口成功后应已解除钉住并给出到期时刻: %+v", rec)
	}
	if rec.TxID == "" || rec.Backend != string(BackendOrdinaryDir) || rec.BootID == "" {
		t.Fatalf("record identity incomplete: %+v", rec)
	}
	if rec.Capture.Consistency != snapshotConsistencyLiveCopy || rec.Capture.SymlinksRecorded != 1 {
		t.Fatalf("capture meta wrong: %+v", rec.Capture)
	}
	if !slices.Contains(rec.Capture.AbsentPaths, "never/created") {
		t.Fatalf("缺失路径必须记录: %+v", rec.Capture.AbsentPaths)
	}
	if rec.LogicalSize != int64(len("state-v1")+len("k = 1")) {
		t.Fatalf("logical size = %d", rec.LogicalSize)
	}
	if rec.BaselineDigest == "" || !strings.HasPrefix(rec.BaselineDigest, "sha256:") {
		t.Fatalf("baseline digest = %q", rec.BaselineDigest)
	}
	if !slices.Contains(rec.Restore.MetadataPreserved, "symlinks") || !rec.Restore.RequiresWriterGate {
		t.Fatalf("restore meta wrong: %+v", rec.Restore)
	}
	if rec.Scope.DeclaredStateRoot != "data" || rec.Scope.RootLabel != "runtime_dir" {
		t.Fatalf("scope = %+v", rec.Scope)
	}
	dbEntry := entryOf(t, rec, "data/app.db")
	if dbEntry.Kind != "file" || dbEntry.Digest != shaOf([]byte("state-v1")) {
		t.Fatalf("file entry wrong: %+v", dbEntry)
	}
	linkEntry := entryOf(t, rec, "latest")
	if linkEntry.Kind != "symlink" || linkEntry.Link != "data/app.db" {
		t.Fatalf("symlink must be recorded, not followed: %+v", linkEntry)
	}
	entryOf(t, rec, "config")
	entryOf(t, rec, "config/empty")

	// 载荷字节存 Cupbearer 存储目录，且符号链接在载荷里仍是符号链接。
	if !strings.HasPrefix(rec.dir, o.cfg.Orchestration.StateDir) {
		t.Fatalf("snapshot dir must live in cupbearer state: %s", rec.dir)
	}
	got, err := os.ReadFile(filepath.Join(rec.payloadDir(), "data", "app.db"))
	if err != nil || string(got) != "state-v1" {
		t.Fatalf("payload bytes = %q err=%v", got, err)
	}
	tgt, err := os.Readlink(filepath.Join(rec.payloadDir(), "latest"))
	if err != nil || tgt != "data/app.db" {
		t.Fatalf("payload symlink = %q err=%v", tgt, err)
	}
	if _, err := os.Stat(filepath.Join(rec.payloadDir(), "config", "empty")); err != nil {
		t.Fatalf("empty dir must be retained: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rec.dir, "listing.json")); err != nil {
		t.Fatalf("listing.json missing: %v", err)
	}
	// 单元目录不被快照污染。
	if _, err := os.Stat(filepath.Join(root, "snapshots")); !os.IsNotExist(err) {
		t.Fatal("snapshots must not be written under the unit dir")
	}
}

// TestSnapshotSkippedWithoutDeclaration：没有声明就没有基线，但也不阻断部署。
func TestSnapshotSkippedWithoutDeclaration(t *testing.T) {
	o, m, _ := snapEnv(t)
	m.Baremetal.StateRoot = ""
	stop := startFlatHealth(t, m)
	defer stop()
	writeFlatArtifact(t, m, []byte("binary-v1"))
	res := &ProjectResult{}
	run := &Run{ID: "run-nosnap", Results: map[string]*ProjectResult{m.Project: res}}
	o.deployManaged(context.Background(), run, m, o.effective(m), res)
	if res.Outcome != OutcomeDeployed {
		t.Fatalf("deploy failed: %+v", res.Detail)
	}
	if res.SnapshotStatus != string(SnapshotSkipped) || res.SnapshotID != "" {
		t.Fatalf("undeclared unit must report skipped: %+v", res)
	}
	if len(run.SnapshotIDs) != 0 {
		t.Fatalf("no snapshot ids expected, got %v", run.SnapshotIDs)
	}
	if recs, _ := o.snapshotRecords(""); len(recs) != 0 {
		t.Fatalf("catalogue must stay empty: %d", len(recs))
	}
}

// TestSnapshotBadDeclarationBlocksActivation：与可执行文件重叠、越出授权根的声明
// 都不能静默放过——基线建不起来就不激活（§3）。
func TestSnapshotBadDeclarationBlocksActivation(t *testing.T) {
	o, m, root := snapEnv(t, "svc-a") // 与单元可执行文件重叠
	if _, _, err := o.protectedDeclaration(m, o.effective(m)); err == nil {
		t.Fatal("declaration overlapping the owned executable must be rejected")
	}
	escape := &manifest.Manifest{}
	*escape = *m
	escape.Baremetal.ProtectedPaths = []string{"../outside"}
	if _, _, err := o.protectedDeclaration(escape, o.effective(escape)); err == nil {
		t.Fatal("declaration outside the authorized root must be rejected")
	}
	absolute := &manifest.Manifest{}
	*absolute = *m
	absolute.Baremetal.ProtectedPaths = []string{"/etc/shadow"}
	if _, _, err := o.protectedDeclaration(absolute, o.effective(absolute)); err == nil {
		t.Fatal("absolute declaration must be rejected")
	}

	stop := startFlatHealth(t, m)
	defer stop()
	writeUnitFile(t, root, "data/app.db", "state-v1")
	writeFlatArtifact(t, m, []byte("binary-v1"))
	res := &ProjectResult{}
	run := &Run{ID: "run-baddecl", Results: map[string]*ProjectResult{m.Project: res}}
	o.deployManaged(context.Background(), run, m, o.effective(m), res)
	if res.Outcome != OutcomeFailed || !strings.Contains(res.Detail, "snapshot_capture_failed") {
		t.Fatalf("bad declaration must block the run: %+v (%s)", res.Outcome, res.Detail)
	}
	if _, err := os.Stat(filepath.Join(root, "svc-a")); !os.IsNotExist(err) {
		t.Fatal("activation must not install bytes when the baseline failed")
	}
	if recs, _ := o.snapshotRecords(""); len(recs) != 0 {
		t.Fatalf("failed capture must leave no catalogue record: %d", len(recs))
	}
	var step *StepRecord
	for i := range res.Steps {
		if res.Steps[i].Name == "snapshot" {
			step = &res.Steps[i]
		}
	}
	if step == nil || step.OK {
		t.Fatalf("snapshot step must be recorded as failed: %+v", step)
	}
}

// TestSnapshotRetentionRules 覆盖 §10 的四条保留规则：更早启动、到期时长、
// 每单元 eligible 数量、字节帽——清理只删载荷，目录记录与原因永久保留。
func TestSnapshotRetentionRules(t *testing.T) {
	o, m, root := snapEnv(t)
	writeUnitFile(t, root, "data/blob", strings.Repeat("x", 512))
	o.cfg.Orchestration.Retention = models.SnapshotRetentionConfig{AgeHours: 24, MaxEligible: 2}

	ids := make([]string, 0, 4)
	for i := range 4 {
		txID := "tx-ret-" + string(rune('a'+i))
		rec := mustCapture(t, o, m, txID, "1.0."+string(rune('0'+i)), TxDone)
		ids = append(ids, rec.SnapshotID)
	}
	// 每次收口都会套用规则：第 3、4 个落成后，最旧的两个 eligible 被数量规则驱逐。
	state := func(id string) (SnapshotStatus, string, bool) {
		t.Helper()
		rec, err := o.loadSnapshotRecord(m.Project, id)
		if err != nil {
			t.Fatal(err)
		}
		return rec.Availability, rec.Audit.EvictedReason, rec.hasPayload()
	}
	if s, reason, payload := state(ids[0]); s != SnapshotExpired || reason != EvictCount || payload {
		t.Fatalf("oldest eligible must be count-evicted: %s/%s/payload=%v", s, reason, payload)
	}
	if s, reason, payload := state(ids[1]); s != SnapshotExpired || reason != EvictCount || payload {
		t.Fatalf("second oldest must be count-evicted: %s/%s/payload=%v", s, reason, payload)
	}
	for _, id := range ids[2:] {
		if s, _, payload := state(id); s != SnapshotAvailable || !payload {
			t.Fatalf("newest eligible must survive: %s payload=%v", s, payload)
		}
	}
	// 记录永不清除：四个目录都在，都带 evicted_reason。
	entries, err := os.ReadDir(o.snapshotUnitDir(m.Project))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 4 {
		t.Fatalf("catalogue records must outlive payloads, got %d", len(entries))
	}

	// 到期时长：把最新的两个到期时刻挪到过去。
	for _, id := range ids[2:] {
		rec, err := o.loadSnapshotRecord(m.Project, id)
		if err != nil {
			t.Fatal(err)
		}
		past := time.Now().UTC().Add(-time.Hour)
		rec.ExpiresAt = &past
		if err := o.saveSnapshotRecord(rec); err != nil {
			t.Fatal(err)
		}
	}
	o.applySnapshotRetention(m.Project)
	for _, id := range ids[2:] {
		if s, reason, payload := state(id); s != SnapshotExpired || reason != EvictAge || payload {
			t.Fatalf("expired baselines must be age-evicted: %s/%s payload=%v", s, reason, payload)
		}
	}

	// 更早启动遗留的已收口历史：boot 标识不同即过期。
	bootRec := mustCapture(t, o, m, "tx-ret-boot", "1.0.9", TxDone)
	rec, err := o.loadSnapshotRecord(m.Project, bootRec.SnapshotID)
	if err != nil {
		t.Fatal(err)
	}
	rec.BootID = "boot-of-an-earlier-era"
	if err := o.saveSnapshotRecord(rec); err != nil {
		t.Fatal(err)
	}
	o.applySnapshotRetention(m.Project)
	if s, reason, payload := state(bootRec.SnapshotID); s != SnapshotExpired || reason != EvictBoot || payload {
		t.Fatalf("earlier-boot history must be boot-evicted: %s/%s payload=%v", s, reason, payload)
	}
}

// TestSnapshotByteCapAndPin 覆盖字节帽与钉住：钉住的基线不因容量被牺牲，
// 超出部分通过容量压力上报。
func TestSnapshotByteCapAndPin(t *testing.T) {
	o, m, root := snapEnv(t)
	writeUnitFile(t, root, "data/blob", strings.Repeat("y", 1024))
	o.cfg.Orchestration.Retention = models.SnapshotRetentionConfig{
		ProjectBytes: map[string]int64{m.Project: 1500}}

	a := mustCapture(t, o, m, "tx-cap-a", "1.0.0", TxDone)
	b := mustCapture(t, o, m, "tx-cap-b", "1.0.1", TxDone)
	for _, rec := range []*snapshotRecord{a, b} {
		if rec.LogicalSize != 1024 {
			t.Fatalf("logical size = %d", rec.LogicalSize)
		}
	}
	if ca, _ := o.loadSnapshotRecord(m.Project, a.SnapshotID); ca.Availability != SnapshotExpired ||
		ca.Audit.EvictedReason != EvictSpace || ca.Audit.EvictedCapScope != "project" || ca.hasPayload() {
		t.Fatalf("byte cap must evict oldest with reason space: %+v", ca)
	}
	usage := o.RetentionUsage()
	if len(usage) != 1 || usage[0].Project != m.Project {
		t.Fatalf("retention usage = %+v", usage)
	}
	if usage[0].Usage.SnapshotsTotal != 2 || usage[0].Usage.EligibleCount != 1 ||
		usage[0].Usage.LogicalBytes != 1024 || usage[0].Usage.PinnedCount != 0 {
		t.Fatalf("usage counters wrong: %+v", usage[0].Usage)
	}
	if usage[0].Usage.PhysicalBytes == nil || *usage[0].Usage.PhysicalBytes != 1024 {
		t.Fatalf("ordinary_dir copies report physical bytes: %+v", usage[0].Usage)
	}
	if usage[0].Policy.Source != "project" || usage[0].Policy.AgeHours != 24 ||
		usage[0].Policy.MaxEligibleCount != defaultSnapshotEligible || usage[0].Policy.OperatorBytes != nil ||
		*usage[0].Policy.ProjectBytes != 1500 {
		t.Fatalf("policy = %+v", usage[0].Policy)
	}
	if len(usage[0].Evictions) != 1 || usage[0].Evictions[0].SnapshotID != a.SnapshotID ||
		usage[0].Evictions[0].Reason != EvictSpace || usage[0].Evictions[0].CapScope != "project" ||
		*usage[0].Evictions[0].ReleasedBytes != 1024 {
		t.Fatalf("evictions = %+v", usage[0].Evictions)
	}
	if usage[0].CapacityPressure != nil {
		t.Fatalf("no capacity pressure while pinned bytes fit the cap: %+v", usage[0].CapacityPressure)
	}

	// 钉住的基线不得被容量规则牺牲；腾不出空间时上报容量压力。
	pinned := mustCapture(t, o, m, "tx-cap-pin", "1.0.2", TxFailed)
	if !pinned.PinnedRecovery {
		t.Fatal("failed transaction must keep the baseline pinned")
	}
	o.applySnapshotRetention(m.Project)
	fresh, err := o.loadSnapshotRecord(m.Project, pinned.SnapshotID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Availability != SnapshotAvailable || !fresh.hasPayload() {
		t.Fatalf("pinned baseline must survive retention: %+v", fresh)
	}
	o.cfg.Orchestration.Retention.ProjectBytes = map[string]int64{m.Project: 500}
	o.applySnapshotRetention(m.Project)
	if cb, _ := o.loadSnapshotRecord(m.Project, b.SnapshotID); cb.Availability != SnapshotExpired {
		t.Fatalf("eligible bytes must yield to the tightened cap: %+v", cb)
	}
	pressure := o.RetentionUsage()[0]
	if pressure.Usage.PinnedBytes == nil || *pressure.Usage.PinnedBytes != 1024 ||
		pressure.Usage.EligibleCount != 0 {
		t.Fatalf("usage after tightening = %+v", pressure.Usage)
	}
	if pressure.CapacityPressure == nil || pressure.CapacityPressure.ReasonCode != "retention_capacity_exceeded" ||
		!pressure.CapacityPressure.Reporting ||
		pressure.CapacityPressure.ReasonParams["cap_scope"] != "project" {
		t.Fatalf("capacity pressure must be reported: %+v", pressure.CapacityPressure)
	}
	detail, err := o.GetSnapshot(SnapshotRef{Project: m.Project, SnapshotID: pinned.SnapshotID})
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.ProtectedBy) == 0 || detail.ProtectedBy[0].Kind != PinFailedRunRecovery ||
		detail.ProtectedBy[0].RequiredForCode != "snapshot_in_use" {
		t.Fatalf("protected_by = %+v", detail.ProtectedBy)
	}
	if detail.DeleteAvailable {
		t.Fatal("pinned snapshot must not be deletable")
	}
	var pinnedErr *SnapshotPinnedError
	if _, err := o.DeleteSnapshot(SnapshotRef{Project: m.Project, SnapshotID: pinned.SnapshotID}, "ops"); !errors.As(err, &pinnedErr) {
		t.Fatalf("delete of pinned snapshot must be refused: %v", err)
	}
	if rec, _ := o.loadSnapshotRecord(m.Project, pinned.SnapshotID); rec.Audit.LastDeleteOutcome != "refused_pinned" {
		t.Fatalf("refused delete must be audited, got %q", rec.Audit.LastDeleteOutcome)
	}
}

// TestSnapshotListAndArchive 覆盖目录面：过滤、游标分页、外部删除对账、
// 归档流内容（manifest.json + payload/）与下载审计。
func TestSnapshotListAndArchive(t *testing.T) {
	o, m, root := snapEnv(t)
	writeUnitFile(t, root, "data/blob", "hello-state")
	if err := os.Symlink("blob", filepath.Join(root, "data", "link")); err != nil {
		t.Fatal(err)
	}
	rec := mustCapture(t, o, m, "tx-list", "1.0.0", TxDone)
	other := mustCapture(t, o, m, "tx-list-2", "1.0.1", TxDone)

	items, next, total, err := o.ListSnapshots(SnapshotFilter{Project: m.Project}, 50, "")
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 || len(items) != 2 || next != "" {
		t.Fatalf("list = %d/%d next=%q", len(items), total, next)
	}
	if items[0].SnapshotID != other.SnapshotID {
		t.Fatalf("list must be newest first: %+v", items)
	}
	if items[0].ProtectedPaths == nil || items[0].DownloadAvailable != true || items[0].DeleteAvailable != true {
		t.Fatalf("summary incomplete: %+v", items[0])
	}
	// 游标分页：limit=1 逐页取完，不重不漏。
	seen := []string{}
	cursor := ""
	for round := 0; round < 5; round++ {
		page, nxt, _, lerr := o.ListSnapshots(SnapshotFilter{Project: m.Project}, 1, cursor)
		if lerr != nil {
			t.Fatal(lerr)
		}
		if len(page) != 1 {
			t.Fatalf("page size = %d", len(page))
		}
		seen = append(seen, page[0].SnapshotID)
		if nxt == "" {
			break
		}
		cursor = nxt
	}
	if len(seen) != 2 || seen[0] != other.SnapshotID || seen[1] != rec.SnapshotID {
		t.Fatalf("cursor walk = %v", seen)
	}
	if _, _, _, err := o.ListSnapshots(SnapshotFilter{Project: m.Project}, 50, "not-a-cursor"); !errors.Is(err, ErrSnapshotCursor) {
		t.Fatalf("bad cursor: %v", err)
	}
	if _, _, _, err := o.ListSnapshots(SnapshotFilter{Availability: "bogus"}, 50, ""); !errors.Is(err, ErrSnapshotAvail) {
		t.Fatalf("bad availability filter: %v", err)
	}
	if _, _, _, err := o.ListSnapshots(SnapshotFilter{Project: m.Project, Target: "no-such-target"}, 50, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := o.GetSnapshot(SnapshotRef{Project: m.Project, SnapshotID: "snap-nope"}); !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("unknown snapshot: %v", err)
	}
	if _, err := o.GetSnapshot(SnapshotRef{SnapshotID: rec.SnapshotID}); !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("project is required to address a snapshot: %v", err)
	}

	// 归档流：tar.gz 里 manifest.json + payload 树，符号链接仍是符号链接。
	archive, err := o.OpenSnapshotArchive(SnapshotRef{Project: m.Project, SnapshotID: rec.SnapshotID}, "ops")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(archive.Filename, ".tar.gz") || !strings.Contains(archive.Filename, sanitizeUnit(m.Project)) {
		t.Fatalf("filename = %q", archive.Filename)
	}
	if archive.LogicalSize != rec.LogicalSize {
		t.Fatalf("logical size = %d, want %d", archive.LogicalSize, rec.LogicalSize)
	}
	if o.dlCount(rec) != 1 {
		t.Fatal("in-flight download must pin the snapshot")
	}
	names := map[string]*tar.Header{}
	zr, err := gzip.NewReader(archive.Body)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	for {
		h, herr := tr.Next()
		if errors.Is(herr, io.EOF) {
			break
		}
		if herr != nil {
			t.Fatal(herr)
		}
		body, _ := io.ReadAll(tr)
		hdr := *h
		names[filepath.ToSlash(hdr.Name)] = &hdr
		if h.Typeflag == tar.TypeReg {
			if h.Name == "manifest.json" {
				var manifest map[string]any
				if jerr := json.Unmarshal(body, &manifest); jerr != nil {
					t.Fatal(jerr)
				}
				if manifest["snapshot_id"] != rec.SnapshotID || manifest["project"] != m.Project {
					t.Fatalf("archive manifest identity wrong: %v", manifest)
				}
				if manifest["consistency"] != snapshotConsistencyLiveCopy || manifest["backend"] != string(BackendOrdinaryDir) {
					t.Fatalf("archive manifest capture meta wrong: %v", manifest)
				}
				if len(manifest["protected_paths"].([]any)) != 1 {
					t.Fatalf("archive manifest protected paths = %v", manifest["protected_paths"])
				}
				if entries, ok := manifest["entries"].([]any); !ok || len(entries) != len(rec.Entries) {
					t.Fatalf("archive manifest entries = %v", manifest["entries"])
				}
			}
			if h.Name == "payload/data/blob" && string(body) != "hello-state" {
				t.Fatalf("archived payload = %q", body)
			}
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if h, ok := names["payload/data/link"]; !ok || h.Typeflag != tar.TypeSymlink || h.Linkname != "blob" {
		t.Fatalf("symlink must stream as a symlink: %+v ok=%v", h, ok)
	}
	if _, ok := names["payload/data/"]; !ok {
		t.Fatalf("directory entries missing: %v", names)
	}
	if o.dlCount(rec) != 0 {
		t.Fatal("download pin must be released on close")
	}
	viewed, err := o.GetSnapshot(SnapshotRef{Project: m.Project, SnapshotID: rec.SnapshotID})
	if err != nil {
		t.Fatal(err)
	}
	if viewed.Audit.LastDownloadOutcome != "completed" || viewed.Audit.LastDownloadAt == nil ||
		viewed.Audit.LastDownloadOperator != "ops" {
		t.Fatalf("download must be audited: %+v", viewed.Audit)
	}

	// 外部删除载荷：查看即对账，下载如实拒绝而不是假装可用。
	if err := os.RemoveAll(other.payloadDir()); err != nil {
		t.Fatal(err)
	}
	missing, err := o.GetSnapshot(SnapshotRef{Project: m.Project, SnapshotID: other.SnapshotID})
	if err != nil {
		t.Fatal(err)
	}
	if missing.Availability != SnapshotMissing || missing.DownloadAvailable {
		t.Fatalf("external removal must reconcile to missing: %+v", missing)
	}
	var unavail *SnapshotUnavailableError
	if _, err := o.OpenSnapshotArchive(SnapshotRef{Project: m.Project, SnapshotID: other.SnapshotID}, "ops"); !errors.As(err, &unavail) {
		t.Fatalf("download of missing payload must fail: %v", err)
	}
	if unavail.ReasonCode != "snapshot_payload_unavailable" {
		t.Fatalf("reason code = %q", unavail.ReasonCode)
	}

	// 操作员删除：载荷没了、记录还在、重复删除幂等。
	deleted, err := o.DeleteSnapshot(SnapshotRef{Project: m.Project, SnapshotID: rec.SnapshotID}, "ops")
	if err != nil {
		t.Fatal(err)
	}
	if deleted.Availability != SnapshotDeleted || deleted.Audit.LastDeleteOutcome != "deleted" ||
		deleted.Audit.EvictedReason != EvictManual || deleted.Audit.EvictedAt == nil {
		t.Fatalf("delete view = %+v audit = %+v", deleted.Availability, deleted.Audit)
	}
	again, err := o.DeleteSnapshot(SnapshotRef{Project: m.Project, SnapshotID: rec.SnapshotID}, "ops")
	if err != nil {
		t.Fatalf("repeat delete must be idempotent: %v", err)
	}
	if again.Audit.LastDeleteOutcome != "already_absent" {
		t.Fatalf("repeat delete outcome = %q", again.Audit.LastDeleteOutcome)
	}
	if _, err := o.loadSnapshotRecord(m.Project, rec.SnapshotID); err != nil {
		t.Fatalf("catalogue record must survive: %v", err)
	}
	got, _, _, ferr := o.ListSnapshots(SnapshotFilter{Project: m.Project, Availability: string(SnapshotDeleted)}, 50, "")
	if ferr != nil {
		t.Fatal(ferr)
	}
	if len(got) != 1 {
		t.Fatalf("deleted filter = %d", len(got))
	}
}

// TestSnapshotReconcileAfterCrash：崩溃在收口与落状态之间时，启动/开局对账补齐钉住。
func TestSnapshotReconcileAfterCrash(t *testing.T) {
	o, m, root := snapEnv(t)
	writeUnitFile(t, root, "data/blob", "crash-state")
	rec := mustCapture(t, o, m, "tx-crash", "1.0.0", TxDone)
	// 模拟崩溃现场：journal 已收口，记录仍钉住且没有到期时刻。
	stale, err := o.loadSnapshotRecord(m.Project, rec.SnapshotID)
	if err != nil {
		t.Fatal(err)
	}
	stale.PinnedRecovery = true
	stale.ExpiresAt = nil
	if err := o.saveSnapshotRecord(stale); err != nil {
		t.Fatal(err)
	}
	o.reconcileSnapshotsFromJournal()
	fresh, err := o.loadSnapshotRecord(m.Project, rec.SnapshotID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.PinnedRecovery || fresh.ExpiresAt == nil {
		t.Fatalf("reconcile must release the stale pin: %+v", fresh)
	}
	if fresh.hasPayload() != (fresh.Availability == SnapshotAvailable) {
		t.Fatalf("availability/payload disagree: %+v", fresh)
	}
}
