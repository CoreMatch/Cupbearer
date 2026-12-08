package orchestrator

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"HA-Cupbearer/internal/discovery"
	"HA-Cupbearer/internal/docker"
	"HA-Cupbearer/internal/manifest"
	"HA-Cupbearer/internal/models"
)

// IsImportedManifest distinguishes operator imports from ordinary scanned manifests.
func (o *Orchestrator) IsImportedManifest(sourcePath string) bool {
	return discovery.IsImportedSource(o.importedManifestsDir(), sourcePath)
}

func (o *Orchestrator) Discover(ctx context.Context) (discovery.DiscoveryReport, []string) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	snapshot, warnings, warningMsgs := o.discoverySnapshot(ctx)
	existing, rep := o.Load()
	if !rep.OK() {
		// 清单校验错误并入发现告警：中文文本进 warnings，结构化条目
		// 按 manifest 伴生数组同序透传（越界时回退纯 text）。
		for i, e := range rep.Errors {
			warnings = append(warnings, e)
			if i < len(rep.ErrorMessages) {
				warningMsgs = append(warningMsgs, rep.ErrorMessages[i])
			} else {
				warningMsgs = append(warningMsgs, models.Plain(e))
			}
		}
	}
	report := discovery.Scan(ctx, o.cfg.Orchestration.DeploymentRoots, o.importedManifestsDir(), snapshot, existing)
	report.WarningMessages = warningMsgs
	return report, warnings
}

func (o *Orchestrator) discoverySnapshot(ctx context.Context) (discovery.Snapshot, []string, []models.Message) {
	var snapshot discovery.Snapshot
	var warnings []string
	var warningMsgs []models.Message
	add := func(code, text, cause string) {
		warnings = append(warnings, text)
		warningMsgs = append(warningMsgs, models.Msg(code, text, map[string]any{"cause": cause}))
	}

	processes, err := discovery.ReadProcesses("/proc")
	if err != nil {
		add("discovery_warn_proc_read", "读取 /proc 失败："+err.Error(), err.Error())
	} else {
		snapshot.Processes = processes
	}
	if o.cfg.Orchestration.Tinyvisor.URL != "" {
		scripts, err := o.tv.List(ctx)
		if err != nil {
			add("discovery_warn_tinyvisor_read", "读取 Tinyvisor 脚本失败："+err.Error(), err.Error())
		} else {
			for _, script := range scripts {
				snapshot.Scripts = append(snapshot.Scripts, discovery.Script{
					Name: script.Name, WorkDir: script.WorkDir, Content: script.Content,
				})
			}
		}
	}
	if lister, ok := o.docker.(interface {
		ListComposeContainers(context.Context) ([]docker.ComposeContainerRef, error)
	}); ok {
		containers, err := lister.ListComposeContainers(ctx)
		if err != nil {
			add("discovery_warn_compose_read", "读取 Compose 容器失败："+err.Error(), err.Error())
		} else {
			for _, container := range containers {
				snapshot.Containers = append(snapshot.Containers, discovery.Container{
					Name: container.Name, Project: container.Project, WorkingDir: container.WorkingDir,
				})
			}
		}
	}
	return snapshot, warnings, warningMsgs
}

