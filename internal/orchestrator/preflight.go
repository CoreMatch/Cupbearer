package orchestrator

// 部署前置检查（preflight）：把能在开局查出来的问题一次查全、一次报全，
// 而不是让人跑到流水线第三步才撞见。
//
// 输出分级：
//   - blocker（阻断项）——会导致部署失败，直接拒绝执行；
//   - warning（警告项）——能继续但有风险。
// 每条结果必须带具体路径/端口/地址，不允许只说"检查失败"。
//
// 检查面（deploy 模式）：安装根目录/版本目录/共享数据目录可写性、
// current 软链形态、workdir、env 文件存在可读、
// smoke 引用的密钥可在凭据文件解析、目标端口占用（跳过"就是它自己"）、
// 磁盘空间、local_path 产物本体与校验和旁路、Manifest 声明的依赖可达性、
// Tinyvisor 可达与 apiKey 有效；面板纳管的项目另查守卫插件在位、
// 面板 Go 项目在位且已被允许、project_exe 指向 <root>/current/<bin>。
// rollback 模式不查产物与磁盘（不拉新产物），其余相同。

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"syscall"
	"time"

	"HA-Cupbearer/internal/artifact"
	"HA-Cupbearer/internal/manifest"
	"HA-Cupbearer/internal/tinyvisor"
)

// preflightTimeout 限制一次前置检查的总耗时（单项探测本身都是短超时，此为兜底）。
const preflightTimeout = 60 * time.Second

// POSIX access(2) 模式常量（Go 的 syscall 包未导出）。
const (
	accessROK = 0x4 // R_OK
	accessWOK = 0x2 // W_OK
)

// CheckLevel 是检查结果的分级。
type CheckLevel string

const (
	LevelBlocker CheckLevel = "blocker"
	LevelWarning CheckLevel = "warning"
)

// CheckResult 是单条检查结果。失败时 Level 给出分级，Detail 必须落到
// 具体路径/端口/地址。Project 为空表示全局检查（如 Tinyvisor）。
//
// i18n 兼容扩展：Detail 原文不动（消费端回退用）；DetailCode/DetailParams
// 是伴生结构化字段（preflight_ 前缀 snake_case 字典键 + 插值参数），
// 消费端按 code 查字典、缺登记回退 Detail。Name 是机器标识符
// （"install-root"、"port" 等，非展示文案），不改不译。
type CheckResult struct {
	Project      string         `json:"project,omitempty"`
	Name         string         `json:"name"`
	Level        CheckLevel     `json:"level,omitempty"`
	OK           bool           `json:"ok"`
	Detail       string         `json:"detail"`
	DetailCode   string         `json:"detail_code,omitempty"`
	DetailParams map[string]any `json:"detail_params,omitempty"`
}

// pvs 从交替的 key/value 构造字典插值参数表。
func pvs(kv ...any) map[string]any {
	m := make(map[string]any, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		if k, ok := kv[i].(string); ok {
			m[k] = kv[i+1]
		}
	}
	return m
}

// PreflightReport 是一次前置检查的完整报告。
type PreflightReport struct {
	CheckedAt time.Time     `json:"checked_at"`
	Mode      string        `json:"mode"` // deploy | rollback
	Scope     []string      `json:"scope"`
	Results   []CheckResult `json:"results"`
	Blockers  []CheckResult `json:"blockers"`
	Warnings  []CheckResult `json:"warnings"`
	// MergeIntervals / MaintenanceWindows 是裸机合并面视图（契约 1.19.0，
	// 只在范围内有裸机单元时出现）。
	MergeIntervals     []MergeIntervalView      `json:"merge_intervals,omitempty"`
	MaintenanceWindows []MaintenanceWindowEntry `json:"maintenance_windows,omitempty"`
	// Backends / Retention / Limits 是裸机存储面视图（契约 1.19.0）：每个目标
	// 实际探测过的后端能力与阻断原因、范围内的快照保留用量、服务端真正执行的
	// 批量上限。
	Backends  []StorageBackendCapabilities `json:"backends,omitempty"`
	Retention []SnapshotRetentionUsage     `json:"retention,omitempty"`
	Limits    *DeployOrchestrationLimits   `json:"limits,omitempty"`
}

func (r *PreflightReport) HasBlockers() bool { return len(r.Blockers) > 0 }

func (r *PreflightReport) add(res CheckResult) {
	if !res.OK && res.Level == "" {
		// 失败必须分级；未分级的一律按阻断处理，宁可拦下也不静默放行。
		res.Level = LevelBlocker
	}
	r.Results = append(r.Results, res)
	if res.OK {
		return
	}
	if res.Level == LevelBlocker {
		r.Blockers = append(r.Blockers, res)
	} else {
		r.Warnings = append(r.Warnings, res)
	}
}

// ErrPreflightBlocked 表示前置检查发现阻断项，运行被拒绝。
// 完整报告随错误返回，端点原样输出。
type ErrPreflightBlocked struct {
	Report *PreflightReport
}

func (e *ErrPreflightBlocked) Error() string {
	return fmt.Sprintf("preflight found %d blocker(s); run refused", len(e.Report.Blockers))
}

// diskSpaceCheck 是磁盘空间预检注入点（真实实现走 artifact 包），测试可替换。
var diskSpaceCheck = artifact.EnsureDiskSpaceFor

// Preflight 对指定范围（项目列表或分组，空=全部）做一次前置检查。
// 只读：不改任何状态，也不受单飞限制（运行进行中也可查）。
func (o *Orchestrator) Preflight(ctx context.Context, projects []string, group, mode string) (*PreflightReport, error) {
	return o.preflight(ctx, projects, group, mode, nil)
}

