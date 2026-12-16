package delivery

// 站点 HTTP 面（契约 ha-cupbearer.yaml 1.23.0 /api/v1/deploy/sites*）：
// 清单/详情只读投影 + adopt/retire 只派生计划 + approve 绑定 plan_digest +
// apply/rollback 异步执行 + certificate 直传插件 + verify 探测。
//
// 纪律：
//   - adopt/retire 绝不直接改面板：只落一份待批准计划，变更必须经
//     X-Operator-Token 批准后再 apply；
//   - 站点单飞：同一站点同时只允许一个操作（site_busy → 409），交付应用
//     与编排运行期间站点操作同样拒绝；
//   - 证书 PEM 只经 stdin 到插件，绝不落盘、绝不进日志与状态文件。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/panelguard"
)

// ErrSiteCapabilityUnavailable 表示面板守卫站点面未装配（503）。
var ErrSiteCapabilityUnavailable = errors.New("panel guard site operations are not available on this instance")

// SiteAdoptInput 是 adopt/retire 请求携带的面板条目身份。
type SiteAdoptInput struct {
	PanelID         int64
	ExpectedRoot    string
	ExpectedDomains []string
}

// --- 契约视图（字段名不得改动） ---

// SiteTLSView 是契约 DeploySiteTLSView：只含公开证书元数据。
type SiteTLSView struct {
	Mode          string     `json:"mode,omitempty"`
	CertRef       string     `json:"cert_ref,omitempty"`
	Fingerprint   string     `json:"fingerprint,omitempty"`
	Issuer        string     `json:"issuer,omitempty"`
	Subject       string     `json:"subject,omitempty"`
	Names         []string   `json:"names,omitempty"`
	NotBefore     *time.Time `json:"not_before,omitempty"`
	NotAfter      *time.Time `json:"not_after,omitempty"`
	RedirectHTTPS bool       `json:"redirect_https,omitempty"`
}

// SiteView 是契约 DeploySiteView（清单行）。
type SiteView struct {
	ServiceID           string         `json:"service_id"`
	ContentSource       string         `json:"content_source"`
	Ownership           string         `json:"ownership"`
	State               string         `json:"state"`
	PanelID             int64          `json:"panel_id,omitempty"`
	PanelName           string         `json:"panel_name,omitempty"`
	PrimaryDomain       string         `json:"primary_domain,omitempty"`
	Aliases             []string       `json:"aliases,omitempty"`
	InstallRoot         string         `json:"install_root,omitempty"`
	ActiveRelease       string         `json:"active_release,omitempty"`
	TLS                 SiteTLSView    `json:"tls"`
	PendingReason       string         `json:"pending_reason,omitempty"`
	PendingReasonCode   string         `json:"pending_reason_code,omitempty"`
	PendingReasonParams map[string]any `json:"pending_reason_params,omitempty"`
	LastVerifiedAt      *time.Time     `json:"last_verified_at,omitempty"`
}

// SiteDiff 是契约 DeploySiteDetail.diff 的一条期望/事实差异。
type SiteDiff struct {
	Field    string `json:"field"`
	Observed string `json:"observed,omitempty"`
	Desired  string `json:"desired,omitempty"`
	Action   string `json:"action,omitempty"`
}

// SiteBlocker 是契约 DeploySiteDetail.blockers 的一条阻断项。
type SiteBlocker struct {
	Code   string         `json:"code"`
	Params map[string]any `json:"params,omitempty"`
	Detail string         `json:"detail,omitempty"`
}

// SiteDetailView 是契约 DeploySiteDetail。
type SiteDetailView struct {
	SiteView
	Desired           *SiteDesired     `json:"desired,omitempty"`
	Observed          *SiteObserved    `json:"observed,omitempty"`
	Diff              []SiteDiff       `json:"diff,omitempty"`
	Releases          []SiteRelease    `json:"releases,omitempty"`
	Plan              *PlanView        `json:"plan,omitempty"`
	PlanOrigin        string           `json:"plan_origin,omitempty"`
	Approval          Approval         `json:"approval"`
	Executions        []ExecutionView  `json:"executions,omitempty"`
	RollbackCandidate string           `json:"rollback_candidate,omitempty"`
	Blockers          []SiteBlocker    `json:"blockers,omitempty"`
	ProducerServiceID string           `json:"producer_service_id,omitempty"`
	DeliveryID        string           `json:"delivery_id,omitempty"`
	Generation        int64            `json:"generation,omitempty"`
}

// SiteProbeResult 是契约 DeploySiteVerifyResult.results 的一条。
type SiteProbeResult struct {
	Host           string `json:"host"`
	Path           string `json:"path"`
	ExpectedStatus int    `json:"expected_status,omitempty"`
	ActualStatus   int    `json:"actual_status,omitempty"`
	ContentMatch   bool   `json:"content_match"`
	Pass           bool   `json:"pass"`
	Detail         string `json:"detail,omitempty"`
}

