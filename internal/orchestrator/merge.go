// 已接受状态与延迟合并（契约 1.19.0 MergeJob / MergeIntervalView /
// MaintenanceWindowView；规格 §7「分阶段验收与延迟」、§10「每 accepted
// update 独立 deadline」）。
//
// 单元声明隔离状态目录（baremetal.merge.staged_state）后，交付流水线在激活
// 可执行文件之前先把候选运行写入的隔离状态封存成 Cupbearer 拥有的「已接受
// 状态」，并按解析出的间隔为其建一个合并任务：验收成功但不合并，服务继续
// 用现有状态运行。任务、状态与已确认的生产写入只落在持久化存储目录
// （<state>/baremetal/merge/），绝不写进单元运行时目录；每次验收一个独立
// 任务、一个独立期限，失败与空操作不建任务、也不改任何已有期限。
//
// 合并按状态顺序执行：同单元更早验收的任务是后一个的前置依赖；到期的任务
// 把封存树相对记录在案的父状态真正改变的那部分应用到受保护路径，生产侧
// 后来写过的路径一律保留（既不覆盖也不删除），冲突即 blocked-drift 交给
// 运维判断——宁可停住也不静默丢字节。任务生命周期状态只由 journal 与盘上
// 事实重建，重启不猜。
package orchestrator

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"HA-Cupbearer/internal/manifest"
)

// defaultMergeIntervalSeconds 是五天的缺省合并间隔（契约 default_seconds）。
const defaultMergeIntervalSeconds = 5 * 24 * 60 * 60

// MergeJobState 是合并任务的调度态（契约 MergeJob.state）。
type MergeJobState string

const (
	MergeScheduled          MergeJobState = "scheduled"
	MergeWaitingPredecessor MergeJobState = "waiting-predecessor"
	MergeEligible           MergeJobState = "eligible"
	MergeMerging            MergeJobState = "merging"
	MergeMerged             MergeJobState = "merged"
	MergeFailed             MergeJobState = "failed"
	MergeBlockedDrift       MergeJobState = "blocked-drift"
)

// MergeIntervalSource 是合并间隔的来源层（契约 MergeIntervalView.interval_source）。
type MergeIntervalSource string

const (
	MergeIntervalUser    MergeIntervalSource = "user"
	MergeIntervalProject MergeIntervalSource = "project"
	MergeIntervalDefault MergeIntervalSource = "default"
)

// 合并结论（契约 OrchestrationProjectResult.merge_outcome）。
const (
	MergeOutcomeMerged        = "merged"
	MergeOutcomeAccepted      = "accepted"
	MergeOutcomeDeferred      = "deferred"
	MergeOutcomeFailed        = "failed"
	MergeOutcomeSkipped       = "skipped"
	MergeOutcomeNotApplicable = "not_applicable"
)

// stagedStateRel 给出清单声明的暂存状态目录（相对运行时目录，未声明为空）。
func stagedStateRel(m *manifest.Manifest) string {
	return strings.TrimSpace(m.Baremetal.Merge.StagedState)
}

// 合并进度阶段（契约 MergeJob.progress.stage）。
const (
	MergeStageNotStarted = "not_started"
	MergeStageSealing    = "sealing"
	MergeStageApplying   = "applying"
	MergeStageVerifying  = "verifying"
	MergeStageRebinding  = "rebinding"
	MergeStageComplete   = "complete"
)

// 恢复态（契约 MergeJob.recovery_state）：仅在任务无法自动推进时出现——
// blocked 需运维决断，recovering 表示有半程工作等待收口。
const (
	RecoveryRecovering = "recovering"
	RecoveryBlocked    = "blocked"
)

// 合并面稳定码（MC-Contract/docs/api/error-codes.md 登记，权威清单即本文件）。
const (
	CodeMergeBlockedPredecessor = "merge_blocked_predecessor"
	CodeMergeFailed             = "merge_failed"
	CodeMergeBaselineDrift      = "merge_baseline_drift"
	CodeMergeStateUnavailable   = "merge_state_unavailable"
	CodeMergeWriterGate         = "merge_writer_gate_unavailable"
	CodeMergeJournalRecovered   = "merge_journal_recovered"
)

// 维护窗口面稳定码（run_* 前缀组已登记）。
const (
	CodeWindowInvalid      = "run_maintenance_window_invalid"
	CodeWindowNotOpen      = "run_maintenance_window_not_open"
	CodeWindowExpired      = "run_maintenance_window_expired"
	CodeWindowInUse        = "run_maintenance_window_in_use"
	CodeWindowRestartUnfit = "run_maintenance_window_restart_unfit"
)

// 维护窗口状态词表（契约 MaintenanceWindowView.state）。
const (
	WindowUnconfigured = "unconfigured"
	WindowDisabled     = "disabled"
	WindowAvailable    = "available"
	WindowExpired      = "expired"
	WindowInUse        = "in_use"
	WindowUnavailable  = "unavailable"
)

// MergeProgress 是任务的尝试与恢复进度（契约 MergeJob.progress）。
type MergeProgress struct {
	Stage             string         `json:"stage"`
	JournalID         string         `json:"journal_id,omitempty"`
	AppliedSteps      []string       `json:"applied_steps,omitempty"`
	Attempts          int            `json:"attempts"`
	LastAttemptAt     *time.Time     `json:"last_attempt_at,omitempty"`
	LastOutcome       string         `json:"last_outcome,omitempty"`
	LastOutcomeCode   string         `json:"last_outcome_code,omitempty"`
	LastOutcomeParams map[string]any `json:"last_outcome_params,omitempty"`
}

// MergeJob 是合并任务的对外视图（契约 MergeJob）。
type MergeJob struct {
	JobID                 string              `json:"job_id"`
	RunID                 string              `json:"run_id"`
	Project               string              `json:"project"`
	Target                string              `json:"target"`
	ParentStateID         string              `json:"parent_state_id"`
	AcceptedStateID       string              `json:"accepted_state_id"`
	BaselineSnapshotID    string              `json:"baseline_snapshot_id,omitempty"`
	AcceptanceTime        time.Time           `json:"acceptance_time"`
	ResolvedInterval      int                 `json:"resolved_interval_seconds"`
	IntervalSource        MergeIntervalSource `json:"interval_source"`
	Deadline              time.Time           `json:"deadline"`
	State                 MergeJobState       `json:"state"`
	Progress              MergeProgress       `json:"progress"`
	Dependencies          []string            `json:"dependencies"`
	BlockingDependencies  []string            `json:"blocking_dependencies,omitempty"`
	PinnedSnapshotIDs     []string            `json:"pinned_snapshot_ids,omitempty"`
	ServingStatePreserved bool                `json:"serving_state_preserved"`
	WriterGateRequired    bool                `json:"writer_gate_required"`
	Overdue               bool                `json:"overdue"`
	RecoveryState         string              `json:"recovery_state,omitempty"`
	RecoveryStateCode     string              `json:"recovery_state_code,omitempty"`
	RecoveryStateParams   map[string]any      `json:"recovery_state_params,omitempty"`
}

// MergeIntervalView 是每单元的合并间隔来源（契约 MergeIntervalView）。
type MergeIntervalView struct {
	Project                 string              `json:"project"`
	Target                  string              `json:"target"`
	IntervalSeconds         int                 `json:"interval_seconds"`
	IntervalSource          MergeIntervalSource `json:"interval_source"`
	ConfiguredSeconds       int                 `json:"configured_seconds,omitempty"`
	OperatorOverrideSeconds int                 `json:"operator_override_seconds,omitempty"`
	DefaultSeconds          int                 `json:"default_seconds"`
	MergeBeforeRestart      bool                `json:"merge_before_restart"`
	PendingJobIDs           []string            `json:"pending_job_ids,omitempty"`
}

