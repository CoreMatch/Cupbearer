// Package orchestrator 是 Cupbearer 的裸金属编排核心。
//
// 语义要点：
//   - 进程生命周期一律经进程管理器（登记/重启/状态），编排器不常驻、
//     不当守护、不自己拉进程：Tinyvisor 通道直接登记脚本并重启；aaPanel
//     通道（panel_guard + baremetal.process.panel）经 ha_service_guard
//     插件做强校验重启；
//   - 版本目录 + current 软链：发布 = 落版本目录 → 原子切链 → 重启 →
//     健康判定；只搬文件不重启不算部署；
//   - 幂等：版本未变、脚本无漂移且已健康 → 零动作（up-to-date）；
//   - 失败隔离：单项目失败只连锁其 required 下游，其余分支继续；
//   - 续跑：重跑即续跑——已健康且版本一致的项目自动零动作；
//   - 一键回滚：软链切回上一版本 + 重启 + 健康判定；
//   - manager 既非 tinyvisor、又未接面板守卫（panel）的项目一律 foreign：
//     只读、绝不触碰。
package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"HA-Cupbearer/internal/artifact"
	"HA-Cupbearer/internal/config"
	"HA-Cupbearer/internal/docker"
	"HA-Cupbearer/internal/manifest"
	"HA-Cupbearer/internal/models"
	"HA-Cupbearer/internal/panelguard"
	"HA-Cupbearer/internal/tinyvisor"
)

// ErrRunInProgress 表示已有运行中的编排任务（单飞）。
var ErrRunInProgress = errors.New("an orchestration run is already in progress")

// ErrValidation 表示聚合校验未通过，拒绝执行。
type ErrValidation struct {
	Errors []string
	// Messages 与 Errors 同序的结构化文案（i18n 伴生字段）。
	Messages []models.Message
}

func (e *ErrValidation) Error() string {
	return fmt.Sprintf("manifest validation failed with %d error(s): %v", len(e.Errors), e.Errors)
}

type ProjectOutcome string

const (
	OutcomePending    ProjectOutcome = "pending"
	OutcomeUpToDate   ProjectOutcome = "up-to-date"
	OutcomeDeployed   ProjectOutcome = "deployed"
	OutcomeRolledBack ProjectOutcome = "rolled-back"
	OutcomeReachable  ProjectOutcome = "reachable" // external 依赖可达
	OutcomeFailed     ProjectOutcome = "failed"
	OutcomeSkipped    ProjectOutcome = "skipped"
	OutcomeForeign    ProjectOutcome = "foreign"
	OutcomePlugin     ProjectOutcome = "plugin" // 插件型产物：只登记，不部署
	OutcomeStaticSite ProjectOutcome = "static_site" // 静态站点：只登记，站点子系统管配置
	OutcomeDryRun     ProjectOutcome = "dry-run"
	// OutcomeRestarting 是自更新就地收尾的终态：重启已发出、记录已落盘，
	// 新版本实例的健康由重启后的状态页与 Tinyvisor 实况说话（旧进程里验不了）。
	OutcomeRestarting ProjectOutcome = "restarting"
)

// StepRecord 是流水线单步记录。Detail 中文/英文原文不动；
// DetailCode/DetailParams 为 i18n 伴生字段（仅能确定性归入单一模板的
// 步骤填写，消费端缺 code 时回退 Detail 原文）。
type StepRecord struct {
	Name         string         `json:"name"`
	OK           bool           `json:"ok"`
	Detail       string         `json:"detail,omitempty"`
	DetailCode   string         `json:"detail_code,omitempty"`
	DetailParams map[string]any `json:"detail_params,omitempty"`
}

// ArtifactDeliveryRef 是运行结果里的一条交付产物引用（契约 1.19.0
// DeployDeliveryArtifact）：每个在册产物一条，只写本次运行核实过的事实，
// 未核实的字段省略。
type ArtifactDeliveryRef struct {
	Service string `json:"service"`
	// 契约 DeployDeliveryArtifact 的 required 是 [service, unit, version]：
	// 单元与版本两键恒出现（unit 空串即该服务的主单元）。
	Unit       string `json:"unit"`
	Version    string `json:"version"`
	Source     string `json:"source,omitempty"`
	Platform   string `json:"platform,omitempty"`
	Digest     string `json:"digest,omitempty"`
	SizeBytes  int64  `json:"size_bytes,omitempty"`
	RuntimeDir string `json:"runtime_dir,omitempty"`
	BinaryPath string `json:"binary_path,omitempty"`
	Channel    string `json:"channel,omitempty"`
}

// ProjectResult 是单项目运行结果。Detail 原文不动；
// DetailCode/DetailParams 描述 Detail 的结构化模板（run_ / container_ 前缀），
// Detail 为多段拼接时模板以 {base} 参数携带既有前段文本。
type ProjectResult struct {
	Project         string         `json:"project"`
	Outcome         ProjectOutcome `json:"outcome"`
	Detail          string         `json:"detail,omitempty"`
	DetailCode      string         `json:"detail_code,omitempty"`
	DetailParams    map[string]any `json:"detail_params,omitempty"`
	DeclaredVersion string         `json:"declared_version"`
	ActiveVersion   string         `json:"active_version,omitempty"`
	// ActiveImageID 是容器项目实际运行的镜像内容摘要（sha256:...）。
	// 运行记录按它钉死回滚目标；标签只是人类可读的名字，不作定位依据。
	ActiveImageID string       `json:"active_image_id,omitempty"`
	Steps         []StepRecord `json:"steps,omitempty"`
	StartedAt     time.Time    `json:"started_at"`
	FinishedAt    time.Time    `json:"finished_at"`
	// 裸机运行时扩展（契约 1.19.0，全部可选、对容器/legacy 项目不出现）：
	// 运行时目录与布局、部署前快照与受保护路径、到期合并引用。
	RuntimeDir     string   `json:"runtime_dir,omitempty"`
	Layout         string   `json:"layout,omitempty"`
	SnapshotID     string   `json:"snapshot_id,omitempty"`
	SnapshotStatus string   `json:"snapshot_status,omitempty"`
	ProtectedPaths []string `json:"snapshot_protected_paths,omitempty"`
	// MergeOutcome 是合并面结论（契约 merge_outcome：merged / accepted /
	// deferred / failed / skipped / not_applicable）；MergeJobIDs 列出本次
	// 验收产生的合并任务。容器/legacy 单元不出现。
	MergeOutcome string   `json:"merge_outcome,omitempty"`
	MergeJobIDs  []string `json:"merge_job_ids,omitempty"`
	// Artifacts 是本次运行交付给该服务的产物引用（契约 1.19.0）：主单元在前，
	// 附属单元按声明顺序跟随；无产物声明或本轮未交付产物时省略。
	Artifacts []ArtifactDeliveryRef `json:"artifacts,omitempty"`
}

type RunOptions struct {
	Projects       []string          `json:"projects,omitempty"`
	TargetVersions map[string]string `json:"target_versions,omitempty"`
	Group          string            `json:"group,omitempty"`
	DryRun         bool              `json:"dry_run,omitempty"`
	// AutoRollbackOnFail 默认 true：健康判定失败时自动切回上一版本并重启。
	AutoRollbackOnFail *bool `json:"auto_rollback_on_fail,omitempty"`
}

type Run struct {
	ID      string                    `json:"id"`
	Type    string                    `json:"type"`  // deploy | rollback
	State   string                    `json:"state"` // running | done | failed
	Options RunOptions                `json:"options"`
	Order   []string                  `json:"order"`
	Results map[string]*ProjectResult `json:"results"`
	// Preflight 记录本次运行开局时的前置检查报告。
	// 阻断项已在入口处拦截（不会进入运行），这里留存的是放行时的报告。
	Preflight *PreflightReport `json:"preflight,omitempty"`
	// Notes 记录本次运行需要上报的异常事件（如 state.json 损坏后的恢复动作）。
	// 失败与降级必须可被看见，不静默。
	Notes []string `json:"notes,omitempty"`
	// NoteMessages 是 Notes 的同序结构化伴生（i18n 兼容扩展）：每条与
	// 对应 Note 文本一致，带 code 的条目可字典翻译，无 code 为纯回退。
	NoteMessages []models.Message `json:"note_messages,omitempty"`
	StartedAt    time.Time        `json:"started_at"`
	FinishedAt   *time.Time       `json:"finished_at,omitempty"`
	// Backend/TxID 记录裸机部署使用的存储后端与事务标识（契约 1.19 §11：
	// in-flight run 如实记录 backend + identifiers，重启后可对账）。
	Backend string `json:"backend,omitempty"`
	TxID    string `json:"tx_id,omitempty"`
	// SnapshotIDs 列出本次运行捕获的基线快照（契约 1.19.0 run.snapshot_ids）：
	// 每次受保护路径捕获一个，可跨多个单元。
	SnapshotIDs []string `json:"snapshot_ids,omitempty"`
	// MergeJobs 列出本次运行开局的到期合并对账结论（契约 run.merge_jobs）。
	MergeJobs []MergeJob `json:"merge_jobs,omitempty"`
}