func (o *Orchestrator) PreflightDeploy(ctx context.Context, projects []string, group string, targets map[string]string) (*PreflightReport, error) {
	return o.preflight(ctx, projects, group, "deploy", targets)
}

func (o *Orchestrator) preflight(ctx context.Context, projects []string, group, mode string, targets map[string]string) (*PreflightReport, error) {
	ms, rep := o.Load()
	if !rep.OK() {
		return nil, &ErrValidation{Errors: rep.Errors, Messages: rep.ErrorMessages}
	}
	order, err := Plan(ms, projects, group)
	if err != nil {
		return nil, err
	}
	if mode == "" {
		mode = "deploy"
	}
	if err := o.validateTargets(ms, order, targets); err != nil {
		return nil, err
	}
	return o.preflightScope(ctx, ms, order, mode, targets, o.releaseChannelSnapshot()), nil
}

// preflightScope 对给定执行序做一次查全：全局检查在前，随后逐项目。
func (o *Orchestrator) preflightScope(ctx context.Context, ms []*manifest.Manifest, scope []string, mode string, targets map[string]string, channel string) *PreflightReport {
	report := &PreflightReport{
		CheckedAt: time.Now(),
		Mode:      mode,
		Scope:     append([]string(nil), scope...),
		Results:   []CheckResult{},
		Blockers:  []CheckResult{},
		Warnings:  []CheckResult{},
	}
	byProject := indexByProject(ms)
	scopeSet := make(map[string]bool, len(scope))
	for _, name := range scope {
		scopeSet[name] = true
	}

	resolved := make([]*manifest.Manifest, 0, len(scope))
	needTinyvisor := false
	guardModes := map[string]bool{}
	needDocker := false
	for _, name := range scope {
		m := o.resolveManifestAtChannel(byProject[name], channel)
		applyTarget(m, targets[name])
		resolved = append(resolved, m)
		eff := o.effective(m)
		if m.IsExternal() || m.IsStaticSite() {
			continue
		}
		if eff.runtime == "container" {
			needDocker = true
		} else if eff.panelProject != "" {
			startMode := eff.panelStartMode
			if startMode == "" {
				startMode = o.guard.Opt().StartMode
			}
			guardModes[startMode] = true
		} else if eff.manager == "tinyvisor" {
			needTinyvisor = true
		}
	}

	if needTinyvisor {
		o.checkTinyvisor(ctx, report)
	}
	modes := make([]string, 0, len(guardModes))
	for startMode := range guardModes {
		modes = append(modes, startMode)
	}
	sort.Strings(modes)
	for _, startMode := range modes {
		o.checkPanelGuard(ctx, report, startMode)
	}
	if needDocker {
		o.checkDocker(ctx, report)
	}

	for _, m := range resolved {
		if m.IsExternal() {
			o.checkExternalSelf(ctx, m, report)
			continue
		}
		if m.IsPlugin() {
			// 插件型产物：只登记不部署，本阶段没有任何写入动作，
			// 也就没有可检查的写入面；如实报登记结论即可。
			report.add(CheckResult{Project: m.Project, Name: "plugin", OK: true, Detail: pluginDetail(m),
				DetailCode: "preflight_plugin_registered"})
			continue
		}
		if m.IsStaticSite() {
			report.add(CheckResult{Project: m.Project, Name: "static_site", OK: true,
				Detail:     "static site: registered; managed by the sites subsystem",
				DetailCode: "preflight_static_site_registered"})
			continue
		}
		eff := o.effective(m)
		if eff.runtime == "container" {
			if mode == "deploy" {
				o.checkContainerImage(m, report)
			}
			o.checkContainerVolumes(m, eff, report)
			o.checkSmokeSecrets(m, report)
			o.checkPorts(ctx, m, eff, report)
			o.checkDependencies(ctx, m, byProject, scopeSet, report)
			continue
		}
		if !eff.managed() {
			// foreign：编排器只读，没有写入动作可检查。
			report.add(CheckResult{Project: m.Project, Name: "foreign", OK: true,
				Detail:     fmt.Sprintf("manager=%s: read-only, write-side checks skipped", eff.manager),
				DetailCode: "preflight_foreign_readonly", DetailParams: pvs("manager", eff.manager)})
			continue
		}
		if eff.panelProject != "" {
			o.checkPanelProject(ctx, m, eff, report)
		}
		if o.isSelfProject(m, eff) {
			// 自更新提醒（不是阻断）：这次重启会带走编排器自己，运行记录
			// 就地收尾，健康/冒烟不在旧进程里做；建议单独部署本项目。
			report.add(CheckResult{Project: m.Project, Name: "self-update", Level: LevelWarning,
				Detail: "deploying this project restarts the orchestrator itself: the run closes in place at " +
					"the restart step (no health/smoke from the old process); deploy it alone and re-run " +
					"any pending projects afterwards",
				DetailCode: "preflight_self_update"})
		}
		o.checkInstallPaths(ctx, m, eff, mode, report)
		if m.Baremetal.Install.Root != "" {
			o.checkMergeFace(m, report)
			o.checkBackendFace(m, eff, report)
			o.checkLayoutFace(m, eff, mode, report)
		}
		o.checkEnvFile(m, report)
		o.checkSmokeSecrets(m, report)
		o.checkPorts(ctx, m, eff, report)
		if mode == "deploy" {
			o.checkDiskSpace(ctx, m, eff, report)
			o.checkArtifact(ctx, m, eff, targets[m.Project] != "", report)
			o.checkFileUpdateHooks(m, report)
		}
		o.checkDependencies(ctx, m, byProject, scopeSet, report)
	}
	report.MergeIntervals = o.MergeIntervals(resolved)
	report.MaintenanceWindows = o.MaintenanceWindows(resolved)
	report.Backends = o.BackendCapabilities(resolved)
	report.Retention = o.retentionUsageFor(resolved)
	limits := o.OrchestrationLimits()
	report.Limits = &limits
	return report
}