// MaintenanceWindowView 是每单元的维护窗口（契约 MaintenanceWindowView）。
type MaintenanceWindowView struct {
	Configured                  bool           `json:"configured"`
	Enabled                     bool           `json:"enabled"`
	State                       string         `json:"state"`
	StartAt                     *time.Time     `json:"start_at,omitempty"`
	EndAt                       *time.Time     `json:"end_at,omitempty"`
	DurationLimitSeconds        int            `json:"duration_limit_seconds,omitempty"`
	ExpectedInterruptionSeconds int            `json:"expected_interruption_seconds,omitempty"`
	Interval                    string         `json:"interval,omitempty"`
	IntervalCode                string         `json:"interval_code,omitempty"`
	Source                      string         `json:"source,omitempty"`
	Reason                      string         `json:"reason,omitempty"`
	ReasonCode                  string         `json:"reason_code,omitempty"`
	ReasonParams                map[string]any `json:"reason_params,omitempty"`
}

// acceptedStateRecord 是封存已接受状态的盘上记录（record.json）。
type acceptedStateRecord struct {
	StateID            string          `json:"accepted_state_id"`
	Project            string          `json:"project"`
	Target             string          `json:"target"`
	RunID              string          `json:"run_id,omitempty"`
	TxID               string          `json:"tx_id,omitempty"`
	Version            string          `json:"version,omitempty"`
	ParentStateID      string          `json:"parent_state_id,omitempty"`
	BaselineSnapshotID string          `json:"baseline_snapshot_id,omitempty"`
	CreatedAt          time.Time       `json:"created_at"`
	Digest             string          `json:"digest"`
	LogicalBytes       int64           `json:"logical_bytes"`
	AbsentPaths        []string        `json:"absent_paths,omitempty"`
	Entries            []snapshotEntry `json:"-"` // 落 listing.json

	dir string `json:"-"`
}

func (a *acceptedStateRecord) treeDir() string { return filepath.Join(a.dir, "tree") }

func (a *acceptedStateRecord) hasTree() bool {
	info, err := os.Stat(a.treeDir())
	return err == nil && info.IsDir()
}

// mergeJobRecord 是任务的盘上记录：契约字段之外另存内部记账。
type mergeJobRecord struct {
	MergeJob
	AcceptedVersion string    `json:"accepted_version,omitempty"`
	ParentDigest    string    `json:"parent_digest,omitempty"`
	StagedRel       string    `json:"staged_rel,omitempty"`
	AppliedPaths    []string  `json:"applied_paths,omitempty"`
	SkippedPaths    []string  `json:"skipped_paths,omitempty"`
	MergedAt        time.Time `json:"merged_at,omitempty"`
	dir             string    `json:"-"`
}

// unitStateLedger 记录单元当前的正式状态身份（合并成功后前移）。
type unitStateLedger struct {
	Project       string    `json:"project"`
	FormalStateID string    `json:"formal_state_id"`
	FormalVersion string    `json:"formal_version,omitempty"`
	RunID         string    `json:"run_id,omitempty"`
	UpdatedAt     time.Time `json:"updated_at"`
}

var (
	ErrMergeJobNotFound = errors.New("merge job not found")
	// mergeHalt 表示任务停在某个可解释的状态（不成 failed、不建错误运行）。
	mergeHalt = errors.New("merge attempt halted")
)

// ---------------------------------------------------------------- 存储布局

func (o *Orchestrator) mergeDir(parts ...string) string {
	return o.bmDir(append([]string{"merge"}, parts...)...)
}

func (o *Orchestrator) mergeJobsDir(unit string) string {
	return o.mergeDir("jobs", sanitizeUnit(unit))
}

func (o *Orchestrator) mergeStatesDir(unit string) string {
	return o.mergeDir("states", sanitizeUnit(unit))
}

func (o *Orchestrator) mergeLedgerPath(unit string) string {
	return o.mergeDir("units", sanitizeUnit(unit)+".json")
}

// ---------------------------------------------------------------- 间隔与窗口

// resolveMergeInterval 按「操作员配置 → 项目配置 → 五天」解析单元的合并间隔。
// 项目声明更长的值时延长该单元的等待；项目声明更短的值只在操作员允许时生效
// （契约 MergeIntervalView 说明）。
func (o *Orchestrator) resolveMergeInterval(m *manifest.Manifest) MergeIntervalView {
	cfg := o.cfg.Orchestration.Merge
	user := cfg.IntervalSeconds
	if per, ok := cfg.Targets[m.Project]; ok && per > 0 {
		user = per
	}
	configured := m.Baremetal.Merge.DelaySeconds
	view := MergeIntervalView{
		Project:                 m.Project,
		Target:                  deploymentTarget(),
		ConfiguredSeconds:       configured,
		OperatorOverrideSeconds: user,
		DefaultSeconds:          defaultMergeIntervalSeconds,
		MergeBeforeRestart:      m.Baremetal.Merge.BeforeRestart,
	}
	switch {
	case configured > 0 && (user <= 0 || configured > user):
		view.IntervalSeconds, view.IntervalSource = configured, MergeIntervalProject
	case configured > 0 && configured < user && cfg.AllowShorterProjects:
		view.IntervalSeconds, view.IntervalSource = configured, MergeIntervalProject
	case user > 0:
		view.IntervalSeconds, view.IntervalSource = user, MergeIntervalUser
	default:
		view.IntervalSeconds, view.IntervalSource = defaultMergeIntervalSeconds, MergeIntervalDefault
	}
	return view
}

// MergeIntervals 给出全部裸机单元的合并间隔视图（契约 preflight.merge_intervals）。
func (o *Orchestrator) MergeIntervals(ms []*manifest.Manifest) []MergeIntervalView {
	out := make([]MergeIntervalView, 0, len(ms))
	for _, m := range ms {
		if m.IsExternal() || m.IsPlugin() || m.IsStaticSite() || m.Baremetal.Install.Root == "" {
			continue
		}
		view := o.resolveMergeInterval(m)
		view.PendingJobIDs = o.pendingMergeJobIDs(m.Project)
		out = append(out, view)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Project < out[j].Project })
	return out
}

// mergeTimestamp 解析清单里的时间戳（RFC3339，容许空格分隔）。
func mergeTimestamp(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05", "2006-01-02T15:04:05"} {
		if ts, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return ts, true
		}
	}
	return time.Time{}, false
}

// mergeIntervalCode 把已知的重复形状映射为稳定码（契约 run_*_interval_*）。
func mergeIntervalCode(interval string) string {
	switch strings.ToLower(strings.TrimSpace(interval)) {
	case "":
		return ""
	case "once":
		return "run_maintenance_interval_once"
	case "daily":
		return "run_maintenance_interval_daily"
	case "weekly":
		return "run_maintenance_interval_weekly"
	case "monthly":
		return "run_maintenance_interval_monthly"
	default:
		return ""
	}
}

