package delivery

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"HA-Cupbearer/internal/artifact"
	"HA-Cupbearer/internal/config"
	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/manifest"
	"HA-Cupbearer/internal/models"
	"HA-Cupbearer/internal/orchestrator"
	"HA-Cupbearer/internal/panelguard"
)

// Engine 是交付侧对编排引擎的依赖面（生产实现 = *orchestrator.Orchestrator）。
// 交付计划与应用只经这层复用既有引擎，不另起第二套部署实现。
type Engine interface {
	Projects() ([]orchestrator.ProjectView, error)
	Project(project string) (orchestrator.ProjectView, error)
	PinnedManifest(project, version string) (*manifest.Manifest, error)
	PreflightDeploy(ctx context.Context, projects []string, group string, targets map[string]string) (*orchestrator.PreflightReport, error)
	DeployTarget(ctx context.Context, project, version string) (*orchestrator.Run, error)
	GetRun(id string) (*orchestrator.Run, error)
	RetirePanelProject(ctx context.Context, project string) (string, error)
	AdapterCapabilities() []orchestrator.AdapterCapability
	RunInProgress() bool
	StateDir() string
	RetireMarkerExists(project string) bool
}

// ResolvedArtifact 是交付计划关心的产物解析结果（生产实现包装
// artifact.ResolveGrailArtifact：签名链、版本清单与 digest 钉死都在其中）。
type ResolvedArtifact struct {
	Digest   string
	Resource string
	Size     int64
	Version  string
	Channel  string
}

// ArtifactResolver 核对交付钉住的产物在上游是否可解析且字节一致。
type ArtifactResolver func(ctx context.Context, m *manifest.Manifest, creds *config.Credentials) (ResolvedArtifact, error)

// defaultArtifactResolver 走既有产物解析，不另起一套。
func defaultArtifactResolver(ctx context.Context, m *manifest.Manifest, creds *config.Credentials) (ResolvedArtifact, error) {
	art, err := artifact.ResolveGrailArtifact(ctx, m, creds)
	if err != nil {
		return ResolvedArtifact{}, err
	}
	return ResolvedArtifact{
		Digest:   art.Digest(),
		Resource: art.Resource(),
		Size:     art.Size(),
		Version:  art.Version,
		Channel:  art.Channel,
	}, nil
}

// SiteArtifactFetcher 把交付钉死的站点归档字节取到本地文件 dst（解析
// 签名链 + 流式下载 + digest/长度校验都在其中）。生产实现 = 既有解析 +
// GrailArtifact.FetchTo；测试注入本地归档，不依赖真实 Grail 节点。
type SiteArtifactFetcher func(ctx context.Context, m *manifest.Manifest, creds *config.Credentials, dst string) error

// defaultSiteArtifactFetcher 走既有产物解析与取件，不另起一套。
func defaultSiteArtifactFetcher(ctx context.Context, m *manifest.Manifest, creds *config.Credentials, dst string) error {
	art, err := artifact.ResolveGrailArtifact(ctx, m, creds)
	if err != nil {
		return err
	}
	return art.FetchTo(ctx, creds, dst)
}

// 生产实现即编排器本体；接口漂移在编译期暴露。
var _ Engine = (*orchestrator.Orchestrator)(nil)

// ErrNotFound 表示交付记录在本实例不存在。
var ErrNotFound = errors.New("delivery not found")

// ErrBusy 表示已有交付应用或编排运行在进行（单飞）。
var ErrBusy = errors.New("an apply or orchestration run is already in progress")

// ErrPlanChanged 表示调用方批准的 plan_digest 不是当前计划（409）。
type ErrPlanChanged struct{ Current string }

func (e *ErrPlanChanged) Error() string {
	return fmt.Sprintf("plan changed since it was shown; current plan_digest %s", e.Current)
}

// ErrRefused 表示应用被拒绝（400）：未批准、策略拒绝、计划有阻断项或计划漂移。
// Code 是站点面的稳定错误码（契约 message_code）；服务交付面留空。
type ErrRefused struct {
	Reason  string
	Code    string
	Current string // 计划漂移时返回当前 plan_digest
	Drift   bool
}

func (e *ErrRefused) Error() string { return e.Reason }