// addNote 同步追加运行备注的原文与结构化伴生条目。
func (r *Run) addNote(msg models.Message) {
	r.Notes = append(r.Notes, msg.Text)
	r.NoteMessages = append(r.NoteMessages, msg)
}

type Orchestrator struct {
	cfg    *models.Config
	creds  *config.Credentials
	tv     *tinyvisor.Client
	docker docker.Driver
	store  *Store
	// bmJournal 是裸机部署事务 journal（懒建，进程内唯一写入口）。
	bmJournal *Journal
	// snapMu 守护 snapDownloads（下载在飞计数＝快照下载钉住，规格 §9/§10）。
	snapMu        sync.Mutex
	snapDownloads map[string]int
	// mergeMu 按单元串行化「部署 / 回滚 / 到期合并」（规格 §10：同单元不并发）。
	mergeMuMu sync.Mutex
	mergeMu   map[string]*sync.Mutex
	// windowBusy 记录正在使用维护窗口的受门控操作（契约 window=in_use）。
	windowMu   sync.Mutex
	windowBusy map[string]int
	// guard 为面板守卫插件客户端；panel_guard.enabled=false 时为 nil
	// （所有 aapanel 项目回到只读 foreign 语义）。
	guard *panelguard.Client

	mu         sync.Mutex
	current    *Run
	importMu   sync.Mutex
	mutationMu sync.Mutex

	// releaseMu 守护 releaseChannel：全局发布通道常驻值（运行期可改、落盘 settings.json）。
	// 空串或 "default" 表示不覆盖（各裸金属项目沿用清单声明的 Grail 渠道）；
	// release/candidate/ci 表示部署时统一覆盖所有 grail 来源项目的渠道（仅内存，不回写清单）。
	releaseMu      sync.RWMutex
	releaseChannel string
}

func New(cfg *models.Config, creds *config.Credentials) *Orchestrator {
	stateDir := cfg.Orchestration.StateDir
	if stateDir == "" {
		stateDir = "./data/deploy"
	}
	dockerHost := cfg.Orchestration.Container.DockerHost
	if dockerHost == "" {
		dockerHost = docker.DetectHost() // DOCKER_HOST → rootless 用户 socket → 系统 socket
	}
	o := &Orchestrator{
		cfg:    cfg,
		creds:  creds,
		tv:     tinyvisor.New(cfg.Orchestration.Tinyvisor.URL, creds.TinyvisorAPIKey),
		docker: docker.NewCLI(dockerHost),
		store:  NewStore(stateDir),
	}
	// 载入全局发布通道常驻值；读失败不致命（退化为不覆盖，保持原有行为）。
	if st, err := o.store.LoadSettings(); err != nil {
		log.Printf("orchestrator: 读取 settings 失败，发布通道按不覆盖处理: %v", err)
	} else {
		o.releaseChannel = normalizeReleaseChannel(st.Channel)
	}
	if cfg.Orchestration.PanelGuard.Enabled {
		pg := cfg.Orchestration.PanelGuard
		o.guard = panelguard.New(panelguard.Options{
			PythonBin:  pg.PythonBin,
			PluginDir:  pg.PluginDir,
			ConfigPath: pg.ConfigPath,
			StartMode:  pg.StartMode,
			Timeout:    time.Duration(pg.TimeoutSeconds) * time.Second,
		})
	}
	return o
}

// ReleaseChannel 返回当前全局发布通道常驻值（"default" 表示不覆盖）。
func (o *Orchestrator) ReleaseChannel() string {
	o.releaseMu.RLock()
	defer o.releaseMu.RUnlock()
	if o.releaseChannel == "" {
		return "default"
	}
	return o.releaseChannel
}

// releaseChannelSnapshot 返回内部归一值："" = 不覆盖，否则为显式渠道。
func (o *Orchestrator) releaseChannelSnapshot() string {
	o.releaseMu.RLock()
	defer o.releaseMu.RUnlock()
	return o.releaseChannel
}

// SetReleaseChannel 校验并写入唯一的全局发布通道（一次改全部，落盘 + 更新内存缓存）。
// 接受 default / release / candidate / ci；非法值返回错误。落盘失败返回错误。
func (o *Orchestrator) SetReleaseChannel(ch string) error {
	ch = strings.TrimSpace(ch)
	if !validReleaseChannel(ch) {
		return fmt.Errorf("非法发布通道: %q（应为 default/release/candidate/ci）", ch)
	}
	normalized := normalizeReleaseChannel(ch)
	if err := o.store.SaveSettings(Settings{Channel: normalized}); err != nil {
		return err
	}
	o.releaseMu.Lock()
	o.releaseChannel = normalized
	o.releaseMu.Unlock()
	return nil
}

// validReleaseChannel 判定通道值是否为允许词表。
func validReleaseChannel(ch string) bool {
	switch ch {
	case "default", "", "release", "candidate", "ci":
		return true
	}
	return false
}

// normalizeReleaseChannel 把 "default"/"" 归一为 ""（不覆盖），其余原样返回。
func normalizeReleaseChannel(ch string) string {
	if ch == "default" || ch == "" {
		return ""
	}
	return ch
}

func (o *Orchestrator) importedManifestsDir() string {
	if dir := strings.TrimSpace(o.cfg.Orchestration.ImportedManifests); dir != "" {
		return dir
	}
	stateDir := strings.TrimSpace(o.cfg.Orchestration.StateDir)
	if stateDir == "" {
		stateDir = "./data/deploy"
	}
	return filepath.Join(stateDir, "imported-manifests")
}

// Load 装载并聚合校验全部清单。
//
// 重名清单由装载层按确定性规则取舍（scan_roots 配置顺序在先者胜，
// 见 manifest.LoadAggregate），默认记警告、不阻断运行——并行 worktree
// 或检出副本造成重名是常态，硬阻断会让"开个分支干活"瘫痪整条部署
// 链路。配置 strict_project_names 时才把重名升为错误（重名即失败）。
func (o *Orchestrator) Load() ([]*manifest.Manifest, *manifest.Report) {
	ms, dups, errs := manifest.LoadAggregate(o.cfg.Orchestration.ScanRoots, o.cfg.Orchestration.ExternalManifests, o.importedManifestsDir())
	ms, retirementErrors := o.filterRetiredPanelProjects(ms)
	rep := manifest.ValidateAggregate(ms, append(errs, retirementErrors...))
	for _, d := range dups {
		msg := fmt.Sprintf("项目 %q 清单重名：采用 %s，忽略 %s",
			d.Project, d.Kept, strings.Join(d.Ignored, ", "))
		params := map[string]any{"project": d.Project, "kept": d.Kept,
			"ignored": append([]string(nil), d.Ignored...)}
		if o.cfg.Orchestration.StrictProjectNames {
			text := msg + "（strict_project_names 开启，重名即失败）"
			rep.Errors = append(rep.Errors, text)
			rep.ErrorMessages = append(rep.ErrorMessages, models.Msg("run_manifest_duplicate_strict", text, params))
		} else {
			rep.Warnings = append(rep.Warnings, msg)
			rep.WarningMessages = append(rep.WarningMessages, models.Msg("run_manifest_duplicate_name", msg, params))
		}
	}
	return ms, rep
}

func indexByProject(ms []*manifest.Manifest) map[string]*manifest.Manifest {
	out := make(map[string]*manifest.Manifest)
	for _, m := range ms {
		out[m.Project] = m
	}
	return out
}