// maintenanceWindow 给出单元维护窗口的只读视图（契约 MaintenanceWindowView）：
// Cupbearer 不排程、不改时间，只如实报告声明、当下状态与限制。
func (o *Orchestrator) maintenanceWindow(m *manifest.Manifest, now time.Time) MaintenanceWindowView {
	w := m.Baremetal.MaintenanceWindow
	view := MaintenanceWindowView{State: WindowUnconfigured}
	if w.StartAt == "" && w.EndAt == "" && w.Interval == "" && w.DurationLimitSeconds == 0 && !w.Enabled {
		return view
	}
	view.Configured = true
	view.Enabled = w.Enabled
	view.Source = "project"
	view.Interval = strings.TrimSpace(w.Interval)
	view.IntervalCode = mergeIntervalCode(view.Interval)
	view.DurationLimitSeconds = w.DurationLimitSeconds
	if !view.Enabled {
		view.State = WindowDisabled
		view.Reason = "the project declares a maintenance window but has it disabled"
		view.ReasonCode = "run_maintenance_window_disabled"
		return view
	}
	start, startOK := mergeTimestamp(w.StartAt)
	end, endOK := mergeTimestamp(w.EndAt)
	if !startOK && !endOK {
		view.State = WindowUnavailable
		view.Reason = "the declared maintenance window timestamps are not parsable"
		view.ReasonCode = CodeWindowInvalid
		return view
	}
	if startOK {
		ts := start
		view.StartAt = &ts
	}
	if endOK {
		ts := end
		view.EndAt = &ts
	}
	if startOK && endOK && !end.After(start) {
		view.State = WindowUnavailable
		view.Reason = "the declared maintenance window ends before it starts"
		view.ReasonCode = CodeWindowInvalid
		view.ReasonParams = map[string]any{"start_at": start.Format(time.RFC3339), "end_at": end.Format(time.RFC3339)}
		return view
	}
	// 窗口长度与限制共同给出受限计划的中断预算。
	span := 0
	if startOK && endOK {
		span = int(end.Sub(start).Seconds())
	}
	if view.DurationLimitSeconds > 0 && (span == 0 || view.DurationLimitSeconds < span) {
		view.ExpectedInterruptionSeconds = view.DurationLimitSeconds
	} else {
		view.ExpectedInterruptionSeconds = span
	}
	switch {
	case startOK && now.Before(start):
		view.State = WindowUnavailable
		view.Reason = "the declared maintenance window has not opened yet"
		view.ReasonCode = CodeWindowNotOpen
		view.ReasonParams = map[string]any{"starts_in": int(start.Sub(now).Seconds())}
	case endOK && now.After(end):
		view.State = WindowExpired
		view.Reason = "the declared maintenance window has passed"
		view.ReasonCode = CodeWindowExpired
	case o.windowInUse(m.Project):
		view.State = WindowInUse
		view.Reason = "a gated operation is using the maintenance window now"
		view.ReasonCode = CodeWindowInUse
	default:
		view.State = WindowAvailable
	}
	return view
}

// windowOpen 判断当下是否可以按窗口执行受门控的合并。
func (o *Orchestrator) windowOpen(m *manifest.Manifest, now time.Time) bool {
	view := o.maintenanceWindow(m, now)
	if !view.Configured || !view.Enabled {
		// 未声明窗口 = 没有额外门控，合并按任务期限执行。
		return true
	}
	return view.State == WindowAvailable || view.State == WindowInUse
}

// MaintenanceWindowEntry 是 preflight 报告里的一条窗口视图。
type MaintenanceWindowEntry struct {
	Project string                `json:"project"`
	Window  MaintenanceWindowView `json:"window"`
}

// MaintenanceWindows 给出全部裸机单元的维护窗口视图。
func (o *Orchestrator) MaintenanceWindows(ms []*manifest.Manifest) []MaintenanceWindowEntry {
	out := make([]MaintenanceWindowEntry, 0, len(ms))
	for _, m := range ms {
		if m.IsExternal() || m.IsPlugin() || m.IsStaticSite() || m.Baremetal.Install.Root == "" {
			continue
		}
		view := o.maintenanceWindow(m, time.Now())
		if !view.Configured {
			continue
		}
		out = append(out, MaintenanceWindowEntry{Project: m.Project, Window: view})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Project < out[j].Project })
	return out
}

// ---------------------------------------------------------------- 任务账本

// loadMergeJobs 载入单元的全部任务记录（按验收时刻升序）。
func (o *Orchestrator) loadMergeJobs(unit string) ([]*mergeJobRecord, error) {
	dir := o.mergeJobsDir(unit)
	items, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read merge jobs: %w", err)
	}
	out := make([]*mergeJobRecord, 0, len(items))
	for _, it := range items {
		if it.IsDir() || !strings.HasSuffix(it.Name(), ".json") {
			continue
		}
		rec, err := o.loadMergeJob(unit, strings.TrimSuffix(it.Name(), ".json"))
		if err != nil {
			// 记录损坏不能拖垮整个单元的报告：跳过并保留现场。
			continue
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].AcceptanceTime.Equal(out[j].AcceptanceTime) {
			return out[i].JobID < out[j].JobID
		}
		return out[i].AcceptanceTime.Before(out[j].AcceptanceTime)
	})
	return out, nil
}

func (o *Orchestrator) loadMergeJob(unit, id string) (*mergeJobRecord, error) {
	path := filepath.Join(o.mergeJobsDir(unit), id+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s/%s", ErrMergeJobNotFound, unit, id)
		}
		return nil, err
	}
	rec := &mergeJobRecord{}
	if err := json.Unmarshal(data, rec); err != nil {
		return nil, fmt.Errorf("merge job record %s: %w", id, err)
	}
	rec.dir = filepath.Dir(path)
	return rec, nil
}

func (o *Orchestrator) saveMergeJob(rec *mergeJobRecord) error {
	dir := o.mergeJobsDir(rec.Project)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create merge job dir: %w", err)
	}
	return writeJSONAtomic(filepath.Join(dir, rec.JobID+".json"), rec)
}

// writeJSONAtomic 落一份缩进 JSON（与快照记录同一写入口径：临时文件 + rename）。
func writeJSONAtomic(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(path, raw)
}

// unitLedger 读取单元的正式状态身份；没有账本时按基线快照推导。
func (o *Orchestrator) unitLedger(unit string) unitStateLedger {
	path := o.mergeLedgerPath(unit)
	ledger := unitStateLedger{Project: unit}
	data, err := os.ReadFile(path)
	if err == nil {
		if json.Unmarshal(data, &ledger) == nil && ledger.Project == "" {
			ledger.Project = unit
		}
	}
	if ledger.FormalStateID != "" {
		return ledger
	}
	// 首次合并之前的正式状态就是最近一条基线的指纹身份。
	if recs, err := o.snapshotRecords(unit); err == nil && len(recs) > 0 {
		if dig := recs[0].BaselineDigest; dig != "" {
			ledger.FormalStateID = stateIDOf(dig)
			ledger.FormalVersion = recs[0].BaselineVersion
		}
	}
	return ledger
}

func (o *Orchestrator) setUnitLedger(ledger unitStateLedger) error {
	if ledger.UpdatedAt.IsZero() {
		ledger.UpdatedAt = time.Now()
	}
	dir := o.mergeDir("units")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	return writeJSONAtomic(o.mergeLedgerPath(ledger.Project), ledger)
}

// stateIDOf 把状态指纹转成契约要求的 st_ 身份。
func stateIDOf(digest string) string {
	if digest == "" {
		return ""
	}
	return "st_" + shortHash(digest)
}

// ---------------------------------------------------------------- 封存与建单