// Options 构造 Service 的入参。
type Options struct {
	Config      models.DeliveryConfig
	Credentials *config.Credentials
	Engine      Engine
	// StateDir 覆盖 delivery.state_dir（留空按配置，再留空取编排状态目录）。
	StateDir string
	// Upstream 覆盖默认的 Grail 节点客户端（测试注入）。
	Upstream Upstream
	// ResolveArtifact 覆盖产物解析（测试注入）。
	ResolveArtifact ArtifactResolver
	// PanelGuard 是面板守卫配置（站点操作经插件 CLI）；Enabled=false 时
	// 不装配站点客户端，含站点的交付会被规划器阻断。
	PanelGuard models.PanelGuardConfig
	// SiteRunner 覆盖站点插件执行器（测试注入）。
	SiteRunner panelguard.SiteRunner
	// FetchSiteArtifact 覆盖站点归档取件（测试注入）。
	FetchSiteArtifact SiteArtifactFetcher
}

// Service 是交付版本发现、处置、计划与执行的本地门面。
//
// 锁纪律：s.mu 只保护 store 的读改写（记录与基线的磁盘快照）。计划推导
// （engine.Projects / PreflightDeploy / 产物解析：磁盘加网络，单条可达数十
// 秒）一律在锁外进行，提交前重新载入记录并复核状态与摘要。上游 Grail 按
// 秒级轮询这些端点，持锁推导会把多仓并行交付串成排队风暴。
type Service struct {
	cfg      models.DeliveryConfig
	creds    *config.Credentials
	engine   Engine
	store    *Store
	policy   *policySet
	upstream Upstream
	resolve  ArtifactResolver

	sites      *SiteStore
	siteClient *panelguard.SiteClient
	sitePolicy *sitePolicy
	fetchSite  SiteArtifactFetcher

	mu         sync.Mutex // 保护记录/基线的磁盘读改写（短暂持有，绝不覆盖计划推导）
	discoverMu sync.Mutex // 串行化发现
	applyMu    sync.Mutex // 应用单飞
	applying   bool

	refillMu sync.Mutex           // 保护定向补拉的限速状态
	refillAt map[string]time.Time // 每条交付上一次被定向补拉认领的时间

	refreshedMu sync.Mutex           // 保护计划重导冷却窗口
	refreshedAt map[string]time.Time // 每条记录上一次被认领重导计划的时间

	siteMu   sync.Mutex    // 保护站点操作单飞表
	siteBusy map[string]bool
}

// refreshCooldown 是一条待批准记录两次计划重导的最小间隔；refreshConcurrency
// 是单批重导的并发上限（推导是网络往返，有限并行既压平 wake 延迟又不打爆引擎）。
const (
	refreshCooldown    = 30 * time.Second
	refreshConcurrency = 4
)

// refillMinInterval 是同一交付两次定向补拉的最小间隔：上游提交交付后调用方
// 会连续轮询详情/批准/应用，未命中不限速就会反复打下游，这里强制限速。
const refillMinInterval = 2 * time.Second

// New 构造交付服务。配置非法（如未知处置值）直接报错，不静默降级。
// upstream_base_url 为空时不装配上游、不轮询——行为与今天完全一致。
func New(opts Options) (*Service, error) {
	if opts.Engine == nil {
		return nil, fmt.Errorf("delivery: orchestration engine is required")
	}
	policy, err := newPolicySet(opts.Config)
	if err != nil {
		return nil, err
	}
	dir := opts.StateDir
	if dir == "" {
		dir = opts.Config.StateDir
	}
	if dir == "" {
		dir = filepath.Join(opts.Engine.StateDir(), "deliveries")
	}
	baselineDir := opts.Config.BaselineDir
	if baselineDir == "" {
		baselineDir = dir
	}
	s := &Service{
		cfg:         opts.Config,
		creds:       opts.Credentials,
		engine:      opts.Engine,
		store:       NewStore(dir, baselineDir),
		policy:      policy,
		resolve:     opts.ResolveArtifact,
		refreshedAt: map[string]time.Time{},
		refillAt:    map[string]time.Time{},
	}
	if s.resolve == nil {
		s.resolve = defaultArtifactResolver
	}
	s.fetchSite = opts.FetchSiteArtifact
	if s.fetchSite == nil {
		s.fetchSite = defaultSiteArtifactFetcher
	}
	s.upstream = opts.Upstream
	if s.upstream == nil && opts.Config.UpstreamBaseURL != "" {
		s.upstream = newNodeUpstream(opts.Config.UpstreamBaseURL, opts.Credentials)
	}
	// 站点面：状态存储恒装配（只读端点要用）；插件客户端仅在面板守卫
	// 启用时装配，未启用时含站点的交付由规划器如实阻断。
	sitePolicy, err := newSitePolicy(opts.Config.SiteRules)
	if err != nil {
		return nil, err
	}
	s.sitePolicy = sitePolicy
	s.sites, err = NewSiteStore(filepath.Join(filepath.Dir(dir), "sites"))
	if err != nil {
		return nil, err
	}
	if opts.PanelGuard.Enabled {
		pgOpt := panelguard.Options{
			PythonBin:  opts.PanelGuard.PythonBin,
			PluginDir:  opts.PanelGuard.PluginDir,
			ConfigPath: opts.PanelGuard.ConfigPath,
			StartMode:  opts.PanelGuard.StartMode,
			Timeout:    time.Duration(opts.PanelGuard.TimeoutSeconds) * time.Second,
		}
		if opts.SiteRunner != nil {
			s.siteClient = panelguard.NewSiteClientWithRunner(pgOpt, opts.SiteRunner)
		} else {
			s.siteClient = panelguard.NewSiteClient(pgOpt)
		}
	}
	return s, nil
}

