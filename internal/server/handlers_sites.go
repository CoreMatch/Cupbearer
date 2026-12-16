package server

// 静态站点端点（契约 ha-cupbearer.yaml 1.23.0 /api/v1/deploy/sites*）。
//
// 鉴权边界：
//   - 只读面（清单、详情）与既有部署只读面一致，不加鉴权；
//   - adopt/retire/apply/rollback/certificate/verify 经 deployAuth
//     （X-Deploy-Token，fail-closed）；adopt/retire 只派生计划，不改面板；
//   - approve 走独立的 X-Operator-Token（目标侧操作员批准权威）：部署令牌、
//     CI 与 --approve 都无法满足它；未配置操作员令牌时 503（fail-closed）；
//   - 证书 PEM 只读入内存并直传插件 stdin：≤64KiB 请求体上限，绝不落盘。

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"

	"HA-Cupbearer/internal/delivery"

	"github.com/gin-gonic/gin"
)

// siteOperatorAuth 是站点批准端点的令牌校验（只认 X-Operator-Token）。
func (h *Handler) siteOperatorAuth(c *gin.Context) {
	if h.orch == nil {
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{
			"success": false, "code": "orchestration_disabled",
			"message": "orchestration disabled (config: orchestration.enabled=false)",
		})
		return
	}
	if h.operatorToken == "" {
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{
			"success": false, "code": "site_operator_token_not_configured",
			"message": "operator token not configured; site approval is fail-closed",
		})
		return
	}
	got := c.GetHeader("X-Operator-Token")
	if subtle.ConstantTimeCompare([]byte(got), []byte(h.operatorToken)) != 1 {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
			"success": false, "code": "site_operator_token_invalid",
			"message": "invalid or missing X-Operator-Token",
		})
		return
	}
	c.Next()
}

// siteUnavailable 统一处理交付面未装配 / 编排关闭的情况。
func (h *Handler) siteUnavailable(c *gin.Context) bool {
	if h.deliveryDisabled(c) {
		return true
	}
	if h.deliveries == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false, "code": "site_capability_unsupported",
			"message": "delivery service is not assembled on this instance",
		})
		return true
	}
	return false
}

// siteError 把 delivery 层错误映射成契约状态码与稳定错误码。
func siteError(c *gin.Context, err error, fallback string) {
	out := gin.H{"success": false}
	var changed *delivery.ErrPlanChanged
	var refused *delivery.ErrRefused
	switch {
	case errors.Is(err, delivery.ErrNotFound):
		out["code"] = "site_not_found"
		out["message"] = "site not found"
		c.JSON(http.StatusNotFound, out)
	case errors.Is(err, delivery.ErrSiteCapabilityUnavailable):
		out["code"] = "site_capability_unsupported"
		out["message"] = err.Error()
		c.JSON(http.StatusServiceUnavailable, out)
	case errors.Is(err, delivery.ErrBusy):
		out["code"] = "site_busy"
		out["message"] = "a serialized site operation is already in progress"
		c.JSON(http.StatusConflict, out)
	case errors.As(err, &changed):
		out["code"] = "site_plan_stale"
		out["message"] = changed.Error()
		out["data"] = gin.H{"plan_digest": changed.Current}
		c.JSON(http.StatusConflict, out)
	case errors.As(err, &refused):
		code := refused.Code
		if code == "" {
			code = "site_approval_required"
		}
		out["code"] = code
		out["message"] = refused.Reason
		c.JSON(http.StatusBadRequest, out)
	default:
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false, "message": fallback, "error": err.Error(),
		})
	}
}

// GetDeploySites 站点清单（只读）。
func (h *Handler) GetDeploySites(c *gin.Context) {
	if h.deliveryDisabled(c) {
		return
	}
	if h.deliveries == nil {
		c.JSON(http.StatusOK, gin.H{
			"success": true, "message": "sites listed",
			"data": gin.H{"count": 0, "sites": []delivery.SiteView{}},
		})
		return
	}
	sites, err := h.deliveries.Sites()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "failed to list sites", "error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true, "message": "sites listed",
		"data":    gin.H{"count": len(sites), "sites": sites},
	})
}

// GetDeploySite 单个站点完整详情（只读）。
func (h *Handler) GetDeploySite(c *gin.Context) {
	if h.siteUnavailable(c) {
		return
	}
	detail, err := h.deliveries.Site(c.Param("site"))
	if err != nil {
		siteError(c, err, "failed to load site")
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "site loaded", "data": detail})
}

// siteIdentityBody 是 adopt/retire 共用的身份请求体。
type siteIdentityBody struct {
	PanelID         int64    `json:"panel_id"`
	ExpectedRoot    string   `json:"expected_root"`
	ExpectedDomains []string `json:"expected_domains"`
}

func (b siteIdentityBody) toInput() delivery.SiteAdoptInput {
	return delivery.SiteAdoptInput{PanelID: b.PanelID, ExpectedRoot: b.ExpectedRoot, ExpectedDomains: b.ExpectedDomains}
}