func (o *Orchestrator) ImportDiscovered(ctx context.Context, input discovery.ImportRequest) (discovery.ImportResult, error) {
	input = discovery.NormalizeImportRequest(input)
	configured := input.ConfiguredDirectory != ""
	if configured && (input.ImportManifests || len(input.Items) > 0) {
		return discovery.ImportResult{}, discovery.NewValidationError("discovery_validate_takeover_directory_only", "configured_directory", "接管仅接受服务目录", nil)
	}
	if !configured && !input.ImportManifests && len(input.Items) == 0 {
		return discovery.ImportResult{}, discovery.NewValidationError("discovery_validate_items_required", "items", "请至少选择一个项目", nil)
	}
	if len(input.Items) > discovery.MaxDirectoryEntries {
		return discovery.ImportResult{}, discovery.NewValidationError("discovery_validate_items_limit", "items", "单次最多导入 256 个项目", map[string]any{"count": len(input.Items), "max": discovery.MaxDirectoryEntries})
	}
	root, err := discovery.ValidateRoot(o.cfg.Orchestration.DeploymentRoots, input.Root)
	if err != nil {
		return discovery.ImportResult{}, err
	}

	o.importMu.Lock()
	defer o.importMu.Unlock()

	report, _ := o.Discover(ctx)
	candidates := make(map[string]discovery.Candidate)
	var skipped []discovery.ImportedManifestSkip
	if input.ImportManifests {
		input.Items = nil
	}
	for _, rootReport := range report.Roots {
		if rootReport.Root != root {
			continue
		}
		for _, candidate := range rootReport.Candidates {
			candidates[candidate.Directory] = candidate
			if input.ImportManifests && candidate.ExistingManifest && !candidate.Imported {
				if !candidate.Importable {
					blockerCodes := make([]string, 0, len(candidate.BlockerMessages))
					for _, bm := range candidate.BlockerMessages {
						blockerCodes = append(blockerCodes, bm.Code)
					}
					skipped = append(skipped, discovery.ImportedManifestSkip{
						Directory:    candidate.Directory,
						Project:      candidate.Project,
						Reason:       strings.Join(candidate.Blockers, "；"),
						ReasonCode:   "discovery_import_skip_blockers",
						ReasonParams: map[string]any{"blockers": append([]string(nil), candidate.Blockers...), "blocker_codes": blockerCodes},
					})
					continue
				}
				input.Items = append(input.Items, discovery.ImportItem{
					Directory:    candidate.Directory,
					Project:      candidate.Project,
					DisplayName:  candidate.DisplayName,
					Manager:      candidate.ImportManager,
					Port:         candidate.Port,
					HealthPath:   candidate.HealthPath,
					HealthStatus: candidate.HealthStatus,
				})
			}
		}
	}
	if configured {
		directory, err := discovery.ValidateImportDirectory(root, input.ConfiguredDirectory, true)
		if err != nil {
			return discovery.ImportResult{}, err
		}
		c, ok := candidates[directory]
		if !ok || !c.Importable || !c.ExistingManifest || c.Settings == nil {
			return discovery.ImportResult{}, discovery.NewValidationError("discovery_validate_takeover_unconfirmed", "configured_directory", "无法从现有服务清单与配置确认接管信息，请重新读取", map[string]any{"directory": directory})
		}
		if input.SettingsRevision != c.Settings.Revision {
			return discovery.ImportResult{}, discovery.NewValidationError("discovery_validate_settings_revision_stale", "settings_revision", "服务配置或清单已变更，请重新读取后确认", map[string]any{"directory": directory})
		}
		input.Items = []discovery.ImportItem{{Directory: directory, Project: c.Project, DisplayName: c.DisplayName, Manager: c.ImportManager, Port: c.Settings.Port, HealthPath: c.HealthPath, HealthStatus: c.HealthStatus}}
	}
	if input.ImportManifests && len(input.Items) == 0 {
		return discovery.ImportResult{}, discovery.NewValidationError("discovery_validate_no_manifests_found", "items", "没有发现可导入的 deploy-manifest.yaml", nil)
	}
	sort.Slice(skipped, func(i, j int) bool { return skipped[i].Directory < skipped[j].Directory })

	existing, rep := o.Load()
	if !rep.OK() {
		return discovery.ImportResult{}, fmt.Errorf("现有清单校验失败：%v", rep.Errors)
	}
	known := make(map[string]string)
	ports := make(map[int]string)
	for _, m := range existing {
		known[m.Project] = m.SourcePath
		for _, port := range m.Facts.Ports {
			if port.Port > 0 {
				ports[port.Port] = m.Project
			}
		}
	}

	manifests := make([]*manifest.Manifest, 0, len(input.Items))
	seenDirectories := make(map[string]bool)
	for _, item := range input.Items {
		directory, err := discovery.ValidateImportDirectory(root, item.Directory, configured || input.ImportManifests)
		if err != nil {
			return discovery.ImportResult{}, err
		}
		if seenDirectories[directory] {
			return discovery.ImportResult{}, discovery.NewValidationError("discovery_validate_directory_duplicate", "directory", "同一目录不能重复导入："+directory, map[string]any{"directory": directory})
		}
		seenDirectories[directory] = true
		candidate, ok := candidates[directory]
		if !ok {
			return discovery.ImportResult{}, discovery.NewValidationError("discovery_validate_directory_unseen", "directory", "目录未通过发现检查："+directory, map[string]any{"directory": directory})
		}
		if candidate.Imported || candidate.Runtime == "container" || (candidate.ExistingManifest && !input.ImportManifests && !configured) {
			return discovery.ImportResult{}, discovery.NewValidationError("discovery_validate_directory_not_importable", "directory", "该目录当前不可导入："+directory, map[string]any{"directory": directory})
		}
		if input.ImportManifests && !candidate.ExistingManifest {
			return discovery.ImportResult{}, discovery.NewValidationError("discovery_validate_directory_no_manifest", "directory", "该目录没有 deploy-manifest.yaml："+directory, map[string]any{"directory": directory})
		}
		if previous := known[item.Project]; previous != "" {
			if input.ImportManifests {
				skipped = append(skipped, discovery.ImportedManifestSkip{Directory: directory, Project: item.Project, Reason: "项目名重复：" + item.Project + "（" + previous + "）",
					ReasonCode: "discovery_import_skip_project_duplicate", ReasonParams: map[string]any{"project": item.Project, "source": previous}})
				continue
			}
			return discovery.ImportResult{}, discovery.NewValidationError("discovery_validate_project_duplicate", "project", "项目名已存在："+item.Project+"（"+previous+"）", map[string]any{"project": item.Project, "source": previous})
		}
		if previous := ports[item.Port]; previous != "" && previous != item.Project {
			if input.ImportManifests {
				skipped = append(skipped, discovery.ImportedManifestSkip{Directory: directory, Project: item.Project, Reason: fmt.Sprintf("端口 %d 已由项目 %s 声明", item.Port, previous),
					ReasonCode: "discovery_import_skip_port_taken", ReasonParams: map[string]any{"port": item.Port, "project": previous}})
				continue
			}
			return discovery.ImportResult{}, discovery.NewValidationError("discovery_validate_port_taken", "port", fmt.Sprintf("端口 %d 已由项目 %s 声明", item.Port, previous), map[string]any{"port": item.Port, "project": previous})
		}
		known[item.Project] = directory
		ports[item.Port] = item.Project
		m, err := discovery.BuildImportedManifest(item, directory, "")
		if err != nil {
			return discovery.ImportResult{}, err
		}
		if configured {
			m.ServiceVersion = candidate.Settings.Version
		}
		manifests = append(manifests, m)
	}
	sort.Slice(skipped, func(i, j int) bool { return skipped[i].Directory < skipped[j].Directory })
	sort.Slice(manifests, func(i, j int) bool { return manifests[i].Project < manifests[j].Project })

	created, err := discovery.WriteBatch(o.importedManifestsDir(), manifests)
	if err != nil {
		return discovery.ImportResult{}, err
	}
	result := discovery.ImportResult{
		Imported: make([]discovery.ImportedProject, 0, len(created)),
		Skipped:  append([]discovery.ImportedManifestSkip{}, skipped...),
	}
	for i, path := range created {
		result.Imported = append(result.Imported, discovery.ImportedProject{
			Project: manifests[i].Project, SourcePath: strings.TrimSpace(path),
		})
	}
	return result, nil
}
