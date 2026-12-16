package delivery

// 静态站点规划器：把签名交付里的 sites[] 推导成确定性步骤，混入交付计划。
//
// 纪律（cupbearer-static-sites.md §5/§7）：
//   - 站点规则独立于服务规则：无命中即阻断，绝不隐式授权；
//   - 所有权先于一切变更：foreign / 冲突 / 退役复用一律阻断，批准不能覆盖；
//   - 能力以插件 ping 声明为准：未知能力阻断（site_capability_unsupported）；
//   - grail 内容走 releases/<digest> 不可变目录 + current 指针原子改名；
//     producer 内容只读绑定，绝不复制/接管 producer 输出。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/manifest"
	"HA-Cupbearer/internal/orchestrator"
	"HA-Cupbearer/internal/panelguard"
)

// SiteStepSpec 是站点步骤的内部执行参数（参与计划摘要，不随契约视图下发）。
type SiteStepSpec struct {
	SiteID          string                  `json:"site_id"`
	Domain          string                  `json:"domain,omitempty"`
	Root            string                  `json:"root,omitempty"`
	Base            string                  `json:"base,omitempty"`
	ProducerBound   bool                    `json:"producer_bound,omitempty"`
	ResolveProducer string                  `json:"resolve_producer,omitempty"`
	Add             []string                `json:"add,omitempty"`
	Remove          []string                `json:"remove,omitempty"`
	Spec            map[string]any          `json:"spec,omitempty"`
	SpecDigest      string                  `json:"spec_digest,omitempty"`
	Artifact        *model.DeliveryArtifact `json:"artifact,omitempty"`
	Checks          []SiteProbe             `json:"checks,omitempty"`
	BackupDir       string                  `json:"backup_dir,omitempty"`
	HTTPToHTTPS     *bool                   `json:"http_to_https,omitempty"`
	PanelID         int64                   `json:"panel_id,omitempty"`
	ExpectedRoot    string                  `json:"expected_root,omitempty"`
	ExpectedDomains []string                `json:"expected_domains,omitempty"`
	TLSMode         string                  `json:"tls_mode,omitempty"`
	CertRef         string                  `json:"cert_ref,omitempty"`
}

// SiteProbe 是一条探测的内部表达（file 在执行时解析为 expect_sha256）。
type SiteProbe struct {
	Domain   string `json:"domain,omitempty"`
	Path     string `json:"path"`
	Status   int    `json:"status,omitempty"`
	File     string `json:"file,omitempty"`
	Location string `json:"location,omitempty"`
	TLS      bool   `json:"tls,omitempty"`
}

// siteInspectData 是插件 site-inspect 的解码形状（只取规划需要的事实）。
type siteInspectData struct {
	SiteID             string            `json:"site_id"`
	Registered         bool              `json:"registered"`
	Record             *sitePluginRecord `json:"record"`
	Retired            json.RawMessage   `json:"retired"`
	PendingIntent      json.RawMessage   `json:"pending_intent"`
	Blocked            json.RawMessage   `json:"blocked"`
	Panel              *sitePanelFacts   `json:"panel"`
	Vhosts             []siteVhostFacts  `json:"vhosts"`
	UnmanagedConflicts []string          `json:"unmanaged_conflicts"`
	OwnedBlock         bool              `json:"owned_block"`
}

type sitePluginRecord struct {
	SiteID        string `json:"site_id"`
	PanelID       int64  `json:"panel_id"`
	PanelName     string `json:"panel_name"`
	Root          string `json:"root"`
	ProducerBound bool   `json:"producer_bound"`
}

type sitePanelFacts struct {
	PanelID   int64    `json:"panel_id"`
	PanelName string   `json:"panel_name"`
	Docroot   string   `json:"docroot"`
	Domains   []string `json:"domains"`
}

type siteVhostFacts struct {
	Ports         []int    `json:"ports"`
	ServerName    string   `json:"server_name"`
	Aliases       []string `json:"aliases"`
	DocumentRoot  string   `json:"document_root"`
	AllowOverride []string `json:"allow_override"`
	Handlers      []string `json:"handlers"`
	SSL           bool     `json:"ssl"`
}