// SiteVerifyResult 是契约 DeploySiteVerifyResult。
type SiteVerifyResult struct {
	ServiceID string            `json:"service_id"`
	CheckedAt time.Time         `json:"checked_at"`
	Pass      bool              `json:"pass"`
	Results   []SiteProbeResult `json:"results"`
}

// siteViewOf 把托管状态投影成清单行。
func siteViewOf(st *SiteState) SiteView {
	active := ""
	for _, r := range st.Releases {
		if r.Active {
			active = r.Digest
		}
	}
	tls := SiteTLSView{
		Mode: st.TLSMode, CertRef: st.CertRef, Fingerprint: st.CertSHA256,
		Issuer: st.CertIssuer, Subject: st.CertSubject, Names: st.CertNames,
		NotBefore: st.CertNotBefore, NotAfter: st.CertNotAfter,
		RedirectHTTPS: st.RedirectHTTPS,
	}
	return SiteView{
		ServiceID: st.SiteID, ContentSource: st.ContentSource,
		Ownership: orDefault(st.Ownership, "pending"), State: orDefault(st.State, "pending"),
		PanelID: st.PanelID, PanelName: st.PanelName,
		PrimaryDomain: st.PrimaryDomain, Aliases: append([]string{}, st.Aliases...),
		InstallRoot: st.InstallRoot, ActiveRelease: active, TLS: tls,
		PendingReason: st.PendingReason, PendingReasonCode: st.PendingReasonCode,
		PendingReasonParams: st.PendingReasonParams, LastVerifiedAt: st.LastVerifiedAt,
	}
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// siteDetailOf 把托管状态投影成完整详情（含 diff 与 blockers）。
func siteDetailOf(st *SiteState) *SiteDetailView {
	detail := &SiteDetailView{
		SiteView: siteViewOf(st), Desired: st.Desired, Observed: st.Observed,
		Releases: append([]SiteRelease{}, st.Releases...),
		PlanOrigin: st.PlanOrigin, Approval: st.Approval,
		RollbackCandidate: st.RollbackCandidate,
		ProducerServiceID: st.ProducerServiceID, DeliveryID: st.DeliveryID,
		Generation: st.Generation,
	}
	if st.Plan != nil {
		detail.Plan = planView(st.Plan)
		for _, step := range st.Plan.Steps {
			if step.DetailCode == "" {
				continue
			}
			detail.Blockers = append(detail.Blockers, SiteBlocker{
				Code: step.DetailCode, Params: step.DetailParams,
				Detail: step.Name + ": " + step.Detail,
			})
		}
	}
	for _, exec := range st.Executions {
		detail.Executions = append(detail.Executions, executionView(exec))
	}
	detail.Diff = siteDiff(st)
	return detail
}

// siteDiff 对比期望与已核实事实（只列能证伪的维度）。
func siteDiff(st *SiteState) []SiteDiff {
	if st.Desired == nil {
		return nil
	}
	var diffs []SiteDiff
	if st.Observed != nil && st.Observed.Root != "" && st.ServedRoot != "" && st.Observed.Root != st.ServedRoot {
		diffs = append(diffs, SiteDiff{Field: "root", Observed: st.Observed.Root, Desired: st.ServedRoot, Action: "realign"})
	}
	have := map[string]bool{}
	if st.Observed != nil {
		for _, d := range st.Observed.Domains {
			have[d] = true
		}
	}
	desiredDomains := append([]string{st.PrimaryDomain}, st.Aliases...)
	for _, d := range desiredDomains {
		if !have[d] {
			diffs = append(diffs, SiteDiff{Field: "domain:" + d, Observed: "absent", Desired: "bound", Action: "bind"})
		}
	}
	if st.Desired.TLS.RedirectHTTPS && st.Observed != nil && !st.Observed.RedirectHTTPS {
		diffs = append(diffs, SiteDiff{Field: "redirect_https", Observed: "false", Desired: "true", Action: "configure"})
	}
	if st.Desired.TLS.Mode != "http" && st.Observed != nil && st.Observed.TLSFingerprint == "" && st.CertSHA256 == "" {
		diffs = append(diffs, SiteDiff{Field: "tls", Observed: "none", Desired: st.Desired.TLS.Mode, Action: "certificate"})
	}
	return diffs
}

// --- 站点单飞锁 ---

func (s *Service) acquireSite(siteID string) error {
	s.siteMu.Lock()
	defer s.siteMu.Unlock()
	if s.siteBusy == nil {
		s.siteBusy = map[string]bool{}
	}
	if s.siteBusy[siteID] {
		return ErrBusy
	}
	// 交付应用/编排运行会触碰同一批站点步骤，站点操作期间同样互斥。
	if s.engine != nil && s.engine.RunInProgress() {
		return ErrBusy
	}
	if !s.applyMu.TryLock() {
		return ErrBusy
	}
	s.applyMu.Unlock()
	s.siteBusy[siteID] = true
	return nil
}

func (s *Service) releaseSite(siteID string) {
	s.siteMu.Lock()
	defer s.siteMu.Unlock()
	delete(s.siteBusy, siteID)
}

// --- 只读面 ---

// Sites 返回站点清单（按 site_id 排序，确定性输出）。
func (s *Service) Sites() ([]SiteView, error) {
	s.mu.Lock()
	list, err := s.sites.List()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	out := make([]SiteView, 0, len(list))
	for _, st := range list {
		out = append(out, siteViewOf(st))
	}
	return out, nil
}

// Site 返回一个站点的完整详情；未登记即 ErrNotFound。
func (s *Service) Site(siteID string) (*SiteDetailView, error) {
	st, err := s.siteState(siteID)
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, ErrNotFound
	}
	return siteDetailOf(st), nil
}

