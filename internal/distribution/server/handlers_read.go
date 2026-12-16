// 读侧处理函数：健康探测、信任分发（密钥环/状态）、解析、规范取件 URL。
package server

import (
	"net/http"
	"slices"
	"strconv"

	"github.com/gin-gonic/gin"

	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/distribution/store"
	"HA-Cupbearer/internal/models"
)

func (s *Server) handleHealthz(c *gin.Context) {
	meta, _ := s.store.NodeMeta()
	c.JSON(http.StatusOK, gin.H{
		"node": meta.Name,
		"role": s.cfg.Node.Role,
		"time": nowUTC(),
		"tier": s.Tier(),
	})
}

func (s *Server) handleKeyring(c *gin.Context) {
	env := s.store.Keyring()
	if env == nil {
		abortMsg(c, http.StatusNotFound, models.Msg("dist_keyring_not_initialized_node", "keyring not initialized on this node", nil))
		return
	}
	c.JSON(http.StatusOK, env)
}

func (s *Server) handleRevocations(c *gin.Context) {
	env := s.store.States()
	if env == nil {
		abortMsg(c, http.StatusNotFound, models.Msg("dist_states_not_initialized_node", "states document not initialized on this node", nil))
		return
	}
	c.JSON(http.StatusOK, env)
}

// versionSummary 是版本列表的条目。
type versionSummary struct {
	Version     string           `json:"version"`
	Seq         int64            `json:"seq"`
	Yanked      bool             `json:"yanked"`
	Grace       *model.GraceInfo `json:"grace"`
	PublishedAt string           `json:"published_at"`
}

func (s *Server) handleListVersions(c *gin.Context) {
	project := c.Param("project")
	channel := c.Param("channel")
	if !store.ValidChannel(channel) {
		abortMsg(c, http.StatusNotFound, models.Msg("dist_unknown_channel", "unknown channel", map[string]any{"channel": channel}))
		return
	}
	if !s.requireRead(c, channel) {
		return
	}
	recs, err := s.store.ListVersions(project, channel)
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	includeAll := c.Query("include_unselectable") == "true"
	limit := 50
	if v, err := strconv.Atoi(c.Query("limit")); err == nil && v > 0 && v <= 500 {
		limit = v
	}
	var cursorSeq int64
	if cur := c.Query("cursor"); cur != "" {
		if v, err := strconv.ParseInt(cur, 10, 64); err == nil {
			cursorSeq = v
		}
	}

	out := make([]versionSummary, 0, limit)
	for _, rec := range recs { // 已按 seq 倒序
		if cursorSeq > 0 && rec.Manifest.Seq >= cursorSeq {
			continue
		}
		if !includeAll && !rec.State.Selectable() {
			continue
		}
		sum := versionSummary{
			Version:     rec.Manifest.Version,
			Seq:         rec.Manifest.Seq,
			Yanked:      rec.State.Yanked,
			PublishedAt: rec.Manifest.PublishedAt,
		}
		if rec.State.Grace {
			sum.Grace = &model.GraceInfo{RemoveAt: rec.State.RemoveAt}
		}
		out = append(out, sum)
		if len(out) >= limit {
			break
		}
	}
	var next string
	if len(out) == limit {
		next = strconv.FormatInt(out[len(out)-1].Seq, 10)
	}
	c.JSON(http.StatusOK, gin.H{"versions": out, "next_cursor": next})
}

// deliverySummary 是交付记录列表的条目。
type deliverySummary struct {
	DeliveryID  string   `json:"delivery_id"`
	Seq         int64    `json:"seq"`
	Issuer      string   `json:"issuer"`
	IssuedAt    string   `json:"issued_at"`
	Environment string   `json:"environment"`
	Services    []string `json:"services"`          // 按清单顺序的 service_id
	Sites       []string `json:"sites,omitempty"`   // 按清单顺序的站点 service_id（schema 2 起）
}

// handleListDeliveries 按 seq 倒序返回 since 之后的交付摘要与下一页游标。
func (s *Server) handleListDeliveries(c *gin.Context) {
	if !s.requireDeliveryRead(c) {
		return
	}
	var since int64
	if q := c.Query("since"); q != "" {
		if v, err := strconv.ParseInt(q, 10, 64); err == nil {
			since = v
		}
	}
	limit := 50
	if v, err := strconv.Atoi(c.Query("limit")); err == nil && v > 0 && v <= 500 {
		limit = v
	}
	recs, err := s.store.ListDeliveries(since, limit)
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	out := make([]deliverySummary, 0, len(recs))
	for _, rec := range recs {
		ids := make([]string, 0, len(rec.Manifest.Services))
		for _, svc := range rec.Manifest.Services {
			ids = append(ids, svc.ServiceID)
		}
		sum := deliverySummary{
			DeliveryID:  rec.Manifest.DeliveryID,
			Seq:         rec.Manifest.Seq,
			Issuer:      rec.Manifest.Issuer,
			IssuedAt:    rec.Manifest.IssuedAt,
			Environment: rec.Manifest.Environment,
			Services:    ids,
		}
		if len(rec.Manifest.Sites) > 0 {
			sum.Sites = make([]string, 0, len(rec.Manifest.Sites))
			for _, site := range rec.Manifest.Sites {
				sum.Sites = append(sum.Sites, site.ServiceID)
			}
		}
		out = append(out, sum)
	}
	// 游标 = 本批最高的 seq；没有更新时原样回显调用方给的 since。
	cursor := c.Query("since")
	if len(out) > 0 {
		cursor = strconv.FormatInt(out[0].Seq, 10)
	}
	c.JSON(http.StatusOK, gin.H{"cursor": cursor, "deliveries": out})
}