func rawPresent(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null"
}

// grail 内容布局：<install_root>/releases/<digest-hex> 不可变，
// <install_root>/current 是指向活动 release 的符号链接（面板 docroot）。
func siteServedRoot(base string) string  { return filepath.Join(base, "current") }
func siteReleasesDir(base string) string { return filepath.Join(base, "releases") }
func siteReleaseDir(base, digest string) string {
	return filepath.Join(siteReleasesDir(base), strings.TrimPrefix(digest, "sha256:"))
}

// siteCapabilityOp 把契约能力动词映射到插件操作名。
func siteCapabilityOp(verb string) string {
	switch verb {
	case "site_read":
		return "site-inspect"
	case "site_create", "site_adopt":
		return "site-create"
	case "site_bind":
		return "site-bind"
	case "site_configure":
		return "site-configure"
	case "site_certificate":
		return "site-cert"
	case "site_verify":
		return "site-verify"
	case "site_restore":
		return "site-restore"
	case "site_retire":
		return "site-remove"
	}
	return ""
}

// isSiteCapability 判断能力动词是否属于站点面（服务适配器不参与裁决）。
func isSiteCapability(verb string) bool { return strings.HasPrefix(verb, "site_") }

// siteStep 构造一个站点步骤。
func siteStep(name, action, siteID, check, detail string, spec *SiteStepSpec) Step {
	return Step{
		Name:         name,
		Action:       action,
		Target:       siteID,
		Check:        check,
		Detail:       detail,
		Rollbackable: true,
		Site:         spec,
	}
}

// siteBlock 构造一个站点阻断步骤（错误码进 detail_code，参数进 detail_params）。
func siteBlock(b *planBuilder, name, siteID, detail, code string, params map[string]any) {
	step := verifyStep(name, "verify", siteID, "", "site:ownership", detail)
	step.DetailCode = code
	step.DetailParams = params
	b.block(step)
}

// siteStatesSnapshot 在短锁内读出全部站点状态（推导在锁外进行）。
func (s *Service) siteStatesSnapshot() (map[string]*SiteState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list, err := s.sites.List()
	if err != nil {
		return nil, err
	}
	out := make(map[string]*SiteState, len(list))
	for _, st := range list {
		out[st.SiteID] = st
	}
	return out, nil
}

// registerSites 把交付里的站点声明登记进站点存储（发现即登记，先于计划）。
// 只创建/刷新绑定与期望快照；所有权与发布事实只能由执行写入。
func (s *Service) registerSites(rec *Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, site := range rec.Manifest.Sites {
		st, err := s.sites.Load(site.ServiceID)
		if err != nil {
			return err
		}
		if st == nil {
			st = &SiteState{
				SiteID:     site.ServiceID,
				Ownership:  "pending",
				State:      "pending",
				Generation: 0,
			}
		}
		st.Manager = site.Binding.Manager
		st.Server = site.Binding.Server
		st.ContentSource = site.ContentSource
		st.ProducerServiceID = site.ProducerServiceID
		st.InstallRoot = site.Binding.InstallRoot
		st.PrimaryDomain = site.Binding.PrimaryDomain
		st.Aliases = append([]string{}, site.Binding.Aliases...)
		st.TLSMode = site.Binding.TLS.Mode
		st.CertRef = site.Binding.TLS.CertRef
		st.Routing = site.Desired.Routing
		st.DeliveryID = rec.DeliveryID
		st.Desired = desiredFromSite(site)
		st.UpdatedAt = time.Now().UTC()
		if err := s.sites.Save(st); err != nil {
			return err
		}
	}
	return nil
}