// checkMergeFace 校验合并与窗口声明的可执行形状（规格 §10：不能安全完成的
// 形状在 preflight 就阻断），并如实上报已解析的间隔。
func (o *Orchestrator) checkMergeFace(m *manifest.Manifest, report *PreflightReport) {
	if err := o.ValidateMergeDeclarations(m); err != nil {
		report.add(CheckResult{Project: m.Project, Name: "merge-declarations", Level: LevelBlocker,
			Detail: err.Error()})
		return
	}
	iv := o.resolveMergeInterval(m)
	report.add(CheckResult{Project: m.Project, Name: "merge-declarations", OK: true,
		Detail: fmt.Sprintf("merge interval %ds (source: %s)", iv.IntervalSeconds, iv.IntervalSource)})
}

// checkDocker 检查容器运行时可达且当前用户有权操作（全局一次）。
func (o *Orchestrator) checkDocker(ctx context.Context, report *PreflightReport) {
	if err := o.docker.Info(ctx); err != nil {
		report.add(CheckResult{Name: "docker", Level: LevelBlocker,
			Detail:     fmt.Sprintf("docker daemon unreachable or not permitted: %v", err),
			DetailCode: "preflight_docker_unreachable", DetailParams: pvs("error", err.Error())})
		return
	}
	report.add(CheckResult{Name: "docker", OK: true, Detail: "daemon reachable with current credentials",
		DetailCode: "preflight_docker_ok"})
}

// checkContainerImage 按镜像来源检查部署可行性：
// build 要构建上下文与 Dockerfile 在场；local_image 要压缩包与旁路校验和；
// registry 本轮未实现运行时拉取，如实报阻断。
func (o *Orchestrator) checkContainerImage(m *manifest.Manifest, report *PreflightReport) {
	img := m.Container.Image
	switch img.Source {
	case "build":
		repoDir := filepath.Dir(m.SourcePath)
		contextDir := filepath.Join(repoDir, img.Context)
		if info, err := os.Stat(contextDir); err != nil || !info.IsDir() {
			report.add(CheckResult{Project: m.Project, Name: "image", Level: LevelBlocker,
				Detail:     fmt.Sprintf("build context %s missing or not a directory", contextDir),
				DetailCode: "preflight_build_context_missing", DetailParams: pvs("path", contextDir)})
			return
		}
		dockerfile := img.Dockerfile
		if dockerfile == "" {
			dockerfile = "Dockerfile"
		}
		if _, err := os.Stat(filepath.Join(contextDir, dockerfile)); err != nil {
			report.add(CheckResult{Project: m.Project, Name: "image", Level: LevelBlocker,
				Detail:     fmt.Sprintf("dockerfile %s missing in build context %s", dockerfile, contextDir),
				DetailCode: "preflight_dockerfile_missing", DetailParams: pvs("dockerfile", dockerfile, "path", contextDir)})
			return
		}
		report.add(CheckResult{Project: m.Project, Name: "image", OK: true,
			Detail:     fmt.Sprintf("build context %s with %s present", contextDir, dockerfile),
			DetailCode: "preflight_build_context_ok", DetailParams: pvs("path", contextDir, "dockerfile", dockerfile)})
	case "local_image":
		if _, err := os.Stat(img.LocalPath); err != nil {
			report.add(CheckResult{Project: m.Project, Name: "image", Level: LevelBlocker,
				Detail:     fmt.Sprintf("local_image tarball %s missing", img.LocalPath),
				DetailCode: "preflight_local_image_missing", DetailParams: pvs("path", img.LocalPath)})
			return
		}
		if _, err := os.Stat(img.LocalPath + ".sha256"); err != nil {
			report.add(CheckResult{Project: m.Project, Name: "image", Level: LevelBlocker,
				Detail:     fmt.Sprintf("local_image checksum sidecar %s.sha256 missing", img.LocalPath),
				DetailCode: "preflight_local_image_checksum_missing", DetailParams: pvs("path", img.LocalPath)})
			return
		}
		report.add(CheckResult{Project: m.Project, Name: "image", OK: true,
			Detail:     fmt.Sprintf("local_image %s with checksum sidecar present", img.LocalPath),
			DetailCode: "preflight_local_image_ok", DetailParams: pvs("path", img.LocalPath)})
	case "registry":
		// 拉取发生在部署时（鉴权沿用宿主 docker 登录态）；preflight 只
		// 确认引用形态——repo 与 tag/digest 的完备性由 schema 校验强制。
		report.add(CheckResult{Project: m.Project, Name: "image", OK: true,
			Detail:     fmt.Sprintf("registry source %s: pull at deploy time, auth follows host docker login", registryPullRef(m.Container.Image)),
			DetailCode: "preflight_registry_source", DetailParams: pvs("ref", registryPullRef(m.Container.Image))})
	default:
		report.add(CheckResult{Project: m.Project, Name: "image", Level: LevelBlocker,
			Detail:     fmt.Sprintf("unknown image source %q", img.Source),
			DetailCode: "preflight_image_source_unknown", DetailParams: pvs("source", img.Source)})
	}
}