// --- 计划派生（adopt / retire）：只读比较，绝不改面板 ---

// siteSpecFromDesired 把期望投影渲染成插件 typed spec（与 siteSpecFor 同规则）。
func siteSpecFromDesired(d *SiteDesired, primary string) (map[string]any, string, error) {
	spec := map[string]any{"index": d.Index, "routing": d.Routing}
	if len(d.Redirects) > 0 {
		redirects := make([]map[string]any, 0, len(d.Redirects))
		for _, r := range d.Redirects {
			if r.Status != 301 {
				return nil, "", fmt.Errorf("redirect %s -> %s declares status %d; the panel guard only expresses 301", r.From, r.To, r.Status)
			}
			redirects = append(redirects, map[string]any{"path": r.From, "target": r.To})
		}
		spec["redirects"] = redirects
	}
	if d.Routing == "spa" {
		var routes []string
		for _, p := range d.Probes {
			if p.Status == 200 {
				routes = append(routes, p.Path)
			}
		}
		if len(routes) == 0 {
			return nil, "", fmt.Errorf("spa routing requires probes declaring navigation routes (status 200)")
		}
		spec["spa_routes"] = routes
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(raw)
	return spec, "sha256:" + hex.EncodeToString(sum[:]), nil
}

// siteProbesFromDesired 将期望探测与重定向落成内部探测清单。
func siteProbesFromDesired(d *SiteDesired, primary string) []SiteProbe {
	probes := make([]SiteProbe, 0, len(d.Probes)+len(d.Redirects)+1)
	for _, p := range d.Probes {
		probes = append(probes, SiteProbe{Domain: primary, Path: p.Path, Status: p.Status, File: p.File})
	}
	for _, r := range d.Redirects {
		probes = append(probes, SiteProbe{Domain: primary, Path: r.From, Status: r.Status, Location: r.To})
	}
	if d.TLS.Mode != "http" {
		probes = append(probes, SiteProbe{Domain: primary, Path: "/", Status: 200, TLS: true})
	}
	return probes
}

// siteIdentity 组装 adopt/retire 计划摘要的身份输入。
func siteIdentityDigest(kind, siteID string, in SiteAdoptInput, st *SiteState) string {
	raw := strings.Join([]string{
		kind, siteID, fmt.Sprintf("%d", in.PanelID), in.ExpectedRoot,
		strings.Join(in.ExpectedDomains, ","), st.SpecDigest, st.ArtifactDigest, st.CertSHA256,
		fmt.Sprintf("%d", st.Generation),
	}, "|")
	sum := sha256.Sum256([]byte(raw))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// deriveSitePlan 派生 adopt/retire 计划并落盘为待批准状态。
func (s *Service) deriveSitePlan(siteID, origin string, steps []Step, identity string) (*SiteDetailView, error) {
	digest, err := computePlanDigest(identity, "site:"+origin, "site-1", steps)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	plan := &Plan{
		PlanDigest: digest, Baseline: "site:" + origin, PolicyVersion: "site-1",
		CreatedAt: now, Steps: steps,
	}
	if err := s.mutateSite(siteID, func(st *SiteState) error {
		st.Plan = plan
		st.PlanOrigin = origin
		st.Approval = Approval{Required: true}
		st.UpdatedAt = now
		return nil
	}); err != nil {
		return nil, err
	}
	return s.Site(siteID)
}

// Adopt 只读比较既有面板条目并派生收养计划（绝不直接收养）。
func (s *Service) Adopt(ctx context.Context, siteID string, in SiteAdoptInput) (*SiteDetailView, error) {
	if s.siteClient == nil {
		return nil, ErrSiteCapabilityUnavailable
	}
	if in.PanelID < 1 {
		return nil, &ErrRefused{Code: "site_ownership_conflict", Reason: "adopt requires the numeric panel site id of the entry to compare"}
	}
	if err := s.acquireSite(siteID); err != nil {
		return nil, err
	}
	defer s.releaseSite(siteID)

	st, err := s.siteState(siteID)
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, ErrNotFound
	}
	if st.Ownership == "owned" {
		return nil, &ErrRefused{Code: "site_ownership_conflict", Reason: fmt.Sprintf("site %s is already owned by this instance; adoption is not needed", siteID)}
	}
	if st.Retired {
		return nil, &ErrRefused{Code: "site_ownership_conflict", Reason: fmt.Sprintf("site id %s is retired and cannot be adopted again", siteID)}
	}
	if st.Desired == nil {
		return nil, &ErrRefused{Code: "site_policy_denied", Reason: fmt.Sprintf("no signed delivery declares site %s; adoption needs a declared intent", siteID)}
	}
	decision, allowed := s.sitePolicyAllows(st, "present")
	if !allowed {
		return nil, &ErrRefused{Code: "site_policy_denied", Reason: fmt.Sprintf("no site policy rule authorizes adopting site %q (decision %s)", siteID, decision)}
	}

	env, err := s.siteClient.Inspect(ctx, siteID)
	if err != nil {
		return nil, sitePluginErr("site-inspect", err)
	}
	var ins siteInspectData
	if err := panelguard.DecodeSiteData(env, &ins); err != nil {
		return nil, siteErr("site_capability_unsupported", "site-inspect returned an unreadable envelope: %v", err)
	}
	if ins.Registered {
		return nil, &ErrRefused{Code: "site_ownership_conflict", Reason: "the panel guard already has a registration for this site id; ownership must be resolved before adoption"}
	}
	if rawPresent(ins.Retired) {
		return nil, &ErrRefused{Code: "site_ownership_conflict", Reason: fmt.Sprintf("site id %s carries a retirement marker and cannot be reused", siteID)}
	}
	if len(ins.UnmanagedConflicts) > 0 {
		return nil, &ErrRefused{Code: "site_policy_denied", Reason: "unmanaged directives on the existing entry: " + strings.Join(ins.UnmanagedConflicts, "; ")}
	}

	producerBound := st.ContentSource == "producer"
	root := st.ServedRoot
	if root == "" {
		if producerBound {
			root = st.InstallRoot
		} else {
			root = siteServedRoot(st.InstallRoot)
		}
	}
	prefix := "site-" + siteID + "-adopt-"
	spec := &SiteStepSpec{SiteID: siteID, Root: root, Base: st.InstallRoot,
		ProducerBound: producerBound, PanelID: in.PanelID,
		ExpectedRoot: in.ExpectedRoot, ExpectedDomains: in.ExpectedDomains}
	steps := []Step{
		siteStep(prefix+"inspect", "site_adopt", siteID, "site:inspect",
			fmt.Sprintf("adoption comparison: panel_id=%d expected_root=%s domains=%v (read-only)", in.PanelID, orNone(in.ExpectedRoot), in.ExpectedDomains), spec),
	}
	createSpec := &SiteStepSpec{SiteID: siteID, Domain: st.PrimaryDomain, Root: root,
		Base: st.InstallRoot, ProducerBound: producerBound, ResolveProducer: st.ProducerServiceID}
	if !producerBound {
		createSpec.ResolveProducer = ""
	}
	createStep := siteStep(prefix+"claim", "site_create", siteID, "site:create",
		fmt.Sprintf("claim the existing panel entry at %s via the guard's Cupbearer-marker proof (foreign entries are refused, nothing is changed)", orNone(root)), createSpec)
	createStep.Rollbackable = false
	createStep.ManualRecovery = true
	steps = append(steps, createStep)

	if len(st.Aliases) > 0 {
		steps = append(steps, siteStep(prefix+"bind", "site_bind", siteID, "site:bind",
			fmt.Sprintf("add=%v remove=[]", st.Aliases), &SiteStepSpec{SiteID: siteID, Add: st.Aliases}))
	}
	confSpec, specDigest, err := siteSpecFromDesired(st.Desired, st.PrimaryDomain)
	if err != nil {
		return nil, &ErrRefused{Code: "site_capability_unsupported", Reason: err.Error()}
	}
	steps = append(steps, siteStep(prefix+"configure", "site_configure", siteID, "site:configure",
		fmt.Sprintf("cutover to the managed typed config (backup before write): routing=%s index=%s", st.Desired.Routing, st.Desired.Index),
		&SiteStepSpec{SiteID: siteID, Spec: confSpec, SpecDigest: specDigest}))
	steps = append(steps, siteStep(prefix+"verify", "site_verify", siteID, "site:verify",
		"probe the adopted site against the declared intent",
		&SiteStepSpec{SiteID: siteID, Root: root, Base: st.InstallRoot,
			Checks: siteProbesFromDesired(st.Desired, st.PrimaryDomain), ProducerBound: producerBound}))
	return s.deriveSitePlan(siteID, "adopt", steps, siteIdentityDigest("adopt", siteID, in, st))
}

// Retire 为已托管站点派生退役计划（绝不直接删除）。
func (s *Service) Retire(ctx context.Context, siteID string, in SiteAdoptInput) (*SiteDetailView, error) {
	if s.siteClient == nil {
		return nil, ErrSiteCapabilityUnavailable
	}
	if in.PanelID < 1 {
		return nil, &ErrRefused{Code: "site_removal_unsafe", Reason: "retire requires the numeric panel site id (body panel_id is mandatory)"}
	}
	if err := s.acquireSite(siteID); err != nil {
		return nil, err
	}
	defer s.releaseSite(siteID)

	st, err := s.siteState(siteID)
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, ErrNotFound
	}
	if st.Retired {
		return nil, &ErrRefused{Code: "site_removal_unsafe", Reason: fmt.Sprintf("site %s is already retired", siteID)}
	}
	if st.Ownership != "owned" {
		return nil, &ErrRefused{Code: "site_removal_unsafe", Reason: fmt.Sprintf("retirement only applies to sites owned by this instance (ownership %s)", st.Ownership)}
	}
	if st.PanelID != 0 && st.PanelID != in.PanelID {
		return nil, &ErrRefused{Code: "site_ownership_conflict", Reason: fmt.Sprintf("panel id drifted: recorded %d, requested %d", st.PanelID, in.PanelID)}
	}
	if _, allowed := s.sitePolicyAllows(st, "retire"); !allowed {
		return nil, &ErrRefused{Code: "site_policy_denied", Reason: fmt.Sprintf("no site policy rule authorizes retiring site %q", siteID)}
	}
	// 依赖核对：仍被其它站点 depends_on 的站点不允许退役。
	states, err := s.siteStatesSnapshot()
	if err != nil {
		return nil, err
	}
	for _, other := range states {
		if other.SiteID == siteID || other.Retired || other.Desired == nil {
			continue
		}
		for _, dep := range other.Desired.DependsOn {
			if dep == siteID {
				return nil, &ErrRefused{Code: "site_removal_unsafe", Reason: fmt.Sprintf("site %q still depends on %s", other.SiteID, siteID)}
			}
		}
	}

	prefix := "site-" + siteID + "-retire-"
	removeSpec := &SiteStepSpec{SiteID: siteID, PanelID: in.PanelID,
		ExpectedRoot: in.ExpectedRoot, ExpectedDomains: in.ExpectedDomains}
	step := siteStep(prefix+"remove", "site_retire", siteID, "site:remove",
		fmt.Sprintf("retire panel site (panel_id=%d); content and producer output are preserved by the guard", in.PanelID), removeSpec)
	step.Rollbackable = false
	step.ManualRecovery = true
	step.Downtime = true
	steps := []Step{
		siteStep(prefix+"inspect", "site_retire", siteID, "site:inspect",
			"re-validate ownership and panel identity before removal", &SiteStepSpec{SiteID: siteID, PanelID: in.PanelID}),
		step,
		siteStep(prefix+"retire-verify", "site_verify", siteID, "site:retire-verify",
			"re-check panel absence and retirement marker", &SiteStepSpec{SiteID: siteID}),
	}
	return s.deriveSitePlan(siteID, "retire", steps, siteIdentityDigest("retire", siteID, in, st))
}

