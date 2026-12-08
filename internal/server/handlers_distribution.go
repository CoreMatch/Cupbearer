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
