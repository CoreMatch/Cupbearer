package server

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"HA-Cupbearer/internal/orchestrator"

	"github.com/gin-gonic/gin"
)

// 部署编排端点。设计边界：
//   - 只读面（manifests/validate/status/runs）与现有只读端点一致，不加鉴权，
//     服务默认仅绑回环的既有约束不变；
//   - 变更面（run/rollback）必须携带 X-Deploy-Token，令牌来自本地凭据文件；
//     未配置令牌时一律 503（fail-closed），任何情况下不放开为无鉴权。
//     运维面板（Cupbearer WebUI）作为操作面时由服务端持有并转发该令牌，
//     浏览器端不接触凭据——因此校验只认请求头，不依赖任何前端行为。

func (h *Handler) orchestrationDisabled(c *gin.Context) bool {
	if h.orch == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"message": "orchestration disabled (config: orchestration.enabled=false)",
		})
		return true
	}
	return false
}

// deployAuth 是变更端点的令牌校验中间件（仅认 X-Deploy-Token 请求头）。
func (h *Handler) deployAuth(c *gin.Context) {
	if h.orch == nil {
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"message": "orchestration disabled (config: orchestration.enabled=false)",
		})
		return
	}
	if h.deployToken == "" {
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"message": "deploy token not configured; refusing unauthenticated deployment (fail-closed)",
		})
		return
	}
	got := c.GetHeader("X-Deploy-Token")
	if subtle.ConstantTimeCompare([]byte(got), []byte(h.deployToken)) != 1 {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
			"success": false,
			"message": "invalid or missing X-Deploy-Token",
		})
		return
	}
	c.Next()
}

func (h *Handler) GetDeployManifests(c *gin.Context) {
	if h.orchestrationDisabled(c) {
		return
	}
	manifests, rep := h.orch.Load()

	type view struct {
		orchestrator.ActionCapabilities
		AvailableVersions []string `json:"available_versions,omitempty"`
		Project           string   `json:"project"`
		Kind              string   `json:"kind"`
		DisplayName       string   `json:"display_name"`
		Group             string   `json:"group"`
		ServiceVersion    string   `json:"service_version"`
		Manager           string   `json:"manager"`
		SourcePath        string   `json:"source_path"`
		Imported          bool     `json:"imported"`
		// ArtifactSource 是清单声明的裸金属产物来源
		//（local_path | ci_release | grail；external/plugin 类与未声明为
		// 空串）。契约 ha-cupbearer.yaml v1.5.0：供运维向导展示与核对
		// 来源声明，纯增量字段。
		ArtifactSource string `json:"artifact_source"`
		// FileUpdateHookCount 让操作面在部署前可见文件更新动作的数量。
		FileUpdateHookCount int `json:"file_update_hook_count"`
		// MergeDelay 是裸机单元解析后的延迟合并间隔秒（契约 1.19.0
		// manifests.view.merge_delay；容器/插件/external 单元为 0）。
		MergeDelay int `json:"merge_delay,omitempty"`
		// 契约 1.19.0：清单视图同时给出部署单元的运行时目录、可执行文件路径、
		// 布局与迁移要求、声明的受保护路径（容器/插件/external 单元不出现）。
		orchestrator.BaremetalFace
	}
	views := make([]view, 0, len(manifests))
	for _, m := range manifests {
		manager := m.Baremetal.Process.Manager
		artifactSource := m.Baremetal.Artifact.Source
		if m.IsExternal() {
			manager = ""
			artifactSource = ""
		}
		if m.IsPlugin() {
			manager = "plugin"
			artifactSource = ""
		}
		mergeDelay := 0
		if !m.IsExternal() && !m.IsPlugin() && m.Baremetal.Install.Root != "" {
			mergeDelay = h.orch.MergeDelaySeconds(m)
		}
		capabilities, versions := h.orch.DeploymentOptions(m)
		views = append(views, view{
			ActionCapabilities:  capabilities,
			AvailableVersions:   versions,
			Project:             m.Project,
			Kind:                m.Kind,
			DisplayName:         m.DisplayName,
			Group:               m.Group,
			ServiceVersion:      m.ServiceVersion,
			Manager:             manager,
			SourcePath:          m.SourcePath,
			Imported:            h.orch.IsImportedManifest(m.SourcePath),
			ArtifactSource:      artifactSource,
			FileUpdateHookCount: len(m.Hooks.AfterFileUpdate),
			MergeDelay:          mergeDelay,
			BaremetalFace:       h.orch.ManifestBaremetalFace(m),
		})
	}

	loadErrors := make([]string, 0, len(rep.Errors))
	loadErrors = append(loadErrors, rep.Errors...)

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "manifests aggregated",
		"data": gin.H{
			"count":    len(manifests),
			"projects": views,
			"errors":   loadErrors,
			// 契约 1.19.0：服务端真正执行的批量上限（run/rollback 按它拒绝）。
			"limits": h.orch.OrchestrationLimits(),
			// i18n 伴生字段：与 errors 同序；旧客户端可忽略。
			"error_messages": rep.ErrorMessages,
		},
	})
}