// sitePolicyAllows 用站点规则裁决一次站点级操作（无命中即阻断）。
func (s *Service) sitePolicyAllows(st *SiteState, intent string) (string, bool) {
	in := sitePolicyInput{
		Issuer: st.ProducerServiceID, // 无交付上下文时以 producer 占位不参与匹配（空字段=不约束）
		ServiceID: st.SiteID, Manager: st.Manager, Server: st.Server,
		Intent: intent, ContentSource: st.ContentSource,
	}
	// Environment 从最近一条交付记录取（站点级操作没有独立环境维度）。
	if st.DeliveryID != "" {
		s.mu.Lock()
		if rec, err := s.store.Load(st.DeliveryID); err == nil && rec != nil {
			in.Environment = rec.Environment
			in.Issuer = rec.Issuer
		}
		s.mu.Unlock()
	}
	decision, _, allowed := s.sitePolicy.decide(in)
	return decision, allowed
}

// --- 批准与应用 ---

// ApproveSite 批准站点的待批准计划（adopt/retire）：批准只对一份计划有效。
func (s *Service) ApproveSite(siteID, planDigest, approvedBy string) (*SiteDetailView, error) {
	if err := s.acquireSite(siteID); err != nil {
		return nil, err
	}
	defer s.releaseSite(siteID)
	st, err := s.siteState(siteID)
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, ErrNotFound
	}
	if st.Plan == nil {
		return nil, &ErrRefused{Code: "site_approval_required", Reason: fmt.Sprintf("site %s has no pending plan to approve", siteID)}
	}
	if st.Plan.PlanDigest != planDigest {
		return nil, &ErrPlanChanged{Current: st.Plan.PlanDigest}
	}
	if st.Approval.Approved && st.Approval.PlanDigest == planDigest {
		return siteDetailOf(st), nil
	}
	now := time.Now().UTC()
	if err := s.mutateSite(siteID, func(cur *SiteState) error {
		cur.Approval = Approval{Required: true, Approved: true, PlanDigest: planDigest, ApprovedAt: &now, ApprovedBy: approvedBy}
		cur.UpdatedAt = now
		return nil
	}); err != nil {
		return nil, err
	}
	return s.Site(siteID)
}