// handleGetDelivery 原样返回一条交付记录的签名信封。
func (s *Server) handleGetDelivery(c *gin.Context) {
	if !s.requireDeliveryRead(c) {
		return
	}
	id := c.Param("delivery")
	if !store.DeliveryIDRe.MatchString(id) {
		abortMsg(c, http.StatusBadRequest, models.Msg("dist_delivery_id_invalid", "delivery_id must match "+store.DeliveryIDRe.String(), map[string]any{"pattern": store.DeliveryIDRe.String()}))
		return
	}
	rec, err := s.store.GetDelivery(id)
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	if rec == nil {
		abortMsg(c, http.StatusNotFound, models.Msg("dist_unknown_delivery", "unknown delivery", map[string]any{"delivery_id": id}))
		return
	}
	c.JSON(http.StatusOK, rec.Envelope)
}

// hasPlatform 报告版本是否携带目标平台（或平台无关资源）。
func hasPlatform(rec *store.VersionRecord, platform string) bool {
	if platform == "" {
		return true
	}
	for _, res := range rec.Manifest.Resources {
		if res.Platform == platform || res.Platform == "any" {
			return true
		}
	}
	return false
}

// filterResources 按平台过滤资源（保留精确匹配与 any）。
func filterResources(resources []model.Resource, platform string) []model.Resource {
	if platform == "" {
		return resources
	}
	var out []model.Resource
	for _, res := range resources {
		if res.Platform == platform || res.Platform == "any" {
			out = append(out, res)
		}
	}
	return out
}

func (s *Server) handleResolve(c *gin.Context) {
	project := c.Param("project")
	channel := c.Param("channel")
	if !store.ValidChannel(channel) {
		abortMsg(c, http.StatusNotFound, models.Msg("dist_unknown_channel", "unknown channel", map[string]any{"channel": channel}))
		return
	}
	if !s.requireRead(c, channel) {
		return
	}
	version := c.DefaultQuery("version", "latest")
	platform := c.Query("platform")

	var rec *store.VersionRecord
	var resolvedFrom string
	if version == "latest" {
		recs, err := s.store.ListVersions(project, channel)
		if err != nil {
			abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
			return
		}
		for _, r := range recs { // seq 倒序
			// latest 跳过 yank 与宽限期版本（设计稿 10.1）
			if !r.State.Selectable() {
				continue
			}
			if !hasPlatform(r, platform) {
				continue
			}
			rec = r
			break
		}
		if rec == nil {
			abortMsg(c, http.StatusNotFound, models.Msg("dist_no_selectable_version", "no selectable version in "+project+"/"+channel+
				" (all yanked/in grace, or none match platform)", map[string]any{"project": project, "channel": channel}))
			return
		}
		resolvedFrom = "latest"
	} else {
		var err error
		rec, err = s.store.GetVersion(project, channel, version)
		if err != nil {
			abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
			return
		}
		if rec == nil {
			abortMsg(c, http.StatusNotFound, models.Msg("dist_unknown_version_named", "unknown version "+version, map[string]any{"project": project, "channel": channel, "version": version}))
			return
		}
		resolvedFrom = "pinned"
	}

	resp := model.ResolveResponse{
		Project:      project,
		Channel:      channel,
		Version:      rec.Manifest.Version,
		Seq:          rec.Manifest.Seq,
		Yanked:       rec.State.Yanked,
		ResolvedFrom: resolvedFrom,
		Platforms:    rec.Manifest.Platforms,
		Resources:    filterResources(rec.Manifest.Resources, platform),
		Provenance:   rec.Manifest.Provenance,
		Signature:    rec.Envelope.Signature,
		ServingNode:  s.servingNode(),
	}
	if rec.State.Grace {
		resp.Grace = &model.GraceInfo{RemoveAt: rec.State.RemoveAt}
	}
	c.JSON(http.StatusOK, resp)
}