func (h *Handler) GetDeployValidate(c *gin.Context) {
	if h.orchestrationDisabled(c) {
		return
	}
	_, rep := h.orch.Load()
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "validation executed",
		"data": gin.H{
			"ok":       rep.OK(),
			"errors":   rep.Errors,
			"warnings": rep.Warnings,
			// i18n 伴生字段：与上方数组同序；旧客户端可忽略。
			"error_messages":   rep.ErrorMessages,
			"warning_messages": rep.WarningMessages,
		},
	})
}

func (h *Handler) GetDeployStatus(c *gin.Context) {
	if h.orchestrationDisabled(c) {
		return
	}
	report, err := h.orch.Status(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": "failed to collect status",
			"error":   err.Error(),
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "status collected",
		"data":    report,
	})
}

func (h *Handler) GetDeployRuns(c *gin.Context) {
	if h.orchestrationDisabled(c) {
		return
	}
	summaries, err := h.orch.ListRuns()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": "failed to list runs",
			"error":   err.Error(),
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "runs listed",
		"data": gin.H{
			"runs": summaries,
		},
	})
}

// GetDeployPreflight 只读前置检查：把部署前能查的问题一次查全、一次报全，
// 输出分级为阻断项（拒绝执行）与警告项（可继续但有风险）。
// 查询参数：projects（逗号分隔）与/或 group 指定范围，空=全部。
func (h *Handler) GetDeployPreflight(c *gin.Context) {
	if h.orchestrationDisabled(c) {
		return
	}
	var projects []string
	for _, p := range strings.Split(c.Query("projects"), ",") {
		if p = strings.TrimSpace(p); p != "" {
			projects = append(projects, p)
		}
	}

	var targets map[string]string
	if raw := c.Query("target_versions"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &targets); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "invalid target_versions"})
			return
		}
	}
	report, err := h.orch.PreflightDeploy(c.Request.Context(), projects, c.Query("group"), targets)
	if err != nil {
		var verr *orchestrator.ErrValidation
		if errors.As(err, &verr) {
			c.JSON(http.StatusBadRequest, gin.H{
				"success": false,
				"message": "manifest validation failed",
				"data":    gin.H{"errors": verr.Errors, "error_messages": verr.Messages},
			})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": err.Error(),
		})
		return
	}

	msg := "preflight passed"
	if report.HasBlockers() {
		msg = fmt.Sprintf("preflight found %d blocker(s); a run would be refused", len(report.Blockers))
	} else if len(report.Warnings) > 0 {
		msg = fmt.Sprintf("preflight passed with %d warning(s)", len(report.Warnings))
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": msg,
		"data":    report,
	})
}

func (h *Handler) GetDeployRun(c *gin.Context) {
	if h.orchestrationDisabled(c) {
		return
	}
	run, err := h.orch.GetRun(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"success": false,
			"message": "run not found",
			"error":   err.Error(),
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "run loaded",
		"data":    run,
	})
}