// sealAcceptedState 把候选运行写入的隔离状态目录封存进持久化存储，返回已接受
// 状态身份。封存失败即验收失败：调用方阻断激活，不留「已激活未记账」的空档。
func (o *Orchestrator) sealAcceptedState(m *manifest.Manifest, eff effective, tx *txHandle,
	runID, version, declaredRel, snapshotID string, now time.Time) (*acceptedStateRecord, error) {
	staged := filepath.Join(eff.root, filepath.FromSlash(declaredRel))
	if _, err := os.Lstat(staged); err != nil {
		return nil, fmt.Errorf("declared staged state %q is not present: %w", declaredRel, err)
	}
	paths, _, err := o.protectedDeclaration(m, eff)
	if err != nil {
		return nil, err
	}
	unit := sanitizeUnit(m.Project)
	id := fmt.Sprintf("state-%s-%s", now.UTC().Format("20060102T150405.000000Z"), shortHash(runID+"|"+version+"|"+declaredRel))
	dir := filepath.Join(o.mergeStatesDir(unit), id)
	if err := os.MkdirAll(filepath.Join(dir, "tree"), 0o750); err != nil {
		return nil, err
	}
	rec := &acceptedStateRecord{StateID: id, Project: m.Project, Target: deploymentTarget(),
		RunID: runID, Version: version, BaselineSnapshotID: snapshotID,
		CreatedAt: now.UTC(), dir: dir}
	if tx != nil {
		rec.TxID = tx.entry.TxID
	}
	ledger := o.unitLedger(m.Project)
	rec.ParentStateID = ledger.FormalStateID

	treeDir := filepath.Join(dir, "tree")
	var bytes int64
	var symlinks int
	for _, rel := range paths {
		entries, absent, links, size, cerr := captureProtectedPath(staged, treeDir, rel)
		if cerr != nil {
			return nil, fmt.Errorf("seal staged state %s: %w", rel, cerr)
		}
		rec.Entries = append(rec.Entries, entries...)
		rec.AbsentPaths = append(rec.AbsentPaths, absent...)
		symlinks += links
		bytes += size
	}
	rec.LogicalBytes = bytes
	rec.Digest = digestStateEntries(rec.Entries)
	if err := writeJSONAtomic(filepath.Join(dir, "listing.json"), rec.Entries); err != nil {
		return nil, err
	}
	if err := writeJSONAtomic(filepath.Join(dir, "record.json"), rec); err != nil {
		return nil, err
	}
	return rec, nil
}