// ApplySite 异步执行已批准的站点计划（收养切换或退役），返回执行记录。
func (s *Service) ApplySite(ctx context.Context, siteID, caller string) (*Execution, error) {
	if s.siteClient == nil {
		return nil, ErrSiteCapabilityUnavailable
	}
	if err := s.acquireSite(siteID); err != nil {
		return nil, err
	}
	st, err := s.siteState(siteID)
	if err != nil {
		s.releaseSite(siteID)
		return nil, err
	}
	if st == nil {
		s.releaseSite(siteID)
		return nil, ErrNotFound
	}
	if st.Plan == nil || !st.Approval.Approved || st.Approval.PlanDigest != st.Plan.PlanDigest {
		s.releaseSite(siteID)
		return nil, &ErrRefused{Code: "site_approval_required", Reason: fmt.Sprintf("site %s has no approved pending plan; approve the current plan_digest first", siteID)}
	}
	if len(st.Plan.Blockers) > 0 {
		s.releaseSite(siteID)
		return nil, &ErrRefused{Code: "site_approval_required", Reason: fmt.Sprintf("site plan %s carries blockers; re-derive and approve a clean plan", shortDigest(st.Plan.PlanDigest))}
	}

	plan := st.Plan
	execID := "site-" + st.PlanOrigin + "-" + shortDigest(plan.PlanDigest)
	exec := Execution{ID: execID, PlanDigest: plan.PlanDigest, State: "running", StartedAt: time.Now().UTC()}
	if err := s.mutateSite(siteID, func(cur *SiteState) error {
		cur.Executions = appendSiteExecution(cur.Executions, exec)
		cur.LastExecutionID = execID
		return nil
	}); err != nil {
		s.releaseSite(siteID)
		return nil, err
	}
	snapshot := exec
	go func() {
		defer s.releaseSite(siteID)
		s.runSitePlan(ctx, siteID, st.PlanOrigin, plan, execID, caller)
	}()
	return &snapshot, nil
}

