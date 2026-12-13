// 鉴权分层（D12）：
//
//   - 读身份（"谁能看"）：release 在公开节点匿名可读；ci/candidate
//     需读凭据或节点身份。
//   - 节点身份（"谁能在下级建镜像"）：登记过密钥对的下游节点，
//     请求按 nodeID|timestamp|method|request URI 签名，窗口 ±300s。
//
// 两套身份不可合并：持读凭据不获得同步权，持节点身份不自动扩大读范围
// （节点可同步的渠道在登记时声明）。
package server

import (
	"crypto/ed25519"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"HA-Cupbearer/internal/distribution/config"
	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/distribution/signing"
	"HA-Cupbearer/internal/models"
)

const nodeSigWindow = 300 * time.Second

func bearerOf(c *gin.Context) string {
	h := c.GetHeader("Authorization")
	if len(h) > 7 && h[:7] == "Bearer " {
		return h[7:]
	}
	return ""
}

func tokenMatches(entries []config.TokenEntry, token, channel string) bool {
	if token == "" {
		return false
	}
	for _, e := range entries {
		if subtle.ConstantTimeCompare([]byte(e.Token), []byte(token)) != 1 {
			continue
		}
		if len(e.Channels) == 0 {
			return true
		}
		for _, ch := range e.Channels {
			if ch == channel {
				return true
			}
		}
	}
	return false
}

// tokenMatchesAny 只验令牌本身（不看渠道范围）。
func tokenMatchesAny(entries []config.TokenEntry, token string) bool {
	for _, e := range entries {
		if subtle.ConstantTimeCompare([]byte(e.Token), []byte(token)) == 1 {
			return true
		}
	}
	return false
}

// matchedPublishToken 返回令牌匹配的发布令牌条目（交付记录用它登记 issuer）。
func matchedPublishToken(entries []config.TokenEntry, token string) (config.TokenEntry, bool) {
	if token == "" {
		return config.TokenEntry{}, false
	}
	for _, e := range entries {
		if subtle.ConstantTimeCompare([]byte(e.Token), []byte(token)) == 1 {
			return e, true
		}
	}
	return config.TokenEntry{}, false
}

// requireAdmin 校验管理令牌；失败回 401。
func (s *Server) requireAdmin(c *gin.Context) bool {
	if s.creds.AdminToken == "" ||
		subtle.ConstantTimeCompare([]byte(s.creds.AdminToken), []byte(bearerOf(c))) != 1 {
		abortMsg(c, http.StatusUnauthorized, models.Msg("dist_admin_token_required", "admin token required", nil))
		return false
	}
	return true
}

// requireOrigin 将发布、项目密钥管理和版本维护限制在原站。
func (s *Server) requireOrigin(c *gin.Context) bool {
	if s.cfg.Node.Role != "root" {
		abortMsg(c, http.StatusForbidden, models.Msg("dist_origin_required", "this node is a mirror: publish/maintenance is served by the origin", nil))
		return false
	}
	return true
}

// requirePublish 校验发布令牌的渠道范围。
func (s *Server) requirePublish(c *gin.Context, channel string) bool {
	if !tokenMatches(s.creds.PublishTokens, bearerOf(c), channel) {
		abortMsg(c, http.StatusUnauthorized, models.Msg("dist_publish_channel_token_required", "publish token required for channel "+channel, map[string]any{"channel": channel}))
		return false
	}
	return true
}

// requireRead 按渠道读规则放行（读凭据或节点身份；release 在公开节点匿名）。
func (s *Server) requireRead(c *gin.Context, channel string) bool {
	if channel == "release" && s.cfg.Node.Public {
		return true
	}
	if tokenMatches(s.creds.ReadTokens, bearerOf(c), channel) {
		return true
	}
	if _, ok := s.verifyNodeIdentity(c, channel); ok {
		return true
	}
	abortMsg(c, http.StatusUnauthorized, models.Msg("dist_read_credentials_required", "channel "+channel+" requires read credentials", map[string]any{"channel": channel}))
	return false
}

// requireNode 仅放行持有效节点身份且渠道权限覆盖的请求。
func (s *Server) requireNode(c *gin.Context, channel string) bool {
	if _, ok := s.verifyNodeIdentity(c, channel); !ok {
		abortMsg(c, http.StatusUnauthorized, models.Msg("dist_node_identity_required", "registered node identity required", nil))
		return false
	}
	return true
}

