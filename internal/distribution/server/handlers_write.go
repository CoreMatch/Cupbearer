// 写侧处理函数：字节上传、发布、yank/宽限期维护、镜像同步、节点管理。
// 发布、项目密钥管理和版本维护只在原站开放。
package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"HA-Cupbearer/internal/distribution/config"
	"HA-Cupbearer/internal/distribution/httputil"
	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/distribution/signing"
	"HA-Cupbearer/internal/distribution/store"
	"HA-Cupbearer/internal/models"
)

var projectNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// --- 字节上传 ---

// handleBlobUpload 流式接收字节：声明 digest → 临时文件+全程哈希 →
// 匹配才原子落盘（大小上限中途强制）。发布前置步骤。
func (s *Server) handleBlobUpload(c *gin.Context) {
	if !s.requireOrigin(c) {
		return
	}
	if !s.requirePublishAny(c) {
		return
	}
	digest := c.GetHeader("X-Grail-Digest")
	if !store.DigestRe.MatchString(digest) {
		abortMsg(c, http.StatusBadRequest, models.Msg("dist_digest_header_required", "X-Grail-Digest header (sha256:<64hex>) required", nil))
		return
	}
	size, err := s.store.PutBlob(c.Request.Body, digest, s.cfg.EffectiveMaxArtifactBytes())
	if err != nil {
		status, code := http.StatusBadRequest, "dist_blob_upload_failed"
		if errors.Is(err, store.ErrSizeCap) {
			status, code = http.StatusRequestEntityTooLarge, "dist_blob_size_cap_exceeded"
		}
		abortMsg(c, status, models.Msg(code, err.Error(), map[string]any{"detail": err.Error()}))
		return
	}
	c.JSON(http.StatusOK, gin.H{"digest": digest, "size": size})
}

// requirePublishAny 放行任一发布令牌（blob 上传先于渠道归属）。
func (s *Server) requirePublishAny(c *gin.Context) bool {
	if len(s.creds.PublishTokens) == 0 || bearerOf(c) == "" ||
		!tokenMatchesAny(s.creds.PublishTokens, bearerOf(c)) {
		abortMsg(c, http.StatusUnauthorized, models.Msg("dist_publish_token_required", "publish token required", nil))
		return false
	}
	return true
}

// --- 发布 ---