// loadStateRecovered 加载 GlobalState，并在 state.json 损坏时恢复。
// 返回可用状态与恢复说明（正常时为空）。恢复策略：隔离损坏文件 → 从 runs
// 记录重建；重建无结果则显式降级为"全部重跑"。全过程记录并上报，不静默。
func (o *Orchestrator) loadStateRecovered() (*GlobalState, []string) {
	empty := func() *GlobalState { return &GlobalState{Projects: map[string]*ProjectState{}} }

	state, err := o.store.LoadState()
	if err == nil {
		return state, nil
	}

	var notes []string
	note := func(f string, a ...interface{}) {
		msg := fmt.Sprintf(f, a...)
		notes = append(notes, msg)
		log.Printf("orchestrator: state recovery: %s", msg)
	}

	if !errors.Is(err, ErrStateCorrupt) {
		note("state.json unreadable (%v); degraded to full re-run", err)
		return empty(), notes
	}

	note("state.json is corrupt (%v)", err)
	if qpath, qerr := o.store.quarantineState(); qerr != nil {
		note("failed to quarantine corrupt state.json: %v", qerr)
	} else {
		note("corrupt state.json quarantined to %s", qpath)
	}

	rebuilt, rerr := o.store.RebuildStateFromRuns()
	if rerr != nil {
		note("rebuild from runs failed (%v); degraded to full re-run", rerr)
		return empty(), notes
	}
	if len(rebuilt.Projects) == 0 {
		note("no run records available to rebuild state; degraded to full re-run (all projects will be re-checked)")
		return empty(), notes
	}
	note("state rebuilt from run records (%d project(s))", len(rebuilt.Projects))
	return rebuilt, notes
}

// StartRun 启动一次异步编排运行（单飞）。返回运行快照，进度经
// GetRun/CurrentRun 查询，逐项落盘保证中断后可续跑。
func (o *Orchestrator) StartRun(opts RunOptions) (*Run, error) {
	o.mutationMu.Lock()
	defer o.mutationMu.Unlock()
	ms, _, order, err := o.prepare(opts.Projects, opts.Group)
	if err != nil {
		return nil, err
	}
	// 批量上限门（契约 1.19.0 orchestration.limits.max_batch）：范围超限在生成
	// 运行 ID、写日志、改动状态之前拒绝。
	if err := o.BatchGuard(order); err != nil {
		return nil, err
	}

	opts.TargetVersions = maps.Clone(opts.TargetVersions)
	if err := o.validateTargets(ms, order, opts.TargetVersions); err != nil {
		return nil, err
	}

	// 前置检查门：能查的一次查全，发现阻断项直接拒绝（dry_run 同样拒绝）。
	ctx, cancel := context.WithTimeout(context.Background(), preflightTimeout)
	channel := o.releaseChannelSnapshot()
	report := o.preflightScope(ctx, ms, order, "deploy", opts.TargetVersions, channel)
	cancel()
	if report.HasBlockers() {
		return nil, &ErrPreflightBlocked{Report: report}
	}

	// 运行开局对账（规格 §4.5、§10）：上次进程崩溃遗留的未收口事务按在位字节
	// 分类复位，基线快照的钉住与保留状态同步补齐。结论进 run notes——降级
	// 必须可被看见，不静默。
	findings, recErr := o.Reconcile()
	o.reconcileSnapshotsFromJournal()
	// 到期合并对账（规格 §10）：开局把已到期限的任务按状态顺序推进，
	// 每单元一次一个；结论进 run notes，不静默。
	dueMerges := o.RunDueMerges(ms, time.Now())

	run := &Run{
		Type:      "deploy",
		State:     "running",
		Options:   opts,
		Order:     order,
		Results:   map[string]*ProjectResult{},
		Preflight: report,
		StartedAt: time.Now(),
		MergeJobs: dueMerges,
	}
	for _, job := range dueMerges {
		run.addNote(models.Message{
			Text: fmt.Sprintf("due merge %s for %s completed (accepted state %s)",
				job.JobID, job.Project, job.AcceptedStateID),
			Code:   CodeMergeJournalRecovered,
			Params: map[string]any{"job_id": job.JobID, "project": job.Project}})
	}
	for _, f := range findings {
		switch f.Classification {
		case RecoveryNotActivated, RecoveryApplied:
			continue // 与声明一致，无需上报
		}
		text := fmt.Sprintf("recovery reconcile: %s transaction %s classified %s", f.Project, f.TxID, f.Classification)
		if f.Detail != "" {
			text += " — " + f.Detail
		}
		run.addNote(models.Message{Text: text,
			Code:   "run_recovery_" + string(f.Classification),
			Params: map[string]any{"project": f.Project, "tx_id": f.TxID, "classification": string(f.Classification)}})
	}
	if recErr != nil {
		run.addNote(models.Message{Text: "recovery reconcile failed: " + recErr.Error(),
			Code: "run_journal_unavailable", Params: map[string]any{"detail": recErr.Error()}})
	}

	o.mu.Lock()
	if o.current != nil && o.current.State == "running" {
		o.mu.Unlock()
		return nil, ErrRunInProgress
	}
	run.ID = o.newRunID("")
	o.current = run
	o.mu.Unlock()
	_ = o.store.SaveRun(run)

	// 快照先于执行协程：之后 run 会被执行侧并发写入。
	snap := snapshotRun(run)
	go o.execute(run, ms, channel)
	return snap, nil
}

// Rollback 一键回滚：软链切回上一版本（或指定版本）+ 重启 + 健康判定。
// cascade 时按依赖序连带重启直接依赖方。
func (o *Orchestrator) Rollback(project, to string, cascade bool) (*Run, error) {
	o.mutationMu.Lock()
	defer o.mutationMu.Unlock()
	ms, rep := o.Load()
	if !rep.OK() {
		return nil, &ErrValidation{Errors: rep.Errors, Messages: rep.ErrorMessages}
	}
	byProject := indexByProject(ms)
	rawM, ok := byProject[project]
	if !ok {
		return nil, fmt.Errorf("project %q not found", project)
	}
	if rawM.IsExternal() {
		return nil, fmt.Errorf("project %q is external, nothing to roll back", project)
	}
	if rawM.IsPlugin() {
		return nil, fmt.Errorf("project %q is a plugin artifact: no version directory or process to roll back", project)
	}
	if rawM.IsStaticSite() {
		return nil, fmt.Errorf("project %q is a static site: rollback goes through the sites subsystem, not the service pipeline", project)
	}
	m := o.resolveManifest(rawM)
	eff := o.effective(m)
	if !eff.managed() {
		return nil, fmt.Errorf("project %q manager is %q (foreign): rollback refused", project, eff.manager)
	}

	// 候选版本：裸金属 = 版本目录列表；容器 = 镜像标签列表（新→旧）。
	// 标签只回答"有哪些版本可选"；回滚定位一律按运行记录里的摘要，
	// 标签可以重打移动，摘要不会撒谎。
	var active string
	var candidates []string
	if eff.runtime == "container" {
		active = o.containerActiveVersion(context.Background(), m)
		tags, err := o.docker.ImageTags(context.Background(), m.Project)
		if err != nil {
			return nil, err
		}
		candidates = tags
	} else {
		active = o.activeVersionOf(m, eff)
		releases, err := o.candidatesOf(m, eff)
		if err != nil {
			return nil, err
		}
		candidates = releases
	}
	target := to
	if target == "" {
		for _, name := range candidates {
			if name != active {
				target = name
				break
			}
		}
	}
	if target == "" {
		return nil, fmt.Errorf("no previous version to roll back to (project %s)", project)
	}
	if target == active {
		return nil, fmt.Errorf("version %q is already active", target)
	}
	if eff.runtime != "container" && !slices.Contains(candidates, target) {
		return nil, fmt.Errorf("no previous version to roll back to (project %s, requested release %q is not installed)", project, target)
	}

	// 容器回滚：目标版本的镜像摘要从运行记录解析，并校验镜像仍在。
	// 无记录或镜像已不存在 → 明确拒绝；绝不退回按标签定位——
	// 标签重打一次，按标签回滚就会静默落到另一份内容上。
	var targetDigest string
	if eff.runtime == "container" {
		targetDigest = o.store.ImageIDForVersion(project, target)
		if targetDigest == "" {
			return nil, fmt.Errorf("运行记录中没有 %s 版本 %s 的镜像摘要：无法钉死回滚目标（先部署该版本以记录其摘要）", project, target)
		}
		exists, err := o.docker.ImageExists(context.Background(), targetDigest)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, fmt.Errorf("目标镜像已不存在：版本 %s 的镜像摘要 %s 不在本机——拒绝回滚，不会回滚到任何其它镜像", target, shortID(targetDigest))
		}
	}

	order := []string{project}
	if cascade {
		order = append(order, requiredDependents(ms, project)...)
	}
	// 批量上限门同样适用于回滚：级联展开后超限就在任何副作用之前拒绝。
	if err := o.BatchGuard(order); err != nil {
		return nil, err
	}

	// 单飞先行：已有运行就不必再跑前置检查。
	o.mu.Lock()
	busy := o.current != nil && o.current.State == "running"
	o.mu.Unlock()
	if busy {
		return nil, ErrRunInProgress
	}

	// 前置检查门（rollback 模式：不查产物/磁盘，其余相同）。
	ctx, cancel := context.WithTimeout(context.Background(), preflightTimeout)
	report := o.preflightScope(ctx, ms, order, "rollback", nil, o.releaseChannelSnapshot())
	cancel()
	if report.HasBlockers() {
		return nil, &ErrPreflightBlocked{Report: report}
	}

	run := &Run{
		ID:        o.newRunID("-rb"),
		Type:      "rollback",
		State:     "running",
		Options:   RunOptions{Projects: order},
		Order:     order,
		Results:   map[string]*ProjectResult{},
		Preflight: report,
		StartedAt: time.Now(),
	}

	o.mu.Lock()
	if o.current != nil && o.current.State == "running" {
		o.mu.Unlock()
		return nil, ErrRunInProgress
	}
	o.current = run
	o.mu.Unlock()
	_ = o.store.SaveRun(run)

	// 快照先于执行协程：之后 run 会被执行侧并发写入。
	snap := snapshotRun(run)
	if eff.runtime == "container" {
		go o.executeRollbackContainer(run, m, eff, target, targetDigest, cascade)
	} else {
		go o.executeRollback(run, m, target, cascade)
	}
	return snap, nil
}