// Enabled 报告是否配置了发现上游（未配置 = 不轮询、端点返回空列表）。
func (s *Service) Enabled() bool { return s.upstream != nil }

// Start 按配置的间隔启动发现轮询（未配置上游时什么都不做）。
// 发现失败只记日志，下一轮重试；游标只在整批落盘后推进，未处理项不丢。
func (s *Service) Start(ctx context.Context) {
	if !s.Enabled() {
		return
	}
	interval := time.Duration(s.cfg.PollIntervalSeconds) * time.Second
	if interval <= 0 {
		interval = 60 * time.Second
	}
	s.noteInterruptedApplies()
	go func() {
		if err := s.Discover(ctx); err != nil {
			log.Printf("delivery: discovery failed: %v", err)
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := s.Discover(ctx); err != nil {
					log.Printf("delivery: discovery failed: %v", err)
				}
			}
		}
	}()
}

// noteInterruptedApplies 给重启前停在 applying 的记录留痕：执行可能被
// 打断，下次应用会按稳定执行 ID 续跑（已成功的步骤不会重放）。
func (s *Service) noteInterruptedApplies() {
	s.mu.Lock()
	defer s.mu.Unlock()
	records, err := s.store.List()
	if err != nil {
		log.Printf("delivery: read records: %v", err)
		return
	}
	for _, rec := range records {
		if rec.State != StateApplying {
			continue
		}
		if !hasRunningExecution(rec) {
			continue
		}
		rec.Notes = append(rec.Notes, fmt.Sprintf("%s apply interrupted by a restart; the next apply resumes it (finished steps are skipped by execution id)", time.Now().Format(time.RFC3339)))
		if err := s.store.Save(rec); err != nil {
			log.Printf("delivery: save record %s: %v", rec.DeliveryID, err)
		}
	}
}

func hasRunningExecution(rec *Record) bool {
	for _, exec := range rec.Executions {
		if exec.State == "running" {
			return true
		}
	}
	return false
}

// List 返回全部已发现交付的列表视图（最新在前）。
func (s *Service) List() ([]Summary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	records, err := s.store.List()
	if err != nil {
		return nil, err
	}
	out := make([]Summary, 0, len(records))
	for _, rec := range records {
		out = append(out, rec.SummaryOf())
	}
	return out, nil
}

// Get 返回一条交付的详情视图；本地没有这条记录时先按需发现一次再重试，
// 仍不存在才返回 ErrNotFound。
func (s *Service) Get(ctx context.Context, id string) (*Detail, error) {
	detail, err := s.getOnce(id)
	if err == nil || !s.wakeRetry(ctx, id, err) {
		return detail, err
	}
	return s.getOnce(id)
}

// Approve 批准当前计划。记录只在上游刚提交、本地尚未发现时先按需发现再重试。
func (s *Service) Approve(ctx context.Context, id, planDigest, approvedBy, comment string) (*Detail, error) {
	detail, err := s.approveOnce(ctx, id, planDigest, approvedBy, comment)
	if err == nil || !s.wakeRetry(ctx, id, err) {
		return detail, err
	}
	return s.approveOnce(ctx, id, planDigest, approvedBy, comment)
}