// appendSiteExecution 追加一条执行记录并保留最近 20 条。
func appendSiteExecution(list []Execution, exec Execution) []Execution {
	for i := range list {
		if list[i].ID == exec.ID {
			list[i] = exec
			return list
		}
	}
	list = append(list, exec)
	if len(list) > 20 {
		list = list[len(list)-20:]
	}
	return list
}

// runSitePlan 按计划顺序执行站点步骤并落执行终态。
func (s *Service) runSitePlan(ctx context.Context, siteID, origin string, plan *Plan, execID, caller string) {
	results := make([]ExecutionStep, 0, len(plan.Steps))
	failed := false
	for i, step := range plan.Steps {
		if ctxErr := ctx.Err(); ctxErr != nil {
			results = append(results, ExecutionStep{ID: stepExecutionID(plan.PlanDigest, i, step), Name: step.Name,
				Detail: "execution interrupted: " + ctxErr.Error(), DetailCode: "site_recovery_failed"})
			failed = true
			break
		}
		res := s.runSiteStep(ctx, step, stepExecutionID(plan.PlanDigest, i, step), plan.PlanDigest)
		results = append(results, res)
		if !res.OK {
			failed = true
			break
		}
	}
	finished := time.Now().UTC()
	_ = s.mutateSite(siteID, func(st *SiteState) error {
		for i := range st.Executions {
			if st.Executions[i].ID != execID {
				continue
			}
			st.Executions[i].Steps = results
			st.Executions[i].FinishedAt = &finished
			if failed {
				st.Executions[i].State = "failed"
				code := "site_recovery_failed"
				detail := "site plan execution failed"
				if len(results) > 0 && !results[len(results)-1].OK {
					if results[len(results)-1].DetailCode != "" {
						code = results[len(results)-1].DetailCode
					}
					detail = results[len(results)-1].Detail
				}
				st.PendingReason = fmt.Sprintf("%s plan %s failed at %s: %s", origin, shortDigest(plan.PlanDigest), lastStepName(results), detail)
				st.PendingReasonCode = code
				st.PendingReasonParams = map[string]any{"site": siteID, "plan_digest": plan.PlanDigest}
			} else {
				st.Executions[i].State = "done"
				st.Plan = nil
				st.PlanOrigin = ""
				st.Approval = Approval{}
				if origin == "retire" {
					st.Retired = true
					st.State = "retired"
				}
				st.PendingReason = ""
				st.PendingReasonCode = ""
				st.PendingReasonParams = nil
			}
			break
		}
		st.UpdatedAt = finished
		return nil
	})
}

func lastStepName(results []ExecutionStep) string {
	if len(results) == 0 {
		return "unknown step"
	}
	return results[len(results)-1].Name
}

// --- 证书 / 回滚 / 探测 ---