func (h *Handler) PostDeployRun(c *gin.Context) {
	var opts orchestrator.RunOptions
	if err := c.ShouldBindJSON(&opts); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "invalid deploy payload"})
		return
	}

	run, err := h.orch.StartRun(opts)
	if err != nil {
		if errors.Is(err, orchestrator.ErrRunInProgress) {
			c.JSON(http.StatusConflict, gin.H{
				"success": false,
				"message": err.Error(),
			})
			return
		}
		var verr *orchestrator.ErrValidation
		if errors.As(err, &verr) {
			c.JSON(http.StatusBadRequest, gin.H{
				"success": false,
				"message": "manifest validation failed; run refused",
				"data":    gin.H{"errors": verr.Errors, "error_messages": verr.Messages},
			})
			return
		}
		var perr *orchestrator.ErrPreflightBlocked
		if errors.As(err, &perr) {
			c.JSON(http.StatusBadRequest, gin.H{
				"success": false,
				"message": "preflight blocked; run refused",
				"data":    gin.H{"preflight": perr.Report},
			})
			return
		}
		// 契约 1.19.0：范围超过 orchestration.limits.max_batch 的运行在任何
		// 副作用之前被拒绝，稳定码 run_batch_too_large + 参数。
		if batch, ok := batchRefusal(err); ok {
			c.JSON(http.StatusBadRequest, gin.H{
				"success": false,
				"message": "deployment scope exceeds the effective orchestration limit; run refused",
				"code":    batch.Code(),
				"params":  batch.RefusalParams(),
			})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": err.Error(),
		})
		return
	}

	c.JSON(http.StatusAccepted, gin.H{
		"success": true,
		"message": "run started",
		"data":    run,
	})
}

// availableReleaseChannels 是发布通道可选值（default 表示不覆盖、沿用各项目清单声明）。
var availableReleaseChannels = []string{"default", "release", "candidate", "ci"}

func (h *Handler) getDeployReleaseChannel(c *gin.Context) {
	if h.orch == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"message": "orchestration disabled (config: orchestration.enabled=false)",
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": gin.H{
			"channel":   h.orch.ReleaseChannel(),
			"available": availableReleaseChannels,
		},
	})
}

func (h *Handler) postDeployReleaseChannel(c *gin.Context) {
	if h.orch == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"message": "orchestration disabled (config: orchestration.enabled=false)",
		})
		return
	}
	var body struct {
		Channel string `json:"channel"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "invalid release-channel payload"})
		return
	}
	if err := h.orch.SetReleaseChannel(body.Channel); err != nil {
		out := gin.H{"success": false, "message": err.Error()}
		// 非法通道值 → 稳定码 release_channel_invalid（message 逐字不变；
		// 落盘失败等其它错误不带码）。
		if strings.Contains(err.Error(), "非法发布通道") {
			out["code"] = "release_channel_invalid"
			out["params"] = map[string]any{"channel": body.Channel, "available": availableReleaseChannels}
		}
		c.JSON(http.StatusBadRequest, out)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": gin.H{
			"channel":   h.orch.ReleaseChannel(),
			"available": availableReleaseChannels,
		},
	})
}

func (h *Handler) PostDeployRollback(c *gin.Context) {
	var body struct {
		Project string `json:"project"`
		To      string `json:"to"`
		Cascade bool   `json:"cascade"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Project == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "project is required",
		})
		return
	}

	run, err := h.orch.Rollback(body.Project, body.To, body.Cascade)
	if err != nil {
		if errors.Is(err, orchestrator.ErrRunInProgress) {
			c.JSON(http.StatusConflict, gin.H{
				"success": false,
				"message": err.Error(),
			})
			return
		}
		var verr *orchestrator.ErrValidation
		if errors.As(err, &verr) {
			c.JSON(http.StatusBadRequest, gin.H{
				"success": false,
				"message": "manifest validation failed; rollback refused",
				"data":    gin.H{"errors": verr.Errors, "error_messages": verr.Messages},
			})
			return
		}
		var perr *orchestrator.ErrPreflightBlocked
		if errors.As(err, &perr) {
			c.JSON(http.StatusBadRequest, gin.H{
				"success": false,
				"message": "preflight blocked; rollback refused",
				"data":    gin.H{"preflight": perr.Report},
			})
			return
		}
		out := gin.H{
			"success": false,
			"message": err.Error(),
		}
		// 契约 1.19.0：级联展开后超限的回滚同样在任何副作用之前被拒绝。
		if batch, ok := batchRefusal(err); ok {
			out["code"] = batch.Code()
			out["params"] = batch.RefusalParams()
			c.JSON(http.StatusBadRequest, out)
			return
		}
		// 稳定码伴生（code-first i18n）：message 逐字不变，回滚目标不可用
		// 类拒绝额外带 code/params；其余拒绝保持既有形状。
		if code, params, ok := classifyRollbackRefusal(err, body.Project, body.To); ok {
			out["code"] = code
			if len(params) > 0 {
				out["params"] = params
			}
		}
		c.JSON(http.StatusBadRequest, out)
		return
	}

	c.JSON(http.StatusAccepted, gin.H{
		"success": true,
		"message": "rollback started",
		"data":    run,
	})
}

