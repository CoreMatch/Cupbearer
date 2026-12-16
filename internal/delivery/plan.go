package delivery

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/manifest"
	"HA-Cupbearer/internal/orchestrator"
)

// projectIndex 是本地项目视图的索引（按项目名 / 安装根 / 面板项目名）。
type projectIndex struct {
	byName  map[string]orchestrator.ProjectView
	byRoot  map[string][]orchestrator.ProjectView
	byPanel map[string][]orchestrator.ProjectView
}

func newProjectIndex(views []orchestrator.ProjectView) *projectIndex {
	idx := &projectIndex{
		byName:  make(map[string]orchestrator.ProjectView, len(views)),
		byRoot:  map[string][]orchestrator.ProjectView{},
		byPanel: map[string][]orchestrator.ProjectView{},
	}
	for _, view := range views {
		idx.byName[view.Project] = view
		if view.Root != "" {
			idx.byRoot[view.Root] = append(idx.byRoot[view.Root], view)
		}
		if view.PanelProject != "" {
			idx.byPanel[view.PanelProject] = append(idx.byPanel[view.PanelProject], view)
		}
	}
	return idx
}

// resolve 把交付里的一个服务解析到本地项目。解析顺序确定：同名项目 →
// 安装根唯一命中 → 面板项目名唯一命中。返回空 reason 即解析成功。
func (idx *projectIndex) resolve(svc model.DeliveryService) (orchestrator.ProjectView, string) {
	if view, ok := idx.byName[svc.ServiceID]; ok {
		return view, ""
	}
	if root := svc.Desired.InstallRoot; root != "" {
		if hits := idx.byRoot[root]; len(hits) == 1 {
			return hits[0], ""
		} else if len(hits) > 1 {
			return orchestrator.ProjectView{}, fmt.Sprintf("install root %s is claimed by %d local projects (%s)",
				root, len(hits), joinProjects(hits))
		}
	}
	if panel := svc.PanelName; panel != "" {
		if hits := idx.byPanel[panel]; len(hits) == 1 {
			return hits[0], ""
		} else if len(hits) > 1 {
			return orchestrator.ProjectView{}, fmt.Sprintf("panel project %s is claimed by %d local projects (%s)",
				panel, len(hits), joinProjects(hits))
		}
	}
	return orchestrator.ProjectView{}, fmt.Sprintf("service %q has no local project (looked up by service_id, install_root %q and panel project %q)",
		svc.ServiceID, svc.Desired.InstallRoot, svc.PanelName)
}