// InstallCertificate 把操作员提供的证书经 stdin 直传插件安装（PEM 不落盘），
// 成功后只回读公开元数据。
func (s *Service) InstallCertificate(ctx context.Context, siteID, certPEM, keyPEM string, redirectHTTPS bool) (*SiteDetailView, error) {
	if s.siteClient == nil {
		return nil, ErrSiteCapabilityUnavailable
	}
	st, err := s.siteState(siteID)
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, ErrNotFound
	}
	if st.Ownership != "owned" {
		return nil, &ErrRefused{Code: "site_ownership_conflict", Reason: fmt.Sprintf("certificates can only be installed on sites owned by this instance (ownership %s)", st.Ownership)}
	}
	if err := s.acquireSite(siteID); err != nil {
		return nil, err
	}
	defer s.releaseSite(siteID)

	var spec map[string]any
	if st.Desired != nil {
		if rendered, _, renderErr := siteSpecFromDesired(st.Desired, st.PrimaryDomain); renderErr == nil {
			spec = rendered
		}
	}
	now := time.Now().UTC()
	sum := sha256.Sum256([]byte(siteID + "|" + now.Format(time.RFC3339Nano)))
	execID := "cert-" + hex.EncodeToString(sum[:8])
	env, err := s.siteClient.Certificate(ctx, siteID, certPEM, keyPEM, redirectHTTPS, spec, execID, "certificate")
	if err != nil {
		if f, ok := err.(*panelguard.Failure); ok {
			return nil, &ErrRefused{Code: f.Code, Reason: fmt.Sprintf("certificate installation failed: %s", f.Msg)}
		}
		return nil, sitePluginErr("site-cert", err)
	}
	var data struct {
		Action     string `json:"action"`
		BackupDir  string `json:"backup_dir"`
		Certificate struct {
			Fingerprint string   `json:"public_key_sha256"`
			Names       []string `json:"san"`
			NotBefore   string   `json:"not_before"`
			NotAfter    string   `json:"not_after"`
		} `json:"certificate"`
	}
	if err := panelguard.DecodeSiteData(env, &data); err != nil {
		return nil, siteErr("site_capability_unsupported", "site-cert returned an unreadable envelope: %v", err)
	}
	notBefore := parseOpenSSLDate(data.Certificate.NotBefore)
	notAfter := parseOpenSSLDate(data.Certificate.NotAfter)
	if err := s.mutateSite(siteID, func(cur *SiteState) error {
		cur.TLSMode = "uploaded"
		cur.CertSHA256 = data.Certificate.Fingerprint
		cur.CertNames = data.Certificate.Names
		cur.CertNotBefore = notBefore
		cur.CertNotAfter = notAfter
		cur.RedirectHTTPS = redirectHTTPS
		cur.Generation++
		if data.BackupDir != "" {
			cur.LastBackupDir = data.BackupDir
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return s.Site(siteID)
}

// parseOpenSSLDate 解析 openssl notBefore/notAfter 文本（解析失败留空，
// 公开元数据缺失不是错误）。
func parseOpenSSLDate(text string) *time.Time {
	for _, layout := range []string{"Jan _2 15:04:05 2006 GMT", "Jan  2 15:04:05 2006 GMT"} {
		if ts, err := time.Parse(layout, strings.TrimSpace(text)); err == nil {
			return &ts
		}
	}
	return nil
}

// Rollback 把站点回退到上一个已验证状态：grail 源恢复发布指针与配置备份，
// producer 源只恢复配置（内容绝不恢复）。
func (s *Service) Rollback(ctx context.Context, siteID, to string) (*Execution, error) {
	if s.siteClient == nil {
		return nil, ErrSiteCapabilityUnavailable
	}
	st, err := s.siteState(siteID)
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, ErrNotFound
	}
	if st.Ownership != "owned" {
		return nil, &ErrRefused{Code: "site_recovery_failed", Reason: fmt.Sprintf("only sites owned by this instance can be rolled back (ownership %s)", st.Ownership)}
	}
	if to == "" {
		to = st.RollbackCandidate
	}
	if st.ContentSource == "grail" && to == "" {
		return nil, &ErrRefused{Code: "site_recovery_failed", Reason: fmt.Sprintf("site %s has no rollback candidate release", siteID)}
	}
	if st.ContentSource == "grail" && to != "" {
		known := false
		for _, r := range st.Releases {
			if r.Digest == to {
				known = true
			}
		}
		if !known {
			return nil, &ErrRefused{Code: "site_recovery_failed", Reason: fmt.Sprintf("release %s is not a verified release of this site", to)}
		}
	}
	if err := s.acquireSite(siteID); err != nil {
		return nil, err
	}

	prefix := "site-" + siteID + "-rollback-"
	var steps []Step
	if st.ContentSource == "grail" {
		steps = append(steps, siteStep(prefix+"activate", "site_rollback", siteID, "site:activate",
			fmt.Sprintf("point current back at releases/%s", strings.TrimPrefix(to, "sha256:")),
			&SiteStepSpec{SiteID: siteID, Base: st.InstallRoot, Root: siteServedRoot(st.InstallRoot),
				Artifact: &model.DeliveryArtifact{Digest: to}}))
	}
	probes := []SiteProbe{}
	if st.Desired != nil {
		probes = siteProbesFromDesired(st.Desired, st.PrimaryDomain)
	}
	if st.LastBackupDir != "" {
		steps = append(steps, siteStep(prefix+"restore", "site_rollback", siteID, "site:restore",
			"restore the last verified configuration backup", &SiteStepSpec{SiteID: siteID, BackupDir: st.LastBackupDir}))
	}
	steps = append(steps, siteStep(prefix+"verify", "site_verify", siteID, "site:verify",
		fmt.Sprintf("re-probe %d declared checks after rollback", len(probes)),
		&SiteStepSpec{SiteID: siteID, Root: st.ServedRoot, Base: st.InstallRoot, Checks: probes,
			ProducerBound: st.ContentSource == "producer"}))

	identity := siteIdentityDigest("rollback|"+to, siteID, SiteAdoptInput{PanelID: st.PanelID}, st)
	digest, err := computePlanDigest(identity, "site:rollback", "site-1", steps)
	if err != nil {
		s.releaseSite(siteID)
		return nil, err
	}
	plan := &Plan{PlanDigest: digest, Baseline: "site:rollback", PolicyVersion: "site-1", CreatedAt: time.Now().UTC(), Steps: steps}
	execID := "site-rollback-" + shortDigest(digest)
	exec := Execution{ID: execID, PlanDigest: digest, State: "running", StartedAt: time.Now().UTC()}
	if err := s.mutateSite(siteID, func(cur *SiteState) error {
		cur.Executions = appendSiteExecution(cur.Executions, exec)
		cur.LastExecutionID = execID
		return nil
	}); err != nil {
		s.releaseSite(siteID)
		return nil, err
	}
	snapshot := exec
	go func() {
		defer s.releaseSite(siteID)
		s.runSitePlan(ctx, siteID, "rollback", plan, execID, "rollback")
	}()
	return &snapshot, nil
}

// VerifySite 按声明探测对站点跑一次只读探活（origin 事实，不含外部 DNS）。
func (s *Service) VerifySite(ctx context.Context, siteID string) (*SiteVerifyResult, error) {
	if s.siteClient == nil {
		return nil, ErrSiteCapabilityUnavailable
	}
	st, err := s.siteState(siteID)
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, ErrNotFound
	}
	if st.Desired == nil || len(st.Desired.Probes) == 0 {
		return nil, &ErrRefused{Code: "site_verify_failed", Reason: fmt.Sprintf("site %s declares no probes", siteID)}
	}
	probes := siteProbesFromDesired(st.Desired, st.PrimaryDomain)
	checks, err := s.siteChecksFor(&SiteStepSpec{SiteID: siteID, Root: st.ServedRoot, Checks: probes}, st)
	if err != nil {
		// 探测文件暂不可解析（如尚未发布内容）时降级为状态探测，如实说明。
		checks = nil
		for _, p := range probes {
			c := panelguard.SiteVerifyCheck{Domain: p.Domain, Path: p.Path, ExpectStatus: p.Status, ExpectLocation: p.Location, TLS: p.TLS}
			if c.Domain == "" {
				c.Domain = st.PrimaryDomain
			}
			if p.TLS {
				c.Port = 443
			} else {
				c.Port = 80
			}
			checks = append(checks, c)
		}
	}
	env, err := s.siteClient.Verify(ctx, siteID, checks)
	if err != nil {
		return nil, sitePluginErr("site-verify", err)
	}
	var data struct {
		OK      bool `json:"ok"`
		Results []struct {
			Domain   string `json:"domain"`
			Path     string `json:"path"`
			OK       bool   `json:"ok"`
			Failures []string `json:"failures"`
			Got      struct {
				Status int    `json:"status"`
				Error  string `json:"error"`
			} `json:"got"`
		} `json:"results"`
	}
	if err := panelguard.DecodeSiteData(env, &data); err != nil {
		return nil, siteErr("site_capability_unsupported", "site-verify returned an unreadable envelope: %v", err)
	}
	expected := map[string]int{}
	for _, p := range probes {
		expected[p.Domain+"|"+p.Path] = p.Status
	}
	result := &SiteVerifyResult{ServiceID: siteID, CheckedAt: time.Now().UTC(), Pass: data.OK}
	for _, r := range data.Results {
		contentMatch := true
		for _, f := range r.Failures {
			if f == "body_sha256" {
				contentMatch = false
			}
		}
		result.Results = append(result.Results, SiteProbeResult{
			Host: r.Domain, Path: r.Path,
			ExpectedStatus: expected[r.Domain+"|"+r.Path],
			ActualStatus:   r.Got.Status,
			ContentMatch:   contentMatch, Pass: r.OK,
			Detail: strings.Join(r.Failures, ","),
		})
	}
	// 探测通过即刷新 last_verified_at（只读面不改所有权与发布事实）。
	if data.OK {
		now := result.CheckedAt
		_ = s.mutateSite(siteID, func(cur *SiteState) error { cur.LastVerifiedAt = &now; return nil })
	}
	return result, nil
}