// newRunID 生成运行 ID（秒级时间戳 + 可选后缀）。同一秒内的多次运行
// 追加序号避让——运行记录是回滚钉死 digest 的证据链，绝不允许同秒
// 第二次运行静默覆盖第一次的记录。
func (o *Orchestrator) newRunID(suffix string) string {
	base := time.Now().Format("20060102-150405") + suffix
	id := base
	for i := 2; ; i++ {
		if _, err := o.store.LoadRun(id); err != nil {
			return id
		}
		id = fmt.Sprintf("%s-%d", base, i)
	}
}

func (o *Orchestrator) prepare(projects []string, group string) ([]*manifest.Manifest, *manifest.Report, []string, error) {
	o.mu.Lock()
	if o.current != nil && o.current.State == "running" {
		o.mu.Unlock()
		return nil, nil, nil, ErrRunInProgress
	}
	o.mu.Unlock()

	ms, rep := o.Load()
	if !rep.OK() {
		return nil, rep, nil, &ErrValidation{Errors: rep.Errors, Messages: rep.ErrorMessages}
	}
	order, err := Plan(ms, projects, group)
	if err != nil {
		return nil, rep, nil, err
	}
	return ms, rep, order, nil
}

// execute 按依赖序执行部署流水线，逐项落盘。
func (o *Orchestrator) execute(run *Run, ms []*manifest.Manifest, channel string) {
	ctx := context.Background()
	byProject := indexByProject(ms)
	state, notes := o.loadStateRecovered()
	if len(notes) > 0 {
		for _, n := range notes {
			run.addNote(models.Plain(n))
		}
		_ = o.store.SaveRun(run)
	}

	// 孤儿容器：带本编排器标签但项目已不在清单——默认只报不删。
	o.reconcileOrphanContainers(ctx, run, ms)
	if len(run.Notes) > 0 {
		_ = o.store.SaveRun(run)
	}

	for _, name := range run.Order {
		m := byProject[name]
		res := o.executeProject(ctx, run, m, byProject, channel)
		res.FinishedAt = time.Now()
		run.Results[name] = res

		if !run.Options.DryRun {
			state.Projects[name] = &ProjectState{
				Outcome:       string(res.Outcome),
				ActiveVersion: res.ActiveVersion,
				ImageID:       res.ActiveImageID,
				Detail:        res.Detail,
				UpdatedAt:     time.Now(),
			}
			_ = o.store.SaveState(state)
		}
		_ = o.store.SaveRun(run)
	}

	now := time.Now()
	run.FinishedAt = &now
	run.State = "done"
	for _, res := range run.Results {
		if res.Outcome == OutcomeFailed {
			run.State = "failed"
			break
		}
	}
	_ = o.store.SaveRun(run)

	o.mu.Lock()
	if o.current == run {
		o.current = run
	}
	o.mu.Unlock()
}

// executeProject 执行单项目流水线（含失败隔离与 foreign 只读语义）。
func (o *Orchestrator) executeProject(ctx context.Context, run *Run, raw *manifest.Manifest, byProject map[string]*manifest.Manifest, channel string) *ProjectResult {
	m := o.resolveManifestAtChannel(raw, channel)
	applyTarget(m, run.Options.TargetVersions[m.Project])
	res := &ProjectResult{
		Project:         m.Project,
		Outcome:         OutcomePending,
		DeclaredVersion: m.ServiceVersion,
		StartedAt:       time.Now(),
	}

	// 失败隔离：required 依赖在本次运行中失败/跳过 → 本项目跳过。
	for _, d := range m.Facts.DependsOn {
		if d.Kind == "optional" {
			continue
		}
		depRes, inRun := run.Results[d.Project]
		if inRun && (depRes.Outcome == OutcomeFailed || depRes.Outcome == OutcomeSkipped) {
			res.Outcome = OutcomeSkipped
			res.Detail = fmt.Sprintf("required dependency %q %s", d.Project, depRes.Outcome)
			return res
		}
		// 依赖不在本次范围内（含 foreign / external）：用健康/可达判定兜底。
		if !inRun {
			if dep, ok := byProject[d.Project]; ok {
				if err := o.checkDependencyLive(ctx, dep); err != nil {
					res.Outcome = OutcomeSkipped
					res.Detail = fmt.Sprintf("required dependency %q not healthy: %v", d.Project, err)
					return res
				}
			}
		}
	}

	if m.IsExternal() {
		if err := o.checkExternal(ctx, m); err != nil {
			res.Outcome = OutcomeFailed
			res.Detail = err.Error()
		} else {
			res.Outcome = OutcomeReachable
		}
		return res
	}

	// 插件型产物：只登记、不部署。插件装进别人的进程，没有自己的版本
	// 目录与进程，部署流水线对它没有可执行动作；安装由目标运行时一侧
	// 完成（阶段未设）。依赖隔离照常生效（上面已处理）。
	if m.IsPlugin() {
		res.Outcome = OutcomePlugin
		res.Detail, res.DetailCode, res.DetailParams = pluginDetailFor(m)
		return res
	}

	// 静态站点：只登记、不走服务流水线。站点的内容与面板配置由站点
	// 子系统（/deploy/sites）管理，这里没有进程可部署。
	if m.IsStaticSite() {
		res.Outcome = OutcomeStaticSite
		res.Detail = "static site: registered; content and panel configuration are managed by the sites subsystem"
		res.DetailCode = "static_site_registered"
		return res
	}

	eff := o.effective(m)
	if eff.runtime == "container" {
		res.ActiveVersion = o.containerActiveVersion(ctx, m)
	} else {
		res.ActiveVersion = o.activeVersionOf(m, eff)
	}

	if eff.runtime == "container" {
		if run.Options.DryRun {
			res.Outcome = OutcomeDryRun
			res.Steps = append(res.Steps,
				StepRecord{Name: "image", OK: true, Detail: "dry-run: " + m.Container.Image.Source + " -> " + containerImageRef(m)},
				StepRecord{Name: "ensure-volumes", OK: true, Detail: fmt.Sprintf("dry-run: mkdir %d volume dir(s)", len(m.Container.Volumes))},
				StepRecord{Name: "recreate", OK: true, Detail: "dry-run: recreate container " + m.Project},
				StepRecord{Name: "health", OK: true, Detail: "dry-run: probe " + mustProbeURL(o, m)},
			)
			if len(m.Facts.Smoke) > 0 {
				res.Steps = append(res.Steps, StepRecord{Name: "smoke", OK: true,
					Detail: fmt.Sprintf("dry-run: %d smoke check(s)", len(m.Facts.Smoke))})
			}
			return res
		}
		o.deployContainer(ctx, run, m, eff, res)
		return res
	}

	if !eff.managed() {
		// foreign：只读不碰。仅附一次被动探测用于状态可见性。
		res.Outcome = OutcomeForeign
		if err := o.probeOnce(ctx, m, eff.healthPort); err != nil {
			res.Detail = fmt.Sprintf("manager=%s (read-only); passive probe: %v", eff.manager, err)
		} else {
			res.Detail = fmt.Sprintf("manager=%s (read-only); passive probe: healthy", eff.manager)
		}
		return res
	}

	if run.Options.DryRun {
		res.Outcome = OutcomeDryRun
		dryVersion := m.ServiceVersion
		if m.Baremetal.Artifact.Source == "grail" {
			if v, err := artifact.ResolveGrailVersion(ctx, m, o.creds); err == nil {
				dryVersion = v
			}
		}
		res.Steps = append(res.Steps,
			StepRecord{Name: "artifact", OK: true, Detail: "dry-run: stage " + m.Baremetal.Artifact.Source},
		)
		if shared := m.Baremetal.Install.SharedData; shared != "" {
			res.Steps = append(res.Steps, StepRecord{Name: "ensure-shared", OK: true,
				Detail: "dry-run: mkdir " + filepath.Join(eff.root, shared)})
		}
		if len(m.Hooks.AfterFileUpdate) > 0 {
			res.Steps = append(res.Steps, StepRecord{Name: "after-file-update", OK: true,
				Detail: fmt.Sprintf("dry-run: %d action(s) after an actual artifact update or unfinished hook attempt", len(m.Hooks.AfterFileUpdate))})
		}
		res.Steps = append(res.Steps,
			StepRecord{Name: "symlink", OK: true, Detail: "dry-run: current -> releases/" + dryVersion},
			StepRecord{Name: "ensure-script", OK: true, Detail: dryRunScriptStep(eff, m.Project)},
			StepRecord{Name: "restart", OK: true, Detail: "dry-run: restart via " + restartChannel(eff)},
			StepRecord{Name: "health", OK: true, Detail: "dry-run: probe " + mustProbeURL(o, m)},
		)
		if len(m.Facts.Smoke) > 0 {
			res.Steps = append(res.Steps, StepRecord{Name: "smoke", OK: true,
				Detail: fmt.Sprintf("dry-run: %d smoke check(s)", len(m.Facts.Smoke))})
		}
		return res
	}

	o.deployManaged(ctx, run, m, eff, res)
	return res
}