// siteAggregateDecision 汇总站点策略结论（最严格者胜）。无命中 → wait
// 且计划阻断（site_policy_denied 在 addSiteSteps 落成步骤）。返回汇总
// 决策与命中的规则名。站点规则不进 policyVersion。
func (s *Service) siteAggregateDecision(rec *Record) (string, string) {
	rank := map[string]int{DecisionApply: 0, DecisionWait: 1, DecisionRegisterOnly: 2, DecisionReject: 3}
	best, bestRule := DecisionApply, ""
	for _, site := range rec.Manifest.Sites {
		decision, rule, allowed := s.sitePolicy.decide(sitePolicyInput{
			Environment:   rec.Environment,
			Issuer:        rec.Issuer,
			ServiceID:     site.ServiceID,
			Manager:       site.Binding.Manager,
			Server:        site.Binding.Server,
			Intent:        site.Binding.Intent,
			ContentSource: site.ContentSource,
		})
		if !allowed {
			return DecisionWait, ""
		}
		if rank[decision] > rank[best] {
			best, bestRule = decision, rule
		}
	}
	return best, bestRule
}

// moreRestrictive 报告 a 是否比 b 更严格（空决策最宽松）。
func moreRestrictive(a, b string) bool {
	rank := map[string]int{"": -1, DecisionApply: 0, DecisionWait: 1, DecisionRegisterOnly: 2, DecisionReject: 3}
	return rank[a] > rank[b]
}

// siteOrder 按站点间依赖排出确定性顺序（复用编排器拓扑排序）。
func siteOrder(m model.DeliveryManifest, b *planBuilder) []model.DeliverySite {
	syn := make([]*manifest.Manifest, 0, len(m.Sites))
	for _, site := range m.Sites {
		deps := make([]manifest.Dependency, 0, len(site.Desired.DependsOn))
		for _, dep := range site.Desired.DependsOn {
			deps = append(deps, manifest.Dependency{Project: dep, Kind: "required"})
		}
		syn = append(syn, &manifest.Manifest{Project: site.ServiceID, Facts: manifest.Facts{DependsOn: deps}})
	}
	order, err := orchestrator.Plan(syn, nil, "")
	if err != nil {
		siteBlock(b, "verify-site-topology", "", "site dependencies cannot be ordered: "+err.Error(),
			"delivery_capability_missing", map[string]any{"missing": []string{err.Error()}})
		order = make([]string, 0, len(m.Sites))
		for _, site := range m.Sites {
			order = append(order, site.ServiceID)
		}
		sort.Strings(order)
	}
	byID := make(map[string]model.DeliverySite, len(m.Sites))
	for _, site := range m.Sites {
		byID[site.ServiceID] = site
	}
	out := make([]model.DeliverySite, 0, len(order))
	for _, id := range order {
		if site, ok := byID[id]; ok {
			out = append(out, site)
		}
	}
	return out
}

// addSiteSteps 把交付里的全部站点落成有序步骤（在服务步骤之后：混合计划
// 里 producer 先部署，站点后配置）。无站点的交付不产生任何额外步骤，
// 旧计划字节不变。
func (s *Service) addSiteSteps(ctx context.Context, b *planBuilder, rec *Record, index *projectIndex) {
	m := rec.Manifest
	if len(m.Sites) == 0 {
		return
	}
	states, err := s.siteStatesSnapshot()
	if err != nil {
		siteBlock(b, "verify-site-state", "", "site ownership store is unavailable: "+err.Error(),
			"site_ownership_conflict", nil)
		return
	}
	var caps *panelguard.SiteCapabilities
	if s.siteClient == nil {
		for _, site := range m.Sites {
			siteBlock(b, "site-capabilities-"+site.ServiceID, site.ServiceID,
				"panelguard site client is not configured on this instance",
				"site_capability_unsupported",
				map[string]any{"site": site.ServiceID, "capability": "site", "provider": "ha_service_guard"})
		}
		return
	}
	caps, capsErr := s.siteClient.Capabilities(ctx)
	if capsErr != nil {
		for _, site := range m.Sites {
			siteBlock(b, "site-capabilities-"+site.ServiceID, site.ServiceID,
				"site capabilities could not be read from the panel guard: "+capsErr.Error(),
				"site_capability_unsupported",
				map[string]any{"site": site.ServiceID, "capability": "site", "provider": "ha_service_guard"})
		}
		return
	}
	// 交付声明的站点能力动词逐条对照插件声明（未知/未启用 → 阻断）。
	for _, verb := range m.Constraints.RequiredCapabilities {
		if !isSiteCapability(verb) {
			continue
		}
		op := siteCapabilityOp(verb)
		if op == "" || !caps.Enabled(op) {
			siteBlock(b, "verify-site-capability-"+verb, "",
				fmt.Sprintf("required capability %q is not enabled by the panel guard", verb),
				"site_capability_unsupported",
				map[string]any{"capability": verb, "provider": "ha_service_guard"})
		}
	}
	for _, site := range siteOrder(m, b) {
		s.addOneSiteSteps(ctx, b, rec, site, index, states[site.ServiceID], caps)
	}
}