func joinProjects(views []orchestrator.ProjectView) string {
	names := make([]string, 0, len(views))
	for _, view := range views {
		names = append(names, view.Project)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// planBuilder 累积有序步骤与阻断项。
type planBuilder struct {
	plan *Plan
}

func (b *planBuilder) add(step Step) { b.plan.Steps = append(b.plan.Steps, step) }

func (b *planBuilder) block(step Step) {
	b.plan.Steps = append(b.plan.Steps, step)
	b.plan.Blockers = append(b.plan.Blockers, step.Name+": "+step.Detail)
}

// verifyStep 构造一个只读核对步骤（不改状态）。
func verifyStep(name, action, target, project, check, detail string) Step {
	return Step{
		Name:         name,
		Action:       action,
		Target:       target,
		Project:      project,
		Check:        check,
		Detail:       detail,
		Rollbackable: true,
	}
}

// derivePlan 推导一条交付的执行计划：读实际状态 + 基线 → 核对产物、端口、
// 依赖、面板归属与适配器能力 → 给出有序步骤。同一输入必然产出同一计划与
// 同一 plan_digest；适配器表达不了或前置条件不成立的条目记为阻断项。
//
// 本函数不取 s.mu、也不碰 s.store：唯一的磁盘证据（baseline）由调用方在短
// 锁内快照好传进来（见 baselineSnapshot）。其余输入都是只读的：rec 是调用
// 方从盘上读出的私有对象（Store.Load 每次反序列化新副本，别处改不到），
// engine 侧 Projects / PinnedManifest / PreflightDeploy / AdapterCapabilities
// 全是「每次重新读盘 + 发只读请求」的投影，自身带锁或不持有可变状态，
// s.policy 构造后只读。因此推导（含大量网络往返）必须在 s.mu 之外进行——
// 持锁推导会把所有 HTTP 端点串成排队风暴。
func (s *Service) derivePlan(ctx context.Context, rec *Record, baseline Baseline) (*Plan, error) {
	plan := &Plan{
		Baseline:       baseline.label(),
		PolicyVersion:  s.policy.Version(),
		CreatedAt:      time.Now(),
		DeliveryDigest: rec.Digest,
	}
	b := &planBuilder{plan: plan}
	m := rec.Manifest

	var index *projectIndex
	views, viewErr := s.engine.Projects()
	if viewErr != nil {
		b.block(verifyStep("verify-manifests", "verify", "", "", "manifests",
			"local manifests are unavailable: "+viewErr.Error()))
	} else {
		index = newProjectIndex(views)
	}

	// 交付内的依赖拓扑（复用编排器的拓扑排序）。
	order := serviceOrder(m, index, b)

	s.addCapabilityStep(b, m)

	// 一次前置检查覆盖交付内全部目标（钉死目标版本），其结论逐条落成步骤。
	report, reportErr := s.preflight(ctx, m, index, order)

	if index != nil {
		if reportErr != nil {
			b.block(verifyStep("verify-preflight", "verify", "", "", "preflight",
				"preflight could not run: "+reportErr.Error()))
		} else if report != nil {
			s.addGlobalPreflightSteps(b, report)
		}
		for _, svc := range order {
			s.addServiceSteps(ctx, b, m, svc, index, report)
		}
	}
	s.addMigrationSteps(b, m, index)
	// 站点步骤在服务步骤之后：混合计划里 producer 先部署、站点后配置。
	s.addSiteSteps(ctx, b, rec, index)

	digest, err := computePlanDigest(plan.DeliveryDigest, plan.Baseline, plan.PolicyVersion, plan.Steps)
	if err != nil {
		return nil, err
	}
	plan.PlanDigest = digest
	return plan, nil
}

// serviceOrder 按交付内声明的依赖排出确定性执行顺序。
func serviceOrder(m model.DeliveryManifest, index *projectIndex, b *planBuilder) []model.DeliveryService {
	syn := make([]*manifest.Manifest, 0, len(m.Services))
	for _, svc := range m.Services {
		group := ""
		if index != nil {
			if view, reason := index.resolve(svc); reason == "" {
				group = view.Group
			}
		}
		deps := make([]manifest.Dependency, 0, len(svc.Desired.DependsOn))
		for _, dep := range svc.Desired.DependsOn {
			deps = append(deps, manifest.Dependency{Project: dep, Kind: "required"})
		}
		syn = append(syn, &manifest.Manifest{
			Project: svc.ServiceID,
			Group:   group,
			Facts:   manifest.Facts{DependsOn: deps},
		})
	}
	order, err := orchestrator.Plan(syn, nil, "")
	if err != nil {
		b.block(verifyStep("verify-topology", "topology", "", "", "topology",
			"delivery dependencies cannot be ordered: "+err.Error()))
		order = make([]string, 0, len(m.Services))
		for _, svc := range m.Services {
			order = append(order, svc.ServiceID)
		}
		sort.Strings(order)
	}
	byID := make(map[string]model.DeliveryService, len(m.Services))
	for _, svc := range m.Services {
		byID[svc.ServiceID] = svc
	}
	out := make([]model.DeliveryService, 0, len(order))
	for _, id := range order {
		if svc, ok := byID[id]; ok {
			out = append(out, svc)
		}
	}
	return out
}

// addCapabilityStep 核对交付要求的动作是否被本机适配器支持（声明只反映
// 现有客户端真实能力）。
func (s *Service) addCapabilityStep(b *planBuilder, m model.DeliveryManifest) {
	caps := map[string]orchestrator.AdapterCapability{}
	for _, cap := range s.engine.AdapterCapabilities() {
		caps[cap.Manager] = cap
	}
	// 站点能力动词由站点规划器对照插件声明裁决，服务适配器不参与。
	var required []string
	for _, action := range m.Constraints.RequiredCapabilities {
		if !isSiteCapability(action) {
			required = append(required, action)
		}
	}
	var missing []string
	for _, svc := range m.Services {
		cap, known := caps[svc.Desired.Manager]
		if !known || !cap.Available {
			missing = append(missing, fmt.Sprintf("service %s: manager %q has no available adapter on this instance",
				svc.ServiceID, svc.Desired.Manager))
			continue
		}
		for _, action := range required {
			if !cap.Supports(action) {
				missing = append(missing, fmt.Sprintf("service %s: adapter %s cannot %q",
					svc.ServiceID, cap.Manager, action))
			}
		}
	}
	detail := fmt.Sprintf("required capabilities %v checked against the declared adapters (tinyvisor, aapanel)", required)
	if len(required) == 0 {
		detail = "delivery declares no required capabilities; adapters: tinyvisor, aapanel"
	}
	step := verifyStep("verify-capabilities", "verify", "", "", "capabilities", detail)
	if len(missing) > 0 {
		step.Detail = strings.Join(missing, "; ")
		step.DetailCode = "delivery_capability_missing"
		step.DetailParams = map[string]any{"missing": missing}
		step.Rollbackable = true
		b.block(step)
		return
	}
	b.add(step)
}

// preflight 对交付内的全部本地目标跑一次前置检查（钉死目标版本）。
func (s *Service) preflight(ctx context.Context, m model.DeliveryManifest, index *projectIndex, order []model.DeliveryService) (*orchestrator.PreflightReport, error) {
	if index == nil {
		return nil, nil
	}
	var projects []string
	targets := map[string]string{}
	for _, svc := range order {
		view, reason := index.resolve(svc)
		if reason != "" {
			continue
		}
		if _, seen := targets[view.Project]; seen {
			continue
		}
		projects = append(projects, view.Project)
		targets[view.Project] = svc.Artifact.Version
	}
	if len(projects) == 0 {
		return nil, nil
	}
	return s.engine.PreflightDeploy(ctx, projects, "", targets)
}

// addGlobalPreflightSteps 把全局检查（无项目归属，如 tinyvisor / 面板守卫）
// 逐条落成步骤。
func (s *Service) addGlobalPreflightSteps(b *planBuilder, report *orchestrator.PreflightReport) {
	for _, res := range report.Results {
		if res.Project != "" {
			continue
		}
		step := Step{
			Name:           "preflight-" + res.Name,
			Action:         "verify",
			Check:          "preflight",
			Detail:         res.Detail,
			DetailCode:     res.DetailCode,
			DetailParams:   res.DetailParams,
			Rollbackable:   true,
			ManualRecovery: false,
		}
		if res.OK {
			b.add(step)
			continue
		}
		b.block(step)
	}
}

// addServiceSteps 为一个服务生成读取、核对与变更步骤。
func (s *Service) addServiceSteps(ctx context.Context, b *planBuilder, m model.DeliveryManifest, svc model.DeliveryService, index *projectIndex, report *orchestrator.PreflightReport) {
	view, reason := index.resolve(svc)
	read := verifyStep("read-"+svc.ServiceID, "read", svc.ServiceID, view.Project, "read", "")
	if reason != "" {
		read.Detail = reason
		read.DetailCode = "delivery_service_unresolved"
		read.DetailParams = map[string]any{"service_id": svc.ServiceID}
		b.block(read)
		return
	}
	read.Detail = fmt.Sprintf("project %s: manager=%s runtime=%s root=%s active version=%s panel project=%s",
		view.Project, view.Manager, view.Runtime, view.Root, orNone(view.ActiveVersion), orNone(view.PanelProject))
	b.add(read)

	s.addDeliveryDependencyStep(b, m, svc, index)
	s.addDesiredStateStep(b, svc, view)
	s.addArtifactPinStep(ctx, b, svc, view)
	if report != nil {
		s.addProjectPreflightSteps(b, svc, view, report)
	}

	action := "modify"
	rollbackable := true
	manualRecovery := false
	if view.ActiveVersion == "" {
		action = "create"
		rollbackable = false
		manualRecovery = true
	}
	switchStep := Step{
		Name:    "switch-" + svc.ServiceID,
		Action:  action,
		Target:  svc.ServiceID,
		Project: view.Project,
		Version: svc.Artifact.Version,
		Check:   "deploy",
		Detail: fmt.Sprintf("current: %s -> %s (artifact %s/%s@%s %s, pinned by delivery %s)",
			orNone(view.ActiveVersion), svc.Artifact.Version, svc.Artifact.Project, svc.Artifact.Channel,
			svc.Artifact.Version, shortDigest(svc.Artifact.Digest), m.DeliveryID),
		Rollbackable:   rollbackable,
		Downtime:       true,
		ManualRecovery: manualRecovery,
	}
	b.add(switchStep)

	health := svc.Desired.Health
	healthStep := verifyStep("verify-health-"+svc.ServiceID, "verify", svc.ServiceID, view.Project, "deploy-verify",
		fmt.Sprintf("health %s %s expect status %d; verified by the deployment pipeline after the switch (health + smoke)",
			orNone(health.Kind), orNone(health.Target), health.ExpectStatus))
	healthStep.Version = svc.Artifact.Version
	b.add(healthStep)
}

// addDeliveryDependencyStep 核对交付声明的依赖：必须在本次交付内，或在本地
// 清单里解析得到（只读存在性；可达性由前置检查覆盖）。
func (s *Service) addDeliveryDependencyStep(b *planBuilder, m model.DeliveryManifest, svc model.DeliveryService, index *projectIndex) {
	inDelivery := map[string]bool{}
	for _, other := range m.Services {
		inDelivery[other.ServiceID] = true
	}
	var missing []string
	for _, dep := range svc.Desired.DependsOn {
		if inDelivery[dep] {
			continue
		}
		if _, ok := index.byName[dep]; ok {
			continue
		}
		missing = append(missing, dep)
	}
	detail := fmt.Sprintf("declared dependencies %v are carried by this delivery or present locally", svc.Desired.DependsOn)
	if len(svc.Desired.DependsOn) == 0 {
		detail = "no declared dependencies"
	}
	step := verifyStep("verify-dependencies-"+svc.ServiceID, "verify", svc.ServiceID, "", "dependencies", detail)
	if len(missing) > 0 {
		step.Detail = fmt.Sprintf("declared dependencies %v are neither in this delivery nor in the local manifests", missing)
		step.DetailCode = "delivery_dependency_missing"
		step.DetailParams = map[string]any{"missing": missing}
		b.block(step)
		return
	}
	b.add(step)
}

// addDesiredStateStep 比对交付希望的状态与本地清单/上下文：适配器表达不了
// 的差异（安装根、二进制名、端口、健康面、管理器、域名）一律记为阻断项。
func (s *Service) addDesiredStateStep(b *planBuilder, svc model.DeliveryService, view orchestrator.ProjectView) {
	var diffs []string
	if want, got := svc.Desired.Manager, view.Manager; want != "" && want != got {
		diffs = append(diffs, fmt.Sprintf("manager %s -> %s", got, want))
	}
	if want, got := svc.Desired.InstallRoot, view.Root; want != "" && want != got {
		diffs = append(diffs, fmt.Sprintf("install root %s -> %s", got, want))
	}
	if want, got := svc.Desired.BinaryName, view.BinaryName; want != "" && want != got {
		diffs = append(diffs, fmt.Sprintf("binary name %s -> %s", got, want))
	}
	for _, want := range svc.Desired.Ports {
		got, ok := portByName(view.Ports, want.Name)
		if !ok {
			diffs = append(diffs, fmt.Sprintf("port %s is not declared locally", want.Name))
			continue
		}
		if got != want.Port {
			diffs = append(diffs, fmt.Sprintf("port %s %d -> %d", want.Name, got, want.Port))
		}
	}
	if want, got := svc.Desired.Health.Kind, healthKind(view); want != "" && want != got {
		diffs = append(diffs, fmt.Sprintf("health kind %s -> %s", orNone(got), want))
	}
	if want := svc.Desired.Health.ExpectStatus; want != 0 && view.Health.HTTP != nil && want != view.Health.HTTP.ExpectStatus {
		diffs = append(diffs, fmt.Sprintf("health expect status %d -> %d", view.Health.HTTP.ExpectStatus, want))
	}
	for _, domain := range svc.Desired.Domains {
		if !containsString(view.PanelDomains, domain) {
			diffs = append(diffs, fmt.Sprintf("domain %s is not wired locally", domain))
		}
	}

	name := "verify-topology-" + svc.ServiceID
	if len(diffs) == 0 {
		b.add(verifyStep(name, "verify", svc.ServiceID, view.Project, "desired-state",
			"desired state matches the local manifest and deployment context"))
		return
	}
	step := verifyStep(name, "topology", svc.ServiceID, view.Project, "topology",
		"the adapter cannot express this topology change: "+strings.Join(diffs, "; "))
	step.DetailCode = "delivery_topology_unsupported"
	step.DetailParams = map[string]any{"diffs": diffs}
	step.Rollbackable = false
	step.Downtime = true
	step.ManualRecovery = true
	b.block(step)
}

func portByName(ports []manifest.Port, name string) (int, bool) {
	for _, p := range ports {
		if p.Name == name {
			return p.Port, true
		}
	}
	return 0, false
}

func healthKind(view orchestrator.ProjectView) string {
	if view.Health.HTTP != nil {
		return "http"
	}
	return ""
}

func containsString(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

// addArtifactPinStep 核对交付钉住的产物在上游可解析且与声明的摘要一致。
// 契约 0.4.0 多产物：附属条目（artifacts[1:]）各自成一步，主单元沿用既有
// 步骤名与文案，只声明单产物的计划逐字节不变。
func (s *Service) addArtifactPinStep(ctx context.Context, b *planBuilder, svc model.DeliveryService, view orchestrator.ProjectView) {
	refs := deliveryArtifactRefs(svc)
	pinned, err := s.engine.PinnedManifest(view.Project, svc.Artifact.Version)
	for i, ref := range refs {
		name := "verify-artifact-" + svc.ServiceID
		if i > 0 {
			name = fmt.Sprintf("%s[%d]", name, i)
		}
		step := verifyStep(name, "verify", svc.ServiceID, view.Project, "artifact", "")
		step.Version = ref.Version
		detail, ok := s.verifyArtifactPin(ctx, svc, view, ref, i, pinned, err)
		step.Detail = detail
		if !ok {
			step.DetailCode = "delivery_artifact_unavailable"
			b.block(step)
			continue
		}
		b.add(step)
	}
}

// deliveryArtifactRefs 列出交付在册的产物声明，下标即本地清单
// baremetal.artifacts[] 的位次：0 恒取 required 的 artifact（契约规定
// artifacts[0] 逐字镜像它，不重复成步），附属条目按声明顺序取 artifacts[1:]。
func deliveryArtifactRefs(svc model.DeliveryService) []model.DeliveryArtifact {
	refs := []model.DeliveryArtifact{svc.Artifact}
	if len(svc.Artifacts) > 1 {
		refs = append(refs, svc.Artifacts[1:]...)
	}
	return refs
}

// verifyArtifactPin 在计划期核对交付钉住的某一条产物：目标版本必须是引擎接受的
// 部署目标，本地清单同位次的 Grail 声明须与交付一致，上游解析出的字节摘要须与
// 交付声明的摘要逐字相同。pos 是该条目在交付声明序列里的位次；pinned 是引擎
// 接受的目标版本清单（同一服务的各条产物共用），err 是取清单本身的失败。
func (s *Service) verifyArtifactPin(ctx context.Context, svc model.DeliveryService, view orchestrator.ProjectView, ref model.DeliveryArtifact, pos int, pinned *manifest.Manifest, pinErr error) (string, bool) {
	if pinErr != nil {
		return fmt.Sprintf("version %q is not a deployable target for project %s: %v", svc.Artifact.Version, view.Project, pinErr), false
	}
	declared := pinned.Baremetal.ArtifactRefs()
	if pos >= len(declared) {
		return fmt.Sprintf("project %s declares %d artifact(s), the delivery pins %d: baremetal.artifacts[%d] is missing locally",
			view.Project, len(declared), len(deliveryArtifactRefs(svc)), pos), false
	}
	art := declared[pos]
	target := pinned
	if pos > 0 {
		// 附属单元按自身声明解析上游：清单副本把该条目当主链路走一遍既有解析。
		name := art.StageName()
		if name == "" {
			return fmt.Sprintf("project %s declares companion artifact %s/%s with no deployable file name (set baremetal.artifacts[%d].unit)",
				view.Project, ref.Project, ref.Channel, pos), false
		}
		target = pinned.ForArtifactUnit(art, name)
	}
	if art.Source != "grail" {
		return fmt.Sprintf("project %s takes artifacts from %s; the delivery pins a Grail artifact %s/%s",
			view.Project, art.Source, ref.Project, ref.Channel), false
	}
	if art.Grail.Project != ref.Project {
		return fmt.Sprintf("project %s resolves Grail project %q, the delivery pins %q",
			view.Project, art.Grail.Project, ref.Project), false
	}
	if art.Grail.Channel != ref.Channel {
		return fmt.Sprintf("project %s resolves Grail channel %q, the delivery pins %q",
			view.Project, art.Grail.Channel, ref.Channel), false
	}
	if platform := target.EffectiveGrailPlatform(); platform != ref.Platform && ref.Platform != "" {
		return fmt.Sprintf("project %s resolves platform %q, the delivery pins %q",
			view.Project, platform, ref.Platform), false
	}
	resolved, err := s.resolve(ctx, target, s.creds)
	if err != nil {
		return fmt.Sprintf("artifact %s/%s@%s is not resolvable from the upstream: %v",
			ref.Project, ref.Channel, ref.Version, err), false
	}
	if resolved.Digest != ref.Digest {
		return fmt.Sprintf("upstream resolves %s for %s/%s@%s, the delivery pins %s",
			resolved.Digest, ref.Project, ref.Channel, ref.Version, ref.Digest), false
	}
	if ref.Resource != "" && resolved.Resource != ref.Resource {
		return fmt.Sprintf("upstream resolves resource %q, the delivery pins %q", resolved.Resource, ref.Resource), false
	}
	if ref.Size != 0 && resolved.Size != ref.Size {
		return fmt.Sprintf("upstream resolves %d bytes, the delivery pins %d", resolved.Size, ref.Size), false
	}
	return fmt.Sprintf("artifact %s/%s@%s resolves from the upstream with digest %s (signature chain verified)",
		ref.Project, ref.Channel, ref.Version, ref.Digest), true
}

// addProjectPreflightSteps 把某个项目的前置检查结论逐条落成步骤：OK 与
// warning 都是非阻断步骤（warning 的 Detail 加 "warning: " 前缀留痕），只有
// blocker 或未分级的失败才记为 plan blocker。
func (s *Service) addProjectPreflightSteps(b *planBuilder, svc model.DeliveryService, view orchestrator.ProjectView, report *orchestrator.PreflightReport) {
	counters := map[string]int{}
	for _, res := range report.Results {
		if res.Project != view.Project {
			continue
		}
		counters[res.Name]++
		name := "preflight-" + res.Name
		if counters[res.Name] > 1 {
			name = fmt.Sprintf("preflight-%s[%d]", res.Name, counters[res.Name])
		}
		step := Step{
			Name:         name,
			Action:       "verify",
			Target:       svc.ServiceID,
			Project:      view.Project,
			Version:      svc.Artifact.Version,
			Check:        "preflight",
			Detail:       res.Detail,
			DetailCode:   res.DetailCode,
			DetailParams: res.DetailParams,
			Rollbackable: true,
		}
		if res.OK {
			b.add(step)
			continue
		}
		if res.Level == orchestrator.LevelWarning {
			// warning 是提醒不是阻断（如编排器自身的 self-update）：照样进计划留痕，
			// 但不记 blocker，否则这类交付被永久堵死在 pending。
			step.Detail = "warning: " + res.Detail
			b.add(step)
			continue
		}
		// LevelBlocker 或未分级维持原语义：宁可拦下也不静默放行。
		b.block(step)
	}
}

// addMigrationSteps 把交付隐含的迁移声明落成显式步骤：退役与数据清理各自
// 独立，绝不并进版本切换；适配器没有对应能力的条目一律阻断。
func (s *Service) addMigrationSteps(b *planBuilder, m model.DeliveryManifest, index *projectIndex) {
	caps := map[string]orchestrator.AdapterCapability{}
	for _, cap := range s.engine.AdapterCapabilities() {
		caps[cap.Manager] = cap
	}
	for i, mig := range m.Migrations {
		kind := mig.Kind
		switch kind {
		case "retire":
			for _, id := range mig.From {
				s.addRetireStep(b, i, id, mig, index, caps)
			}
		case "rename", "split", "merge":
			step := verifyStep(fmt.Sprintf("migration-%d-%s", i+1, kind), "topology", firstOf(mig.From, mig.To), "", "topology",
				fmt.Sprintf("the orchestrator has no topology adapter for a %s migration (from %v to %v); the apply refuses instead of half-doing it",
					kind, mig.From, mig.To))
			step.DetailCode = "delivery_migration_unsupported"
			step.DetailParams = map[string]any{"kind": kind, "from": mig.From, "to": mig.To}
			step.Rollbackable = false
			step.Downtime = true
			step.ManualRecovery = true
			b.block(step)
		default:
			step := verifyStep(fmt.Sprintf("migration-%d-%s", i+1, orNone(kind)), "topology", firstOf(mig.From, mig.To), "", "topology",
				fmt.Sprintf("unknown migration kind %q; the adapter cannot execute it", kind))
			step.DetailCode = "delivery_migration_unknown_kind"
			step.Rollbackable = false
			step.ManualRecovery = true
			b.block(step)
		}
		if handling := strings.TrimSpace(mig.DataHandling); handling != "" && !strings.EqualFold(handling, "none") {
			step := verifyStep(fmt.Sprintf("data-cleanup-%d", i+1), "data", firstOf(mig.From, mig.To), "", "data",
				fmt.Sprintf("data handling %q is a separately authorized action; apply never bundles it into a version switch (cutover: %v, recovery: %s)",
					handling, mig.Cutover, orNone(mig.Recovery)))
			step.DetailCode = "delivery_data_cleanup_separate"
			step.DetailParams = map[string]any{"data_handling": handling, "recovery": mig.Recovery}
			step.Rollbackable = false
			step.Data = true
			step.ManualRecovery = true
			b.block(step)
		}
	}
}

// addRetireStep 生成一个显式退役步骤（面板项目删除的唯一入口）。
func (s *Service) addRetireStep(b *planBuilder, i int, serviceID string, mig model.MigrationIntent, index *projectIndex, caps map[string]orchestrator.AdapterCapability) {
	name := fmt.Sprintf("retire-%s", serviceID)
	step := Step{
		Name:           name,
		Action:         "retire",
		Target:         serviceID,
		Check:          "retire",
		Rollbackable:   false,
		Downtime:       true,
		ManualRecovery: true,
	}
	stated := fmt.Sprintf("stated condition: %s", orNone(mig.RetireWhen))
	if len(mig.Preconditions) > 0 {
		stated += fmt.Sprintf(" (preconditions: %s)", strings.Join(mig.Preconditions, "; "))
	}
	if index == nil {
		step.Detail = "local manifests are unavailable; cannot retire " + serviceID
		step.DetailCode = "delivery_retire_unavailable"
		b.block(step)
		return
	}
	view, reason := index.resolve(model.DeliveryService{ServiceID: serviceID})
	if reason != "" {
		step.Detail = "cannot retire: " + reason
		step.DetailCode = "delivery_retire_unresolved"
		b.block(step)
		return
	}
	step.Project = view.Project
	cap := caps[view.Manager]
	if !cap.Supports("retire") {
		step.Detail = fmt.Sprintf("adapter %s has no retire capability (the client cannot unregister or remove it); %s",
			view.Manager, stated)
		step.DetailCode = "delivery_retire_unsupported"
		b.block(step)
		return
	}
	if view.PanelProject == "" {
		step.Detail = fmt.Sprintf("project %s is not wired to a panel Go project; the explicit retire action only removes panel projects (%s)",
			view.Project, stated)
		step.DetailCode = "delivery_retire_not_panel"
		b.block(step)
		return
	}
	step.Detail = fmt.Sprintf("explicit retire of panel project %s (project %s) after the stated condition holds; %s",
		view.PanelProject, view.Project, stated)
	if s.engine.RetireMarkerExists(view.Project) {
		step.Detail += "; retirement already recorded, the panel removal can be retried"
	}
	if i >= 0 {
		step.DetailParams = map[string]any{"migration_index": i + 1}
	}
	b.add(step)
}

func firstOf(values ...[]string) string {
	for _, list := range values {
		for _, v := range list {
			if v != "" {
				return v
			}
		}
	}
	return ""
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}