// digestStateEntries 把条目清单折叠成一个状态指纹。
func digestStateEntries(entries []snapshotEntry) string {
	h := sha256.New()
	lines := make([]string, 0, len(entries))
	for _, e := range entries {
		lines = append(lines, fmt.Sprintf("%s\x00%s\x00%d\x00%s\x00%s", e.Rel, e.Kind, e.Mode, e.Digest, e.Link))
	}
	sort.Strings(lines)
	for _, l := range lines {
		h.Write([]byte(l))
		h.Write([]byte("\n"))
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func (o *Orchestrator) loadAcceptedState(unit, id string) (*acceptedStateRecord, error) {
	dir := filepath.Join(o.mergeStatesDir(unit), id)
	data, err := os.ReadFile(filepath.Join(dir, "record.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("accepted state %s/%s is not on file", unit, id)
		}
		return nil, err
	}
	rec := &acceptedStateRecord{}
	if err := json.Unmarshal(data, rec); err != nil {
		return nil, fmt.Errorf("accepted state record %s: %w", id, err)
	}
	rec.dir = dir
	if entries, err := os.ReadFile(filepath.Join(dir, "listing.json")); err == nil {
		_ = json.Unmarshal(entries, &rec.Entries)
	}
	return rec, nil
}

// planMergeJob 为一次验收建一个独立任务（每 accepted update 一个期限）。
// 已存在的同运行任务复用，保证中断后重建幂等。
func (o *Orchestrator) planMergeJob(m *manifest.Manifest, sealed *acceptedStateRecord,
	snapshotID string, now time.Time) (*mergeJobRecord, error) {
	interval := o.resolveMergeInterval(m)
	pending, err := o.loadMergeJobs(m.Project)
	if err != nil {
		return nil, err
	}
	for _, rec := range pending {
		if rec.AcceptedStateID == sealed.StateID {
			return rec, nil
		}
	}
	for _, rec := range pending {
		if rec.RunID == sealed.RunID && rec.Project == sealed.Project {
			// 同一运行的重复验收（崩溃重建）：期限不变，补齐缺失的状态身份。
			if rec.AcceptedStateID == "" {
				rec.AcceptedStateID = sealed.StateID
				if err := o.saveMergeJob(rec); err != nil {
					return nil, err
				}
			}
			return rec, nil
		}
	}
	ledger := o.unitLedger(m.Project)
	if sealed.ParentStateID == "" {
		sealed.ParentStateID = ledger.FormalStateID
	}
	job := &mergeJobRecord{MergeJob: MergeJob{
		JobID: fmt.Sprintf("merge-%s-%s", now.UTC().Format("20060102T150405.000000Z"),
			shortHash(sealed.RunID+"|"+sealed.StateID)),
		RunID:                 sealed.RunID,
		Project:               m.Project,
		Target:                deploymentTarget(),
		ParentStateID:         sealed.ParentStateID,
		AcceptedStateID:       sealed.StateID,
		BaselineSnapshotID:    snapshotID,
		AcceptanceTime:        now.UTC(),
		ResolvedInterval:      interval.IntervalSeconds,
		IntervalSource:        interval.IntervalSource,
		State:                 MergeScheduled,
		ServingStatePreserved: true,
		WriterGateRequired:    stateNeedsWriterGate(sealed),
		Progress:              MergeProgress{Stage: MergeStageNotStarted},
	}}
	if snapshotID != "" {
		job.PinnedSnapshotIDs = []string{snapshotID}
	}
	job.Deadline = job.AcceptanceTime.Add(time.Duration(job.ResolvedInterval) * time.Second)
	job.AcceptedVersion = sealed.Version
	job.ParentDigest = ledger.FormalVersion
	job.StagedRel = ""
	job.dir = o.mergeJobsDir(m.Project)
	if err := o.saveMergeJob(job); err != nil {
		return nil, err
	}
	return job, nil
}

// uncoveredByStaging 判断某个父状态条目是否落在暂存根整体缺席（absent）的
// 受保护路径之下——这类路径没有「删除」语义。
func uncoveredByStaging(rel string, absent []string) bool {
	for _, ap := range absent {
		if rel == ap || strings.HasPrefix(rel, ap+"/") {
			return true
		}
	}
	return false
}

// stateNeedsWriterGate 判断封存状态是否含需要停写才安全的动作（删除/改名/符号链接）。
func stateNeedsWriterGate(sealed *acceptedStateRecord) bool {
	for _, e := range sealed.Entries {
		if e.Kind == "symlink" {
			return true
		}
	}
	// 相对父状态有删除即为改名/删除动作，需要门控。
	return len(sealed.AbsentPaths) > 0
}

// ---------------------------------------------------------------- 任务读取

// refreshMergeJob 按盘上事实重算任务的调度态（重启后不猜）。
func (o *Orchestrator) refreshMergeJob(rec *mergeJobRecord, now time.Time) *mergeJobRecord {
	if rec.State == MergeMerged {
		rec.Overdue = false
		return rec
	}
	pending, _ := o.loadMergeJobs(rec.Project)
	var deps, blocking []string
	for _, other := range pending {
		if other.JobID == rec.JobID || other.State == MergeMerged || other.State == MergeFailed {
			continue
		}
		if other.AcceptanceTime.Before(rec.AcceptanceTime) ||
			(other.AcceptanceTime.Equal(rec.AcceptanceTime) && other.JobID < rec.JobID) {
			deps = append(deps, other.JobID)
			blocking = append(blocking, other.JobID)
		}
	}
	rec.Dependencies = deps
	rec.BlockingDependencies = blocking
	rec.Overdue = now.After(rec.Deadline)
	switch {
	case len(blocking) > 0:
		if rec.State != MergeBlockedDrift {
			rec.State = MergeWaitingPredecessor
		}
	case rec.State == MergeMerging || rec.State == MergeScheduled && rec.Progress.Stage == MergeStageApplying:
		// 上一次尝试被中断：由 journal 收尾后重跑一次。
		rec.State = MergeEligible
		rec.RecoveryState = RecoveryRecovering
		if rec.RecoveryStateCode == "" {
			rec.RecoveryStateCode = CodeMergeJournalRecovered
		}
	case rec.State == MergeBlockedDrift:
		// 漂移需运维判断，不再自动回到 eligible。
	case rec.State == MergeFailed:
		// 失败的尝试不删任务：期限到点后按原期限重试。
		if now.After(rec.Deadline) {
			rec.State = MergeEligible
		}
	case now.Before(rec.Deadline):
		rec.State = MergeScheduled
	default:
		rec.State = MergeEligible
	}
	return rec
}

// MergeJobs 返回尚未完成的合并任务（契约 status.merge_jobs）。
func (o *Orchestrator) MergeJobs() []MergeJob {
	now := time.Now()
	out := make([]MergeJob, 0)
	for _, unit := range o.mergeUnitsWithJobs() {
		jobs, err := o.loadMergeJobs(unit)
		if err != nil {
			continue
		}
		for _, rec := range jobs {
			o.refreshMergeJob(rec, now)
			if rec.State == MergeMerged {
				continue
			}
			out = append(out, rec.MergeJob)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Deadline.Equal(out[j].Deadline) {
			return out[i].JobID < out[j].JobID
		}
		return out[i].Deadline.Before(out[j].Deadline)
	})
	return out
}

// MergeJobsFor 返回某单元的全部任务视图（含已合并的历史）。
func (o *Orchestrator) MergeJobsFor(project string) []MergeJob {
	now := time.Now()
	jobs, err := o.loadMergeJobs(project)
	if err != nil {
		return nil
	}
	out := make([]MergeJob, 0, len(jobs))
	for _, rec := range jobs {
		o.refreshMergeJob(rec, now)
		out = append(out, rec.MergeJob)
	}
	return out
}

func (o *Orchestrator) pendingMergeJobIDs(project string) []string {
	jobs, err := o.loadMergeJobs(project)
	if err != nil {
		return nil
	}
	now := time.Now()
	out := make([]string, 0, len(jobs))
	for _, rec := range jobs {
		o.refreshMergeJob(rec, now)
		if rec.State != MergeMerged {
			out = append(out, rec.JobID)
		}
	}
	return out
}

// mergeUnitsWithJobs 列出账本上出现过任务的单元目录名。
func (o *Orchestrator) mergeUnitsWithJobs() []string {
	root := o.mergeDir("jobs")
	items, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		if it.IsDir() {
			out = append(out, it.Name())
		}
	}
	sort.Strings(out)
	return out
}

// ---------------------------------------------------------------- 执行

// mergeMuFor 给每个单元一把合并锁：部署、回滚与到期合并按单元串行。
func (o *Orchestrator) mergeMuFor(unit string) *sync.Mutex {
	o.mergeMuMu.Lock()
	defer o.mergeMuMu.Unlock()
	if o.mergeMu == nil {
		o.mergeMu = map[string]*sync.Mutex{}
	}
	mu, ok := o.mergeMu[unit]
	if !ok {
		mu = &sync.Mutex{}
		o.mergeMu[unit] = mu
	}
	return mu
}

// beginWindow / endWindow 标记受门控操作正在使用单元的维护窗口。
func (o *Orchestrator) beginWindow(unit string) {
	unit = sanitizeUnit(unit)
	o.windowMu.Lock()
	if o.windowBusy == nil {
		o.windowBusy = map[string]int{}
	}
	o.windowBusy[unit]++
	o.windowMu.Unlock()
}

func (o *Orchestrator) endWindow(unit string) {
	unit = sanitizeUnit(unit)
	o.windowMu.Lock()
	if o.windowBusy[unit] > 1 {
		o.windowBusy[unit]--
	} else {
		delete(o.windowBusy, unit)
	}
	o.windowMu.Unlock()
}

// windowInUse 报告该单元是否有正在使用维护窗口的受门控操作。
func (o *Orchestrator) windowInUse(unit string) bool {
	o.windowMu.Lock()
	defer o.windowMu.Unlock()
	return o.windowBusy[sanitizeUnit(unit)] > 0
}

// RunDueMerges 执行到期的合并任务（每单元一次一个，按状态顺序）。
// 触发点是运行开局的对账与部署/回滚入口——本期不引入额外守护进程。
func (o *Orchestrator) RunDueMerges(ms []*manifest.Manifest, now time.Time) []MergeJob {
	ran := make([]MergeJob, 0)
	// 先重建「已封存但缺任务」的验收（崩溃落在两个持久转换之间）。
	o.reconcileAcceptedStates(ms, now)
	byUnit := make(map[string]*manifest.Manifest, len(ms))
	for _, it := range ms {
		byUnit[sanitizeUnit(it.Project)] = it
	}
	for _, unit := range o.mergeUnitsWithJobs() {
		target, ok := byUnit[unit]
		if !ok {
			continue
		}
		jobs, err := o.loadMergeJobs(target.Project)
		if err != nil {
			continue
		}
		for _, rec := range jobs {
			o.refreshMergeJob(rec, now)
			if rec.State != MergeEligible {
				continue
			}
			if !o.windowOpen(target, now) {
				continue
			}
			o.beginWindow(target.Project)
			err := o.mergeJobOnce(target, rec, now)
			o.endWindow(target.Project)
			if err == nil && rec.State == MergeMerged {
				ran = append(ran, rec.MergeJob)
			}
			// 一次只推进一个：后续任务的前置依赖要在下一轮才成立。
			break
		}
	}
	sort.Slice(ran, func(i, j int) bool { return ran[i].JobID < ran[j].JobID })
	return ran
}

// reconcileAcceptedStates 为「验收事务已收口 done、但合并任务缺失」的封存状态
// 重建任务（规格 §10：状态与任务必须同时持久）。失败/回滚/未收口的运行不建。
func (o *Orchestrator) reconcileAcceptedStates(ms []*manifest.Manifest, now time.Time) {
	for _, m := range ms {
		if !m.DeclaresStagedState() {
			continue
		}
		dirs, err := os.ReadDir(o.mergeStatesDir(m.Project))
		if err != nil {
			continue
		}
		jobs, _ := o.loadMergeJobs(m.Project)
		for _, d := range dirs {
			if !d.IsDir() {
				continue
			}
			sealed, serr := o.loadAcceptedState(m.Project, d.Name())
			if serr != nil || sealed.RunID == "" || !o.txAcceptedDone(m.Project, sealed.TxID) {
				continue
			}
			known := false
			for _, rec := range jobs {
				if rec.AcceptedStateID == sealed.StateID {
					known = true
					break
				}
			}
			if known {
				continue
			}
			rec, perr := o.planMergeJob(m, sealed, sealed.BaselineSnapshotID, now)
			if perr != nil || rec == nil {
				continue
			}
			if rec.Progress.LastOutcomeCode == "" {
				// 崩溃后由封存状态重建出的任务：如实上报，不静默。
				rec.Progress.LastOutcome = "merge job rebuilt from the sealed accepted state"
				rec.Progress.LastOutcomeCode = CodeMergeJournalRecovered
				_ = o.saveMergeJob(rec)
			}
		}
	}
}

// txAcceptedDone 报告封存所属事务是否已在 journal 里收口为 done。
func (o *Orchestrator) txAcceptedDone(project, txID string) bool {
	if txID == "" {
		return false
	}
	entries, err := o.journal().readAll(project)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.TxID == txID && e.State == TxDone {
			return true
		}
	}
	return false
}

