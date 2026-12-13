package server

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

func (h *Handler) distributionAvailable(c *gin.Context) bool {
	if h.distributionNode != nil {
		return true
	}
	c.JSON(http.StatusServiceUnavailable, gin.H{
		"success": false,
		"code":    "distribution_disabled",
		"message": "artifact distribution is disabled",
	})
	return false
}

func (h *Handler) getDistributionArtifacts(c *gin.Context) {
	if h.distributionAvailable(c) {
		h.distributionNode.ListArtifacts(c)
	}
}

func (h *Handler) changeDistributionArtifact(c *gin.Context) {
	if h.distributionAvailable(c) {
		h.distributionNode.ChangeArtifactState(c)
	}
}

// 镜像运维面（规格 §4）：同步历史/触发、策略读写与下游节点详情，
// 全部委托给 distribution 节点，沿用同一运维响应包络。

func (h *Handler) listDistributionSyncRuns(c *gin.Context) {
	if h.distributionAvailable(c) {
		h.distributionNode.ListSyncRuns(c)
	}
}

func (h *Handler) startDistributionSyncRun(c *gin.Context) {
	if h.distributionAvailable(c) {
		h.distributionNode.StartSyncRun(c)
	}
}

func (h *Handler) getDistributionMirrorPolicy(c *gin.Context) {
	if h.distributionAvailable(c) {
		h.distributionNode.GetMirrorPolicy(c)
	}
}

func (h *Handler) previewDistributionMirrorPolicy(c *gin.Context) {
	if h.distributionAvailable(c) {
		h.distributionNode.PreviewMirrorPolicy(c)
	}
}

func (h *Handler) applyDistributionMirrorPolicy(c *gin.Context) {
	if h.distributionAvailable(c) {
		h.distributionNode.ApplyMirrorPolicy(c)
	}
}

func (h *Handler) getDistributionNodeDetail(c *gin.Context) {
	if h.distributionAvailable(c) {
		h.distributionNode.GetNodeDetail(c)
	}
}
