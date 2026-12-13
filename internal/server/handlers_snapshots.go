package server

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"HA-Cupbearer/internal/orchestrator"

	"github.com/gin-gonic/gin"
)

// 快照目录面（契约 1.19.0 §9 / 规格 §3、§10）。四个端点一律要求部署令牌：
// 基线载荷含业务状态，未授权时既不能读也不能删。
//   - 列表/详情：只读，读取时顺带对账外部删除与到期，不静默假装可下载；
//   - 删除：只释放载荷，目录记录与原因保留（幂等，重复删除返回记录态）；
//   - 下载：服务端现场生成 tar.gz（本地不保留归档文件），期间钉住快照，
//     尝试与结果按可用身份审计。

// snapshotOperator 是该面可用的操作者身份（令牌鉴权的调用方即操作者）。
const snapshotOperator = "deploy-token"

// GetDeploySnapshots 分页列出部署前基线快照。
func (h *Handler) GetDeploySnapshots(c *gin.Context) {
	if h.orchestrationDisabled(c) {
		return
	}
	limit := 50
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 500 {
			c.JSON(http.StatusBadRequest, gin.H{
				"success": false,
				"message": "limit must be an integer between 1 and 500",
				"code":    "snapshot_filter_invalid",
				"params":  gin.H{"filter": "limit", "value": raw},
			})
			return
		}
		limit = n
	}
	filter := orchestrator.SnapshotFilter{
		Project:      strings.TrimSpace(c.Query("project")),
		Target:       strings.TrimSpace(c.Query("target")),
		SourceRun:    strings.TrimSpace(c.Query("source_run")),
		Availability: strings.TrimSpace(c.Query("availability")),
	}
	items, next, total, err := h.orch.ListSnapshots(filter, limit, strings.TrimSpace(c.Query("cursor")))
	if err != nil {
		h.snapshotListError(c, err, filter, limit)
		return
	}
	if items == nil {
		items = []orchestrator.SnapshotSummary{}
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "snapshot catalogue listed",
		"data": gin.H{
			"snapshots":   items,
			"next_cursor": next,
			"total":       total,
		},
	})
}

func (h *Handler) snapshotListError(c *gin.Context, err error, filter orchestrator.SnapshotFilter, limit int) {
	switch {
	case errors.Is(err, orchestrator.ErrSnapshotCursor):
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "cursor is not valid for this filter set",
			"code":    "snapshot_cursor_invalid",
		})
	case errors.Is(err, orchestrator.ErrSnapshotAvail):
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "availability filter must be available, expired, deleted or missing",
			"code":    "snapshot_filter_invalid",
			"params": gin.H{"filter": "availability",
				"value": filter.Availability, "limit": limit},
		})
	default:
		h.snapshotStoreUnavailable(c, "failed to list snapshots", err)
	}
}

// snapshotRef 解析目录定位（project 必带：防止跨单元误下载/误删）。
func snapshotRef(c *gin.Context) (orchestrator.SnapshotRef, bool) {
	ref := orchestrator.SnapshotRef{
		Project:    strings.TrimSpace(c.Query("project")),
		SnapshotID: strings.TrimSpace(c.Param("snapshot")),
	}
	if ref.Project == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "project query parameter is required to address a snapshot",
			"code":    "snapshot_project_required",
			"params":  gin.H{"snapshot": ref.SnapshotID},
		})
		return ref, false
	}
	if ref.SnapshotID == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "snapshot id is required",
			"code":    "snapshot_filter_invalid",
			"params":  gin.H{"filter": "snapshot"},
		})
		return ref, false
	}
	return ref, true
}

// GetDeploySnapshot 返回单个基线快照的目录详情。
func (h *Handler) GetDeploySnapshot(c *gin.Context) {
	if h.orchestrationDisabled(c) {
		return
	}
	ref, ok := snapshotRef(c)
	if !ok {
		return
	}
	detail, err := h.orch.GetSnapshot(ref)
	if err != nil {
		h.snapshotError(c, err, detail)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true, "message": "snapshot loaded", "data": detail,
	})
}

// DeleteDeploySnapshot 释放快照载荷，目录记录与原因保留。
func (h *Handler) DeleteDeploySnapshot(c *gin.Context) {
	if h.orchestrationDisabled(c) {
		return
	}
	ref, ok := snapshotRef(c)
	if !ok {
		return
	}
	detail, err := h.orch.DeleteSnapshot(ref, snapshotOperator)
	if err != nil {
		h.snapshotError(c, err, detail)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "snapshot payload released (catalogue record retained)",
		"data":    detail,
	})
}