// checkContainerVolumes 检查容器根与各卷宿主目录可写（不存在则须可创建）。
func (o *Orchestrator) checkContainerVolumes(m *manifest.Manifest, eff effective, report *PreflightReport) {
	detail, code, params, err := probeWritable(eff.root)
	if err != nil {
		report.add(CheckResult{Project: m.Project, Name: "container-root", Level: LevelBlocker,
			Detail: detail, DetailCode: code, DetailParams: params})
	} else {
		report.add(CheckResult{Project: m.Project, Name: "container-root", OK: true,
			Detail: detail, DetailCode: code, DetailParams: params})
	}
	for i, v := range m.Container.Volumes {
		volDir := filepath.Join(eff.root, v.HostRelative)
		detail, code, _, err := probeWritable(volDir)
		if err != nil {
			report.add(CheckResult{Project: m.Project, Name: "volume", Level: LevelBlocker,
				Detail:       fmt.Sprintf("volumes[%d] %s: %v", i, volDir, err),
				DetailCode:   "preflight_volume_check_failed",
				DetailParams: pvs("index", i, "path", volDir, "reason_code", code, "reason", err.Error())})
		} else {
			report.add(CheckResult{Project: m.Project, Name: "volume", OK: true,
				Detail:       fmt.Sprintf("volumes[%d] %s -> %s (%s)", i, volDir, v.Container, briefDetail(detail)),
				DetailCode:   "preflight_volume_writable",
				DetailParams: pvs("index", i, "host_path", volDir, "container_path", v.Container, "status", briefDetail(detail))})
		}
	}
}

// checkTinyvisor 检查 Tinyvisor 可达与 apiKey 有效（全局一次）。
// /ping 免鉴权探可达；脚本列表走鉴权，401 即密钥无效。
func (o *Orchestrator) checkTinyvisor(ctx context.Context, report *PreflightReport) {
	url := o.cfg.Orchestration.Tinyvisor.URL
	if err := o.tv.Ping(ctx); err != nil {
		report.add(CheckResult{Name: "tinyvisor", Level: LevelBlocker,
			Detail:     fmt.Sprintf("tinyvisor unreachable at %s: %v", url, err),
			DetailCode: "preflight_tinyvisor_unreachable", DetailParams: pvs("url", url, "error", err.Error())})
		return
	}
	if _, err := o.tv.List(ctx); err != nil {
		if errors.Is(err, tinyvisor.ErrUnauthorized) {
			report.add(CheckResult{Name: "tinyvisor", Level: LevelBlocker,
				Detail:     fmt.Sprintf("tinyvisor reachable at %s but apiKey is invalid (401 unauthorized)", url),
				DetailCode: "preflight_tinyvisor_unauthorized", DetailParams: pvs("url", url)})
			return
		}
		report.add(CheckResult{Name: "tinyvisor", Level: LevelBlocker,
			Detail:     fmt.Sprintf("tinyvisor reachable at %s but listing scripts failed: %v", url, err),
			DetailCode: "preflight_tinyvisor_list_failed", DetailParams: pvs("url", url, "error", err.Error())})
		return
	}
	report.add(CheckResult{Name: "tinyvisor", OK: true,
		Detail:     fmt.Sprintf("reachable at %s, apiKey accepted", url),
		DetailCode: "preflight_tinyvisor_ok", DetailParams: pvs("url", url)})
}

// checkExternalSelf 检查范围内的 external 项目自身可达性
// （执行期不可达即失败，故为阻断项）。
func (o *Orchestrator) checkExternalSelf(ctx context.Context, m *manifest.Manifest, report *PreflightReport) {
	if err := o.checkExternal(ctx, m); err != nil {
		report.add(CheckResult{Project: m.Project, Name: "reachability", Level: LevelBlocker,
			Detail:     fmt.Sprintf("external dependency unreachable: %v", err),
			DetailCode: "preflight_external_unreachable", DetailParams: pvs("error", err.Error())})
		return
	}
	report.add(CheckResult{Project: m.Project, Name: "reachability", OK: true,
		Detail:     fmt.Sprintf("external reachable (%s)", m.Facts.External.Host),
		DetailCode: "preflight_external_reachable", DetailParams: pvs("host", m.Facts.External.Host)})
}

// effectiveDeployVersion 报告本次部署真正落版本目录的版本号：
// grail 来源为上游解析出的版本（latest 是动态结果，可能不等于清单
// 声明的 service_version）；其余来源为 service_version。解析失败时
// 回退 service_version——错误本身由 artifact 预检显式报告。
func (o *Orchestrator) effectiveDeployVersion(ctx context.Context, m *manifest.Manifest) string {
	if m.Baremetal.Artifact.Source != "grail" {
		return m.ServiceVersion
	}
	v, err := artifact.ResolveGrailVersion(ctx, m, o.creds)
	if err != nil {
		return m.ServiceVersion
	}
	return v
}