// handlePublish 登记新版本（D5/D7/D13）：
// 版本字符串永久消耗；字节必须已在库或给出外部地址（原站按兜底限制摄取）；
// 项目密钥签名后指针可见。不做任何"移动指针"式操作。
func (s *Server) handlePublish(c *gin.Context) {
	project := c.Param("project")
	channel := c.Param("channel")
	if !store.ValidChannel(channel) {
		abortMsg(c, http.StatusNotFound, models.Msg("dist_unknown_channel", "unknown channel", map[string]any{"channel": channel}))
		return
	}
	if !s.requireOrigin(c) {
		return
	}
	if !s.requirePublish(c, channel) {
		return
	}
	if _, err := s.projectEntry(project); err != nil {
		abortMsg(c, http.StatusNotFound, projectEntryMessage(project, err))
		return
	}

	var req model.PublishRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		abortMsg(c, http.StatusBadRequest, models.Msg("dist_publish_request_parse_failed", "parse publish request: "+err.Error(), map[string]any{"detail": err.Error()}))
		return
	}
	if !store.VersionRe.MatchString(req.Version) {
		abortMsg(c, http.StatusBadRequest, models.Msg("dist_version_format_invalid", "version string must match "+store.VersionRe.String(), map[string]any{"pattern": store.VersionRe.String()}))
		return
	}
	if len(req.Resources) == 0 {
		abortMsg(c, http.StatusBadRequest, models.Msg("dist_publish_no_resources", "at least one resource required", nil))
		return
	}
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	existing, err := s.store.GetVersion(project, channel, req.Version)
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	ref := model.VersionRef{Project: project, Channel: channel, Version: req.Version}
	if existing != nil {
		if samePublishedResources(existing, req.Resources) {
			if _, err := s.store.AppendJournal("publish", ref); err != nil {
				abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
				return
			}
			c.JSON(http.StatusOK, gin.H{
				"project": project, "channel": channel, "version": req.Version,
				"seq": existing.Manifest.Seq, "signature": existing.Envelope.Signature,
			})
		} else {
			abortMsg(c, http.StatusConflict, models.Msg("dist_version_conflict", "version already published with different resources", map[string]any{"project": project, "channel": channel, "version": req.Version}))
		}
		return
	}

	retired, err := s.store.VersionRetired(ref)
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	if retired {
		abortMsg(c, http.StatusConflict, models.Msg("dist_version_retired", "version was retired and cannot be republished", map[string]any{"project": project, "channel": channel, "version": req.Version}))
		return
	}

	maxBytes := s.cfg.EffectiveMaxArtifactBytes()
	resources := make([]model.Resource, 0, len(req.Resources))
	externals := make(map[string]string)
	type ingestionReport struct {
		Digest       string         `json:"digest"`
		State        string         `json:"state"` // stored | external | failed
		Detail       string         `json:"detail,omitempty"`
		DetailCode   string         `json:"detail_code,omitempty"`
		DetailParams map[string]any `json:"detail_params,omitempty"`
	}
	var ingestions []ingestionReport
	seenPlatforms := make(map[string]bool)

	for _, pr := range req.Resources {
		if !store.DigestRe.MatchString(pr.Digest) {
			abortMsg(c, http.StatusBadRequest, models.Msg("dist_resource_digest_malformed", "resource "+pr.Name+": malformed digest", map[string]any{"name": pr.Name}))
			return
		}
		if pr.Platform == "" || pr.Name == "" {
			abortMsg(c, http.StatusBadRequest, models.Msg("dist_resource_fields_missing", "resource name and platform required", nil))
			return
		}
		if seenPlatforms[pr.Platform] || strings.ContainsAny(pr.Platform, "/?#%") {
			abortMsg(c, http.StatusBadRequest, models.Msg("dist_resource_platform_invalid", "resource platform must be unique and URL-safe", map[string]any{"platform": pr.Platform}))
			return
		}
		seenPlatforms[pr.Platform] = true
		if pr.Size < 0 || (pr.Size > 0 && pr.Size > maxBytes) {
			abortMsg(c, http.StatusBadRequest, models.Msg("dist_resource_size_exceeds_cap", "resource "+pr.Name+": declared size breaches size cap", map[string]any{"name": pr.Name, "max_bytes": maxBytes}))
			return
		}

		switch {
		case pr.ExternalURL != "":
			// URL 型：先做 SSRF 硬校验，再尝试摄取落盘（D4/D10）。
			if _, err := httputil.ValidateExternalURL(pr.ExternalURL); err != nil {
				abortMsg(c, http.StatusBadRequest, models.Msg("dist_resource_external_url_invalid", "resource "+pr.Name+": "+err.Error(), map[string]any{"name": pr.Name, "detail": err.Error()}))
				return
			}
			if err := s.ingestExternal(c.Request.Context(), pr.ExternalURL, pr.Digest, maxBytes); err != nil {
				externals[pr.Digest] = pr.ExternalURL
				report := ingestionReport{Digest: pr.Digest, State: "external", Detail: err.Error()}
				var f ingestionFailure
				if errors.As(err, &f) {
					report.DetailCode = f.message.Code
					report.DetailParams = f.message.Params
				}
				ingestions = append(ingestions, report)
			} else {
				ingestions = append(ingestions, ingestionReport{Digest: pr.Digest, State: "stored"})
			}
		default:
			blob, actualSize, err := s.store.OpenBlob(pr.Digest)
			if err != nil {
				abortMsg(c, http.StatusBadRequest, models.Msg("dist_resource_digest_missing",
					"resource "+pr.Name+": digest "+pr.Digest+" not in blob store (upload via POST /v1/blobs first, or declare external_url)",
					map[string]any{"name": pr.Name, "digest": pr.Digest}))
				return
			}
			blob.Close()
			if actualSize != pr.Size {
				abortMsg(c, http.StatusBadRequest, models.Msg("dist_resource_size_mismatch", "resource size differs from stored blob", map[string]any{"name": pr.Name}))
				return
			}
			ingestions = append(ingestions, ingestionReport{Digest: pr.Digest, State: "stored"})
		}

		resources = append(resources, model.Resource{
			Name:     pr.Name,
			Platform: pr.Platform,
			Digest:   pr.Digest,
			Size:     pr.Size,
			URL:      fmt.Sprintf("/%s/%s/%s/%s", project, channel, req.Version, pr.Platform),
		})
	}

	seq, err := s.store.NextSeq(project, channel)
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	platforms := uniquePlatforms(resources)
	manifest := model.VersionManifest{
		Project:     project,
		Channel:     channel,
		Version:     req.Version,
		Seq:         seq,
		Platforms:   platforms,
		Resources:   resources,
		Provenance:  req.Provenance,
		PublishedAt: nowUTC(),
	}

	entry, err := s.projectEntry(project)
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	priv, err := signing.DecodePrivateKey(s.creds.ProjectPrivateKeys[project])
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, models.Msg("dist_project_key_unusable", "project private key for "+project+": "+err.Error(), map[string]any{"project": project, "detail": err.Error()}))
		return
	}
	env, err := signing.SignEnvelope(manifest, entry.KeyID, priv)
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}

	rec := &store.VersionRecord{
		Envelope:  env,
		Manifest:  &manifest,
		Externals: externals,
	}
	if err := s.store.PutVersion(project, channel, req.Version, rec); err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	if _, err := s.store.AppendJournal("publish", ref); err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"project":   project,
		"channel":   channel,
		"version":   req.Version,
		"seq":       seq,
		"signature": env.Signature,
		"ingestion": ingestions,
	})
}