// deployManaged 是受管裸金属项目的完整流水线：
// 拉产物 → 校验 → 落版本目录 → 切软链 → 登记脚本 → 重启 → 健康判定（→ 自动回滚）。
// deployManaged 是裸机「常规更新」的入口。规格 §5 / 决策 D1：仍处
// releases/current 布局的单元在任何写入之前被冻结——可检视、可显式迁移，
// 只有迁移验证通过才恢复常规更新。运行面这道门是 preflight layout_migration
// 阻断之外的硬后援。
func (o *Orchestrator) deployManaged(ctx context.Context, run *Run, m *manifest.Manifest, eff effective, res *ProjectResult) {
	if eff.layout != LayoutFlatRuntimeDir {
		code, params, detail := layoutRefusal(m, eff)
		res.Steps = append(res.Steps, StepRecord{Name: "layout", OK: false,
			Detail: detail, DetailCode: code, DetailParams: params})
		res.Outcome = OutcomeFailed
		res.Detail = detail
		res.DetailCode = code
		res.DetailParams = params
		res.ActiveVersion = readActiveVersion(eff.root)
		return
	}
	o.deployBaremetal(ctx, run, m, eff, res)
}

// deployBaremetal 是裸机更新的实际流水线：扁平布局走 deployFlat；legacy
// （releases/current）流水线不再由常规更新到达，只服务于显式迁移前后的
// 回滚与兼容路径。
func (o *Orchestrator) deployBaremetal(ctx context.Context, run *Run, m *manifest.Manifest, eff effective, res *ProjectResult) {
	addStep := func(name string, err error, detail string) bool {
		step := StepRecord{Name: name, OK: err == nil, Detail: detail}
		if err != nil {
			step.Detail = fmt.Sprintf("%s: %v", detail, err)
			applyErrorDetail(&step, err)
		}
		res.Steps = append(res.Steps, step)
		return err == nil
	}

	// 0. 生效版本：grail 来源以解析出的上游版本为准（latest 是动态结果，
	// 可能不等于清单声明的 service_version）；其余来源沿用 service_version。
	deployVersion := m.ServiceVersion
	stage := artifact.Stage
	if m.Baremetal.Artifact.Source == "grail" {
		selected, err := artifact.ResolveGrailArtifact(ctx, m, o.creds)
		detail := fmt.Sprintf("grail %s/%s", m.Baremetal.Artifact.Grail.Project, m.Baremetal.Artifact.Grail.Channel)
		if err == nil {
			detail = fmt.Sprintf("grail %s/%s -> version %s",
				m.Baremetal.Artifact.Grail.Project, selected.Channel, selected.Version)
		}
		if !addStep("resolve", err, detail) {
			res.Outcome = OutcomeFailed
			res.Detail = "grail version resolve failed"
			return
		}
		deployVersion = selected.Version
		stage = selected.Stage
	} else if run.Options.TargetVersions[m.Project] != "" {
		stage = artifact.StageImmutable
	}

	// 扁平布局（新单元默认形态，契约 1.19.0 / 规格 §1）：交付字节落
	// Cupbearer 存储、同卷原子 rename 激活、事务 journal 全程落盘。
	// legacy（releases/current）单元继续走下面的旧流水线直至显式迁移。
	if eff.layout == LayoutFlatRuntimeDir {
		o.deployFlat(ctx, run, m, eff, res, deployVersion, stage)
		return
	}

	// 1. 产物：下载/复制 + sha256 校验 + 幂等落版本目录。
	relDir := releaseDir(eff.root, deployVersion)
	staged, err := stage(ctx, m, relDir, o.creds)
	if !addStep("artifact", err, fmt.Sprintf("stage %s (sha256 %s, changed=%v)", m.Baremetal.Artifact.Source, shortSHA(staged.SHA256), staged.Changed)) {
		res.Outcome = OutcomeFailed
		res.Detail = "artifact stage failed"
		return
	}

	// 1.5 共享数据目录：声明 shared_data 时，配置与数据落在版本目录之外。
	// 幂等确保存在；版本切换与 prune 从不触碰该目录，升级不重置数据。
	if shared := m.Baremetal.Install.SharedData; shared != "" {
		sharedDir := filepath.Join(eff.root, shared)
		if err = os.MkdirAll(sharedDir, 0o755); !addStep("ensure-shared", err, sharedDir) {
			res.Outcome = OutcomeFailed
			res.Detail = "shared data dir creation failed"
			return
		}
	}

	// 2. 文件更新动作：失败时新版本尚未激活，current 仍指向上一版本。
	stepsBeforeHooks := len(res.Steps)
	if err = o.runAfterFileUpdate(ctx, m, relDir, deployVersion, staged.SHA256, staged.Changed, res); err != nil {
		if len(res.Steps) == stepsBeforeHooks {
			addStep("after-file-update", err, "run file update actions")
		}
		res.Outcome = OutcomeFailed
		res.Detail = "file update action failed before activation: " + o.redactHookOutput(err.Error())
		return
	}

	// 3. 软链：原子切换 current -> releases/<version>。
	activeBefore := readActiveVersion(eff.root)
	self := o.isSelfProject(m, eff)
	linkChanged := activeBefore != deployVersion
	if linkChanged {
		err = switchSymlink(eff.root, deployVersion)
	}
	if !addStep("symlink", err, fmt.Sprintf("current: %s -> %s", orNone(activeBefore), deployVersion)) {
		res.Outcome = OutcomeFailed
		res.Detail = "symlink switch failed"
		return
	}
	res.ActiveVersion = deployVersion

	// 3. 脚本：按名幂等登记（内容漂移才写）。面板守卫通道不登记 Tinyvisor
	// 脚本——进程由面板的 Go 项目启动器承载，漂移判定改由插件在重启时强校验。
	var scriptDrift bool
	var createdPanelID int
	if eff.panelProject == "" {
		scriptDrift, err = o.upsertScript(ctx, m, eff)
		if !addStep("ensure-script", err, fmt.Sprintf("upsert %s (drift=%v)", m.Project, scriptDrift)) {
			res.Outcome = OutcomeFailed
			res.Detail = "tinyvisor script upsert failed"
			return
		}
	} else if spec, ok := o.cfg.Orchestration.PanelGuard.Provision[m.Project]; ok {
		env, provisionErr := o.guard.EnsureProject(ctx, eff.panelProject, panelExePath(m, eff), spec.Port, spec.Domains, false)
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
			o.autoRollback(ctx, run.ID, m, eff, res, activeBefore)
			return
		}
		scriptDrift = env.Data["action"] == "created"
	} else {
		addStep("ensure-script", nil, "skipped (panel guard owns the launcher)")
	}

	// 4. 激活判定：版本未变 + 无漂移 + 已健康 → 幂等零动作。
	healthyBefore := o.probeOnce(ctx, m, eff.healthPort) == nil
	if !linkChanged && !scriptDrift && !staged.Changed && healthyBefore {
		res.Outcome = OutcomeUpToDate
		res.Detail = "version active, script aligned, health ok: no action"
		addStep("activate", nil, "skipped (up-to-date)")
		recordReleasePrune(res, m, eff.root, deployVersion, activeBefore)
		return
	}

	rollbackFailedDeploy := func() {
		if createdPanelID != 0 && activeBefore == "" && !o.runAutoRollbackDisabled() {
			_, err := o.guard.RemoveProject(ctx, eff.panelProject, panelExePath(m, eff), createdPanelID)
			addStep("panel-remove-failed-first-deploy", err, "remove the newly created project and preserve its files")
			if err == nil {
				res.ActiveVersion = ""
			}
			return
		}
		o.autoRollback(ctx, run.ID, m, eff, res, activeBefore)
	}

	// 5. 重启（软链变化/脚本漂移/不健康都必须重启——只搬文件不算部署）。
	// 自更新走就地收尾：本进程就在被重启的服务里，健康/冒烟无法在旧进程
	// 内完成——先落盘"已发出重启"，再经 Tinyvisor 重启，进程随重启结束。
	if self {
		recordReleasePrune(res, m, eff.root, deployVersion, activeBefore)
		o.finishSelfRestart(ctx, run, m, eff, res, "", staged.SHA256)
		return
	}
	restart := o.restartBaremetal
	if eff.panelProject != "" && scriptDrift {
		restart = o.ensurePanelRunning
	}
	if detail, rerr := restart(ctx, run.ID, m, eff, staged.SHA256); !addStep("restart", rerr, detail) {
		res.Outcome = OutcomeFailed
		res.Detail = "restart failed"
		rollbackFailedDeploy()
		return
	}

	// 6. 健康判定。
	if err := o.probeUntilHealthy(ctx, m, eff.healthPort); !addStep("health", err, "probe until healthy") {
		res.Outcome = OutcomeFailed
		res.Detail = "health check failed after restart"
		rollbackFailedDeploy()
		return
	}

	// 7. 冒烟验证（仅声明了 facts.smoke 的项目）：健康只证明进程活着，
	// 冒烟用真实请求证明服务真的在干活；失败同样视为部署失败 → 自动回滚。
	if len(m.Facts.Smoke) > 0 {
		err := o.runSmoke(ctx, m, eff.healthPort)
		if !addStep("smoke", err, fmt.Sprintf("%d smoke check(s)", len(m.Facts.Smoke))) {
			res.Outcome = OutcomeFailed
			res.Detail = "smoke verification failed after health"
			rollbackFailedDeploy()
			return
		}
	}

	recordReleasePrune(res, m, eff.root, deployVersion, activeBefore)
	res.Outcome = OutcomeDeployed
	res.Detail = fmt.Sprintf("version %s active and healthy", deployVersion)
}