// PostDeployContainerTrigger 一键触发整套容器编排（容器路径的默认交互）：
// 按清单已发布镜像引用生成 override，叠加平台 compose 模板执行
// `docker compose up -d`，结果如实记入运行记录。编排器在此路径不做
// 逐容器管理（那是 runtime=container 的可选能力）。
func (h *Handler) PostDeployContainerTrigger(c *gin.Context) {
	run, err := h.orch.TriggerContainerStack()
	if err != nil {
		if errors.Is(err, orchestrator.ErrRunInProgress) {
			c.JSON(http.StatusConflict, gin.H{
				"success": false,
				"message": err.Error(),
			})
			return
		}
		var verr *orchestrator.ErrValidation
		if errors.As(err, &verr) {
			c.JSON(http.StatusBadRequest, gin.H{
				"success": false,
				"message": "manifest validation failed; trigger refused",
				"data":    gin.H{"errors": verr.Errors, "error_messages": verr.Messages},
			})
			return
		}
		out := gin.H{
			"success": false,
			"message": err.Error(),
		}
		// 稳定码伴生（code-first i18n，message 逐字不变）：容器路径的一键
		// 触发拒绝按特征片段归因；未识别的错误不带码（消费端回退原文）。
		if code, params, ok := classifyContainerTriggerRefusal(err); ok {
			out["code"] = code
			if len(params) > 0 {
				out["params"] = params
			}
		}
		c.JSON(http.StatusBadRequest, out)
		return
	}

	c.JSON(http.StatusAccepted, gin.H{
		"success": true,
		"message": "container trigger started",
		"data":    run,
	})
}

// --- 拒绝响应的稳定码归因（code-first i18n） ---
//
// 以下拒绝文本源自 internal/orchestrator 的纯文本错误（该包的错误尚未
// 结构化，且归另一条工作线所有）。服务层在职责范围内按特征片段为响应
// 补稳定码：message 逐字保留中文原文（消费端未登记 code 时回退渲染），
// params 只放端点已知、展示所需的标量。orchestrator 侧文案变化时这些
// 归因会静默退化为"无码"，不会误标。

// batchRefusal 识别批量上限拒绝（400 run_batch_too_large）：命中时返回错误
// 本身以携带 Code()/RefusalParams()，未命中返回 false。
func batchRefusal(err error) (*orchestrator.ErrBatchTooLarge, bool) {
	var batch *orchestrator.ErrBatchTooLarge
	if errors.As(err, &batch) {
		return batch, true
	}
	return nil, false
}

// classifyRollbackRefusal 识别回滚目标不可用类拒绝（目标版本摘要未记录、
// 目标镜像已被清理、没有可回滚的前一版本）→ rollback_not_available。
func classifyRollbackRefusal(err error, project, to string) (string, map[string]any, bool) {
	msg := err.Error()
	markers := []string{
		"无法钉死回滚目标", // 运行记录中没有该版本的镜像摘要
		"目标镜像已不存在", // 摘要在本机已被清理
		"no previous version to roll back to",
	}
	for _, marker := range markers {
		if strings.Contains(msg, marker) {
			params := map[string]any{"project": project}
			if to != "" {
				params["target"] = to
			}
			return "rollback_not_available", params, true
		}
	}
	return "", nil, false
}