func samePublishedResources(existing *store.VersionRecord, requested []model.PublishResource) bool {
	matches := make(map[model.PublishResource]int)
	for _, resource := range existing.Manifest.Resources {
		matches[model.PublishResource{
			Name: resource.Name, Platform: resource.Platform, Digest: resource.Digest,
			Size: resource.Size,
		}]++
	}
	if len(existing.Manifest.Resources) != len(requested) {
		return false
	}
	for _, resource := range requested {
		if fallback := existing.Externals[resource.Digest]; fallback != "" && fallback != resource.ExternalURL {
			return false
		}
		resource.ExternalURL = ""
		if matches[resource] == 0 {
			return false
		}
		matches[resource]--
	}
	return true
}

func uniquePlatforms(resources []model.Resource) []string {
	seen := make(map[string]bool)
	var out []string
	for _, res := range resources {
		if !seen[res.Platform] {
			seen[res.Platform] = true
			out = append(out, res.Platform)
		}
	}
	return out
}

// ingestExternal 抓取外部字节落盘：不带任何凭据、重定向经 SSRF 守卫、
// 大小上限、digest 校验。失败返回错误（调用方降级为 302 外部）。
func (s *Server) ingestExternal(ctx context.Context, rawURL, expectDigest string, maxBytes int64) error {
	client := &http.Client{
		Timeout:       10 * time.Minute,
		CheckRedirect: httputil.SafeRedirectPolicy(),
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return ingestionFailure{models.Msg("dist_external_fetch_failed", "fetch external: "+err.Error(),
			map[string]any{"url": rawURL, "detail": err.Error()})}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ingestionFailure{models.Msg("dist_external_status_unexpected",
			fmt.Sprintf("fetch external: GET %s -> %d", rawURL, resp.StatusCode),
			map[string]any{"url": rawURL, "status": resp.StatusCode})}
	}
	if _, err := s.store.PutBlob(resp.Body, expectDigest, maxBytes); err != nil {
		return ingestionFailure{models.Msg("dist_external_ingest_failed", "ingest external: "+err.Error(),
			map[string]any{"digest": expectDigest, "detail": err.Error()})}
	}
	return nil
}