// checkInstallPaths 检查安装根目录、版本目录可写性与 current 软链形态。
// 不存在的路径向上找最近存在的祖先探写权限：可写即"部署时将被创建"。
func (o *Orchestrator) checkInstallPaths(ctx context.Context, m *manifest.Manifest, eff effective, mode string, report *PreflightReport) {
	root := eff.root

	detail, code, params, err := probeWritable(root)
	if err != nil {
		report.add(CheckResult{Project: m.Project, Name: "install-root", Level: LevelBlocker,
			Detail: detail, DetailCode: code, DetailParams: params})
	} else {
		report.add(CheckResult{Project: m.Project, Name: "install-root", OK: true,
			Detail: detail, DetailCode: code, DetailParams: params})
	}

	if mode == "deploy" {
		relDir := releaseDir(root, o.effectiveDeployVersion(ctx, m))
		if !eff.isLegacyLayout() {
			// 扁平 runtime-dir 没有版本目录：交付物以 <root>/<binary> 在位，
			// 激活靠同目录 temp+rename，可写性判据落在承载目录本身。
			relDir = filepath.Dir(flatExePath(m, eff))
		}
		detail, code, params, err := probeWritable(relDir)
		if err != nil {
			report.add(CheckResult{Project: m.Project, Name: "version-dir", Level: LevelBlocker,
				Detail: detail, DetailCode: code, DetailParams: params})
		} else {
			report.add(CheckResult{Project: m.Project, Name: "version-dir", OK: true,
				Detail: detail, DetailCode: code, DetailParams: params})
		}
	}

	// 共享数据目录（声明时）：启动脚本把它注入为进程数据根，部署时创建；
	// 不可创建即阻断（两种模式都查——回滚后进程同样要读写它）。
	if shared := m.Baremetal.Install.SharedData; shared != "" {
		sharedDir := filepath.Join(root, shared)
		detail, code, params, err := probeWritable(sharedDir)
		if err != nil {
			report.add(CheckResult{Project: m.Project, Name: "shared-data", Level: LevelBlocker,
				Detail: detail, DetailCode: code, DetailParams: params})
		} else {
			report.add(CheckResult{Project: m.Project, Name: "shared-data", OK: true,
				Detail: detail, DetailCode: code, DetailParams: params})
		}
	}

	link := currentLink(root)
	if !eff.isLegacyLayout() {
		// 扁平 runtime-dir 原地激活，不经 current 指针：同名的历史残留（例如迁移
		// 后手工留下的文件）只提示，不得阻断部署——按历史布局判"原子切换不可能"
		// 是误报。
		if info, err := os.Lstat(link); err == nil && info.Mode()&os.ModeSymlink == 0 {
			report.add(CheckResult{Project: m.Project, Name: "current-link", Level: LevelWarning,
				Detail: fmt.Sprintf("%s exists but is not a symlink (%s); flat runtime dir activates %s in place, so it is ignored",
					link, info.Mode(), filepath.Base(flatExePath(m, eff))),
				DetailCode: "preflight_current_link_not_symlink", DetailParams: pvs("path", link, "mode", info.Mode().String())})
		} else {
			report.add(CheckResult{Project: m.Project, Name: "current-link", OK: true,
				Detail:     "flat runtime dir: activates the in-place binary, no current pointer is used",
				DetailCode: "preflight_current_link_absent", DetailParams: pvs("path", link)})
		}
	} else if info, err := os.Lstat(link); err == nil {
		if info.Mode()&os.ModeSymlink == 0 {
			report.add(CheckResult{Project: m.Project, Name: "current-link", Level: LevelBlocker,
				Detail:     fmt.Sprintf("%s exists but is not a symlink (%s); atomic switch impossible", link, info.Mode()),
				DetailCode: "preflight_current_link_not_symlink", DetailParams: pvs("path", link, "mode", info.Mode().String())})
		} else {
			report.add(CheckResult{Project: m.Project, Name: "current-link", OK: true, Detail: link + " is a symlink",
				DetailCode: "preflight_current_link_symlink", DetailParams: pvs("path", link)})
		}
	} else if os.IsNotExist(err) {
		report.add(CheckResult{Project: m.Project, Name: "current-link", OK: true,
			Detail:     link + " absent (first deploy creates it)",
			DetailCode: "preflight_current_link_absent", DetailParams: pvs("path", link)})
	} else {
		report.add(CheckResult{Project: m.Project, Name: "current-link", Level: LevelBlocker,
			Detail:     fmt.Sprintf("lstat %s: %v", link, err),
			DetailCode: "preflight_current_link_lstat", DetailParams: pvs("path", link, "error", err.Error())})
	}

	// workdir：Tinyvisor 登记的工作目录就是部署根。流水线先创建目录再登记，
	// 因此结论与安装根一致——不可创建才阻断。
	detail, code, params, err = probeWritable(root)
	if err != nil {
		report.add(CheckResult{Project: m.Project, Name: "workdir", Level: LevelBlocker,
			Detail:       fmt.Sprintf("workdir %s cannot be created: %v", root, err),
			DetailCode:   "preflight_workdir_not_creatable",
			DetailParams: pvs("path", root, "reason_code", code, "reason", err.Error())})
	} else {
		report.add(CheckResult{Project: m.Project, Name: "workdir", OK: true,
			Detail:     fmt.Sprintf("workdir %s (%s); created by pipeline before script registration", root, briefDetail(detail)),
			DetailCode: "preflight_workdir_ok", DetailParams: pvs("path", root, "status", briefDetail(detail))})
	}
}

// briefDetail 截取检查结论的主句，避免嵌套详情过长。
func briefDetail(detail string) string {
	for i, r := range detail {
		if r == '(' {
			return detail[:i]
		}
	}
	return detail
}