// classifyContainerTriggerRefusal 识别容器一键触发的拒绝归因：
// docker 守护不可达 → container_stack_docker_unavailable（reason 为
// 原始成因）；容器路径没有任何已发布镜像引用可编排 →
// container_stack_no_enabled_projects。
func classifyContainerTriggerRefusal(err error) (string, map[string]any, bool) {
	msg := err.Error()
	const dockerPrefix = "docker daemon unreachable or not permitted: "
	if strings.HasPrefix(msg, dockerPrefix) {
		return "container_stack_docker_unavailable",
			map[string]any{"reason": strings.TrimPrefix(msg, dockerPrefix)}, true
	}
	if strings.Contains(msg, "无可触发的已发布镜像引用") {
		return "container_stack_no_enabled_projects", nil, true
	}
	return "", nil, false
}

func (h *Handler) PostPanelProject(c *gin.Context) {
	var req struct {
		Project string `json:"project" binding:"required"`
		Action  string `json:"action" binding:"required,oneof=enable remove"`
		PanelID int    `json:"panel_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "project and a valid action are required", "code": "panel_project_invalid_request"})
		return
	}
	outcome, err := h.orch.SetPanelProjectEnabled(c.Request.Context(), req.Project, req.Action == "enable", req.PanelID)
	if err != nil {
		status := http.StatusBadRequest
		code := "panel_project_operation_failed"
		if errors.Is(err, orchestrator.ErrRunInProgress) {
			status = http.StatusConflict
			code = "panel_project_busy"
		}
		c.JSON(status, gin.H{"success": false, "message": err.Error(), "code": code})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": outcome, "data": gin.H{"project": req.Project, "outcome": outcome}})
}

// PostDeployMigrate 是 legacy 单元的显式迁移入口（规格 §5 / 决策 D1）：旧
// 布局的常规更新被冻结，只有这里会动它。dry_run 只出计划、零写入；不可迁移
// 出 409 并附逐单元计划，跑了但没验证通过同样出 409 并附冻结中的记录——
// 绝不静默半途迁移。
func (h *Handler) PostDeployMigrate(c *gin.Context) {
	if h.orchestrationDisabled(c) {
		return
	}
	var body struct {
		Project string `json:"project"`
		DryRun  bool   `json:"dry_run,omitempty"`
	}
	if err := c.ShouldBindJSON(&body); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "invalid migrate payload"})
		return
	}
	if strings.TrimSpace(body.Project) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "project is required"})
		return
	}
	rec, err := h.orch.MigrateLegacy(c.Request.Context(), body.Project, body.DryRun)
	var blocked *orchestrator.ErrMigrationBlocked
	if errors.As(err, &blocked) {
		c.JSON(http.StatusConflict, gin.H{
			"success": false,
			"message": "the unit cannot be migrated yet; nothing was changed",
			"code":    orchestrator.CodeLayoutMigrationRequired,
			"data":    gin.H{"plan": blocked.Plan},
		})
		return
	}
	if err != nil {
		out := gin.H{"success": false, "message": err.Error()}
		if rec != nil {
			// 迁移已开跑但未通过验证：记录留在盘上，冻结继续生效。
			out["code"] = rec.ReasonCode
			out["data"] = rec
			c.JSON(http.StatusConflict, out)
			return
		}
		c.JSON(http.StatusBadRequest, out)
		return
	}
	message := "legacy layout migrated and verified"
	if rec.State == orchestrator.MigrationPlanned {
		message = "migration plan only; nothing was changed"
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": message, "data": rec})
}

// GetDeployMigrations 只读迁移面：全部落盘记录，可按单元取显式迁移计划。
// 计划含摘要与盘上版本清单，与快照目录面同样要求部署令牌（fail-closed）。
func (h *Handler) GetDeployMigrations(c *gin.Context) {
	if h.orchestrationDisabled(c) {
		return
	}
	out := gin.H{"migrations": h.orch.Migrations()}
	if project := strings.TrimSpace(c.Query("project")); project != "" {
		plan, err := h.orch.MigrationPlan(project)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": err.Error()})
			return
		}
		out["plan"] = plan
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true, "message": "legacy layout migrations listed", "data": out})
}