// autoRollback 健康判定失败时切回上一版本并重启（默认开启）。
func (o *Orchestrator) autoRollback(ctx context.Context, runID string, m *manifest.Manifest, eff effective, res *ProjectResult, activeBefore string) {
	if o.runAutoRollbackDisabled() {
		return
	}
	target := activeBefore
	if target == "" {
		releases, err := listReleases(eff.root)
		if err != nil {
			return
		}
		for _, name := range releases {
			if name != res.ActiveVersion {
				target = name
				break
			}
		}
	}
	if target == "" {
		res.Detail += "; auto-rollback skipped: no previous release"
		return
	}

	if err := switchSymlink(eff.root, target); err != nil {
		res.Detail += "; auto-rollback symlink failed: " + err.Error()
		return
	}
	res.ActiveVersion = target
	// 回滚重启不带 sha：切链后按 current 指向的在位产物现算，
	// 面板守卫据此确认起的是回滚目标而不是失败版本。
	if detail, err := o.restartBaremetal(ctx, runID+"/auto-rollback", m, eff, ""); err != nil {
		res.Detail += "; auto-rollback restart failed (" + detail + "): " + err.Error()
		return
	}
	res.Detail += fmt.Sprintf("; auto-rolled back to %s", target)
	res.Steps = append(res.Steps, StepRecord{Name: "auto-rollback", OK: true, Detail: "switched back to " + target})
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
}

// currentRunID 取当前运行的编号（守卫请求号的一部分）；无运行上下文时回落。
func (o *Orchestrator) currentRunID() string {
	o.mu.Lock()
	run := o.current
	o.mu.Unlock()
	if run == nil || run.ID == "" {
		return "adhoc"
	}
	return run.ID
}

func (o *Orchestrator) runAutoRollbackDisabled() bool {
	// 由当前运行选项决定；缺省为开启自动回滚。
	o.mu.Lock()
	run := o.current
	o.mu.Unlock()
	if run != nil && run.Options.AutoRollbackOnFail != nil {
		return !*run.Options.AutoRollbackOnFail
	}
	return false
}