// requireDeliveryRead 放行交付记录的读取。交付跨渠道，渠道范围不适用：
// 任一读令牌或任一已登记节点身份均可。
func (s *Server) requireDeliveryRead(c *gin.Context) bool {
	if token := bearerOf(c); token != "" && tokenMatchesAny(s.creds.ReadTokens, token) {
		return true
	}
	if _, ok := s.verifyNodeIdentity(c, ""); ok {
		return true
	}
	abortMsg(c, http.StatusUnauthorized, models.Msg("dist_read_credentials_required", "delivery records require read credentials or a node identity", nil))
	return false
}

// allowSyncPoll budgets metadata requests per authenticated downstream.
func (s *Server) allowSyncPoll(c *gin.Context, id string) bool {
	interval := int64(s.cfg.Node.Limits.SyncMinIntervalSeconds)
	if interval == 0 {
		return true
	}
	s.nodesMu.Lock()
	defer s.nodesMu.Unlock()
	now := time.Now()
	if last, ok := s.lastPoll[id]; ok {
		if elapsed := int64(now.Sub(last) / time.Second); elapsed < interval {
			c.Header("Retry-After", strconv.FormatInt(interval-elapsed, 10))
			abortMsg(c, http.StatusTooManyRequests, models.Msg("dist_sync_poll_too_frequent", "sync polling too frequently", map[string]any{"retry_after_seconds": interval - elapsed}))
			return false
		}
	}
	if s.lastPoll == nil {
		s.lastPoll = make(map[string]time.Time)
	}
	s.lastPoll[id] = now
	return true
}

// verifyNodeIdentity 验证节点签名并核对渠道权限；失败返回 ok=false
// （调用方决定是否已回 401——此处不重复写响应）。
func (s *Server) verifyNodeIdentity(c *gin.Context, channel string) (info *model.NodeInfo, ok bool) {
	id := c.GetHeader("X-Grail-Node-Id")
	tsStr := c.GetHeader("X-Grail-Timestamp")
	sigB64 := c.GetHeader("X-Grail-Signature")
	if !projectNameRe.MatchString(id) || tsStr == "" || sigB64 == "" {
		return nil, false
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return nil, false
	}
	d := time.Since(time.Unix(ts, 0))
	if d > nodeSigWindow || d < -nodeSigWindow {
		return nil, false
	}
	info, err = s.store.GetNode(id)
	if err != nil || info == nil {
		return nil, false
	}
	pub, err := signing.DecodePublicKey(info.PublicKey)
	if err != nil {
		return nil, false
	}
	msg := id + "\n" + tsStr + "\n" + c.Request.Method + "\n" + c.Request.URL.RequestURI()
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil || !ed25519.Verify(pub, []byte(msg), sig) {
		return nil, false
	}
	if channel != "" && !nodeChannelAllowed(info.Channels, channel) {
		return nil, false
	}
	return info, true
}

func nodeChannelAllowed(channels []string, channel string) bool {
	if len(channels) == 0 {
		return true
	}
	for _, ch := range channels {
		if ch == channel {
			return true
		}
	}
	return false
}

func abort(c *gin.Context, status int, msg string) {
	abortMsg(c, status, models.Plain(msg))
}

// abortMsg 是带稳定消息键（i18n 伴生）的错误出口。兼容扩展：既有
// success/code/message 与 error 字段的类型与内容保持不变；结构化键
// 以伴生字段下发——运维侧为顶层 message_code/message_params，
// 节点原始面为顶层 code/params（该信封此前没有 code 字段）。
// m.Text 必须与既有 message/error 字段逐字一致（前端回退渲染用）。
func abortMsg(c *gin.Context, status int, m models.Message) {
	if c.GetBool(operatorRequest) {
		code := "invalid_request"
		text := m.Text
		switch status {
		case http.StatusUnauthorized:
			code = "invalid_credentials"
		case http.StatusForbidden:
			code = "distribution_origin_required"
		case http.StatusNotFound:
			code = "distribution_version_not_found"
		case http.StatusInternalServerError:
			code, text = "internal_error", "artifact distribution operation failed"
		}
		out := gin.H{"success": false, "code": code, "message": text}
		if m.Code != "" {
			out["message_code"] = m.Code
			if len(m.Params) > 0 {
				out["message_params"] = m.Params
			}
		}
		c.AbortWithStatusJSON(status, out)
		return
	}
	out := gin.H{"error": m.Text}
	if m.Code != "" {
		out["code"] = m.Code
		if len(m.Params) > 0 {
			out["params"] = m.Params
		}
	}
	c.AbortWithStatusJSON(status, out)
}

func abortf(c *gin.Context, status int, format string, args ...any) {
	abort(c, status, fmt.Sprintf(format, args...))
}