// DownloadDeploySnapshot 流式导出基线归档（tar.gz：manifest.json + payload/）。
func (h *Handler) DownloadDeploySnapshot(c *gin.Context) {
	if h.orchestrationDisabled(c) {
		return
	}
	ref, ok := snapshotRef(c)
	if !ok {
		return
	}
	archive, err := h.orch.OpenSnapshotArchive(ref, snapshotOperator)
	if err != nil {
		var unavail *orchestrator.SnapshotUnavailableError
		var pinned *orchestrator.SnapshotPinnedError
		var detail *orchestrator.SnapshotDetail
		switch {
		case errors.As(err, &unavail):
			detail = unavail.Detail
		case errors.As(err, &pinned):
			detail = pinned.Detail
		}
		h.snapshotError(c, err, detail)
		return
	}
	defer archive.Close()
	c.Header("Content-Type", "application/gzip")
	c.Header("Content-Disposition", `attachment; filename="`+archive.Filename+`"`)
	c.Header("Cache-Control", "no-store")
	if archive.LogicalSize > 0 {
		c.Header("X-Snapshot-Logical-Bytes", strconv.FormatInt(archive.LogicalSize, 10))
	}
	c.Status(http.StatusOK)
	if _, err := io.Copy(c.Writer, archive.Body); err != nil {
		archive.Fail() // 失败尝试同样进审计
		return
	}
}

// snapshotError 把目录面错误映射为契约错误码（snapshot_*）。
func (h *Handler) snapshotError(c *gin.Context, err error, detail *orchestrator.SnapshotDetail) {
	var notFound = errors.Is(err, orchestrator.ErrSnapshotNotFound)
	switch {
	case notFound:
		c.JSON(http.StatusNotFound, gin.H{
			"success": false,
			"message": "no snapshot with this id in the addressed deployment unit",
			"code":    "snapshot_not_found",
			"params":  gin.H{"project": c.Query("project"), "snapshot": c.Param("snapshot")},
			"data": gin.H{
				"kind":    "deployment_target",
				"hint":    "address the unit with the project parameter and list /api/v1/deploy/snapshots for its recorded baselines",
				"details": gin.H{"snapshot": detail},
			},
			"error": err.Error(),
		})
	case errors.Is(err, orchestrator.ErrSnapshotCursor):
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "cursor is not valid for this filter set",
			"code":    "snapshot_cursor_invalid",
			"error":   err.Error(),
		})
	case errors.Is(err, orchestrator.ErrSnapshotAvail):
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "invalid availability filter",
			"code":    "snapshot_filter_invalid",
			"error":   err.Error(),
		})
	default:
		var pinned *orchestrator.SnapshotPinnedError
		if errors.As(err, &pinned) {
			c.JSON(http.StatusConflict, gin.H{
				"success": false,
				"message": pinned.Reason,
				"code":    "snapshot_in_use",
				"params":  gin.H{"project": c.Query("project"), "snapshot": c.Param("snapshot")},
				"data":    pinned.Detail,
				"error":   err.Error(),
			})
			return
		}
		var unavail *orchestrator.SnapshotUnavailableError
		if errors.As(err, &unavail) {
			code := unavail.ReasonCode
			if code == "" {
				code = "snapshot_payload_unavailable"
			}
			params := gin.H{"project": c.Query("project"), "snapshot": c.Param("snapshot")}
			if unavail.Availability != "" {
				params["availability"] = string(unavail.Availability)
			}
			if unavail.Detail != nil && unavail.Detail.Backend != "" {
				params["backend"] = unavail.Detail.Backend
			}
			c.JSON(http.StatusConflict, gin.H{
				"success": false,
				"message": unavail.Reason,
				"code":    code,
				"params":  params,
				"data":    unavail.Detail,
				"error":   err.Error(),
			})
			return
		}
		h.snapshotStoreUnavailable(c, "snapshot operation failed", err)
	}
}

// snapshotStoreUnavailable 目录本身答不上来（元数据库不可达）：与「没有这条
// 快照」严格区分，契约登记为 503 snapshot_backend_unavailable。
func (h *Handler) snapshotStoreUnavailable(c *gin.Context, message string, err error) {
	c.JSON(http.StatusServiceUnavailable, gin.H{
		"success": false,
		"message": message,
		"code":    "snapshot_backend_unavailable",
		"params":  gin.H{"reason": err.Error()},
		"error":   err.Error(),
	})
}
