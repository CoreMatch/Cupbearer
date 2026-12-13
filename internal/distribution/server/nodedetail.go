// 下游登记详情（契约 1.21.0 GET /api/v1/distribution/nodes/{node}）：
// 单孩子视图——渠道范围、登记时间、最近观测到的拉取，以及撤销它对该
// 孩子下一次拉取的确切影响。撤销按设计是定向的，因此预览只涉及这一个
// 节点，且 affects_other_nodes 恒为 false。不返回私钥或令牌值。
package server

import (
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"HA-Cupbearer/internal/distribution/mirror"
	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/models"
)

// recordNodePull 记录一次来自子节点的拉取观测（详情视图 last_pull_* 用）。
// 写入幂等且有界：同一时刻同一结果不重复落盘。
func (s *Server) recordNodePull(nodeID string, c *gin.Context, outcome string) {
	if s.store == nil || nodeID == "" {
		return
	}
	addr := ""
	if c != nil {
		addr = c.ClientIP()
	}
	if err := s.store.RecordNodePull(nodeID, time.Now().UTC().Format(time.RFC3339), outcome, addr); err != nil {
		// 观测记录失败不改变响应语义，但必须显式留痕。
		log.Printf("cupbearer distribution: record pull of node %s: %v", nodeID, err)
	}
}

// GetNodeDetail 输出一个下游登记的细节与撤销预览。
func (s *Server) GetNodeDetail(c *gin.Context) {
	c.Set(operatorRequest, true)
	if !s.registrationSupported() {
		mirrorRefusal(c, http.StatusConflict, mirror.RegistrationUnsupported,
			"this node does not accept downstream registrations",
			map[string]any{"role": s.cfg.Node.Role})
		return
	}
	id := strings.TrimSpace(c.Param("node"))
	info, err := s.store.GetNodeRecord(id)
	if err != nil {
		mirrorRefusal(c, http.StatusServiceUnavailable, "catalog_index_unavailable",
			"the node registry is unreadable on this node", map[string]any{"reason": err.Error()})
		return
	}
	if info == nil {
		mirrorRefusal(c, http.StatusNotFound, mirror.DownstreamNodeNotFound,
			"no such downstream registration on this node (revoked here, or registered at another tier)",
			map[string]any{"node": id})
		return
	}
	channels := info.Channels
	if channels == nil {
		channels = []string{}
	}
	data := gin.H{
		"node_id":            info.NodeID,
		"channels":           channels,
		"created":            info.Created,
		"revoked":            info.Revoked,
		"revocation_preview": s.revocationPreview(info),
	}
	if info.PublicKey != "" {
		data["public_key"] = info.PublicKey
	}
	if info.LastPullAt != "" {
		data["last_pull_at"] = info.LastPullAt
		data["last_pull_outcome"] = info.LastPullOutcome
		if info.LastPullAddress != "" {
			data["address_hint"] = info.LastPullAddress
		}
	}
	operatorSuccess(c, models.Msg("dist_node_detail", "downstream registration detail", nil), data)
}

// revocationPreview 说明撤销该孩子后它会失去什么。
func (s *Server) revocationPreview(info *model.NodeInfo) gin.H {
	out := gin.H{
		// 撤销是定向的：不会扰动其它节点（按节点撤销，无全局吊销）。
		"affects_other_nodes": false,
	}
	if info.Revoked {
		out["loses_channels"] = []string{}
		out["held_content_action"] = "orphaned"
		out["next_pull_effect"] = "该登记已撤销：子节点的下一次拉取返回 401 registered node identity required，" +
			"它继续对外服务已经持有的内容，但再也拿不到新的清单、密钥环与状态文档。"
		out["next_pull_effect_code"] = mirror.RegistrationUnsupported
		out["next_pull_effect_params"] = map[string]any{"node": info.NodeID, "state": "already_revoked"}
		return out
	}
	loses := info.Channels
	if loses == nil {
		// 空渠道范围 = 登记时未收窄，失去全部可同步渠道。
		loses = []string{"release", "candidate", "ci"}
	}
	out["loses_channels"] = loses
	out["held_content_action"] = "orphaned"
	out["next_pull_effect"] = "撤销后子节点的下一次拉取返回 401 registered node identity required：" +
		"它仍可向自己的下级服务已持有的内容，但无法再刷新清单、密钥环与状态文档，已持有的字节因此成为孤儿。"
	out["next_pull_effect_code"] = mirror.RegistrationUnsupported
	out["next_pull_effect_params"] = map[string]any{
		"node":        info.NodeID,
		"channels":    loses,
		"http_status": http.StatusUnauthorized,
	}
	return out
}