// PostDeploySiteAdopt 派生收养计划（只读比较，绝不直接收养）。
func (h *Handler) PostDeploySiteAdopt(c *gin.Context) {
	if h.siteUnavailable(c) {
		return
	}
	var body siteIdentityBody
	if err := c.ShouldBindJSON(&body); err != nil || body.PanelID < 1 {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "code": "invalid_request", "message": "panel_id is required"})
		return
	}
	detail, err := h.deliveries.Adopt(c.Request.Context(), c.Param("site"), body.toInput())
	if err != nil {
		siteError(c, err, "failed to derive adoption plan")
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "adoption plan derived", "data": detail})
}

// PostDeploySiteRetire 派生退役计划（绝不直接删除）。
func (h *Handler) PostDeploySiteRetire(c *gin.Context) {
	if h.siteUnavailable(c) {
		return
	}
	var body siteIdentityBody
	if err := c.ShouldBindJSON(&body); err != nil || body.PanelID < 1 {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "code": "invalid_request", "message": "panel_id is required"})
		return
	}
	detail, err := h.deliveries.Retire(c.Request.Context(), c.Param("site"), body.toInput())
	if err != nil {
		siteError(c, err, "failed to derive retirement plan")
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "retirement plan derived", "data": detail})
}

// PostDeploySiteApprove 操作员批准待批准站点计划（X-Operator-Token）。
func (h *Handler) PostDeploySiteApprove(c *gin.Context) {
	if h.siteUnavailable(c) {
		return
	}
	var body struct {
		PlanDigest string `json:"plan_digest"`
		Comment    string `json:"comment"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || strings.TrimSpace(body.PlanDigest) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "code": "invalid_request", "message": "plan_digest is required"})
		return
	}
	detail, err := h.deliveries.ApproveSite(c.Param("site"), body.PlanDigest, c.ClientIP())
	if err != nil {
		siteError(c, err, "failed to approve site plan")
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "site plan approved", "data": detail})
}

// PostDeploySiteApply 执行已批准的站点计划（202 + 执行记录）。
func (h *Handler) PostDeploySiteApply(c *gin.Context) {
	if h.siteUnavailable(c) {
		return
	}
	exec, err := h.deliveries.ApplySite(c.Request.Context(), c.Param("site"), c.ClientIP())
	if err != nil {
		siteError(c, err, "failed to apply site plan")
		return
	}
	c.JSON(http.StatusAccepted, gin.H{
		"success": true, "message": "site apply started",
		"data": delivery.ExecutionViewOf(*exec),
	})
}

// PostDeploySiteCertificate 安装操作员提供的证书（PEM 只经 stdin 到插件）。
func (h *Handler) PostDeploySiteCertificate(c *gin.Context) {
	if h.siteUnavailable(c) {
		return
	}
	const siteCertLimit = 64 << 10
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, siteCertLimit)
	var body struct {
		CertPEM       string `json:"cert_pem"`
		KeyPEM        string `json:"key_pem"`
		RedirectHTTPS bool   `json:"redirect_https"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false, "code": "site_tls_invalid",
			"message": "certificate payload must be a JSON body of at most 64 KiB with cert_pem and key_pem",
		})
		return
	}
	if strings.TrimSpace(body.CertPEM) == "" || strings.TrimSpace(body.KeyPEM) == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false, "code": "site_tls_invalid", "message": "cert_pem and key_pem are required",
		})
		return
	}
	detail, err := h.deliveries.InstallCertificate(c.Request.Context(), c.Param("site"), body.CertPEM, body.KeyPEM, body.RedirectHTTPS)
	if err != nil {
		siteError(c, err, "failed to install certificate")
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "certificate installed", "data": detail})
}

// PostDeploySiteRollback 回退站点到上一个已验证状态（202 + 执行记录）。
func (h *Handler) PostDeploySiteRollback(c *gin.Context) {
	if h.siteUnavailable(c) {
		return
	}
	var body struct {
		To string `json:"to"`
	}
	// body 可选：解析失败按默认（回退到最近已验证发布）处理。
	_ = c.ShouldBindJSON(&body)
	exec, err := h.deliveries.Rollback(c.Request.Context(), c.Param("site"), body.To)
	if err != nil {
		siteError(c, err, "failed to roll site back")
		return
	}
	c.JSON(http.StatusAccepted, gin.H{
		"success": true, "message": "site rollback started",
		"data": delivery.ExecutionViewOf(*exec),
	})
}

// PostDeploySiteVerify 按声明探测跑一次只读探活。
func (h *Handler) PostDeploySiteVerify(c *gin.Context) {
	if h.siteUnavailable(c) {
		return
	}
	result, err := h.deliveries.VerifySite(c.Request.Context(), c.Param("site"))
	if err != nil {
		siteError(c, err, "failed to verify site")
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "site verified", "data": result})
}