// mergeJobOnce 推进一个任务：封存→应用→校验→重绑→完成，全程 journal。
func (o *Orchestrator) mergeJobOnce(m *manifest.Manifest, rec *mergeJobRecord, now time.Time) error {
	mu := o.mergeMuFor(m.Project)
	if !mu.TryLock() {
		// 同单元的部署/回滚/合并正在飞：保持调度态，不改期限。
		rec.State = MergeEligible
		return mergeHalt
	}
	defer mu.Unlock()

	// 该单元有在飞事务（部署/回滚未收口）时不并发改动受保护状态。
	if pending, err := o.journal().Pending(m.Project); err == nil && len(pending) > 0 {
		return mergeHalt
	}
	sealed, err := o.loadAcceptedState(m.Project, rec.AcceptedStateID)
	if err != nil {
		o.failMergeJob(rec, CodeMergeStateUnavailable, err.Error(), map[string]any{
			"accepted_state": rec.AcceptedStateID, "project": m.Project})
		return err
	}
	if !sealed.hasTree() {
		o.failMergeJob(rec, CodeMergeStateUnavailable, "sealed state tree is missing on disk",
			map[string]any{"accepted_state": sealed.StateID, "project": m.Project})
		return fmt.Errorf("sealed tree missing for %s", sealed.StateID)
	}
	tx, err := o.journal().BeginTx(JournalEntry{
		TxID:    "tx_" + shortHash(rec.JobID+"|"+fmt.Sprint(rec.Progress.Attempts+1)+"|merge"),
		RunID:   rec.RunID,
		Project: m.Project,
		Op:      JournalMerge,
		Unit:    m.Project,
		Root:    m.Baremetal.Install.Root,
		Layout:  string(detectLayout(m.Baremetal.Install.Root)),
		Backend: string(BackendOrdinaryDir),
		Step:    MergeStageSealing,
		State:   StepStarted,
		Version: rec.AcceptedVersion,
	})
	if err != nil {
		return err
	}
	// 续跑判定必须在阶段前移之前取值：已落过路径的尝试不得改绑父状态。
	resumed := len(rec.AppliedPaths) > 0 || rec.Progress.Stage == MergeStageApplying
	rec.State = MergeMerging
	rec.Progress.Stage = MergeStageSealing
	rec.Progress.JournalID = tx.entry.TxID
	rec.Progress.Attempts++
	rec.Progress.LastAttemptAt = ptrNow()
	if resumed {
		// 崩溃续跑：上一次尝试已落部分路径，任务需要继续收口。
		rec.RecoveryState = RecoveryRecovering
		if rec.RecoveryStateCode == "" {
			rec.RecoveryStateCode = CodeMergeJournalRecovered
		}
	} else {
		rec.RecoveryState = ""
	}
	if err := o.saveMergeJob(rec); err != nil {
		_ = tx.Close(TxFailed, err.Error())
		return err
	}
	if err := tx.Step(MergeStageSealing, StepDone, "sealed state "+sealed.StateID+" restored for merge"); err != nil {
		_ = tx.Close(TxFailed, err.Error())
		return err
	}

	// 漂移校验：正式状态身份必须仍是记录在案的父状态。
	ledger := o.unitLedger(m.Project)
	if !resumed && ledger.FormalStateID != "" && rec.ParentStateID != ledger.FormalStateID &&
		o.formalStateFromMergedPredecessor(rec, ledger.FormalStateID) {
		// 同单元更早验收已合并：正式身份由那条任务前移，本任务按状态顺序改绑到
		// 它（链式推进），这不是漂移。
		rec.ParentStateID = ledger.FormalStateID
		if err := o.saveMergeJob(rec); err != nil {
			_ = tx.Close(TxFailed, err.Error())
			return err
		}
	}
	if rec.ParentStateID != "" && ledger.FormalStateID != "" && rec.ParentStateID != ledger.FormalStateID {
		rec.State = MergeBlockedDrift
		rec.RecoveryState = RecoveryBlocked
		rec.RecoveryStateCode = CodeMergeBaselineDrift
		rec.RecoveryStateParams = map[string]any{"expected": rec.ParentStateID, "found": ledger.FormalStateID}
		rec.Progress.LastOutcome = "the formal state moved away from the recorded parent"
		rec.Progress.LastOutcomeCode = CodeMergeBaselineDrift
		_ = tx.Close(TxFailed, CodeMergeBaselineDrift)
		if err := o.saveMergeJob(rec); err != nil {
			return err
		}
		return mergeHalt
	}

	parentEntries, parentOK := o.parentEntriesFor(rec)
	applied, skipped, conflict, err := o.applyAcceptedTree(sealed, parentEntries, parentOK, m, tx, rec.AppliedPaths)
	if conflict != "" {
		rec.State = MergeBlockedDrift
		rec.RecoveryState = RecoveryBlocked
		rec.RecoveryStateCode = CodeMergeBaselineDrift
		rec.RecoveryStateParams = map[string]any{"path": conflict}
		rec.Progress.LastOutcome = fmt.Sprintf("production writes conflict with the accepted change on %s", conflict)
		rec.Progress.LastOutcomeCode = CodeMergeBaselineDrift
		rec.Progress.LastOutcomeParams = rec.RecoveryStateParams
		rec.AppliedPaths = append(rec.AppliedPaths, applied...)
		_ = tx.Close(TxFailed, CodeMergeBaselineDrift)
		if err := o.saveMergeJob(rec); err != nil {
			return err
		}
		return mergeHalt
	}
	if err != nil {
		o.failMergeJob(rec, CodeMergeFailed, err.Error(), map[string]any{"job": rec.JobID, "project": m.Project})
		_ = tx.Close(TxFailed, err.Error())
		return err
	}
	if err := tx.Step(MergeStageApplying, StepDone, fmt.Sprintf("applied %d path(s), preserved %d production write(s)",
		len(applied), len(skipped))); err != nil {
		_ = tx.Close(TxFailed, err.Error())
		return err
	}
	rec.Progress.AppliedSteps = mergeAppliedSteps(rec.Progress.AppliedSteps, applied)
	rec.AppliedPaths = dedupeStrings(append(rec.AppliedPaths, applied...))
	rec.SkippedPaths = dedupeStrings(append(rec.SkippedPaths, skipped...))

	// 校验：本次真正写入的路径必须读到同摘要字节；让位给生产写入的路径只要求
	// 还在（生产字节本来就是保留对象），与父一致的无操作路径不校验。
	if bad, err := o.verifyAcceptedTree(sealed, m, applied, skipped); err != nil || bad != "" {
		if err == nil {
			err = fmt.Errorf("readback mismatch on %s", bad)
		}
		o.failMergeJob(rec, CodeMergeFailed, err.Error(), map[string]any{"job": rec.JobID, "path": bad})
		_ = tx.Close(TxFailed, err.Error())
		return err
	}
	if err := tx.Step(MergeStageVerifying, StepDone, "sealed state verified against the protected paths"); err != nil {
		_ = tx.Close(TxFailed, err.Error())
		return err
	}

	// 重绑：正式状态身份前移，任务记录保持不动（不删任务）。
	ledger = unitStateLedger{Project: m.Project, FormalStateID: sealed.StateID,
		FormalVersion: sealed.Version, RunID: rec.RunID, UpdatedAt: now.UTC()}
	if err := o.setUnitLedger(ledger); err != nil {
		o.failMergeJob(rec, CodeMergeFailed, err.Error(), map[string]any{"job": rec.JobID})
		_ = tx.Close(TxFailed, err.Error())
		return err
	}
	if err := tx.Step(MergeStageRebinding, StepDone, "formal state rebound to "+sealed.StateID); err != nil {
		_ = tx.Close(TxFailed, err.Error())
		return err
	}
	if err := tx.Close(TxDone, "merged accepted state "+sealed.StateID); err != nil {
		return err
	}
	rec.State = MergeMerged
	rec.Progress.Stage = MergeStageComplete
	rec.RecoveryState = ""
	rec.RecoveryStateCode = ""
	rec.RecoveryStateParams = nil
	rec.MergedAt = now.UTC()
	if rec.Progress.LastOutcomeCode == CodeMergeJournalRecovered {
		// 中断后由 journal 收尾的一次恢复性合并：结果码如实保留。
		rec.Progress.LastOutcome = "completed after journal recovery"
	} else {
		rec.Progress.LastOutcome = fmt.Sprintf("merged %d path(s) into the protected state", len(applied))
		rec.Progress.LastOutcomeCode = ""
	}
	if err := o.saveMergeJob(rec); err != nil {
		return err
	}
	// 合并完成后解除该基线的 pending_merge 钉住（保留规则接管）。
	o.releaseMergePins(rec)
	return nil
}

