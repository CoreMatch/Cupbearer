package orchestrator

// 交付版本（交付记录）的执行面投影与显式动作。
//
// 纪律：交付计划的推导与执行**复用**既有编排引擎——清单装载（Load）、
// 上下文覆盖（resolveManifest/effective）、依赖拓扑（Plan）、前置检查
// （PreflightDeploy）、目标版本钉死（validateTargets/applyTarget）、部署
// 运行（StartRun）与面板项目退役（SetPanelProjectEnabled）。本文件只暴露
// 交付侧需要的最小只读投影与显式动作，不另起第二套部署引擎。

import (
	"context"
	"fmt"
	"os"
	"sort"
	"time"

	"HA-Cupbearer/internal/manifest"
)

// ProjectView 是一个本地项目在当下部署上下文中的只读投影：
// 清单声明 + 上下文覆盖 + 发布通道 + 在位版本。
type ProjectView struct {
	Project        string
	Kind           string
	Group          string
	Runtime        string
	Manager        string
	Managed        bool
	Root           string
	BinaryName     string
	PanelProject   string
	PanelStartMode string
	// PanelProvisioned/PanelPort/PanelDomains 是 panel_guard.provision 的接线
	//（未配置时为零值）。
	PanelProvisioned bool
	PanelPort        int
	PanelDomains     []string
	ServiceVersion   string
	ArtifactSource   string
	// Artifacts 是该清单在册的全部产物声明（契约 1.19.0 baremetal.artifacts[]，
	// 已按主单元归一化）：只声明 baremetal.artifact 时为单元素切片。
	Artifacts []manifest.ArtifactSpec
	Grail     manifest.GrailSpec
	Ports     []manifest.Port
	Health    manifest.Health
	DependsOn []manifest.Dependency
	// ActiveVersion 是 current 软链指向的在位版本（裸金属；不存在为空）。
	ActiveVersion string
}

// Projects 返回聚合清单的只读投影（按项目名排序，确定性）。
func (o *Orchestrator) Projects() ([]ProjectView, error) {
	ms, rep := o.Load()
	if !rep.OK() {
		return nil, &ErrValidation{Errors: rep.Errors, Messages: rep.ErrorMessages}
	}
	views := make([]ProjectView, 0, len(ms))
	for _, raw := range ms {
		m := o.resolveManifest(raw)
		views = append(views, o.projectView(m))
	}
	sortViews(views)
	return views, nil
}

// Project 返回单个项目的只读投影；项目不存在时返回错误。
func (o *Orchestrator) Project(project string) (ProjectView, error) {
	ms, rep := o.Load()
	if !rep.OK() {
		return ProjectView{}, &ErrValidation{Errors: rep.Errors, Messages: rep.ErrorMessages}
	}
	raw, ok := indexByProject(ms)[project]
	if !ok {
		return ProjectView{}, fmt.Errorf("project %q not found in aggregated manifests", project)
	}
	return o.projectView(o.resolveManifest(raw)), nil
}

func (o *Orchestrator) projectView(m *manifest.Manifest) ProjectView {
	eff := o.effective(m)
	view := ProjectView{
		Project:        m.Project,
		Kind:           m.Kind,
		Group:          m.Group,
		Runtime:        eff.runtime,
		Manager:        eff.manager,
		Managed:        eff.managed(),
		Root:           eff.root,
		BinaryName:     m.Baremetal.Install.BinaryName,
		PanelProject:   eff.panelProject,
		PanelStartMode: eff.panelStartMode,
		ServiceVersion: m.ServiceVersion,
		ArtifactSource: m.Baremetal.Artifact.Source,
		Artifacts:      append([]manifest.ArtifactSpec(nil), m.Baremetal.ArtifactRefs()...),
		Grail:          m.Baremetal.Artifact.Grail,
		Ports:          append([]manifest.Port(nil), m.Facts.Ports...),
		Health:         m.Facts.Health,
		DependsOn:      append([]manifest.Dependency(nil), m.Facts.DependsOn...),
	}
	if spec, ok := o.cfg.Orchestration.PanelGuard.Provision[m.Project]; ok {
		view.PanelProvisioned = true
		view.PanelPort = spec.Port
		view.PanelDomains = append([]string(nil), spec.Domains...)
	}
	if eff.runtime != "container" {
		view.ActiveVersion = o.activeVersionOf(m, eff)
	}
	return view
}

func sortViews(views []ProjectView) {
	sort.Slice(views, func(i, j int) bool { return views[i].Project < views[j].Project })
}

// PinnedManifest 返回应用了部署上下文覆盖并钉死目标版本的清单副本。
// 目标版本先过 validateTargets（未登记的目标版本直接拒绝），因此调用方
// 拿到的一定是引擎自己也会接受的部署上下文。只读：不触发任何部署动作。
func (o *Orchestrator) PinnedManifest(project, version string) (*manifest.Manifest, error) {
	ms, rep := o.Load()
	if !rep.OK() {
		return nil, &ErrValidation{Errors: rep.Errors, Messages: rep.ErrorMessages}
	}
	raw, ok := indexByProject(ms)[project]
	if !ok {
		return nil, fmt.Errorf("project %q not found in aggregated manifests", project)
	}
	if err := o.validateTargets(ms, []string{project}, map[string]string{project: version}); err != nil {
		return nil, err
	}
	m := o.resolveManifest(raw)
	applyTarget(m, version)
	return m, nil
}