// probeWritable 校验路径可写并给出人类可读结论：
// 路径存在须是目录且可写；不存在则向上找最近存在的祖先探写权限。
// 返回 (detail, code, params, err)：detail 是原样输出的人类结论（失败时
// 与 err.Error() 一致，保持旧消费端可见文本不变）；code/params 是伴生
// 结构化字段（preflight_ 前缀）；err 非 nil 表示不可写/不可创建。
func probeWritable(path string) (string, string, map[string]any, error) {
	p := path
	for {
		info, err := os.Stat(p)
		if err == nil {
			if !info.IsDir() {
				msg := fmt.Sprintf("%s exists but is not a directory", p)
				return msg, "preflight_path_not_dir", pvs("path", p), errors.New(msg)
			}
			if err := syscall.Access(p, accessWOK); err != nil {
				msg := fmt.Sprintf("%s is not writable", p)
				return msg, "preflight_path_not_writable", pvs("path", p), errors.New(msg)
			}
			if p == path {
				return path + " exists and is writable", "preflight_path_writable", pvs("path", path), nil
			}
			return fmt.Sprintf("%s will be created (nearest existing parent %s is writable)", path, p),
				"preflight_path_creatable", pvs("path", path, "parent", p), nil
		}
		if !os.IsNotExist(err) {
			msg := fmt.Sprintf("stat %s: %v", p, err)
			return msg, "preflight_path_stat_failed", pvs("path", p, "error", err.Error()), errors.New(msg)
		}
		parent := filepath.Dir(p)
		if parent == p {
			msg := fmt.Sprintf("%s does not exist and has no creatable parent", path)
			return msg, "preflight_path_no_creatable_parent", pvs("path", path), errors.New(msg)
		}
		p = parent
	}
}

// checkEnvFile 检查声明的 env 文件：缺失为警告（启动脚本容忍缺失），
// 存在但不可读为阻断（set -e 下 . file 失败即启动失败）。
func (o *Orchestrator) checkEnvFile(m *manifest.Manifest, report *PreflightReport) {
	envFile := m.Baremetal.Process.Tinyvisor.EnvFile
	if envFile == "" {
		return
	}
	info, err := os.Stat(envFile)
	if err != nil {
		if os.IsNotExist(err) {
			report.add(CheckResult{Project: m.Project, Name: "env-file", Level: LevelWarning,
				Detail:     fmt.Sprintf("%s missing; startup script tolerates absence (service starts without it)", envFile),
				DetailCode: "preflight_env_file_missing", DetailParams: pvs("path", envFile)})
			return
		}
		report.add(CheckResult{Project: m.Project, Name: "env-file", Level: LevelBlocker,
			Detail:     fmt.Sprintf("stat %s: %v", envFile, err),
			DetailCode: "preflight_env_file_stat", DetailParams: pvs("path", envFile, "error", err.Error())})
		return
	}
	if info.IsDir() {
		report.add(CheckResult{Project: m.Project, Name: "env-file", Level: LevelBlocker,
			Detail:     envFile + " is a directory, not a file",
			DetailCode: "preflight_env_file_is_dir", DetailParams: pvs("path", envFile)})
		return
	}
	if err := syscall.Access(envFile, accessROK); err != nil {
		report.add(CheckResult{Project: m.Project, Name: "env-file", Level: LevelBlocker,
			Detail:     fmt.Sprintf("%s exists but is not readable; startup script (set -e) would fail on it", envFile),
			DetailCode: "preflight_env_file_not_readable", DetailParams: pvs("path", envFile)})
		return
	}
	report.add(CheckResult{Project: m.Project, Name: "env-file", OK: true, Detail: envFile + " exists and is readable",
		DetailCode: "preflight_env_file_ok", DetailParams: pvs("path", envFile)})
}

// checkSmokeSecrets 校验 smoke 引用的 ${secret:<name>} 都能在凭据文件解析。
// 缺失则运行时必失败，报阻断项并点名（部署与回滚都会跑冒烟，两种模式都查）。
func (o *Orchestrator) checkSmokeSecrets(m *manifest.Manifest, report *PreflightReport) {
	if len(m.Facts.Smoke) == 0 {
		return
	}
	missingSet := map[string]bool{}
	collect := func(text string) {
		for _, name := range smokeSecretNames(text) {
			if o.creds == nil || o.creds.SmokeSecrets == nil {
				missingSet[name] = true
				continue
			}
			if v, ok := o.creds.SmokeSecrets[name]; !ok || v == "" {
				missingSet[name] = true
			}
		}
	}
	for _, chk := range m.Facts.Smoke {
		for _, v := range chk.Headers {
			collect(v)
		}
		collect(chk.Body)
	}
	if len(missingSet) > 0 {
		names := make([]string, 0, len(missingSet))
		for n := range missingSet {
			names = append(names, n)
		}
		sort.Strings(names)
		report.add(CheckResult{Project: m.Project, Name: "smoke-secrets", Level: LevelBlocker,
			Detail:     fmt.Sprintf("smoke secret(s) %v referenced by facts.smoke not configured in credentials file (smoke_secrets)", names),
			DetailCode: "preflight_smoke_secrets_missing", DetailParams: pvs("secrets", names)})
		return
	}
	report.add(CheckResult{Project: m.Project, Name: "smoke-secrets", OK: true,
		Detail:     fmt.Sprintf("all smoke secrets for %d check(s) resolve from credentials file", len(m.Facts.Smoke)),
		DetailCode: "preflight_smoke_secrets_ok", DetailParams: pvs("count", len(m.Facts.Smoke))})
}