// formalStateFromMergedPredecessor 报告当前正式状态身份是否由同单元更早验收的
// 已合并任务前移而来（合并链），而不是外部改动。
func (o *Orchestrator) formalStateFromMergedPredecessor(rec *mergeJobRecord, stateID string) bool {
	jobs, err := o.loadMergeJobs(rec.Project)
	if err != nil {
		return false
	}
	for _, other := range jobs {
		if other.JobID == rec.JobID || other.State != MergeMerged || other.AcceptedStateID != stateID {
			continue
		}
		if other.AcceptanceTime.Before(rec.AcceptanceTime) ||
			(other.AcceptanceTime.Equal(rec.AcceptanceTime) && other.JobID < rec.JobID) {
			return true
		}
	}
	return false
}

func (o *Orchestrator) failMergeJob(rec *mergeJobRecord, code, outcome string, params map[string]any) {
	rec.State = MergeFailed
	rec.Progress.Stage = MergeStageApplying
	rec.Progress.LastOutcome = outcome
	rec.Progress.LastOutcomeCode = code
	rec.Progress.LastOutcomeParams = params
	rec.RecoveryState = RecoveryRecovering
	rec.RecoveryStateCode = code
	rec.RecoveryStateParams = params
	_ = o.saveMergeJob(rec)
}

// parentEntriesFor 取任务记录在案的父状态条目清单：父身份指向某个已接受状态
// （前置验收已合并）时以那份封存清单为基，否则回落到基线快照的清单。
func (o *Orchestrator) parentEntriesFor(rec *mergeJobRecord) (map[string]snapshotEntry, bool) {
	if strings.HasPrefix(rec.ParentStateID, "state-") {
		if parent, err := o.loadAcceptedState(rec.Project, rec.ParentStateID); err == nil && len(parent.Entries) > 0 {
			out := make(map[string]snapshotEntry, len(parent.Entries))
			for _, e := range parent.Entries {
				out[e.Rel] = e
			}
			return out, true
		}
	}
	if rec.BaselineSnapshotID == "" {
		return nil, false
	}
	snap, err := o.loadSnapshotRecord(rec.Project, rec.BaselineSnapshotID)
	if err != nil {
		return nil, false
	}
	out := make(map[string]snapshotEntry, len(snap.Entries))
	for _, e := range snap.Entries {
		out[e.Rel] = e
	}
	return out, len(snap.Entries) > 0
}

// applyAcceptedTree 把封存树相对父状态真正改变的部分应用到运行时目录：
// 生产侧写过（与父记录不一致）的路径一律保留，冲突路径返回给调用方定漂移。
func (o *Orchestrator) applyAcceptedTree(sealed *acceptedStateRecord, parent map[string]snapshotEntry,
	parentOK bool, m *manifest.Manifest, tx *txHandle, alreadyApplied []string,
) (applied, skipped []string, conflict string, err error) {
	root := m.Baremetal.Install.Root
	accepted := make(map[string]snapshotEntry, len(sealed.Entries))
	for _, e := range sealed.Entries {
		accepted[e.Rel] = e
	}
	for _, e := range sealed.Entries {
		dst := filepath.Join(root, filepath.FromSlash(e.Rel))
		live, liveErr := lstatEntry(dst)
		parentEntry, hasParent := parent[e.Rel]
		// 已应用过（中断续跑）：跨尝试幂等跳过。
		if containsStr(alreadyApplied, e.Rel) || containsStr(applied, e.Rel) {
			continue
		}
		if liveErr == nil && hasParent && !entryMatchesParent(live, parentEntry) && entryUnchanged(e, parentEntry, hasParent) {
			// 生产侧写过这条路径，而合并本身没有改动它——保留生产字节。
			skipped = append(skipped, e.Rel)
			continue
		}
		if !entryChangedVsParent(e, parentEntry, hasParent) {
			// 封存与父状态一致：无操作。
			continue
		}
		if liveErr == nil && hasParent && !entryMatchesParent(live, parentEntry) {
			// 双方都改：交给运维判断，绝不静默覆盖。
			return applied, skipped, e.Rel, nil
		}
		if liveErr == nil && !hasParent && !parentOK {
			// 没有父记录可依据时不覆盖在位字节（宁可停在半程也不猜）。
			return applied, skipped, e.Rel, nil
		}
		if err := o.applyEntry(sealed, e, dst, tx); err != nil {
			return applied, skipped, "", err
		}
		applied = append(applied, e.Rel)
	}
	// 删除项：父状态有、封存树没有。暂存根本来就没覆盖的受保护路径不算
	// 「删除动作」——候选运行没碰过它，生产状态必须原样保留。
	for rel, pe := range parent {
		if _, kept := accepted[rel]; kept || pe.Kind == "dir" {
			continue
		}
		if uncoveredByStaging(rel, sealed.AbsentPaths) {
			continue
		}
		if containsStr(alreadyApplied, rel) || containsStr(applied, rel) {
			continue
		}
		live := filepath.Join(root, filepath.FromSlash(rel))
		if _, statErr := os.Lstat(live); statErr != nil {
			continue
		}
		if pe.Kind == "file" {
			digest, derr := hashFileOnDisk(live)
			if derr != nil || digest != pe.Digest {
				// 生产侧写过这个文件：删除动作让位给生产写入。
				if derr != nil {
					return applied, skipped, "", derr
				}
				skipped = append(skipped, rel)
				continue
			}
		}
		if err := os.RemoveAll(live); err != nil {
			return applied, skipped, "", fmt.Errorf("remove %s: %w", rel, err)
		}
		if err := tx.Step(MergeStageApplying, StepStarted, "removed stale protected path "+rel); err != nil {
			return applied, skipped, "", err
		}
		applied = append(applied, rel)
	}
	sort.Strings(applied)
	return applied, skipped, "", nil
}

