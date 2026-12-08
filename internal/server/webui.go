package server

// 面板监督状态端点（GET /api/v1/deploy/webui）的结构化接线。
// 兼容扩展：信封与 data 的既有字段逐字保留；webuimanager 的
// StatusView.DetailMsg（panel_* 稳定码）此前无人透传，这里以
// message_code/message_params 伴生字段接入响应（命名与 distribution
// 运维信封既有约定一致）。监督源未实现伴生接口时完全回退旧端点
// GetWebUI 的行为，输出与既有形状一致。

import (
	"context"
	"net/http"

	"HA-Cupbearer/internal/models"

	"github.com/gin-gonic/gin"
)

// webUIStatusDetailSource 是 WebUIStatusSource 的可选伴生接口：一次调用
// 同时返回只读状态视图与结构化的面板细节消息（避免二次健康探测）。
// main.go 的 webUIAdapter 实现它。
type webUIStatusDetailSource interface {
	StatusDetail(ctx context.Context) (WebUIStatus, *models.Message)
}

// GetWebUIStatus 是 /api/v1/deploy/webui 的当前接线：在 GetWebUI 既有
// 信封之上补 message_code/message_params（panel_* 码，缺省不带）。
func (h *Handler) GetWebUIStatus(c *gin.Context) {
	src, withDetail := h.webui.(webUIStatusDetailSource)
	if h.webui == nil || !withDetail {
		h.GetWebUI(c)
		return
	}
	view, detail := src.StatusDetail(c.Request.Context())
	out := gin.H{
		"success": true,
		"code":    "bootstrap_webui_status_ok",
		"message": "webui status",
		"data":    view,
	}
	if detail != nil && detail.Code != "" {
		out["message_code"] = detail.Code
		if len(detail.Params) > 0 {
			out["message_params"] = detail.Params
		}
	}
	c.JSON(http.StatusOK, out)
}