// checkPorts 以绑定测试检查声明端口是否被占用；占用者就是项目自己
// （Tinyvisor 状态 running）时不算冲突——部署流水线会重启它。
// 部署上下文覆盖了端口时检查生效端口（与探测/冒烟一致）：
// overrides.ports 按名重映射优先，其次 health_port 对健康端口生效，
// 那才是本上下文里服务真正要绑定的口。
func (o *Orchestrator) checkPorts(ctx context.Context, m *manifest.Manifest, eff effective, report *PreflightReport) {
	selfRunning := false
	if eff.runtime == "container" {
		if cur, err := o.docker.Inspect(ctx, m.Project); err == nil && cur.Running {
			selfRunning = true
		}
	} else if eff.panelProject != "" {
		if p, err := o.guard.Lookup(ctx, eff.panelProject); err == nil && p != nil && p.Status == "running" {
			selfRunning = true
		}
	} else if s, err := o.tv.GetByName(ctx, m.Project); err == nil && s.Status == "running" {
		selfRunning = true
	}
	healthPortName := ""
	if m.Facts.Health.HTTP != nil {
		healthPortName = m.Facts.Health.HTTP.PortName
	}
	ovPorts := o.cfg.Orchestration.Overrides[m.Project].Ports
	for _, p := range m.Facts.Ports {
		port := p.Port
		if ovPort, ok := ovPorts[p.Name]; ok && ovPort > 0 {
			port = ovPort
		} else if eff.healthPort > 0 && p.Name == healthPortName {
			port = eff.healthPort
		}
		addr := net.JoinHostPort("0.0.0.0", strconv.Itoa(port))
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			ln.Close()
			report.add(CheckResult{Project: m.Project, Name: "port", OK: true,
				Detail:     fmt.Sprintf("port %d (%s) is free", port, p.Name),
				DetailCode: "preflight_port_free", DetailParams: pvs("port", port, "port_name", p.Name)})
			continue
		}
		if selfRunning {
			report.add(CheckResult{Project: m.Project, Name: "port", OK: true,
				Detail:     fmt.Sprintf("port %d (%s) held by %s itself (running; will be restarted/recreated)", port, p.Name, m.Project),
				DetailCode: "preflight_port_held_self", DetailParams: pvs("port", port, "port_name", p.Name, "project", m.Project)})
			continue
		}
		report.add(CheckResult{Project: m.Project, Name: "port", Level: LevelBlocker,
			Detail:       fmt.Sprintf("port %d (%s) already in use by another process (bind %s: %v)", port, p.Name, addr, err),
			DetailCode:   "preflight_port_in_use",
			DetailParams: pvs("port", port, "port_name", p.Name, "addr", addr, "error", err.Error())})
	}
}

// checkDiskSpace 复用 artifact 包的磁盘预检（含差额报告）。
// 产物大小未知时降级为警告：落盘安全性仍由临时文件 + sha256 保证。
func (o *Orchestrator) checkDiskSpace(ctx context.Context, m *manifest.Manifest, eff effective, report *PreflightReport) {
	destDir := releaseDir(eff.root, o.effectiveDeployVersion(ctx, m))
	if !eff.isLegacyLayout() {
		// 扁平单元的产物字节落在 Cupbearer 存储的 release 目录，再原地安装进
		// runtime-dir；按 releases/<version> 报路径会把预检指向不存在的目录。
		destDir = o.storageReleaseDir(m.Project, o.effectiveDeployVersion(ctx, m))
	}
	checked, err := diskSpaceCheck(ctx, m, destDir, o.creds)
	if err != nil {
		if errors.Is(err, artifact.ErrGrailSizeUnresolved) {
			// grail 解析失败已在 artifact 项阻断（同一根因）：磁盘项只报告"未预检"，
			// 否则 disk-space_failed 会把真因（信任锚/上游不可达）挤到一边。
			report.add(CheckResult{Project: m.Project, Name: "disk-space", Level: LevelWarning,
				Detail:     "artifact size unresolved, disk space not prechecked: " + err.Error(),
				DetailCode: "preflight_disk_space_unknown",
				DetailParams: pvs("source", m.Baremetal.Artifact.Source, "error", err.Error())})
			return
		}
		report.add(CheckResult{Project: m.Project, Name: "disk-space", Level: LevelBlocker, Detail: err.Error(),
			DetailCode: "preflight_disk_space_failed", DetailParams: pvs("path", destDir, "error", err.Error())})
		return
	}
	if !checked {
		report.add(CheckResult{Project: m.Project, Name: "disk-space", Level: LevelWarning,
			Detail:     fmt.Sprintf("artifact size unknown for source %s; disk space not prechecked", m.Baremetal.Artifact.Source),
			DetailCode: "preflight_disk_space_unknown", DetailParams: pvs("source", m.Baremetal.Artifact.Source)})
		return
	}
	report.add(CheckResult{Project: m.Project, Name: "disk-space", OK: true, Detail: "enough free space for artifact at " + destDir,
		DetailCode: "preflight_disk_space_ok", DetailParams: pvs("path", destDir)})
}

// checkArtifact 检查产物来源的可部署性（部署模式）：
//   - local_path：产物本体 + 同名 .sha256 旁路 + 两者内容一致，缺一必在
//     流水线 artifact 步失败——前置检查必须提前查出；
//   - grail：解析 + 端到端验签（信任锚 → 密钥环 → 项目密钥 → 清单），
//     失败即阻断；yank 的版本直接拒绝，宽限期版本允许钉住部署并给警告；
//   - ci_release：网络来源，可达性由磁盘预检的 HEAD 与流水线自身覆盖。
func (o *Orchestrator) checkArtifact(ctx context.Context, m *manifest.Manifest, eff effective, immutable bool, report *PreflightReport) {
	switch m.Baremetal.Artifact.Source {
	case "local_path":
		var err error
		if immutable {
			err = artifact.VerifyLocalVersion(m, releaseDir(eff.root, m.ServiceVersion))
		} else {
			err = artifact.VerifyLocalArtifact(m)
		}
		if err != nil {
			report.add(CheckResult{Project: m.Project, Name: "artifact", Level: LevelBlocker, Detail: err.Error(),
				DetailCode: "preflight_artifact_local_invalid", DetailParams: pvs("error", err.Error())})
			return
		}
		report.add(CheckResult{Project: m.Project, Name: "artifact", OK: true,
			Detail:     fmt.Sprintf("local_path artifact %s present; checksum sidecar matches", m.ResolveLocalPath()),
			DetailCode: "preflight_artifact_local_ok", DetailParams: pvs("path", m.ResolveLocalPath())})
	case "grail":
		detail, err := artifact.VerifyGrailSource(ctx, m, o.creds)
		if err != nil {
			report.add(CheckResult{Project: m.Project, Name: "artifact", Level: LevelBlocker, Detail: err.Error(),
				DetailCode: "preflight_artifact_grail_invalid", DetailParams: pvs("error", err.Error())})
			return
		}
		report.add(CheckResult{Project: m.Project, Name: "artifact", OK: true, Detail: detail,
			DetailCode: "preflight_artifact_grail_ok", DetailParams: pvs("status", detail)})
	}
}