// siteSpecFor 把期望状态渲染成插件 typed spec（与 apache.render_block 对齐）。
// SPA 的导航路由来自声明的 200 探测路径；表达不了的语义返回错误。
func siteSpecFor(site model.DeliverySite) (map[string]any, string, error) {
	spec := map[string]any{
		"index":   site.Desired.Index,
		"routing": site.Desired.Routing,
	}
	if len(site.Desired.Redirects) > 0 {
		redirects := make([]map[string]any, 0, len(site.Desired.Redirects))
		for _, r := range site.Desired.Redirects {
			if r.Status != 301 {
				return nil, "", fmt.Errorf("redirect %s -> %s declares status %d; the panel guard only expresses 301", r.From, r.To, r.Status)
			}
			redirects = append(redirects, map[string]any{"path": r.From, "target": r.To})
		}
		spec["redirects"] = redirects
	}
	if site.Desired.Routing == "spa" {
		routes := make([]string, 0)
		for _, p := range site.Desired.Probes {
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

// siteProbesFor 把期望探测 + 重定向落成内部探测清单。
func siteProbesFor(site model.DeliverySite) []SiteProbe {
	probes := make([]SiteProbe, 0, len(site.Desired.Probes)+len(site.Desired.Redirects)+1)
	for _, p := range site.Desired.Probes {
		probes = append(probes, SiteProbe{Domain: site.Binding.PrimaryDomain, Path: p.Path, Status: p.Status, File: p.File})
	}
	for _, r := range site.Desired.Redirects {
		probes = append(probes, SiteProbe{Domain: site.Binding.PrimaryDomain, Path: r.From, Status: r.Status, Location: r.To})
	}
	if site.Binding.TLS.Mode != "http" {
		probes = append(probes, SiteProbe{Domain: site.Binding.PrimaryDomain, Path: "/", Status: 200, TLS: true})
	}
	return probes
}

// siteRootFor 解析站点的服务根目录。grail：<install_root>/current；
// producer：producer 安装根 + 本地清单声明的 static_assets（只读绑定）。
// 返回 (root, resolveProducer, error)：resolveProducer 非空表示根目录要在
// producer 部署完成后于执行期解析（首次交付时本地产物清单尚不存在）。
func (s *Service) siteRootFor(site model.DeliverySite, m model.DeliveryManifest, index *projectIndex) (string, string, error) {
	if site.ContentSource == "grail" {
		return siteServedRoot(site.Binding.InstallRoot), "", nil
	}
	if index == nil {
		return "", "", fmt.Errorf("local project view is unavailable")
	}
	view, ok := index.byName[site.ProducerServiceID]
	if !ok {
		return "", "", fmt.Errorf("producer service %q has no local project", site.ProducerServiceID)
	}
	root := view.Root
	version := view.ActiveVersion
	for _, svc := range m.Services {
		if svc.ServiceID == site.ProducerServiceID {
			if svc.Desired.InstallRoot != "" {
				root = svc.Desired.InstallRoot
			}
			version = svc.Artifact.Version
		}
	}
	if root == "" {
		return "", "", fmt.Errorf("producer service %q has no install root", site.ProducerServiceID)
	}
	for _, v := range []string{version, view.ActiveVersion} {
		if v == "" {
			continue
		}
		pinned, err := s.engine.PinnedManifest(view.Project, v)
		if err != nil || pinned == nil || pinned.Facts.StaticSite == nil {
			continue
		}
		facts := pinned.Facts.StaticSite
		if facts.ServiceID != site.ServiceID || facts.ContentSource != "producer" {
			return "", "", fmt.Errorf("producer manifest static_site does not bind site %q", site.ServiceID)
		}
		return filepath.Join(root, pinned.Facts.StaticAssets), "", nil
	}
	// producer 将在本计划内部署：根目录在执行期（switch 之后）解析。
	for _, svc := range m.Services {
		if svc.ServiceID == site.ProducerServiceID {
			return "", site.ProducerServiceID, nil
		}
	}
	return "", "", fmt.Errorf("producer service %q has no deployed output for site %q", site.ProducerServiceID, site.ServiceID)
}

// sitePinArtifact 用既有产物解析核对 grail 站点产物钉死（签名链 + digest）。
func (s *Service) sitePinArtifact(ctx context.Context, site model.DeliverySite) (ResolvedArtifact, error) {
	art := site.Artifact
	syn := &manifest.Manifest{
		Project: site.ServiceID,
		Baremetal: manifest.Baremetal{Artifact: manifest.ArtifactSpec{
			Source: "grail",
			Grail: manifest.GrailSpec{
				BaseURL:  s.cfg.UpstreamBaseURL,
				Project:  art.Project,
				Channel:  art.Channel,
				Version:  art.Version,
				Platform: "static",
			},
		}},
	}
	return s.resolve(ctx, syn, s.creds)
}

// addOneSiteSteps 为一个站点生成核对与变更步骤。
func (s *Service) addOneSiteSteps(ctx context.Context, b *planBuilder, rec *Record, site model.DeliverySite, index *projectIndex, st *SiteState, caps *panelguard.SiteCapabilities) {
	id := site.ServiceID
	prefix := "site-" + id + "-"

	// 策略：无命中即阻断（批准不能覆盖策略拒绝）。
	decision, rule, allowed := s.sitePolicy.decide(sitePolicyInput{
		Environment:   rec.Environment,
		Issuer:        rec.Issuer,
		ServiceID:     id,
		Manager:       site.Binding.Manager,
		Server:        site.Binding.Server,
		Intent:        site.Binding.Intent,
		ContentSource: site.ContentSource,
	})
	if !allowed {
		siteBlock(b, prefix+"policy", id,
			fmt.Sprintf("no site policy rule authorizes site %q (intent %s)", id, site.Binding.Intent),
			"site_policy_denied", map[string]any{"site": id, "action": site.Binding.Intent, "rule": ""})
		return
	}
	_ = decision
	_ = rule

	// 只读核对：插件 inspect 是所有权与漂移判定的唯一事实来源。
	env, err := s.siteClient.Inspect(ctx, id)
	if err != nil {
		code := "site_capability_unsupported"
		if f, ok := err.(*panelguard.Failure); ok {
			code = f.Code
		}
		siteBlock(b, prefix+"inspect", id, "site inspect failed: "+err.Error(), code,
			map[string]any{"site": id, "capability": "site-inspect", "provider": "ha_service_guard"})
		return
	}
	var ins siteInspectData
	if err := panelguard.DecodeSiteData(env, &ins); err != nil {
		siteBlock(b, prefix+"inspect", id, "site inspect returned an unreadable envelope: "+err.Error(),
			"site_capability_unsupported", map[string]any{"site": id, "capability": "site-inspect", "provider": "ha_service_guard"})
		return
	}
	if rawPresent(ins.Blocked) {
		siteBlock(b, prefix+"blocked", id, "site is blocked after a failed recovery; manual restore is required",
			"site_recovery_failed", map[string]any{"site": id, "step": "site-inspect"})
		return
	}
	if rawPresent(ins.PendingIntent) {
		siteBlock(b, prefix+"busy", id, "site has an unfinished mutation intent; recover it before planning new changes",
			"site_busy", map[string]any{"site": id})
		return
	}
	if len(ins.UnmanagedConflicts) > 0 {
		siteBlock(b, prefix+"unmanaged", id,
			"unmanaged rewrite/proxy/handler directives present: "+strings.Join(ins.UnmanagedConflicts, "; "),
			"site_policy_denied", map[string]any{"site": id, "action": "configure", "rule": "unmanaged-conflicts"})
		return
	}

	root, resolveProducer, rootErr := s.siteRootFor(site, rec.Manifest, index)
	if rootErr != nil {
		siteBlock(b, prefix+"binding", id, rootErr.Error(),
			"site_binding_missing", map[string]any{"site": id, "source": site.ContentSource})
		return
	}

	// 所有权判定（退役意图单独走 remove 路径）。
	if site.Binding.Intent == "retire" {
		s.addSiteRetireSteps(b, site, st, &ins, prefix)
		return
	}
	if rawPresent(ins.Retired) {
		siteBlock(b, prefix+"ownership", id, "site id is retired and cannot be reused",
			"site_ownership_conflict", map[string]any{"site": id})
		return
	}
	ownership, conflict := siteOwnership(st, &ins, root)
	if conflict != "" {
		siteBlock(b, prefix+"ownership", id, conflict,
			"site_ownership_conflict", map[string]any{"site": id})
		return
	}

	inspectDetail := fmt.Sprintf("ownership=%s registered=%v panel_id=%d", ownership, ins.Registered, ins.PanelID())
	if ins.Panel != nil {
		inspectDetail += fmt.Sprintf(" docroot=%s domains=%v", ins.Panel.Docroot, ins.Panel.Domains)
	}
	inspectSpec := &SiteStepSpec{SiteID: id, Root: root, Base: site.Binding.InstallRoot, ProducerBound: site.ContentSource == "producer"}
	b.add(siteStep(prefix+"inspect", "site_inspect", id, "site:inspect", inspectDetail, inspectSpec))

	// typed spec 与探测（表达不了的语义在此阻断）。
	spec, specDigest, specErr := siteSpecFor(site)
	if specErr != nil {
		siteBlock(b, prefix+"spec", id, specErr.Error(),
			"site_capability_unsupported", map[string]any{"site": id, "capability": "site-configure", "provider": "ha_service_guard"})
		return
	}
	probes := siteProbesFor(site)

	// grail 产物钉死核对（签名链 + digest + size，复用既有解析）。
	var pinned ResolvedArtifact
	if site.ContentSource == "grail" {
		pinned, err = s.sitePinArtifact(ctx, site)
		if err != nil {
			siteBlock(b, prefix+"pin", id, "artifact pin could not be verified: "+err.Error(),
				"site_capability_unsupported", map[string]any{"site": id, "capability": "site-stage", "provider": "grail"})
			return
		}
		if pinned.Digest != site.Artifact.Digest {
			siteBlock(b, prefix+"pin", id,
				fmt.Sprintf("upstream artifact digest %s does not match delivery pin %s", pinned.Digest, site.Artifact.Digest),
				"site_capability_unsupported", map[string]any{"site": id, "capability": "site-stage", "provider": "grail"})
			return
		}
	}

	// 创建（仅 absent）：首次创建失败由插件隔离为 blocked，不自动物理删除。
	if ownership == "absent" {
		createSpec := &SiteStepSpec{
			SiteID: id, Domain: site.Binding.PrimaryDomain, Root: root,
			Base: site.Binding.InstallRoot, ProducerBound: site.ContentSource == "producer",
			ResolveProducer: resolveProducer,
		}
		step := siteStep(prefix+"create", "site_create", id, "site:create",
			fmt.Sprintf("create panel site %s root=%s producer_bound=%v", site.Binding.PrimaryDomain, orNone(root), createSpec.ProducerBound), createSpec)
		step.Rollbackable = false
		step.ManualRecovery = true
		b.add(step)
	}

	// grail 内容：stage（下载+校验+安全解压）与 activate（current 指针原子改名）。
	contentChanged := st == nil || st.ArtifactDigest != site.Artifact.Digest
	if site.ContentSource == "grail" && contentChanged {
		stageSpec := &SiteStepSpec{SiteID: id, Base: site.Binding.InstallRoot, Root: root, Artifact: site.Artifact}
		b.add(siteStep(prefix+"stage", "site_stage", id, "site:stage",
			fmt.Sprintf("stage %s/%s@%s (static, %s) into releases/", site.Artifact.Project, site.Artifact.Channel, site.Artifact.Version, site.Artifact.Digest), stageSpec))
		activateSpec := &SiteStepSpec{SiteID: id, Base: site.Binding.InstallRoot, Root: root, Artifact: site.Artifact}
		b.add(siteStep(prefix+"activate", "site_activate", id, "site:activate",
			fmt.Sprintf("atomically point current at releases/%s", strings.TrimPrefix(site.Artifact.Digest, "sha256:")), activateSpec))
	}

	// 域名绑定差异（主域名不可移除；观察到的主域名不同 → 所有权冲突已拦）。
	desired := append([]string{site.Binding.PrimaryDomain}, site.Binding.Aliases...)
	observed := ins.Domains()
	add, remove := domainDiff(desired, observed)
	if ownership == "absent" {
		add, remove = site.Binding.Aliases, nil
	}
	if len(add) > 0 || len(remove) > 0 {
		bindSpec := &SiteStepSpec{SiteID: id, Add: add, Remove: remove}
		b.add(siteStep(prefix+"bind", "site_bind", id, "site:bind",
			fmt.Sprintf("add=%v remove=%v", add, remove), bindSpec))
	}

	// typed 配置：spec digest 未变 → 不重写、不 reload。
	if st == nil || st.SpecDigest != specDigest || ownership == "absent" {
		confSpec := &SiteStepSpec{SiteID: id, Spec: spec, SpecDigest: specDigest}
		b.add(siteStep(prefix+"configure", "site_configure", id, "site:configure",
			fmt.Sprintf("routing=%s index=%s redirects=%d", site.Desired.Routing, site.Desired.Index, len(site.Desired.Redirects)), confSpec))
	}

	// TLS：uploaded 必须已经由证书端点安装（交付不携带 PEM）；existing 只核对。
	switch site.Binding.TLS.Mode {
	case "uploaded":
		if st == nil || st.CertSHA256 == "" {
			siteBlock(b, prefix+"tls", id,
				"tls mode uploaded requires a certificate installed via the certificate endpoint before apply",
				"site_tls_invalid", map[string]any{"site": id})
			return
		}
	case "existing":
		if ins.Panel == nil || !ins.HasSSL() {
			siteBlock(b, prefix+"tls", id,
				"tls mode existing requires the panel site to already serve HTTPS",
				"site_tls_invalid", map[string]any{"site": id})
			return
		}
	}

	// 终验：插件只读探活（域名/路径/状态/内容摘要）。
	verifySpec := &SiteStepSpec{SiteID: id, Root: root, Base: site.Binding.InstallRoot, Checks: probes, ProducerBound: site.ContentSource == "producer"}
	b.add(siteStep(prefix+"verify", "site_verify", id, "site:verify",
		fmt.Sprintf("%d probes against %s", len(probes), site.Binding.PrimaryDomain), verifySpec))
}

// addSiteRetireSteps 为退役意图生成步骤：复核所有权 → 受控删除（插件要求
// retirement 审批证据）→ 只读复核缺席。退役永远需要人工批准（disposition）。
func (s *Service) addSiteRetireSteps(b *planBuilder, site model.DeliverySite, st *SiteState, ins *siteInspectData, prefix string) {
	id := site.ServiceID
	if rawPresent(ins.Retired) && !ins.Registered {
		b.add(siteStep(prefix+"retire-replay", "site_verify", id, "site:retire-verify",
			"site is already retired; replay only re-checks absence", &SiteStepSpec{SiteID: id}))
		return
	}
	if st == nil || st.Ownership != "owned" || !ins.Registered || ins.Panel == nil {
		siteBlock(b, prefix+"ownership", id,
			"retire requires a site owned by this instance with a matching panel registration",
			"site_removal_unsafe", map[string]any{"site": id})
		return
	}
	if st.PanelID != 0 && ins.Panel.PanelID != st.PanelID {
		siteBlock(b, prefix+"ownership", id, "panel registration drifted since ownership was recorded",
			"site_ownership_conflict", map[string]any{"site": id})
		return
	}
	retireSpec := &SiteStepSpec{SiteID: id, PanelID: ins.Panel.PanelID, ExpectedRoot: ins.Panel.Docroot, ExpectedDomains: ins.Panel.Domains}
	step := siteStep(prefix+"retire", "site_retire", id, "site:remove",
		fmt.Sprintf("retire panel site %s (panel_id=%d); content and producer output are preserved by the guard", ins.Panel.PanelName, ins.Panel.PanelID), retireSpec)
	step.Rollbackable = false
	step.ManualRecovery = true
	step.Downtime = true
	b.add(step)
	b.add(siteStep(prefix+"retire-verify", "site_verify", id, "site:retire-verify",
		"re-check panel absence and retirement marker", &SiteStepSpec{SiteID: id}))
}

// siteOwnership 依据本地登记 + 插件事实判定所有权。返回 (ownership, conflict)；
// conflict 非空即阻断（批准不能覆盖）。
func siteOwnership(st *SiteState, ins *siteInspectData, root string) (string, string) {
	if ins.Registered {
		if st == nil || st.Ownership != "owned" {
			return "", "the panel guard has a registration but this instance never established ownership; adopt explicitly instead of deploying"
		}
		if ins.Record == nil || ins.Panel == nil {
			return "", "ownership record exists but the panel registration is gone; inspect manually before any change"
		}
		if st.PanelID != 0 && ins.Panel.PanelID != st.PanelID {
			return "", fmt.Sprintf("panel id drifted: recorded %d, observed %d", st.PanelID, ins.Panel.PanelID)
		}
		if root != "" && ins.Record.Root != root {
			return "", fmt.Sprintf("docroot drifted: recorded %s, observed %s", root, ins.Record.Root)
		}
		if st.PrimaryDomain != "" && ins.Record.PanelName != st.PrimaryDomain {
			return "", fmt.Sprintf("primary domain drifted: recorded %s, observed %s", st.PrimaryDomain, ins.Record.PanelName)
		}
		return "owned", ""
	}
	if st != nil && st.Ownership == "owned" {
		return "", "this instance recorded ownership but the panel guard registration is missing; inspect manually"
	}
	if st != nil && st.Retired {
		return "", "site id is retired and cannot be reused"
	}
	return "absent", ""
}

func (ins *siteInspectData) PanelID() int64 {
	if ins.Panel != nil {
		return ins.Panel.PanelID
	}
	return 0
}

func (ins *siteInspectData) Domains() []string {
	if ins.Panel != nil {
		return append([]string{}, ins.Panel.Domains...)
	}
	return nil
}

func (ins *siteInspectData) HasSSL() bool {
	for _, v := range ins.Vhosts {
		if v.SSL {
			return true
		}
	}
	return false
}

// runSiteStep 是站点步骤的执行入口（完整执行器见 site_apply.go）。
func (s *Service) runSiteStep(_ context.Context, step Step, stepID string) ExecutionStep {
	return ExecutionStep{
		ID:         stepID,
		Name:       step.Name,
		Detail:     "site executor is not available on this instance",
		DetailCode: "site_capability_unsupported",
	}
}

// domainDiff 计算期望域名集相对观察域名集的增删（主域名永不删除）。
func domainDiff(desired, observed []string) (add, remove []string) {
	want := map[string]bool{}
	for _, d := range desired {
		want[d] = true
	}
	have := map[string]bool{}
	for _, d := range observed {
		have[d] = true
	}
	for _, d := range desired {
		if !have[d] {
			add = append(add, d)
		}
	}
	for _, d := range observed {
		if !want[d] && d != desired[0] {
			remove = append(remove, d)
		}
	}
	sort.Strings(add)
	sort.Strings(remove)
	return add, remove
}