// ingestionFailure 携带稳定消息键的外部摄取失败（Error() 文本与既有
// fmt.Errorf 输出逐字一致，兼容扩展）。
type ingestionFailure struct{ message models.Message }

func (f ingestionFailure) Error() string { return f.message.Text }

// --- yank / 宽限期 ---

func refOf(c *gin.Context) model.VersionRef {
	return model.VersionRef{
		Project: c.Param("project"),
		Channel: c.Param("channel"),
		Version: c.Param("version"),
	}
}

func (s *Server) handleYank(c *gin.Context) {
	if !s.requireOrigin(c) || !s.requireAdmin(c) {
		return
	}
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	ref := refOf(c)
	rec, err := s.store.GetVersion(ref.Project, ref.Channel, ref.Version)
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	if rec == nil {
		abortMsg(c, http.StatusNotFound, versionUnknownMessage(ref))
		return
	}
	if rec.State.Yanked {
		artifactActionSuccess(c, gin.H{"already": true})
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	_ = c.ShouldBindJSON(&body)

	if err := s.updateStates(func(sp *model.StatesPayload) {
		sp.Yanked = append(sp.Yanked, model.StateEntry{
			Project: ref.Project, Channel: ref.Channel, Version: ref.Version,
			At: nowUTC(), Reason: body.Reason,
		})
	}); err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	st := rec.State
	st.Yanked = true
	st.YankAt = nowUTC()
	st.Reason = body.Reason
	if err := s.store.SetVersionState(ref.Project, ref.Channel, ref.Version, st); err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	artifactActionSuccess(c, gin.H{"yanked": true})
}

func (s *Server) handleUnyank(c *gin.Context) {
	if !s.requireOrigin(c) || !s.requireAdmin(c) {
		return
	}
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	ref := refOf(c)
	rec, err := s.store.GetVersion(ref.Project, ref.Channel, ref.Version)
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	if rec == nil {
		abortMsg(c, http.StatusNotFound, versionUnknownMessage(ref))
		return
	}
	if err := s.updateStates(func(sp *model.StatesPayload) {
		out := sp.Yanked[:0]
		for _, e := range sp.Yanked {
			if e.Project == ref.Project && e.Channel == ref.Channel && e.Version == ref.Version {
				continue
			}
			out = append(out, e)
		}
		sp.Yanked = out
	}); err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	st := rec.State
	st.Yanked = false
	st.YankAt = ""
	st.Reason = ""
	if err := s.store.SetVersionState(ref.Project, ref.Channel, ref.Version, st); err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	artifactActionSuccess(c, gin.H{"yanked": false})
}

// handleDeprecate 把版本置入宽限期（D15）。
// 被引用的版本拒绝清理：返回 409 与引用清单（设计稿 11.3）。
func (s *Server) handleDeprecate(c *gin.Context) {
	if !s.requireOrigin(c) || !s.requireAdmin(c) {
		return
	}
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	ref := refOf(c)
	rec, err := s.store.GetVersion(ref.Project, ref.Channel, ref.Version)
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	if rec == nil {
		abortMsg(c, http.StatusNotFound, versionUnknownMessage(ref))
		return
	}
	if rec.State.Grace {
		artifactActionSuccess(c, gin.H{"already": true, "remove_at": rec.State.RemoveAt})
		return
	}

	refs, err := s.store.ReferencedBy(ref)
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	if len(refs) > 0 {
		artifactReferenced(c, refs)
		return
	}

	var body struct {
		GraceSeconds int64 `json:"grace_seconds"`
	}
	if !c.GetBool(operatorRequest) {
		_ = c.ShouldBindJSON(&body)
	}
	if body.GraceSeconds <= 0 {
		body.GraceSeconds = int64(defaultRemovalGrace / time.Second)
	}
	removeAt := time.Now().UTC().Add(time.Duration(body.GraceSeconds) * time.Second).Format(time.RFC3339)

	if err := s.updateStates(func(sp *model.StatesPayload) {
		sp.Grace = append(sp.Grace, model.GraceEntry{
			Project: ref.Project, Channel: ref.Channel, Version: ref.Version,
			At: nowUTC(), RemoveAt: removeAt,
		})
	}); err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	st := rec.State
	st.Grace = true
	st.GraceAt = nowUTC()
	st.RemoveAt = removeAt
	if err := s.store.SetVersionState(ref.Project, ref.Channel, ref.Version, st); err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	artifactActionSuccess(c, gin.H{"grace": true, "remove_at": removeAt})
}

func (s *Server) handleCancelDeprecate(c *gin.Context) {
	if !s.requireOrigin(c) || !s.requireAdmin(c) {
		return
	}
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	ref := refOf(c)
	rec, err := s.store.GetVersion(ref.Project, ref.Channel, ref.Version)
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	if rec == nil {
		abortMsg(c, http.StatusNotFound, versionUnknownMessage(ref))
		return
	}
	if !rec.State.Grace {
		abortMsg(c, http.StatusNotFound, models.Msg("dist_version_not_in_grace", "version not in grace", map[string]any{"project": ref.Project, "channel": ref.Channel, "version": ref.Version}))
		return
	}
	if err := s.updateStates(func(sp *model.StatesPayload) {
		out := sp.Grace[:0]
		for _, e := range sp.Grace {
			if e.Project == ref.Project && e.Channel == ref.Channel && e.Version == ref.Version {
				continue
			}
			out = append(out, e)
		}
		sp.Grace = out
	}); err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	st := rec.State
	st.Grace = false
	st.GraceAt = ""
	st.RemoveAt = ""
	if err := s.store.SetVersionState(ref.Project, ref.Channel, ref.Version, st); err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	artifactActionSuccess(c, gin.H{"grace": false})
}

// --- 交付记录（交付版本，原站根密钥签署） ---

// handleSubmitDelivery 登记一条交付记录：校验 → 幂等/冲突判定 → 分配 seq、
// 记录 issuer（匹配到的发布令牌名）→ 根密钥签名 → 原子落盘 + 记变更日志。
// 幂等按 delivery_id：内容一致的重试回 200 并原样返回既有信封，
// 同一 id 内容不同回 409。
func (s *Server) handleSubmitDelivery(c *gin.Context) {
	if !s.requireOrigin(c) {
		return
	}
	if !s.requirePublishAny(c) {
		return
	}
	issuer, ok := matchedPublishToken(s.creds.PublishTokens, bearerOf(c))
	if !ok {
		abortMsg(c, http.StatusUnauthorized, models.Msg("dist_publish_token_required", "publish token required", nil))
		return
	}

	var req model.SubmitDeliveryRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		abortMsg(c, http.StatusBadRequest, models.Msg("dist_delivery_request_parse_failed", "parse delivery request: "+err.Error(), map[string]any{"detail": err.Error()}))
		return
	}
	if !store.DeliveryIDRe.MatchString(req.DeliveryID) {
		abortMsg(c, http.StatusBadRequest, models.Msg("dist_delivery_id_invalid", "delivery_id must match "+store.DeliveryIDRe.String(), map[string]any{"pattern": store.DeliveryIDRe.String()}))
		return
	}
	if req.Environment == "" {
		abortMsg(c, http.StatusBadRequest, models.Msg("dist_delivery_environment_required", "environment is required", nil))
		return
	}
	// 清单形状版本（grail.yaml 0.6.0）：缺省/1 = 旧服务交付（字节级不变，
	// 不得携带 sites）；2 = 允许 sites[]（含 sites-only）；其它一律拒收。
	schemaVersion := req.SchemaVersion
	if schemaVersion == 0 {
		schemaVersion = 1
	}
	if schemaVersion != 1 && schemaVersion != 2 {
		abortMsg(c, http.StatusBadRequest, models.Msg("dist_delivery_schema_unsupported", "unsupported delivery schema_version", map[string]any{"schema_version": req.SchemaVersion}))
		return
	}
	if schemaVersion == 1 && (len(req.Sites) > 0 || len(req.EnvManifest.Sites) > 0) {
		abortMsg(c, http.StatusBadRequest, models.Msg("dist_delivery_sites_invalid", "sites require schema_version 2", map[string]any{"site": "", "reason": "sites require schema_version 2"}))
		return
	}
	if len(req.Services) == 0 && !(schemaVersion == 2 && len(req.Sites) > 0) {
		abortMsg(c, http.StatusBadRequest, models.Msg("dist_delivery_no_services", "at least one service required", nil))
		return
	}
	if req.EnvManifest.Path == "" || req.EnvManifest.Revision == "" {
		abortMsg(c, http.StatusBadRequest, models.Msg("dist_delivery_env_manifest_required", "env_manifest.path and env_manifest.revision are required", map[string]any{"path": req.EnvManifest.Path, "revision": req.EnvManifest.Revision}))
		return
	}
	if !store.DigestRe.MatchString(req.EnvManifest.Digest) {
		abortMsg(c, http.StatusBadRequest, models.Msg("dist_delivery_env_manifest_digest_malformed", "env_manifest.digest must be sha256:<64hex>", map[string]any{"digest": req.EnvManifest.Digest}))
		return
	}
	seen := make(map[string]bool, len(req.Services))
	for _, svc := range req.Services {
		if seen[svc.ServiceID] {
			abortMsg(c, http.StatusBadRequest, models.Msg("dist_delivery_duplicate_service", "duplicate service_id: "+svc.ServiceID, map[string]any{"service_id": svc.ServiceID}))
			return
		}
		seen[svc.ServiceID] = true
		// 契约 0.4.0：在册的每一个产物都要过摘要校验——单数 artifact 与
		// artifacts[] 的每个条目都算，缺一个都拒收（沿用同一错误码）。
		for _, ref := range svc.ArtifactRefs() {
			if !store.DigestRe.MatchString(ref.Digest) {
				abortMsg(c, http.StatusBadRequest, models.Msg("dist_delivery_artifact_digest_malformed", "service "+svc.ServiceID+": malformed artifact digest", map[string]any{"service_id": svc.ServiceID, "digest": ref.Digest}))
				return
			}
		}
	}
	if schemaVersion == 2 && len(req.Sites) > 0 {
		if siteID, reason, ok := model.ValidateSiteTargets(req.Services, req.Sites, req.EnvManifest); !ok {
			abortMsg(c, http.StatusBadRequest, models.Msg("dist_delivery_sites_invalid", "site "+siteID+": "+reason, map[string]any{"site": siteID, "reason": reason}))
			return
		}
	}

	s.publishMu.Lock()
	defer s.publishMu.Unlock()

	manifest := req.Manifest()
	digest, err := manifest.ContentDigest()
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	existing, err := s.store.GetDelivery(req.DeliveryID)
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	if existing != nil {
		if existing.Digest != digest {
			abortMsg(c, http.StatusConflict, models.Msg("dist_delivery_conflict", "delivery_id already recorded with different content", map[string]any{"delivery_id": req.DeliveryID}))
			return
		}
		c.JSON(http.StatusOK, existing.Envelope)
		return
	}

	seq, err := s.store.NextDeliverySeq()
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	manifest.Seq = seq
	manifest.Issuer = issuer.Name

	s.mu.Lock()
	rootKeyID := s.keyring.Root.KeyID
	s.mu.Unlock()
	rootKey, err := s.rootPrivateKey()
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	env, err := signing.SignEnvelope(manifest, rootKeyID, rootKey)
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	stored, err := s.store.PutDelivery(&store.DeliveryRecord{Envelope: env, Manifest: &manifest, Digest: digest})
	if err != nil {
		if errors.Is(err, store.ErrDeliveryConflict) {
			abortMsg(c, http.StatusConflict, models.Msg("dist_delivery_conflict", "delivery_id already recorded with different content", map[string]any{"delivery_id": req.DeliveryID}))
			return
		}
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	if _, err := s.store.AppendDeliveryJournal(req.DeliveryID); err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	c.JSON(http.StatusCreated, stored.Envelope)
}

// --- 镜像同步（只拉不推，D11） ---

func (s *Server) handleSyncChanges(c *gin.Context) {
	info, ok := s.verifyNodeIdentity(c, "")
	if !ok {
		abortMsg(c, http.StatusUnauthorized, models.Msg("dist_node_identity_required", "registered node identity required", nil))
		return
	}
	if !s.allowSyncPoll(c, info.NodeID) {
		return
	}
	var since int64
	if q := c.Query("since"); q != "" {
		if v, err := strconv.ParseInt(q, 10, 64); err == nil {
			since = v
		}
	}
	entries, cursor, err := s.store.JournalSince(since)
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}

	var manifests []model.Envelope
	var deliveries []model.Envelope
	var removed []model.VersionRef
	for _, e := range entries {
		if e.Type == "delivery" {
			// 交付记录跨渠道：不按节点的渠道权限过滤。
			rec, err := s.store.GetDelivery(e.Delivery)
			if err != nil {
				abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
				return
			}
			if rec != nil {
				deliveries = append(deliveries, *rec.Envelope)
			}
			continue
		}
		if !nodeChannelAllowed(info.Channels, e.Ref.Channel) {
			continue
		}
		switch e.Type {
		case "publish":
			rec, err := s.store.GetVersion(e.Ref.Project, e.Ref.Channel, e.Ref.Version)
			if err != nil {
				abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
				return
			}
			if rec != nil {
				manifests = append(manifests, *rec.Envelope)
			}
		case "remove":
			removed = append(removed, e.Ref)
		}
	}

	// 观测登记：详情视图的 last_pull_* 来自这里。
	s.recordNodePull(info.NodeID, c, model.SyncOutcomeOK)

	out := model.SyncChanges{
		Cursor:     cursor,
		Tier:       s.Tier(),
		Keyring:    s.store.Keyring(),
		States:     s.store.States(),
		Manifests:  manifests,
		Deliveries: deliveries,
		Removed:    removed,
	}
	c.JSON(http.StatusOK, out)
}