// Apply 应用已批准的计划。同上：未找到先按需发现再重试一次。
func (s *Service) Apply(ctx context.Context, id, caller string) (*Execution, error) {
	exec, err := s.applyOnce(ctx, id, caller)
	if err == nil || !s.wakeRetry(ctx, id, err) {
		return exec, err
	}
	return s.applyOnce(ctx, id, caller)
}

// wakeRetry 判断这次失败是不是"本地还没发现"：是就定向补拉这一条交付并告诉
// 调用方可以重试。补拉失败只记日志（调用方按原错误降级），未配置上游时直接
// 不重试。调用方必须已释放 s.mu——补拉本身要落盘。
func (s *Service) wakeRetry(ctx context.Context, id string, err error) bool {
	if !errors.Is(err, ErrNotFound) || !s.Enabled() {
		return false
	}
	if refillErr := s.refill(ctx, id); refillErr != nil {
		log.Printf("delivery: targeted refill failed: %v", refillErr)
		return false
	}
	return true
}

// getOnce 读取一次本地记录，不触发发现。
func (s *Service) getOnce(id string) (*Detail, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.load(id)
	if err != nil {
		return nil, err
	}
	detail := rec.DetailOf()
	s.applyArtifactUnits(&detail)
	return &detail, nil
}

// applyArtifactUnits 用本地清单把 artifacts[] 的单元标识与运行时目录补齐
// （契约 1.19.0 baremetal.artifacts[]）：清单里没有对应单元的声明就留空，
// 只有主单元填运行时目录——附属单元随批次落进存储 release 目录，不激活进
// 单元目录。解析不到项目（未纳管、改名）时原样返回，视图缺字段不是错误。
func (s *Service) applyArtifactUnits(detail *Detail) {
	if len(detail.Artifacts) == 0 || s.engine == nil {
		return
	}
	views, err := s.engine.Projects()
	if err != nil || len(views) == 0 {
		return
	}
	index := newProjectIndex(views)
	seen := map[string]int{}
	for i := range detail.Artifacts {
		svcID := detail.Artifacts[i].Service
		n := seen[svcID]
		seen[svcID] = n + 1
		view, reason := index.resolve(model.DeliveryService{ServiceID: svcID})
		if reason != "" {
			continue
		}
		if n < len(view.Artifacts) {
			detail.Artifacts[i].Unit = view.Artifacts[n].Unit
		}
		if n == 0 {
			detail.Artifacts[i].RuntimeDir = view.Root
		}
	}
}

// baselineSnapshot 短锁读一次基线证据，供锁外推导使用。
// 不得在已持有 s.mu 的路径上调用（那里直接 s.store.Baseline()）。
func (s *Service) baselineSnapshot() (Baseline, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.store.Baseline()
}

// load 读取记录（调用方持有 s.mu）。返回的记录是本 goroutine 私有副本，
// 释放 s.mu 后仍可安全只读用于锁外推导，但落库前必须重新 load 并复核。
func (s *Service) load(id string) (*Record, error) {
	rec, err := s.store.Load(id)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, ErrNotFound
	}
	return rec, nil
}