// executeRollback 执行回滚运行：目标项目切链+重启+健康判定，
// cascade 时对直接依赖方做连带重启。
func (o *Orchestrator) executeRollback(run *Run, m *manifest.Manifest, target string, cascade bool) {
	ctx := context.Background()
	res := &ProjectResult{
		Project:         m.Project,
		DeclaredVersion: m.ServiceVersion,
		StartedAt:       time.Now(),
	}
	eff := o.effective(m)
	// 扁平布局：回滚 = 用存储里保留的版本字节做同卷原子 rename。
	if eff.layout == LayoutFlatRuntimeDir {
		o.rollbackFlatManaged(run, m, eff, res, target, cascade)
		return
	}
	// legacy 单元的软链回滚不属于「常规更新」（规格 §5），继续可用——
	// 冻结更新的目的正是让单元停在已知可用的旧版本上，剥夺回滚反而更危险。
	activeBefore := readActiveVersion(eff.root)
	self := o.isSelfProject(m, eff)

	if err := switchSymlink(eff.root, target); err != nil {
		res.Outcome = OutcomeFailed
		res.Detail = "symlink switch failed: " + err.Error()
		res.FinishedAt = time.Now()
		run.Results[m.Project] = res
		o.finishRollbackRun(run)
		return
	}
	res.Steps = append(res.Steps, StepRecord{Name: "symlink", OK: true, Detail: fmt.Sprintf("current: %s -> %s", orNone(activeBefore), target)})

	// 自更新回滚同样就地收尾：软链已切到回滚目标，发出重启后进程随
	// 重启结束，不在旧进程里做健康/冒烟判定。
	if self {
		recordReleasePrune(res, m, eff.root, target, activeBefore)
		res.ActiveVersion = target
		o.finishSelfRestart(ctx, run, m, eff, res, target, "")
		return
	}

	detail, err := o.restartBaremetal(ctx, run.ID, m, eff, "")
	if err != nil {
		res.Outcome = OutcomeFailed
		res.Detail = "restart failed: " + err.Error()
		res.ActiveVersion = target
		res.FinishedAt = time.Now()
		run.Results[m.Project] = res
		o.finishRollbackRun(run)
		return
	}
	res.Steps = append(res.Steps, StepRecord{Name: "restart", OK: true, Detail: detail})

	if err := o.probeUntilHealthy(ctx, m, eff.healthPort); err != nil {
		res.Outcome = OutcomeFailed
		res.Detail = "health check failed after rollback: " + err.Error()
		res.ActiveVersion = target
		res.FinishedAt = time.Now()
		run.Results[m.Project] = res
		o.finishRollbackRun(run)
		return
	}
	res.Steps = append(res.Steps, StepRecord{Name: "health", OK: true, Detail: "healthy after rollback"})

	// 回滚目标同样要过冒烟（若声明）：回滚不是目的，回到能用的版本才是。
	// 冒烟失败不再切链（已在回滚目标上），如实报失败。
	if len(m.Facts.Smoke) > 0 {
		if err := o.runSmoke(ctx, m, eff.healthPort); err != nil {
			res.Outcome = OutcomeFailed
			res.Detail = fmt.Sprintf("rolled back %s -> %s, healthy, but smoke failed: %v", orNone(activeBefore), target, err)
			res.ActiveVersion = target
			res.FinishedAt = time.Now()
			run.Results[m.Project] = res
			o.finishRollbackRun(run)
			return
		}
		res.Steps = append(res.Steps, StepRecord{Name: "smoke", OK: true,
			Detail: fmt.Sprintf("%d smoke check(s) passed after rollback", len(m.Facts.Smoke))})
	}

	recordReleasePrune(res, m, eff.root, target, activeBefore)
	res.Outcome = OutcomeRolledBack
	res.ActiveVersion = target
	res.Detail = fmt.Sprintf("rolled back %s -> %s, healthy", orNone(activeBefore), target)
	res.FinishedAt = time.Now()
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

func (o *Orchestrator) restartDependent(ctx context.Context, rawDep *manifest.Manifest) *ProjectResult {
	m := o.resolveManifest(rawDep)
	res := &ProjectResult{Project: m.Project, DeclaredVersion: m.ServiceVersion, StartedAt: time.Now()}
	eff := o.effective(m)
	if !eff.managed() {
		res.Outcome = OutcomeForeign
		res.Detail = fmt.Sprintf("manager=%s (read-only): not restarted", eff.manager)
		res.FinishedAt = time.Now()
		return res
	}
	detail, err := o.restartBaremetal(ctx, o.currentRunID(), m, eff, "")
	if err != nil {
		res.Outcome = OutcomeFailed
		res.Detail = "cascade restart failed (" + detail + "): " + err.Error()
		res.FinishedAt = time.Now()
		return res
	}
	if err := o.probeUntilHealthy(ctx, m, eff.healthPort); err != nil {
		res.Outcome = OutcomeFailed
		res.Detail = "cascade health check failed: " + err.Error()
		res.FinishedAt = time.Now()
		return res
	}
	if len(m.Facts.Smoke) > 0 {
		if err := o.runSmoke(ctx, m, eff.healthPort); err != nil {
			res.Outcome = OutcomeFailed
			res.Detail = "cascade smoke verification failed: " + err.Error()
			res.FinishedAt = time.Now()
			return res
		}
	}
	res.Outcome = OutcomeDeployed
	res.ActiveVersion = readActiveVersion(eff.root)
	res.Detail = "cascade restart healthy"
	res.FinishedAt = time.Now()
	return res
}

func (o *Orchestrator) finishRollbackRun(run *Run) {
	now := time.Now()
	run.FinishedAt = &now
	run.State = "done"
	for _, r := range run.Results {
		if r.Outcome == OutcomeFailed {
			run.State = "failed"
			break
		}
	}
	_ = o.store.SaveRun(run)
	state, notes := o.loadStateRecovered()
	if len(notes) > 0 {
		for _, n := range notes {
			run.addNote(models.Plain(n))
		}
		_ = o.store.SaveRun(run)
	}
	for name, r := range run.Results {
		if r.Outcome == OutcomeRolledBack || r.Outcome == OutcomeDeployed {
			state.Projects[name] = &ProjectState{
				Outcome:       string(r.Outcome),
				ActiveVersion: r.ActiveVersion,
				ImageID:       r.ActiveImageID,
				Detail:        r.Detail,
				UpdatedAt:     time.Now(),
			}
		}
	}
	_ = o.store.SaveState(state)
	o.mu.Lock()
	if o.current == run {
		o.current = run
	}
	o.mu.Unlock()
}

// checkDependencyLive 对范围外依赖做存活判定：
// external → TCP 可达；服务 → 被动健康探测。
func (o *Orchestrator) checkDependencyLive(ctx context.Context, rawDep *manifest.Manifest) error {
	dep := o.resolveManifest(rawDep)
	if dep.IsExternal() {
		return o.checkExternal(ctx, dep)
	}
	return o.probeOnce(ctx, dep, o.effective(dep).healthPort)
}

func (o *Orchestrator) checkExternal(ctx context.Context, m *manifest.Manifest) error {
	if m.Facts.External == nil || m.Facts.External.Host == "" {
		return fmt.Errorf("external host not declared")
	}
	for _, p := range m.Facts.Ports {
		addr := net.JoinHostPort(m.Facts.External.Host, fmt.Sprintf("%d", p.Port))
		conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
		if err != nil {
			return fmt.Errorf("tcp %s: %w", addr, err)
		}
		conn.Close()
	}
	return nil
}

// ProjectStatusView 是状态端点的单项目视图。
type ProjectStatusView struct {
	Project         string `json:"project"`
	Kind            string `json:"kind"`
	Group           string `json:"group"`
	Manager         string `json:"manager"`
	Foreign         bool   `json:"foreign"`
	DeclaredVersion string `json:"declared_version"`
	ActiveVersion   string `json:"active_version,omitempty"`
	// ActiveImageID 容器项目当前运行的镜像摘要（回滚定位依据，供核对）。
	ActiveImageID  string `json:"active_image_id,omitempty"`
	TinyvisorState string `json:"tinyvisor_state,omitempty"`
	// 裸机运行时（契约 1.19.0 扩展，容器/插件项目不出现）：运行时目录与布局。
	RuntimeDir string `json:"runtime_dir,omitempty"`
	Layout     string `json:"layout,omitempty"`
	// BinaryPath 是进程管理器实际启动的可执行文件路径；BinarySHA256 是最近
	// 一次核实在位字节的摘要（按活动版本的登记记录给出）。
	BinaryPath     string   `json:"binary_path,omitempty"`
	BinarySHA256   string   `json:"binary_sha256,omitempty"`
	ProtectedPaths []string `json:"protected_paths,omitempty"`
	// MigrationRequired：单元仍是 legacy current/releases 布局，常规更新被阻断。
	MigrationRequired bool `json:"migration_required,omitempty"`
	// RollbackAvailable：本地留存的版本字节能否满足一次回滚（分发缓存不算）；
	// 为 false 时 RollbackReasonCode 给出稳定原因（run_* 伴生）。
	RollbackAvailable bool   `json:"rollback_available"`
	RollbackCode      string `json:"rollback_reason_code,omitempty"`
	// LatestSnapshotID：该单元最近一次登记的基线（不论可用性）。
	LatestSnapshotID string `json:"latest_snapshot_id,omitempty"`
	// Backend：该单元实际的存储后端（契约 status.projects.backend）。
	Backend string `json:"backend,omitempty"`
	// MaintenanceWindow / PendingMergeJobIDs：维护窗口视图与待合并任务
	//（契约 1.19.0 OrchestrationStatusProject 扩展）。
	MaintenanceWindow  MaintenanceWindowView `json:"maintenance_window,omitempty"`
	PendingMergeJobIDs []string              `json:"pending_merge_job_ids,omitempty"`
	// Healthy 判定结果与健康探测原文。
	Healthy *bool  `json:"healthy,omitempty"`
	Detail  string `json:"detail,omitempty"`
	// DetailCode/DetailParams 是 Detail 的 i18n 结构化伴生（可编码时填写）。
	DetailCode   string         `json:"detail_code,omitempty"`
	DetailParams map[string]any `json:"detail_params,omitempty"`
}

type ProcessManagerStatus struct {
	Manager   string `json:"manager"`
	Reachable bool   `json:"reachable"`
}

type StatusReport struct {
	GeneratedAt        time.Time              `json:"generated_at"`
	TinyvisorReachable bool                   `json:"tinyvisor_reachable"`
	ProcessManagers    []ProcessManagerStatus `json:"process_managers"`
	Projects           []ProjectStatusView    `json:"projects"`
	// Retention 是每单元的快照保留用量与已实施的驱逐（契约 1.19.0）。
	Retention []SnapshotRetentionUsage `json:"retention,omitempty"`
	// MergeJobs 是尚未完成的合并任务（契约 1.19.0 status.merge_jobs）。
	MergeJobs []MergeJob `json:"merge_jobs,omitempty"`
	// Backends / Limits 是裸机存储面视图（契约 1.19.0）：每目标实际探测过的
	// 后端能力，与真正生效的批量上限。
	Backends []StorageBackendCapabilities `json:"backends,omitempty"`
	Limits   *DeployOrchestrationLimits   `json:"limits,omitempty"`
	// Migrations 是逐单元的 legacy 迁移记录（规格 §5）：冻结状态、落平结论与
	// 清退条目。没有迁移过的单元不出现在这里。
	Migrations []MigrationRecord `json:"migrations,omitempty"`
}

// fillBaremetalStatus 补齐裸机单元的状态面扩展（契约 1.19.0
// OrchestrationStatusProject）：可执行文件路径与摘要、受保护路径声明、
// 迁移要求、回滚可行性与最近登记的基线。容器/插件/foreign 单元不调用。
func (o *Orchestrator) fillBaremetalStatus(view *ProjectStatusView, m *manifest.Manifest, eff effective) {
	if eff.root == "" {
		return
	}
	view.BinaryPath = exePath(m, eff)
	view.MigrationRequired = eff.isLegacyLayout()
	if paths, _, derr := o.protectedDeclaration(m, eff); derr == nil {
		view.ProtectedPaths = paths
	}
	if view.ActiveVersion != "" {
		if rec, rerr := o.loadReleaseRecord(m.Project, view.ActiveVersion); rerr == nil {
			view.BinarySHA256 = rec.SHA256
		}
	}
	view.RollbackAvailable, view.RollbackCode = o.rollbackVerdict(m, eff, view.ActiveVersion)
	if recs, serr := o.snapshotRecords(m.Project); serr == nil && len(recs) > 0 {
		view.LatestSnapshotID = recs[0].SnapshotID
	}
	view.Backend = o.backendFor(m, eff)
	view.MaintenanceWindow = o.maintenanceWindow(m, time.Now())
	view.PendingMergeJobIDs = o.pendingMergeJobIDs(m.Project)
}

// rollbackVerdict 判定本地历史能否满足一次回滚（契约 rollback_available）：
// 需要一个不同于当前版本、且存储字节与登记摘要一致的保留 release——
// 分发缓存里的副本不算。
func (o *Orchestrator) rollbackVerdict(m *manifest.Manifest, eff effective, active string) (bool, string) {
	cands, err := o.candidatesOf(m, eff)
	if err != nil || len(cands) == 0 {
		return false, "run_rollback_no_retained_release"
	}
	target := ""
	if ptr, perr := o.loadPointer(m.Project); perr == nil && ptr.Previous != "" && ptr.Previous != active {
		target = ptr.Previous
	} else {
		for _, v := range cands {
			if v != active {
				target = v
				break
			}
		}
	}
	if target == "" {
		return false, "run_rollback_no_retained_release"
	}
	rec, rerr := o.loadReleaseRecord(m.Project, target)
	if rerr != nil || rec.SHA256 == "" {
		return false, "run_rollback_no_retained_release"
	}
	bin := filepath.Base(m.Baremetal.Install.BinaryName)
	if bin == "" || bin == "." {
		// 无可执行文件登记（脚本型单元）：保留记录在案即视为可回滚。
		return true, ""
	}
	stored := filepath.Join(o.storageReleaseDir(m.Project, target), bin)
	sha, herr := hashFileOnDisk(stored)
	if herr != nil || sha != rec.SHA256 {
		return false, "run_rollback_retained_bytes_unverified"
	}
	return true, ""
}

// Status 汇总项目声明、守护进程可达性和被动健康探测。
func (o *Orchestrator) Status(ctx context.Context) (*StatusReport, error) {
	ms, rep := o.Load()
	report := &StatusReport{GeneratedAt: time.Now(), ProcessManagers: []ProcessManagerStatus{}}
	if !rep.OK() {
		for _, e := range rep.Errors {
			report.Projects = append(report.Projects, ProjectStatusView{Detail: "validation: " + e})
		}
	}

	tvReachable := o.tv.Ping(ctx) == nil
	report.TinyvisorReachable = tvReachable

	var tvScripts map[string]string
	if tvReachable {
		if scripts, err := o.tv.List(ctx); err == nil {
			tvScripts = make(map[string]string)
			for _, s := range scripts {
				tvScripts[s.Name] = s.Status
			}
		}
	}

	usesTinyvisor, usesPanelGuard := false, false
	sort.Slice(ms, func(i, j int) bool { return ms[i].Project < ms[j].Project })
	for _, raw := range ms {
		m := o.resolveManifest(raw)
		view := ProjectStatusView{
			Project:         m.Project,
			Kind:            m.Kind,
			Group:           m.Group,
			DeclaredVersion: m.ServiceVersion,
		}

		if m.IsExternal() {
			view.Manager = "external"
			if err := o.checkExternal(ctx, m); err != nil {
				healthy := false
				view.Healthy = &healthy
				view.Detail = err.Error()
			} else {
				healthy := true
				view.Healthy = &healthy
			}
			report.Projects = append(report.Projects, view)
			continue
		}

		if m.IsPlugin() {
			// 插件没有自己的进程与健康面：不做探测，只报登记事实。
			view.Manager = "plugin"
			view.Detail, view.DetailCode, view.DetailParams = pluginDetailFor(m)
			report.Projects = append(report.Projects, view)
			continue
		}

		eff := o.effective(m)
		if eff.runtime == "container" {
			view.Manager = "container"
			view.ActiveVersion, view.ActiveImageID = o.containerActiveVersionAndImage(ctx, m)
		} else {
			view.Manager = eff.manager
			view.ActiveVersion = o.activeVersionOf(m, eff)
			// 契约 1.19.0：裸机单元如实呈现运行时目录与布局。
			view.Layout = string(eff.layout)
			view.RuntimeDir = eff.root
			switch {
			case eff.panelProject != "":
				usesPanelGuard = true
			case eff.manager == "tinyvisor":
				usesTinyvisor = true
				view.TinyvisorState = tvScripts[m.Project]
			default:
				view.Foreign = true
			}
			if !view.Foreign {
				o.fillBaremetalStatus(&view, m, eff)
			}
		}

		if err := o.probeOnce(ctx, m, eff.healthPort); err != nil {
			healthy := false
			view.Healthy = &healthy
			view.Detail = err.Error()
		} else {
			healthy := true
			view.Healthy = &healthy
		}
		report.Projects = append(report.Projects, view)
	}
	if usesTinyvisor {
		report.ProcessManagers = append(report.ProcessManagers, ProcessManagerStatus{Manager: "tinyvisor", Reachable: tvReachable})
	}
	if usesPanelGuard {
		probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, err := o.guard.Ping(probeCtx)
		cancel()
		report.ProcessManagers = append(report.ProcessManagers, ProcessManagerStatus{Manager: "aapanel", Reachable: err == nil})
	}
	// 契约 1.19.0：目录是保留用量的权威索引，状态面如实上报每单元开销与驱逐。
	report.Retention = o.RetentionUsage()
	report.MergeJobs = o.MergeJobs()
	// 契约 1.19.0：每目标的后端探测结论与服务端真正执行的批量上限。
	report.Backends = o.BackendCapabilities(ms)
	limits := o.OrchestrationLimits()
	report.Limits = &limits
	report.Migrations = o.Migrations()
	return report, nil
}

// CurrentRun / GetRun / ListRuns 暴露运行记录。

func (o *Orchestrator) CurrentRun() *Run {
	o.mu.Lock()
	defer o.mu.Unlock()
	return snapshotRun(o.current)
}

func (o *Orchestrator) GetRun(id string) (*Run, error) {
	if cur := o.CurrentRun(); cur != nil && cur.ID == id {
		return cur, nil
	}
	return o.store.LoadRun(id)
}

func (o *Orchestrator) ListRuns() ([]RunSummary, error) {
	return o.store.ListRuns()
}

func snapshotRun(run *Run) *Run {
	if run == nil {
		return nil
	}
	clone := *run
	clone.Results = make(map[string]*ProjectResult, len(run.Results))
	for k, v := range run.Results {
		vv := *v
		clone.Results[k] = &vv
	}
	clone.Order = append([]string(nil), run.Order...)
	clone.Options.TargetVersions = maps.Clone(run.Options.TargetVersions)
	return &clone
}

func mustProbeURL(o *Orchestrator, m *manifest.Manifest) string {
	url, err := o.probeURL(m, o.effective(m).healthPort)
	if err != nil {
		return "(invalid health spec)"
	}
	return url
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// pluginDetail 是插件条目在执行记录与状态报告中的一句话描述。
func pluginDetail(m *manifest.Manifest) string {
	d, _ := pluginDetailMsg(m)
	return d
}

// pluginDetailMsg 同 pluginDetail，另返回结构化伴生文案：Text 与返回的
// 中文原文完全一致；plugin 段缺失的分支为纯英文提示，不带 code。
func pluginDetailMsg(m *manifest.Manifest) (string, models.Message) {
	if m.Plugin == nil {
		return "plugin artifact (plugin section missing)", models.Message{}
	}
	target := m.Plugin.Runtime
	if m.Plugin.TargetProject != "" {
		target = m.Plugin.TargetProject + " (" + m.Plugin.Runtime + ")"
	}
	text := fmt.Sprintf("plugin artifact: install target %s, plugins dir %s/; 编排器只登记不部署插件型产物（阶段未设）",
		target, m.Plugin.PluginsDir)
	return text, models.Msg("run_plugin_registered", text,
		map[string]any{"target": target, "plugins_dir": m.Plugin.PluginsDir})
}

// pluginDetailFor 把 pluginDetailMsg 拆成（原文, 字典键, 参数）三元组，
// 便于同步写入 Detail 与其伴生字段。
func pluginDetailFor(m *manifest.Manifest) (string, string, map[string]any) {
	d, msg := pluginDetailMsg(m)
	return d, msg.Code, msg.Params
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}