// DeployTarget 以钉死的目标版本部署单个项目并等待该次运行结束。
// 单飞与前置检查门禁沿用 StartRun（已有运行中任务时返回 ErrRunInProgress；
// 前置检查发现阻断项时返回 *ErrPreflightBlocked）。
func (o *Orchestrator) DeployTarget(ctx context.Context, project, version string) (*Run, error) {
	run, err := o.StartRun(RunOptions{
		Projects:       []string{project},
		TargetVersions: map[string]string{project: version},
	})
	if err != nil {
		return nil, err
	}
	return o.waitRun(ctx, run.ID)
}

// waitRun 轮询等待一次运行离开 running 态并返回终态快照。
func (o *Orchestrator) waitRun(ctx context.Context, id string) (*Run, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		run, err := o.GetRun(id)
		if err != nil {
			return nil, err
		}
		if run.State != "running" {
			return run, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

// RetirePanelProject 显式退役一个面板纳管项目：面板项目删除的唯一入口。
// 面板项目 id 由守卫插件按项目名解析（dry-run 只读核对），退役的其余
// 条件（依赖占用、退役标记、归属核对）沿用 SetPanelProjectEnabled。
func (o *Orchestrator) RetirePanelProject(ctx context.Context, project string) (string, error) {
	spec, configured := o.cfg.Orchestration.PanelGuard.Provision[project]
	if o.guard == nil || !configured {
		return "", fmt.Errorf("project %q is not configured for panel provisioning", project)
	}
	ms, _, errs := manifest.LoadAggregate(o.cfg.Orchestration.ScanRoots, o.cfg.Orchestration.ExternalManifests, o.importedManifestsDir())
	if len(errs) != 0 {
		return "", fmt.Errorf("load manifests: %v", errs)
	}
	raw := indexByProject(ms)[project]
	if raw == nil {
		return "", fmt.Errorf("project %q has no deployment manifest", project)
	}
	m := o.resolveManifest(raw)
	eff := o.effective(m)
	if m.Kind != "service" || eff.runtime != "baremetal" || eff.panelProject == "" {
		return "", fmt.Errorf("project %q is not a panel-managed Go service", project)
	}
	env, err := o.guard.EnsureProject(ctx, eff.panelProject, panelExePath(m, eff), spec.Port, spec.Domains, true)
	if err != nil {
		return "", err
	}
	id, ok := env.IntField("panel_id")
	if !ok || id <= 0 {
		return "", fmt.Errorf("panel project %q reports no panel id; refusing to retire", eff.panelProject)
	}
	return o.SetPanelProjectEnabled(ctx, project, false, id)
}

// RunInProgress 报告是否有运行中的编排任务（交付应用的单飞判定用）。
func (o *Orchestrator) RunInProgress() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.current != nil && o.current.State == "running"
}

// StateDir 返回编排状态目录（交付侧默认在其下存放交付状态）。
func (o *Orchestrator) StateDir() string { return o.store.Dir() }

// AdapterCapability 是一个进程管理器适配器**今天真实支持**的动作集合。
// 声明只反映现有客户端能力：没有对应 API 的动作一律为 false，计划与
// 应用据此把缺失能力报成具体阻断项，而不是运行期惊喜。
type AdapterCapability struct {
	Manager   string
	Available bool
	Read      bool
	Create    bool
	Modify    bool
	Stop      bool
	Start     bool
	Retire    bool
	Recover   bool
}

// Supports 报告该适配器是否支持指定动作（未知动作一律 false）。
func (c AdapterCapability) Supports(action string) bool {
	if !c.Available {
		return false
	}
	switch action {
	case "read":
		return c.Read
	case "create":
		return c.Create
	case "modify":
		return c.Modify
	case "stop":
		return c.Stop
	case "start":
		return c.Start
	case "retire":
		return c.Retire
	case "recover":
		return c.Recover
	}
	return false
}

// AdapterCapabilities 返回两个进程管理器适配器的能力声明。
//   - tinyvisor：读（按名查询/列表）、建（按名 upsert 会创建）、改（upsert
//     更新 + 版本软链切换）、起（原子重启在未运行时即启动）、恢复（切回上一
//     版本并重启）。**停**与**退役**没有对应 API，如实为 false。
//   - aapanel：经守卫插件读（list-projects/dry-run）、建（ensure-project）、
//     改（强校验 restart/ensure + 版本软链切换）、起（restart/ensure）、
//     退役（remove-project）、恢复（同上）。**停**没有独立 API，如实为 false。
//     守卫插件未启用时该适配器整体不可用（保持只读 foreign 语义）。
func (o *Orchestrator) AdapterCapabilities() []AdapterCapability {
	tinyvisor := AdapterCapability{
		Manager:   "tinyvisor",
		Available: o.cfg.Orchestration.Tinyvisor.URL != "",
		Read:      true,  // GetByName / List
		Create:    true,  // Upsert 按名创建
		Modify:    true,  // Upsert 更新 + current 软链切换
		Stop:      false, // 客户端没有"只停不起"的接口
		Start:     true,  // RestartByName：未运行时直接启动
		Retire:    false, // 客户端没有注销脚本的接口
		Recover:   true,  // 自动回滚：切链 + 重启 + 健康判定
	}
	panel := AdapterCapability{Manager: "aapanel", Available: o.guard != nil}
	if panel.Available {
		panel.Read = true    // list-projects / dry-run
		panel.Create = true  // ensure-project（需 provision 配置）
		panel.Modify = true  // restart/ensure 强校验 + current 软链切换
		panel.Start = true   // restart / ensure
		panel.Retire = true  // remove-project
		panel.Recover = true // 自动回滚经守卫重启
	}
	return []AdapterCapability{tinyvisor, panel}
}

// RetireMarkerExists 报告该项目是否已被标记退役（面板项目删除可重试的证据）。
func (o *Orchestrator) RetireMarkerExists(project string) bool {
	_, err := os.Stat(o.panelRetirementPath(project))
	return err == nil
}