// approveOnce 执行一次批准（不含按需发现）：调用方必须给出它看到的
// plan_digest：与当前计划不一致即 409（并把当前计划落盘，详情端点随之呈现新计划）。
//
// 锁纪律：短锁取记录与基线快照 → 释放 → 锁外推导（网络）→ 短锁重载并复核
// 提交。批准期间记录被别处推进（已批准/应用进行/已应用/已拒绝）时按现状
// 返回，绝不覆盖别人的结论。
func (s *Service) approveOnce(ctx context.Context, id, planDigest, approvedBy, comment string) (*Detail, error) {
	s.mu.Lock()
	rec, err := s.load(id)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	noop, err := approveGate(rec)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if noop != nil {
		// 不需要批准的交付：批准是空操作，如实返回当前详情（策略不会因此改变）。
		s.mu.Unlock()
		return noop, nil
	}
	baseline, err := s.store.Baseline()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}

	plan, err := s.derivePlan(ctx, rec, baseline)
	if err != nil {
		return nil, err
	}

	// 短锁重载复核：推导期间这条记录可能已被别处推进，一切以重新读出的为准。
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err = s.load(id)
	if err != nil {
		return nil, err
	}
	if noop, gateErr := approveGate(rec); gateErr != nil || noop != nil {
		return noop, gateErr
	}
	if rec.State == StateApproved {
		// 已被别处批准（含按同一摘要批准）：按现状返回，不重写批准人。
		detail := rec.DetailOf()
		return &detail, nil
	}
	if plan.PlanDigest != planDigest {
		rec.Plan = plan
		s.disposition(rec, plan)
		if err := s.store.Save(rec); err != nil {
			return nil, err
		}
		return nil, &ErrPlanChanged{Current: plan.PlanDigest}
	}

	rec.Plan = plan
	now := time.Now()
	rec.Approval.Approved = true
	rec.Approval.PlanDigest = plan.PlanDigest
	rec.Approval.ApprovedAt = &now
	rec.Approval.ApprovedBy = approvedBy
	rec.State = StateApproved
	rec.Policy.clearPending()
	if comment = strings.TrimSpace(comment); comment != "" {
		rec.Notes = append(rec.Notes, fmt.Sprintf("%s approval comment: %s", now.Format(time.RFC3339), comment))
	}
	if err := s.store.Save(rec); err != nil {
		return nil, err
	}
	detail := rec.DetailOf()
	return &detail, nil
}

// approveGate 是批准前的廉价校验，不含任何网络往返：返回 (nil, err) 直接
// 拒绝；返回 (detail, nil) 直接按现状成功；返回 (nil, nil) 才需要推导计划
// 并核对摘要。调用方持有 s.mu（只读 rec，不落盘）。
func approveGate(rec *Record) (*Detail, error) {
	if rec.State == StateRejected || rec.Policy.Decision == DecisionReject {
		return nil, &ErrRefused{Reason: fmt.Sprintf("delivery %s was rejected: %s", rec.DeliveryID, rec.Policy.PendingReason)}
	}
	if rec.State == StateApplied || rec.State == StateApplying || rec.Policy.Decision == DecisionRegisterOnly {
		detail := rec.DetailOf()
		return &detail, nil
	}
	return nil, nil
}

// disposition 按策略结论与计划阻断项决定记录状态。它只改传入的本地记录
// 对象、不碰存储：调用方要么持有 s.mu，要么记录是本 goroutine 私有的副本
// （锁外推导后在短锁内落盘）。
func (s *Service) disposition(rec *Record, plan *Plan) {
	blocked := len(plan.Blockers) > 0
	approvalRequired := rec.Manifest.Constraints.ApprovalRequired || rec.Policy.Decision == DecisionWait ||
		blocked || rec.RequiresHumanApproval
	// 退役永远需要人工批准：站点策略的 auto-apply 不能授权删除公网入口。
	for _, site := range rec.Manifest.Sites {
		if site.Binding.Intent == "retire" {
			approvalRequired = true
		}
	}
	rec.Approval.Required = approvalRequired
	rec.Approval.Approved = false
	rec.Approval.PlanDigest = ""
	rec.Approval.ApprovedAt = nil
	rec.Approval.ApprovedBy = ""

	switch {
	case blocked:
		rec.State = StatePendingApproval
		rec.Policy.setPending(
			fmt.Sprintf("plan %s has %d blocker(s); the adapter cannot express or satisfy them: %s",
				shortDigest(plan.PlanDigest), len(plan.Blockers), plan.Blockers[0]),
			"delivery_plan_blocked",
			map[string]any{"plan_digest": plan.PlanDigest, "blockers": plan.Blockers})
	case approvalRequired:
		rec.State = StatePendingApproval
		rec.Policy.setPending(
			fmt.Sprintf("plan %s derived; waiting for an approval call that carries this plan_digest", shortDigest(plan.PlanDigest)),
			"delivery_awaiting_approval",
			map[string]any{"plan_digest": plan.PlanDigest})
	default:
		// auto-apply：策略本身即批准，交付立即可执行。
		rec.State = StateApproved
		rec.Approval.Approved = true
		rec.Approval.PlanDigest = plan.PlanDigest
		rec.Approval.ApprovedBy = "policy:" + rec.Policy.MatchedRule
		rec.Policy.clearPending()
	}
}

func shortDigest(digest string) string {
	if len(digest) > len("sha256:")+12 {
		return digest[:len("sha256:")+12]
	}
	return digest
}