func (s *Server) handleGetVersion(c *gin.Context) {
	project := c.Param("project")
	channel := c.Param("channel")
	version := c.Param("version")
	if !store.ValidChannel(channel) {
		abortMsg(c, http.StatusNotFound, models.Msg("dist_unknown_channel", "unknown channel", map[string]any{"channel": channel}))
		return
	}
	if !s.requireRead(c, channel) {
		return
	}
	rec, err := s.store.GetVersion(project, channel, version)
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	if rec == nil {
		abortMsg(c, http.StatusNotFound, models.Msg("dist_unknown_version_named", "unknown version "+version, map[string]any{"project": project, "channel": channel, "version": version}))
		return
	}
	c.JSON(http.StatusOK, rec.Envelope)
}

// handleCanonical 是规范取件 URL（D10）：
// 本节点托管字节 → 200 直供；否则 302（原站转外部地址，镜像转上级）。
// yank/宽限标记以响应头显式随行。
func (s *Server) handleCanonical(c *gin.Context) {
	project := c.Param("project")
	channel := c.Param("channel")
	version := c.Param("version")
	platform := c.Param("platform")
	if !store.ValidChannel(channel) {
		abortMsg(c, http.StatusNotFound, models.Msg("dist_unknown_channel", "unknown channel", map[string]any{"channel": channel}))
		return
	}
	if !s.requireRead(c, channel) {
		return
	}
	rec, err := s.store.GetVersion(project, channel, version)
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	if rec == nil {
		abortMsg(c, http.StatusNotFound, versionUnknownMessage(ref2(project, channel, version)))
		return
	}
	var res *model.Resource
	for i := range rec.Manifest.Resources {
		if rec.Manifest.Resources[i].Platform == platform || rec.Manifest.Resources[i].Platform == "any" {
			res = &rec.Manifest.Resources[i]
			break
		}
	}
	if res == nil {
		abortMsg(c, http.StatusNotFound, models.Msg("dist_no_resource_for_platform", "no resource for platform "+platform, map[string]any{"project": project, "channel": channel, "version": version, "platform": platform}))
		return
	}
	if rec.State.Yanked {
		c.Header("X-Grail-Yanked", "true")
	}
	if rec.State.Grace {
		c.Header("X-Grail-Grace", rec.State.RemoveAt)
	}

	if s.store.HasBlob(res.Digest) {
		f, size, err := s.store.OpenBlob(res.Digest)
		if err != nil {
			abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
			return
		}
		defer f.Close()
		c.Header("X-Grail-Digest", res.Digest)
		c.DataFromReader(http.StatusOK, size, "application/octet-stream", f, nil)
		return
	}

	if s.cfg.Node.Role == "root" {
		if ext := rec.Externals[res.Digest]; ext != "" {
			c.Redirect(http.StatusFound, ext)
			return
		}
		abortMsg(c, http.StatusNotFound, models.Msg("dist_bytes_unavailable_origin", "bytes not available on origin (no blob, no external)", map[string]any{"project": project, "channel": channel, "version": version, "platform": platform}))
		return
	}
	// 镜像未持有字节：转上级节点的对应规范 URL（设计稿 8.5）。
	c.Redirect(http.StatusFound, s.cfg.Mirror.UpstreamBaseURL+c.Request.URL.Path)
}

// handleBlobGet 以节点身份提供内容寻址字节（镜像同步用）。
func (s *Server) handleBlobGet(c *gin.Context) {
	project, channel, version := c.Query("project"), c.Query("channel"), c.Query("version")
	if !projectNameRe.MatchString(project) || !store.ValidChannel(channel) || !store.VersionRe.MatchString(version) {
		abortMsg(c, http.StatusBadRequest, models.Msg("dist_blob_query_params_required", "project, channel and version are required", nil))
		return
	}
	if !s.requireNode(c, channel) {
		return
	}
	digest := c.Param("digest")
	if !store.DigestRe.MatchString(digest) {
		abortMsg(c, http.StatusNotFound, models.Msg("dist_digest_malformed", "malformed digest", map[string]any{"digest": digest}))
		return
	}
	rec, err := s.store.GetVersion(project, channel, version)
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	if rec == nil || !slices.ContainsFunc(rec.Manifest.Resources, func(res model.Resource) bool {
		return res.Digest == digest
	}) {
		abortMsg(c, http.StatusNotFound, models.Msg("dist_blob_not_referenced", "blob not referenced by this version", map[string]any{"digest": digest}))
		return
	}
	if !s.store.HasBlob(digest) {
		abortMsg(c, http.StatusNotFound, models.Msg("dist_blob_not_stored", "blob not stored on this node", map[string]any{"digest": digest}))
		return
	}
	f, size, err := s.store.OpenBlob(digest)
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	defer f.Close()
	c.DataFromReader(http.StatusOK, size, "application/octet-stream", f, nil)
}

// ref2 便捷构造版本引用（读侧消息参数用）。
func ref2(project, channel, version string) model.VersionRef {
	return model.VersionRef{Project: project, Channel: channel, Version: version}
}
