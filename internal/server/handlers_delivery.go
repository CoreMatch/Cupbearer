package server

// 交付版本（交付记录）端点（契约 ha-cupbearer.yaml 1.18.0）。
//
// 只读面（列表、详情）与既有部署只读面一致，不加鉴权；变更面（批准、应用）
// 经 deployAuth 强制 X-Deploy-Token（未配置令牌时 503，fail-closed）。

import (
	"errors"
	"net/http"
	"strings"

	"HA-Cupbearer/internal/delivery"

	"github.com/gin-gonic/gin"
)

// deliveryUnavailable 在编排关闭时返回 503（与既有部署端点一致）。
func (h *Handler) deliveryDisabled(c *gin.Context) bool {
	return h.orchestrationDisabled(c)
}

// GetDeployDeliveries 列出本实例从 Grail 上游发现的全部交付记录及其本地处置。
func (h *Handler) GetDeployDeliveries(c *gin.Context) {
	if h.deliveryDisabled(c) {
		return
	}
	if h.deliveries == nil {
		c.JSON(http.StatusOK, gin.H{
			"success": true,
			"message": "deliveries listed",
			"data":    gin.H{"count": 0, "deliveries": []delivery.Summary{}},
		})
		return
	}
	summaries, err := h.deliveries.List()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": "failed to list deliveries",
			"error":   err.Error(),
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "deliveries listed",
		"data":    gin.H{"count": len(summaries), "deliveries": summaries},
	})
}

// GetDeployDelivery 返回一条交付的完整本地视图：处置、推导出的计划、批准状态与执行记录。
// 三个端点都经 Service 的按需发现：刚提交、本地还没轮询到的交付不再返回 404。
func (h *Handler) GetDeployDelivery(c *gin.Context) {
	if h.deliveryDisabled(c) {
		return
	}
	if h.deliveries == nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "delivery not found"})
		return
	}
	detail, err := h.deliveries.Get(c.Request.Context(), c.Param("delivery"))
	if err != nil {
		if errors.Is(err, delivery.ErrNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "delivery not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": "failed to load delivery",
			"error":   err.Error(),
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "delivery loaded",
		"data":    detail,
	})
}

// PostDeployDeliveryApprove 批准当前计划。请求体必须携带调用方看到的
// plan_digest：计划已变（重新推导、策略变化、记录重发）即 409 并返回当前摘要。
func (h *Handler) PostDeployDeliveryApprove(c *gin.Context) {
	if h.deliveryDisabled(c) {
		return
	}
	var body struct {
		PlanDigest string `json:"plan_digest"`
		Comment    string `json:"comment"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || strings.TrimSpace(body.PlanDigest) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "plan_digest is required"})
		return
	}
	if h.deliveries == nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "delivery not found"})
		return
	}
	detail, err := h.deliveries.Approve(c.Request.Context(), c.Param("delivery"), body.PlanDigest, c.ClientIP(), body.Comment)
	if err != nil {
		var changed *delivery.ErrPlanChanged
		var refused *delivery.ErrRefused
		switch {
		case errors.Is(err, delivery.ErrNotFound):
			c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "delivery not found"})
		case errors.As(err, &changed):
			c.JSON(http.StatusConflict, gin.H{
				"success": false,
				"message": changed.Error(),
				"data":    gin.H{"plan_digest": changed.Current},
			})
		case errors.As(err, &refused):
			c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": refused.Error()})
		default:
			c.JSON(http.StatusInternalServerError, gin.H{
				"success": false,
				"message": "failed to approve delivery",
				"error":   err.Error(),
			})
		}
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "plan approved",
		"data":    detail,
	})
}

// PostDeployDeliveryApply 应用已批准的计划：前置条件先复核（现实漂移即撤销
// 批准并要求重新批准），随后按计划顺序异步执行，202 返回执行记录。
func (h *Handler) PostDeployDeliveryApply(c *gin.Context) {
	if h.deliveryDisabled(c) {
		return
	}
	if h.deliveries == nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "delivery not found"})
		return
	}
	exec, err := h.deliveries.Apply(c.Request.Context(), c.Param("delivery"), c.ClientIP())
	if err != nil {
		var refused *delivery.ErrRefused
		switch {
		case errors.Is(err, delivery.ErrNotFound):
			c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "delivery not found"})
		case errors.Is(err, delivery.ErrBusy):
			c.JSON(http.StatusConflict, gin.H{"success": false, "message": err.Error()})
		case errors.As(err, &refused):
			out := gin.H{"success": false, "message": refused.Error()}
			if refused.Current != "" {
				out["data"] = gin.H{"plan_digest": refused.Current}
			}
			c.JSON(http.StatusBadRequest, out)
		default:
			c.JSON(http.StatusInternalServerError, gin.H{
				"success": false,
				"message": "failed to apply delivery",
				"error":   err.Error(),
			})
		}
		return
	}
	c.JSON(http.StatusAccepted, gin.H{
		"success": true,
		"message": "apply started",
		"data":    delivery.ExecutionViewOf(*exec),
	})
}
