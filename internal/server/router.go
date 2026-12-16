package server

import (
	"net/http"
	"os"

	"HA-Cupbearer/internal/bootstrap"
	"HA-Cupbearer/internal/delivery"
	distributionserver "HA-Cupbearer/internal/distribution/server"
	"HA-Cupbearer/internal/models"
	"HA-Cupbearer/internal/orchestrator"

	"github.com/gin-gonic/gin"
)

type Handler struct {
	cfg              *models.Config
	orch             *orchestrator.Orchestrator // nil = 编排关闭（零回归）
	deployToken      string
	operatorToken    string // 站点收养/退役的操作员批准令牌（契约 1.23.0）
	boot             *bootstrap.Engine // nil = 初始化层未装配
	webui            WebUIStatusSource // nil = 面板监督未装配
	distribution     DistributionStatus
	distributionNode *distributionserver.Server
	deliveries       *delivery.Service // nil = 交付面未装配（端点仍在，返回空列表）
}

func NewHandler(cfg *models.Config, orch *orchestrator.Orchestrator, deployToken string, boot *bootstrap.Engine, webui WebUIStatusSource) *Handler {
	return &Handler{cfg: cfg, orch: orch, deployToken: deployToken, boot: boot, webui: webui}
}

func NewRouter(cfg *models.Config, orch *orchestrator.Orchestrator, deployToken string, boot *bootstrap.Engine, webui WebUIStatusSource, distribution DistributionStatus, distributionNode *distributionserver.Server, deliveries *delivery.Service, operatorTokens ...string) *gin.Engine {
	router := gin.Default()
	handler := NewHandler(cfg, orch, deployToken, boot, webui)
	if len(operatorTokens) > 0 {
		handler.operatorToken = operatorTokens[0]
	}
	handler.distribution = distribution
	handler.distributionNode = distributionNode
	handler.deliveries = deliveries

	distributionAPI := router.Group("/api/v1/distribution")
	distributionAPI.Use(handler.operatorAuth)
	distributionAPI.GET("/artifacts", handler.getDistributionArtifacts)
	distributionAPI.POST("/artifacts/:project/:channel/:version/:action", handler.changeDistributionArtifact)
	// 镜像运维面（规格 §4）：同步历史与触发、镜像策略读写、下游节点详情。
	distributionAPI.GET("/sync/runs", handler.listDistributionSyncRuns)
	distributionAPI.POST("/sync/runs", handler.startDistributionSyncRun)
	distributionAPI.GET("/mirror/policy", handler.getDistributionMirrorPolicy)
	distributionAPI.POST("/mirror/policy/preview", handler.previewDistributionMirrorPolicy)
	distributionAPI.POST("/mirror/policy/apply", handler.applyDistributionMirrorPolicy)
	distributionAPI.GET("/nodes/:node", handler.getDistributionNodeDetail)

	router.GET("/healthz", handler.Healthz)

	api := router.Group("/api/v1")
	{
		api.GET("/healthz", handler.Healthz)
		api.GET("/manifest", handler.GetManifest)
		api.GET("/projects", handler.GetProjects)
		api.GET("/artifacts/:service/*filepath", handler.GetArtifact)

		// 部署编排面。只读端点不加鉴权（与既有只读面一致）；
		// 变更端点经 deployAuth 强制 X-Deploy-Token（fail-closed）。
		// orch == nil（orchestration.enabled=false）时全部返回 503，
		// 既有 4 个只读端点不受任何影响。
		// 组前缀写全路径（不嵌套在 api 下），与 MC-Contract 的
		// 路由级 drift 提取（单层 Group 前缀解析）保持可校验。
		deploy := router.Group("/api/v1/deploy")
		{
			deploy.GET("/manifests", handler.GetDeployManifests)
			deploy.GET("/validate", handler.GetDeployValidate)
			deploy.GET("/status", handler.GetDeployStatus)
			deploy.GET("/preflight", handler.GetDeployPreflight)
			deploy.GET("/runs", handler.GetDeployRuns)
			deploy.GET("/runs/:id", handler.GetDeployRun)
			deploy.GET("/discovery", handler.GetDeployDiscovery)
			deploy.GET("/release-channel", handler.getDeployReleaseChannel)
			deploy.POST("/release-channel", handler.deployAuth, handler.postDeployReleaseChannel)
			deploy.POST("/discovery/import", handler.deployAuth, handler.PostDeployDiscoveryImport)
			deploy.POST("/run", handler.deployAuth, handler.PostDeployRun)
			deploy.POST("/rollback", handler.deployAuth, handler.PostDeployRollback)
			// legacy 迁移面（规格 §5）：旧布局的常规更新被冻结，显式迁移是唯一
			// 入口；只读计划/记录面同样经 deployAuth（含摘要与盘上版本清单）。
			deploy.GET("/migrations", handler.deployAuth, handler.GetDeployMigrations)
			deploy.POST("/migrate", handler.deployAuth, handler.PostDeployMigrate)
			deploy.POST("/panel/projects", handler.deployAuth, handler.PostPanelProject)
			deploy.POST("/container/trigger", handler.deployAuth, handler.PostDeployContainerTrigger)
			// 交付版本面（契约 1.18.0）：两个只读端点与既有只读面一致，
			// 批准与应用经 deployAuth 强制 X-Deploy-Token（fail-closed）。
			deploy.GET("/deliveries", handler.GetDeployDeliveries)
			// 快照目录面（契约 1.19.0 §9）：基线载荷含业务状态，四个端点全部
			// 要求部署令牌（未配置令牌时 fail-closed 503）。
			deploy.GET("/snapshots", handler.deployAuth, handler.GetDeploySnapshots)
			deploy.GET("/snapshots/:snapshot", handler.deployAuth, handler.GetDeploySnapshot)
			deploy.DELETE("/snapshots/:snapshot", handler.deployAuth, handler.DeleteDeploySnapshot)
			deploy.GET("/snapshots/:snapshot/download", handler.deployAuth, handler.DownloadDeploySnapshot)
			deploy.GET("/deliveries/:delivery", handler.GetDeployDelivery)
			deploy.POST("/deliveries/:delivery/approve", handler.deployAuth, handler.PostDeployDeliveryApprove)
			deploy.POST("/deliveries/:delivery/apply", handler.deployAuth, handler.PostDeployDeliveryApply)
			// 静态站点面（契约 1.23.0）：只读清单/详情不加鉴权；adopt/retire
			// 只派生计划（deployAuth）；批准走独立的 X-Operator-Token
			// （siteOperatorAuth，fail-closed）；apply/rollback/certificate/
			// verify 走 deployAuth。
			deploy.GET("/sites", handler.GetDeploySites)
			deploy.GET("/sites/:site", handler.GetDeploySite)
			deploy.POST("/sites/:site/adopt", handler.deployAuth, handler.PostDeploySiteAdopt)
			deploy.POST("/sites/:site/approve", handler.siteOperatorAuth, handler.PostDeploySiteApprove)
			deploy.POST("/sites/:site/apply", handler.deployAuth, handler.PostDeploySiteApply)
			deploy.POST("/sites/:site/certificate", handler.deployAuth, handler.PostDeploySiteCertificate)
			deploy.POST("/sites/:site/rollback", handler.deployAuth, handler.PostDeploySiteRollback)
			deploy.POST("/sites/:site/retire", handler.deployAuth, handler.PostDeploySiteRetire)
			deploy.POST("/sites/:site/verify", handler.deployAuth, handler.PostDeploySiteVerify)
		}

		// 首次运行初始化面（独立于 orchestration.enabled；变更面经
		// operatorAuth 强制 X-Deploy-Token，fail-closed）。组前缀写全路径，
		// 与 MC-Contract 的路由级 drift 提取（单层 Group 前缀解析）保持可校验。
		bootstrapGroup := router.Group("/api/v1/deploy/bootstrap")
		{
			bootstrapGroup.GET("/status", handler.GetBootstrapStatus)
			bootstrapGroup.GET("/infra", handler.GetBootstrapInfra)
			bootstrapGroup.POST("/infra/mysql", handler.operatorAuth, handler.PostBootstrapInfraMySQL)
			bootstrapGroup.POST("/infra/redis", handler.operatorAuth, handler.PostBootstrapInfraRedis)
			bootstrapGroup.POST("/credential-hints", handler.operatorAuth, handler.PostBootstrapCredentialHints)
			bootstrapGroup.POST("/plan", handler.operatorAuth, handler.PostBootstrapPlan)
			bootstrapGroup.POST("/run", handler.operatorAuth, handler.PostBootstrapRun)
			bootstrapGroup.GET("/runs", handler.GetBootstrapRuns)
			bootstrapGroup.GET("/runs/:id", handler.GetBootstrapRun)
		}
		// 面板监督状态：GetWebUIStatus 在 GetWebUI 既有形状上透传
		// panel_* 稳定码（message_code/message_params 伴生字段）。
		api.GET("/deploy/webui", handler.GetWebUIStatus)
	}

	router.NoRoute(func(c *gin.Context) {
		c.JSON(http.StatusNotFound, gin.H{
			"success": false,
			"message": "route not found",
			"path":    c.Request.URL.Path,
		})
	})

	_ = os.MkdirAll(cfg.Storage.ArtifactsRoot, 0o755)

	return router
}