// applyEntry 落一个封存条目（文件/目录/符号链接）。
func (o *Orchestrator) applyEntry(sealed *acceptedStateRecord, e snapshotEntry, dst string, tx *txHandle) error {
	switch e.Kind {
	case "dir":
		if err := os.MkdirAll(dst, fs.FileMode(e.Mode).Perm()); err != nil {
			return fmt.Errorf("mkdir %s: %w", e.Rel, err)
		}
		return nil
	case "symlink":
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if link, err := os.Readlink(dst); err == nil && link == e.Link {
			return nil
		}
		_ = os.RemoveAll(dst)
		if err := os.Symlink(e.Link, dst); err != nil {
			return fmt.Errorf("symlink %s: %w", e.Rel, err)
		}
		return nil
	case "file":
		src := filepath.Join(sealed.treeDir(), filepath.FromSlash(e.Rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := copyFileBytes(src, dst, fs.FileMode(e.Mode).Perm()); err != nil {
			return fmt.Errorf("apply %s: %w", e.Rel, err)
		}
		return nil
	default:
		return fmt.Errorf("unsupported sealed entry %q for %s", e.Kind, e.Rel)
	}
}

// verifyAcceptedTree 回读合并结果：applied 路径必须与封存字节一致，skipped
// 路径（生产写入保留 / 删除让位）只要求仍在原位。
func (o *Orchestrator) verifyAcceptedTree(sealed *acceptedStateRecord, m *manifest.Manifest,
	applied, skipped []string) (string, error) {
	inSet := func(list []string, rel string) bool { return containsStr(list, rel) }
	for _, rel := range applied {
		if _, kept := sealedEntryOf(sealed, rel); kept {
			continue
		}
		// 删除项：合并后该路径必须不在位。
		if _, err := os.Lstat(filepath.Join(m.Baremetal.Install.Root, filepath.FromSlash(rel))); err == nil {
			return rel, fmt.Errorf("removed path %s is still present", rel)
		}
	}
	for _, e := range sealed.Entries {
		dst := filepath.Join(m.Baremetal.Install.Root, filepath.FromSlash(e.Rel))
		if !inSet(applied, e.Rel) {
			if inSet(skipped, e.Rel) {
				if _, err := os.Lstat(dst); err != nil {
					return e.Rel, fmt.Errorf("preserved production path %s vanished: %w", e.Rel, err)
				}
			}
			continue
		}
		switch e.Kind {
		case "file":
			info, err := os.Stat(dst)
			if err != nil {
				return e.Rel, fmt.Errorf("verify %s: %w", e.Rel, err)
			}
			if info.Size() != e.Size {
				return e.Rel, fmt.Errorf("verify %s: size %d, sealed %d", e.Rel, info.Size(), e.Size)
			}
			digest, err := hashFileOnDisk(dst)
			if err != nil {
				return e.Rel, err
			}
			if e.Digest != "" && digest != e.Digest {
				return e.Rel, fmt.Errorf("verify %s: digest mismatch", e.Rel)
			}
		case "symlink":
			link, err := os.Readlink(dst)
			if err != nil || link != e.Link {
				return e.Rel, fmt.Errorf("verify %s: symlink is not the sealed target", e.Rel)
			}
		}
	}
	return "", nil
}

// sealedEntryOf 在封存条目里按相对路径查一项。
func sealedEntryOf(sealed *acceptedStateRecord, rel string) (snapshotEntry, bool) {
	for _, e := range sealed.Entries {
		if e.Rel == rel {
			return e, true
		}
	}
	return snapshotEntry{}, false
}

// mergeAppliedSteps 汇总进度里的阶段步骤。
func mergeAppliedSteps(existing, applied []string) []string {
	out := append([]string{}, existing...)
	for _, p := range applied {
		tag := "apply:" + p
		if !containsStr(out, tag) {
			out = append(out, tag)
		}
	}
	if len(out) > 64 {
		out = out[len(out)-64:]
	}
	return out
}

// releaseMergePins 在合并完成后交还该任务的基线钉住（记录保留，规则接管）。
func (o *Orchestrator) releaseMergePins(rec *mergeJobRecord) {
	// 任务已置 merged：protectors() 不再据此钉住，这里只补一条收口事实进 journal。
	tx, err := o.journal().BeginTx(JournalEntry{
		TxID: "tx_" + shortHash(rec.JobID+"|release"), RunID: rec.RunID,
		Project: rec.Project, Unit: rec.Project, Op: JournalMerge,
		Version: rec.AcceptedVersion, SnapshotID: rec.BaselineSnapshotID,
		Step: MergeStageComplete, State: StepStarted,
	})
	if err != nil {
		return
	}
	_ = tx.Close(TxDone, "merge "+rec.JobID+" merged: baseline pin released")
}

// ---------------------------------------------------------------- 声明校验

// ValidateMergeDeclarations 校验清单的合并与窗口声明，把不可执行的形状在
// preflight 就拦下来（规格 §10：不能安全完成的形状要么正确建模，要么阻断）。
func (o *Orchestrator) ValidateMergeDeclarations(m *manifest.Manifest) error {
	rel := strings.TrimSpace(m.Baremetal.Merge.StagedState)
	if rel == "" {
		return nil
	}
	if filepath.IsAbs(rel) {
		return fmt.Errorf("baremetal.merge.staged_state %q must be relative to the runtime directory", rel)
	}
	base := m.Baremetal.Install.Root
	if ok, perr := pathWithin(base, filepath.Join(base, filepath.FromSlash(rel))); perr != nil || !ok {
		return fmt.Errorf("baremetal.merge.staged_state %q escapes the runtime directory", rel)
	}
	if !m.DeclaresProtectedPaths() {
		return fmt.Errorf("baremetal.merge.staged_state requires a declared protected state root")
	}
	if rel == "snapshots" || strings.HasPrefix(rel, ".cupbearer") {
		return fmt.Errorf("baremetal.merge.staged_state %q overlaps the Cupbearer-owned runtime layout", rel)
	}
	w := m.Baremetal.MaintenanceWindow
	if w.StartAt != "" && w.EndAt != "" {
		start, ok1 := mergeTimestamp(w.StartAt)
		end, ok2 := mergeTimestamp(w.EndAt)
		if !ok1 || !ok2 || !end.After(start) {
			return fmt.Errorf("baremetal.maintenance_window must declare an end_at after its start_at")
		}
	}
	if interval := o.resolveMergeInterval(m); interval.IntervalSeconds <= 0 {
		return fmt.Errorf("resolved merge interval for %s must be positive", m.Project)
	}
	return nil
}

// mergeDelaySeconds 给出清单视图里的合并间隔（契约 manifests.view.merge_delay）。
func (o *Orchestrator) mergeDelaySeconds(m *manifest.Manifest) int {
	return o.resolveMergeInterval(m).IntervalSeconds
}

// MergeDelaySeconds 是 mergeDelaySeconds 的对外入口（server 清单视图用）。
func (o *Orchestrator) MergeDelaySeconds(m *manifest.Manifest) int {
	return o.mergeDelaySeconds(m)
}

// ---------------------------------------------------------------- 视图映射

// mergeJobViews 把任务记录映射为对外视图集合。
func mergeJobViews(recs []*mergeJobRecord) []MergeJob {
	out := make([]MergeJob, 0, len(recs))
	for _, rec := range recs {
		out = append(out, rec.MergeJob)
	}
	return out
}

// lstatEntry 读取在位条目的可比形态（供与父记录对照）。
func lstatEntry(path string) (snapshotEntry, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return snapshotEntry{}, err
	}
	entry := snapshotEntry{Mode: uint32(info.Mode().Perm()), Mtime: info.ModTime().UTC().Format(time.RFC3339Nano)}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		entry.Kind = "symlink"
		if link, lerr := os.Readlink(path); lerr == nil {
			entry.Link = link
		}
	case info.IsDir():
		entry.Kind = "dir"
	case info.Mode().IsRegular():
		entry.Kind = "file"
		entry.Size = info.Size()
		if digest, derr := hashFileOnDisk(path); derr == nil {
			entry.Digest = digest
		} else {
			entry.Kind = "unreadable"
		}
	default:
		entry.Kind = "special"
	}
	return entry, nil
}

// entryChangedVsParent 判断封存条目相对父记录是否真正改变。
func entryChangedVsParent(e, parent snapshotEntry, hasParent bool) bool {
	if !hasParent {
		return true
	}
	if e.Kind != parent.Kind {
		return true
	}
	switch e.Kind {
	case "file":
		return e.Digest != parent.Digest || e.Size != parent.Size
	case "symlink":
		return e.Link != parent.Link
	case "dir":
		return false
	default:
		return true
	}
}

// entryUnchanged 判断封存条目是否沿用父记录那份（合并没动它）。
func entryUnchanged(e, parent snapshotEntry, hasParent bool) bool {
	return hasParent && !entryChangedVsParent(e, parent, true)
}

// entryMatchesParent 判断在位条目是否仍是父记录那份。
func entryMatchesParent(live, parent snapshotEntry) bool {
	if live.Kind != parent.Kind {
		return false
	}
	switch live.Kind {
	case "file":
		return parent.Digest == "" || live.Digest == parent.Digest
	case "symlink":
		return live.Link == parent.Link
	case "dir":
		return true
	default:
		return false
	}
}

func dedupeStrings(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func containsStr(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