func (o *Orchestrator) checkFileUpdateHooks(m *manifest.Manifest, report *PreflightReport) {
	for i, action := range m.Hooks.AfterFileUpdate {
		name := fmt.Sprintf("file-update-hook[%d]", i+1)
		var texts []string
		script := ""
		switch action.Type {
		case "shell":
			var err error
			script, err = hookScriptPath(m, &action)
			if err != nil {
				report.add(CheckResult{Project: m.Project, Name: name, Level: LevelBlocker, Detail: err.Error(),
					DetailCode: "preflight_hook_script_path_failed", DetailParams: pvs("error", err.Error())})
				continue
			}
			if err := syscall.Access(script, accessROK); err != nil {
				report.add(CheckResult{Project: m.Project, Name: name, Level: LevelBlocker,
					Detail:     fmt.Sprintf("hook script %s exists but is not readable: %v", script, err),
					DetailCode: "preflight_hook_script_not_readable", DetailParams: pvs("path", script, "error", err.Error())})
				continue
			}
			for _, value := range action.Env {
				texts = append(texts, value)
			}
		case "http":
			for _, value := range action.Headers {
				texts = append(texts, value)
			}
			texts = append(texts, action.Body)
		}
		if missing := o.hookSecretValues(texts...); len(missing) > 0 {
			report.add(CheckResult{Project: m.Project, Name: name, Level: LevelBlocker,
				Detail:     fmt.Sprintf("hook secret(s) %v not configured in credentials file (smoke_secrets)", missing),
				DetailCode: "preflight_hook_secrets_missing", DetailParams: pvs("secrets", missing)})
			continue
		}
		detail := fmt.Sprintf("shell script %s readable; secrets resolve; runs only after an artifact update or unfinished hook attempt", script)
		if action.Type == "http" {
			detail = "HTTP request validated; secrets resolve; request is deferred until an artifact update or unfinished hook attempt"
		}
		res := CheckResult{Project: m.Project, Name: name, OK: true, Detail: detail}
		if action.Type == "http" {
			res.DetailCode = "preflight_hook_http_ok"
		} else {
			res.DetailCode = "preflight_hook_shell_ok"
			res.DetailParams = pvs("path", script)
		}
		report.add(res)
	}
}

// checkDependencies 检查 Manifest 声明的依赖服务当前是否可达：
// required 不可达且不在本次范围内 → 阻断（执行期该项目会被跳过）；
// required 不可达但在本次范围内（本运行会先起它）→ 警告；
// optional 不可达 → 警告。
func (o *Orchestrator) checkDependencies(ctx context.Context, m *manifest.Manifest, byProject map[string]*manifest.Manifest, scopeSet map[string]bool, report *PreflightReport) {
	for _, d := range m.Facts.DependsOn {
		depRaw, ok := byProject[d.Project]
		if !ok {
			// 聚合校验应已拦截依赖缺失；双保险。
			report.add(CheckResult{Project: m.Project, Name: "dependency", Level: LevelBlocker,
				Detail:     fmt.Sprintf("declared dependency %q not found in aggregated manifests", d.Project),
				DetailCode: "preflight_dependency_not_found", DetailParams: pvs("dependency", d.Project)})
			continue
		}
		dep := o.resolveManifest(depRaw)
		err := o.checkDependencyLive(ctx, dep)
		if err == nil {
			report.add(CheckResult{Project: m.Project, Name: "dependency", OK: true,
				Detail:     fmt.Sprintf("dependency %s (%s) reachable", d.Project, d.Kind),
				DetailCode: "preflight_dependency_ok", DetailParams: pvs("dependency", d.Project, "kind", d.Kind)})
			continue
		}
		if d.Kind == "optional" {
			report.add(CheckResult{Project: m.Project, Name: "dependency", Level: LevelWarning,
				Detail:       fmt.Sprintf("optional dependency %s not reachable: %v", d.Project, err),
				DetailCode:   "preflight_dependency_optional_unreachable",
				DetailParams: pvs("dependency", d.Project, "error", err.Error())})
			continue
		}
		if scopeSet[d.Project] && !dep.IsExternal() {
			report.add(CheckResult{Project: m.Project, Name: "dependency", Level: LevelWarning,
				Detail:       fmt.Sprintf("required dependency %s not reachable now (%v), but it is in this run's scope and will be deployed first", d.Project, err),
				DetailCode:   "preflight_dependency_in_scope",
				DetailParams: pvs("dependency", d.Project, "error", err.Error())})
			continue
		}
		report.add(CheckResult{Project: m.Project, Name: "dependency", Level: LevelBlocker,
			Detail:       fmt.Sprintf("required dependency %s not reachable and not started by this run: %v", d.Project, err),
			DetailCode:   "preflight_dependency_required_unreachable",
			DetailParams: pvs("dependency", d.Project, "error", err.Error())})
	}
}