// --- 项目和下游节点管理 ---

func (s *Server) handleAdminRegisterProject(c *gin.Context) {
	if !s.requireOrigin(c) || !s.requireAdmin(c) {
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || !projectNameRe.MatchString(body.Name) {
		abortMsg(c, http.StatusBadRequest, models.Msg("dist_project_name_invalid", "project name must match "+projectNameRe.String(), map[string]any{"pattern": projectNameRe.String()}))
		return
	}
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	if _, err := s.projectEntry(body.Name); err == nil {
		abortMsg(c, http.StatusConflict, models.Msg("dist_project_already_registered", "project already registered: "+body.Name, map[string]any{"project": body.Name}))
		return
	}

	pub, priv, err := signing.GenerateKey()
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	keyID := body.Name + "-1"
	if err := s.updateKeyring(func(kr *model.KeyringPayload) {
		kr.Projects[body.Name] = model.KeyEntry{
			KeyID:     keyID,
			Alg:       signing.Alg,
			PublicKey: signing.EncodeKey(pub),
			Created:   nowUTC(),
		}
	}); err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	// 项目私钥只落在原站凭据文件（0600），绝不出服务端。
	if s.creds.ProjectPrivateKeys == nil {
		s.creds.ProjectPrivateKeys = make(map[string]string)
	}
	s.creds.ProjectPrivateKeys[body.Name] = signing.EncodeKey(priv)
	if s.credsPath != "" {
		if err := config.SaveCredentials(s.credsPath, s.creds); err != nil {
			abortMsg(c, http.StatusInternalServerError, models.Msg("dist_project_key_persist_failed", "persist project key: "+err.Error(), map[string]any{"detail": err.Error()}))
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"project":    body.Name,
		"key_id":     keyID,
		"public_key": signing.EncodeKey(pub),
	})
}

func (s *Server) handleAdminRegisterNode(c *gin.Context) {
	if !s.requireAdmin(c) {
		return
	}
	var req model.RegisterNodeRequest
	if err := c.ShouldBindJSON(&req); err != nil || !projectNameRe.MatchString(req.Name) {
		abortMsg(c, http.StatusBadRequest, models.Msg("dist_node_name_invalid", "node name must match "+projectNameRe.String(), map[string]any{"pattern": projectNameRe.String()}))
		return
	}
	for _, channel := range req.Channels {
		if !store.ValidChannel(channel) {
			abortMsg(c, http.StatusBadRequest, models.Msg("dist_channel_unknown", "unknown channel: "+channel, map[string]any{"channel": channel}))
			return
		}
	}
	s.nodesMu.Lock()
	defer s.nodesMu.Unlock()
	existing, err := s.store.GetNode(req.Name)
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	if existing != nil {
		abortMsg(c, http.StatusConflict, models.Msg("dist_node_already_registered", "node already registered: "+req.Name, map[string]any{"node": req.Name}))
		return
	}
	pub, priv, err := signing.GenerateKey()
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	info := &model.NodeInfo{
		NodeID:    req.Name,
		PublicKey: signing.EncodeKey(pub),
		Channels:  req.Channels,
		Created:   nowUTC(),
	}
	if err := s.store.PutNode(info); err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	// 私钥只在登记响应中出现一次（运维交接点）。
	c.JSON(http.StatusOK, model.RegisterNodeResponse{
		NodeID:     req.Name,
		PublicKey:  signing.EncodeKey(pub),
		PrivateKey: signing.EncodeKey(priv),
		Channels:   req.Channels,
	})
}

func (s *Server) handleAdminListNodes(c *gin.Context) {
	if !s.requireAdmin(c) {
		return
	}
	nodes, err := s.store.ListNodes()
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	c.JSON(http.StatusOK, gin.H{"nodes": nodes})
}

func (s *Server) handleAdminDeleteNode(c *gin.Context) {
	if !s.requireAdmin(c) {
		return
	}
	id := c.Param("node")
	if !projectNameRe.MatchString(id) {
		abortMsg(c, http.StatusBadRequest, models.Msg("dist_node_delete_name_invalid", "invalid node name", map[string]any{"node": id}))
		return
	}
	s.nodesMu.Lock()
	defer s.nodesMu.Unlock()
	// 撤销写墓碑：记录保留但旧凭据立即失效（鉴权路径读不到有效身份），
	// 运维详情因此仍能说明"这个子节点已撤销"而非凭空消失。
	info, err := s.store.RevokeNode(id, nowUTC())
	if err != nil {
		abortMsg(c, http.StatusNotFound, models.Msg("dist_node_not_found", err.Error(), map[string]any{"node": id, "detail": err.Error()}))
		return
	}
	delete(s.lastPoll, id)
	c.JSON(http.StatusOK, gin.H{"revoked": info.NodeID})
}

// versionUnknownMessage 是「unknown version」（无版本名回显）的稳定消息。
func versionUnknownMessage(ref model.VersionRef) models.Message {
	return models.Msg("dist_unknown_version", "unknown version", map[string]any{"project": ref.Project, "channel": ref.Channel, "version": ref.Version})
}
