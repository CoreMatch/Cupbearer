// 镜像策略读写面（规格 §4，契约 1.20.0/1.21.0）。
//
// 生效策略只有一个来源：节点配置文件（config.Config）。预览与候选都在它的
// 副本上计算，绝不半途改生效值；应用经 config.Save 原子写回**同一份**配置
// 文件（不新增配置文件、不写凭据），写失败则旧策略原样在效。
// 上游地址与节点身份属于部署配置，策略面永不修改；凭据只报告存在性。
package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"HA-Cupbearer/internal/distribution/config"
	"HA-Cupbearer/internal/distribution/mirror"
	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/models"
)

// maxPolicyPreviews 限制预览登记表大小（有界资源占用，超出淘汰最旧）。
const maxPolicyPreviews = 32

// policyPreviewTTL 是一条预览的有效期。
const policyPreviewTTL = 15 * time.Minute

// minMirrorIntervalSeconds 是本节点轮询周期的下限（再快就属于打坏上游）。
const minMirrorIntervalSeconds = 60

// policyPreview 是本节点签发过的一条预览（apply 必须命中它）。
type policyPreview struct {
	policyDigest string // 签发时的生效策略摘要
	created      time.Time
}

// --- 补丁形状（MirrorPolicyPatch；apply 额外带 preview_digest / sync_now） ---

type policySyncPatch struct {
	Enabled                 *bool  `json:"enabled"`
	IntervalSeconds         *int   `json:"interval_seconds"`
	JitterSeconds           *int   `json:"jitter_seconds"`
	CheckOnStartup          *bool  `json:"check_on_startup"`
	TimeoutSeconds          *int   `json:"timeout_seconds"`
	MaxBytesPerSecond       *int64 `json:"max_bytes_per_second"`
	Concurrency             *int   `json:"concurrency"`
	MinIntervalFloorSeconds *int   `json:"min_interval_floor_seconds"`
}

// unsupported 返回本节点不接受的 sync 字段（宁可显式拒绝，也不假装生效）。
func (p *policySyncPatch) unsupported() string {
	switch {
	case p.JitterSeconds != nil:
		return "sync.jitter_seconds"
	case p.CheckOnStartup != nil:
		return "sync.check_on_startup"
	case p.TimeoutSeconds != nil:
		return "sync.timeout_seconds"
	case p.MaxBytesPerSecond != nil:
		return "sync.max_bytes_per_second"
	case p.Concurrency != nil:
		return "sync.concurrency"
	case p.MinIntervalFloorSeconds != nil:
		return "sync.min_interval_floor_seconds"
	}
	return ""
}

type policySubscriptionChannel struct {
	Channel       string `json:"channel"`
	Selector      string `json:"selector"`
	PinnedVersion string `json:"pinned_version"`
}

type policySubscription struct {
	Project  string                      `json:"project"`
	Channels []policySubscriptionChannel `json:"channels"`
}

type policyStoragePatch struct {
	RetainUnlisted       *bool  `json:"retain_unlisted"`
	AllowMissingDeclared *bool  `json:"allow_missing_declared"`
	DiskBudgetBytes      *int64 `json:"disk_budget_bytes"`
}

type policyWebsitePatch struct {
	Enabled  *bool     `json:"enabled"`
	Exposure *string   `json:"exposure"`
	Projects *[]string `json:"projects"`
}

type policyPatchBody struct {
	Sync          *policySyncPatch      `json:"sync"`
	Subscriptions *[]policySubscription `json:"subscriptions"`
	Storage       *policyStoragePatch   `json:"storage"`
	Website       *policyWebsitePatch   `json:"website"`
	PreviewDigest string                `json:"preview_digest"`
	SyncNow       bool                  `json:"sync_now"`
}

// policyImpact 是单字段变更清单（契约 MirrorPolicyImpact）。
type policyImpact struct {
	Field  string      `json:"field"`
	Before interface{} `json:"before,omitempty"`
	After  interface{} `json:"after,omitempty"`
	Source string      `json:"source,omitempty"`
}

// --- 摘要 ---

// policyDigestOf 计算生效策略摘要：sha256(canonical JSON)，只覆盖策略字段，
// 因此运行期波动（used_bytes、last_run、next_run_at）不会让预览凭空失效。
func policyDigestOf(cfg *config.Config) string {
	channels := cfg.Mirror.Channels
	if channels == nil {
		channels = map[string]config.ChannelPolicy{}
	}
	doc := struct {
		ManagedBy string                          `json:"managed_by"`
		Enabled   *bool                           `json:"enabled"`
		Interval  int                             `json:"interval_seconds"`
		Channels  map[string]config.ChannelPolicy `json:"channels"`
		Storage   config.StorageConfig            `json:"storage"`
		Website   config.WebsiteConfig            `json:"website"`
	}{cfg.ManagedBy(), cfg.Mirror.Enabled, cfg.Mirror.SyncIntervalSeconds, channels, cfg.Mirror.Storage, cfg.Website}
	data, err := json.Marshal(doc)
	if err != nil {
		return "sha256:unavailable"
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// --- 视图投影 ---

// knownProjects 返回本节点已知的分发项目（上游密钥环登记 ∪ 配置点名的项目）。
func (s *Server) knownProjects(cfg *config.Config) []string {
	seen := map[string]bool{}
	if env := s.store.Keyring(); env != nil {
		var kr model.KeyringPayload
		if err := json.Unmarshal(env.Payload, &kr); err == nil {
			for project := range kr.Projects {
				seen[project] = true
			}
		}
	}
	for _, policy := range cfg.Mirror.Channels {
		for _, project := range policy.Projects {
			seen[project] = true
		}
	}
	out := make([]string, 0, len(seen))
	for project := range seen {
		out = append(out, project)
	}
	sort.Strings(out)
	return out
}

// subscriptionOf 报告项目在给定渠道的生效订阅与取值来源。
func subscriptionOf(cfg *config.Config, project, channel string) (bool, string) {
	policy := cfg.ChannelPolicyOf(channel)
	switch policy.Policy {
	case "none":
		return false, "user"
	case "full":
		// 未显式声明渠道时的全量缺省属于 default；显式 full 属于 user。
		if _, declared := cfg.Mirror.Channels[channel]; declared {
			return true, "user"
		}
		return true, "default"
	case "subscribe":
		for _, p := range policy.Projects {
			if p == project {
				return true, "user"
			}
		}
		return false, "user"
	}
	return false, "default"
}

// subscriptionsOf 把渠道策略投影成契约的订阅表（按项目聚合，selector 一律 latest）。
func (s *Server) subscriptionsOf(cfg *config.Config) []gin.H {
	out := []gin.H{}
	for _, project := range s.knownProjects(cfg) {
		channels := []gin.H{}
		for _, channel := range []string{"release", "candidate", "ci"} {
			if ok, _ := subscriptionOf(cfg, project, channel); !ok {
				continue
			}
			held := 0
			if records, err := s.store.ListVersions(project, channel); err == nil {
				held = len(records)
			}
			channels = append(channels, gin.H{
				"channel":            channel,
				"selector":           "latest",
				"available_versions": held,
			})
		}
		if len(channels) > 0 {
			out = append(out, gin.H{"project": project, "channels": channels})
		}
	}
	return out
}

// buildPolicyView 渲染给定配置的策略视图（生效值或候选值都用它）。
// dist 是本节点分发监听器对本次请求呈现的来源地址。
func (s *Server) buildPolicyView(cfg *config.Config, dist string) gin.H {
	role := "origin"
	if cfg.Node.Role == "mirror" {
		role = "mirror"
	}
	view := gin.H{
		"managed_by": cfg.ManagedBy(),
		"role":       role,
		"digest":     policyDigestOf(cfg),
		"sync": gin.H{
			"enabled":          cfg.MirrorSyncEnabled(),
			"interval_seconds": cfg.EffectiveSyncInterval(),
			"jitter_seconds":   0,
			"check_on_startup": true,
		},
		"subscriptions": s.subscriptionsOf(cfg),
		"storage":       s.storageView(cfg),
		"website": gin.H{
			"enabled":             cfg.WebsiteExposed(),
			"exposure":            cfg.WebsiteExposure(),
			"projects":            websiteProjects(cfg),
			"base_path":           cfg.EffectiveWebsiteBasePath(),
			"cache_bound_seconds": cfg.EffectiveCacheBoundSeconds(),
		},
		"registration": s.registrationView(cfg, dist),
		"notes":        s.policyNotes(cfg),
	}
	if up := s.upstreamView(cfg); len(up) > 0 {
		view["upstream"] = up
	}
	if cfg.ManagedBy() == "external" {
		// config_source 只在外部管理时出现：告诉运维去哪儿改。
		view["config_source"] = s.configSource()
	}
	if next := s.NextRunAt(); next != "" {
		view["next_run_at"] = next
	}
	if last := s.lastRunSnapshot(); last != nil {
		view["last_run"] = last
	}
	return view
}

// websiteProjects 返回 limited 暴露的白名单（其它模式为空数组，不是 null）。
func websiteProjects(cfg *config.Config) []string {
	if cfg.Website.Exposure != "limited" {
		return []string{}
	}
	if cfg.Website.Projects == nil {
		return []string{}
	}
	return cfg.Website.Projects
}

func (s *Server) storageView(cfg *config.Config) gin.H {
	used, blobs, err := s.store.Usage()
	if err != nil {
		used, blobs = 0, 0
	}
	_ = blobs
	return gin.H{
		"retain_unlisted":        cfg.Mirror.Storage.RetainUnlisted,
		"allow_missing_declared": cfg.Mirror.Storage.AllowMissingDeclared,
		"disk_budget_bytes":      cfg.Mirror.Storage.DiskBudgetBytes,
		"used_bytes":             used,
	}
}

// upstreamView 报告父级事实：地址、身份、根键、凭据存在性与上次探明的可达性。
// 凭据值永不出现（只报存在）。
func (s *Server) upstreamView(cfg *config.Config) gin.H {
	if cfg.Mirror.UpstreamBaseURL == "" {
		return gin.H{}
	}
	out := gin.H{"base_url": cfg.Mirror.UpstreamBaseURL}
	if s.creds != nil {
		out["credential_present"] = s.creds.NodePrivateKey != ""
		if s.creds.NodeID != "" {
			out["node_id"] = s.creds.NodeID
		}
	}
	if kr := s.keyringPayload(); kr != nil && kr.Root.KeyID != "" {
		out["root_key_id"] = kr.Root.KeyID
		out["root_key_fingerprint"] = kr.Root.PublicKey
	}
	switch last := s.lastRunSnapshot(); {
	case last == nil:
		// 还没有运行过：不猜可达性，省略该键。
	case last.State == model.SyncRunStateRunning:
		// 在飞：尚无结论。
	case last.State == model.SyncRunStateSucceeded || last.State == model.SyncRunStatePartial:
		out["reachable"] = true
	default:
		out["reachable"] = false
		if last.DetailCode != "" {
			out["last_error_code"] = last.DetailCode
		}
	}
	return out
}

// registrationView 报告本节点作为父级时下游需要的事实（不含任何密钥值）。
func (s *Server) registrationView(cfg *config.Config, dist string) gin.H {
	accepts := s.registrationSupported()
	return gin.H{
		"accepts_downstreams": accepts,
		// 本节点不掌握部署者的对外域名（它由前置代理决定），因此公布
		// 本次请求看到的分发监听器来源。
		"distribution_base_url":     dist,
		"default_channels":          []string{"release"},
		"min_poll_interval_seconds": cfg.Node.Limits.SyncMinIntervalSeconds,
		"instructions": models.Msg("dist_registration_instructions",
			"下游登记：在本节点执行 cupbearer distribution admin node add --name <下游名>，"+
				"把返回的 node_id 与只出现一次的私钥写入下游凭据文件（0600），"+
				"下游配置 mirror.upstream_base_url 指向本节点分发监听地址后启动。", nil),
	}
}

// policyNotes 说明本视图管不到的部分，避免运维误读为"这里能改一切"。
func (s *Server) policyNotes(cfg *config.Config) []models.Message {
	notes := []models.Message{
		models.Msg("dist_policy_pull_only", "本节点只拉取上游：推送模式与带宽上限不在此管理。", nil),
		models.Msg("dist_policy_pinned_unsupported", "版本钉住（selector=pinned）本节点尚未实现，订阅一律按最新可选版本，策略面会显式拒绝 pinned 提案。", nil),
		models.Msg("dist_policy_upstream_owned", "上游地址与节点身份属于部署配置，预览与应用永不修改它们。", nil),
	}
	switch {
	case cfg.ManagedBy() == "external":
		notes = append(notes, models.Msg("dist_policy_external_source",
			"配置由外部管理（node.managed_by=external）：请到配置文件的来源处编辑，本接口拒绝写入。", nil))
	case s.configPath == "":
		notes = append(notes, models.Msg("dist_policy_unwritable_source",
			"本进程不知道配置文件路径（配置不是从文件装载的），无法写回：策略写面按外部管理对待。", nil))
	default:
		notes = append(notes, models.Msg("dist_policy_config_path",
			"应用变更写回既有配置文件，不新增文件。", map[string]any{"path": s.configPath}))
	}
	if !cfg.MirrorConfigured() {
		notes = append(notes, models.Msg("dist_policy_no_upstream", "本节点没有上游（不是镜像），没有可管理的镜像策略。", nil))
	}
	return notes
}

func (s *Server) configSource() string {
	if cfg := s.cfg; cfg != nil && cfg.Node.ManagedBy == "external" {
		if s.configPath != "" {
			return s.configPath
		}
		return "external configuration file"
	}
	return "process without a configuration file path"
}

// keyringPayload 返回当前密钥环视图（用于上游根键展示）。
func (s *Server) keyringPayload() *model.KeyringPayload {
	if env := s.store.Keyring(); env != nil {
		var kr model.KeyringPayload
		if err := json.Unmarshal(env.Payload, &kr); err == nil {
			return &kr
		}
	}
	return s.keyring
}

// lastRunSnapshot 返回在飞运行，否则持久历史里最近一条运行。
func (s *Server) lastRunSnapshot() *model.SyncRun {
	if active := s.CurrentSyncRun(); active != nil {
		return active
	}
	runs, err := s.store.ListSyncRuns()
	if err != nil || len(runs) == 0 {
		return nil
	}
	return runs[0]
}

// --- 处理器 ---

// GetMirrorPolicy 读取生效策略（GET /api/v1/distribution/mirror/policy）。
func (s *Server) GetMirrorPolicy(c *gin.Context) {
	c.Set(operatorRequest, true)
	if !s.cfg.MirrorConfigured() {
		mirrorRefusal(c, http.StatusNotFound, mirror.NotConfigured,
			"this node has no upstream configured, so it has no mirror policy",
			map[string]any{"role": s.cfg.Node.Role})
		return
	}
	operatorSuccess(c, models.Msg("dist_mirror_policy_read", "effective mirror policy", nil),
		s.buildPolicyView(s.cfg, requestBase(c)))
}

// PreviewMirrorPolicy 计算影响且不写任何东西（POST .../policy/preview）。
func (s *Server) PreviewMirrorPolicy(c *gin.Context) {
	c.Set(operatorRequest, true)
	s.policyMutation(c, false)
}

// ApplyMirrorPolicy 应用一条已预览的变更（POST .../policy/apply）。
func (s *Server) ApplyMirrorPolicy(c *gin.Context) {
	c.Set(operatorRequest, true)
	s.policyMutation(c, true)
}

// policyMutation 是 preview/apply 的共同骨架。
func (s *Server) policyMutation(c *gin.Context, apply bool) {
	if !s.cfg.MirrorConfigured() {
		mirrorRefusal(c, http.StatusConflict, mirror.NotConfigured,
			"this node has no upstream configured, so there is no mirror policy to change",
			map[string]any{"role": s.cfg.Node.Role})
		return
	}
	if !s.policyWritable() {
		mirrorRefusal(c, http.StatusConflict, mirror.ManagedExternally,
			"the mirror configuration is written by something other than this service; nothing was changed",
			map[string]any{"source": s.configSource()})
		return
	}
	body, field, reason, err := readPolicyPatch(c)
	if err != nil {
		mirrorRefusal(c, http.StatusBadRequest, mirror.PolicyInvalid,
			"the policy patch body is malformed", map[string]any{"detail": err.Error()})
		return
	}
	if field != "" {
		// error-codes 登记 mirror_policy_invalid 的 params 是 field + reason，
		// 只把 reason 放进 message 会让消费方拿不到可插值的结构化原因。
		mirrorRefusal(c, http.StatusBadRequest, mirror.PolicyInvalid, reason,
			map[string]any{"field": field, "reason": reason})
		return
	}
	current := policyDigestOf(s.cfg)
	candidate := s.cfg.Clone()
	impacts, resync, dropsContent, reclaimable, field, reason, ok := applyPolicyPatch(s, s.cfg, candidate, body)
	if !ok {
		mirrorRefusal(c, http.StatusBadRequest, mirror.PolicyInvalid, reason,
			map[string]any{"field": field, "reason": reason})
		return
	}
	if err := candidate.Validate(); err != nil {
		mirrorRefusal(c, http.StatusBadRequest, mirror.PolicyInvalid,
			"the patched configuration is not valid", map[string]any{
				"field":  validateField(err),
				"reason": err.Error(),
			})
		return
	}
	preview := s.renderPreview(current, candidate, impacts, resync, dropsContent, reclaimable)

	if !apply {
		operatorSuccess(c, models.Msg("dist_mirror_policy_preview", "mirror policy change previewed; nothing was written", nil), preview)
		return
	}
	if body.PreviewDigest == "" {
		mirrorRefusal(c, http.StatusConflict, mirror.PolicyDigestMismatch,
			"applying a policy change requires the digest of a preview issued by this node",
			map[string]any{"preview_digest": ""})
		return
	}
	entry, stale := s.lookupPreview(body.PreviewDigest)
	if entry == nil {
		mirrorRefusal(c, http.StatusConflict, mirror.PolicyDigestMismatch,
			"preview_digest matches no preview this node issued for the current policy",
			map[string]any{"preview_digest": body.PreviewDigest})
		return
	}
	if stale || entry.policyDigest != current {
		mirrorRefusal(c, http.StatusConflict, mirror.PolicyPreviewStale,
			"the effective policy moved after this preview; preview again before applying",
			map[string]any{"expected": entry.policyDigest, "actual": current})
		return
	}
	if err := config.Save(s.configPath, candidate); err != nil {
		// 落盘失败：候选从未生效，旧策略原样在效。
		mirrorRefusal(c, http.StatusInternalServerError, mirror.PolicyInvalid,
			"the configuration could not be written; the previous policy remains in force",
			map[string]any{"field": "config_path", "reason": err.Error()})
		return
	}
	*s.cfg = *candidate

	data := gin.H{
		"policy":          s.buildPolicyView(s.cfg, requestBase(c)),
		"applied_at":      time.Now().UTC().Format(time.RFC3339),
		"config_path":     s.configPath,
		"previous_digest": current,
		"notes": []models.Message{models.Msg("dist_policy_applied",
			"策略已写回配置文件并立即对后续运行生效；订阅面的变化在下一轮同步兑现。", nil)},
	}
	if body.SyncNow {
		if run, already := s.beginSyncRun(model.SyncTriggerPolicyApply, nil, false, ""); !already {
			go s.executeSyncRun(context.Background(), run.RunID)
			data["run"] = run
		} else {
			run.DetailCode = mirror.SyncRunAlreadyActive
			data["run"] = run
			data["notes"] = append(data["notes"].([]models.Message),
				models.Msg("dist_policy_sync_already_active", "已有一轮同步在飞，本次触发未重复启动运行。", nil))
		}
	}
	operatorSuccess(c, models.Msg("dist_mirror_policy_applied", "mirror policy change applied", nil), data)
}

// policyWritable 报告本节点能否把策略写回配置文件。
func (s *Server) policyWritable() bool {
	return s.cfg.ManagedBy() == "internal" && s.configPath != ""
}

// readPolicyPatch 读取补丁体并拒绝本节点不管的字段（例如 upstream）。
// 返回 (补丁, 越权字段, 拒绝理由, 解析错误)；越权字段非空即应 400。
func readPolicyPatch(c *gin.Context) (*policyPatchBody, string, string, error) {
	var body policyPatchBody
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 1<<20))
	if err != nil {
		return nil, "", "", err
	}
	if strings.TrimSpace(string(raw)) == "" {
		return &body, "", "", nil
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		return nil, "", "", err
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, "", "", err
	}
	// 只读投影与部署方专属段落：出现即指名拒绝，不静默忽略。
	for key := range keys {
		switch key {
		case "sync", "subscriptions", "storage", "website", "preview_digest", "sync_now":
		case "upstream", "registration", "role", "managed_by", "digest", "next_run_at", "last_run", "notes", "config_source":
			return nil, key, fmt.Sprintf("%s is the deployer's configuration or a read-only projection; this interface never writes it", key), nil
		default:
			return nil, key, "unknown policy field; this node does not manage it from the API", nil
		}
	}
	return &body, "", "", nil
}

// applyPolicyPatch 把补丁施到候选配置上，返回变更清单与后果。
// 返回 ok=false 时 field/reason 说明被拒原因（此时候选可能已被部分改写，
// 调用方直接丢弃副本，生效值不受影响）。
func applyPolicyPatch(s *Server, current, candidate *config.Config, body *policyPatchBody) (impacts []policyImpact, resync, dropsContent bool, reclaimable int64, field, reason string, ok bool) {
	if body.Sync != nil {
		if f := body.Sync.unsupported(); f != "" {
			return nil, false, false, 0, f, "this node does not manage that sync setting; it is fixed by the implementation", false
		}
		if body.Sync.Enabled != nil && *body.Sync.Enabled != current.MirrorSyncEnabled() {
			enabled := *body.Sync.Enabled
			candidate.Mirror.Enabled = &enabled
			impacts = append(impacts, policyImpact{Field: "sync.enabled", Before: current.MirrorSyncEnabled(),
				After: enabled, Source: syncEnabledSource(current)})
		} else if body.Sync.Enabled != nil {
			enabled := *body.Sync.Enabled
			candidate.Mirror.Enabled = &enabled
		}
		if body.Sync.IntervalSeconds != nil {
			seconds := *body.Sync.IntervalSeconds
			if seconds < minMirrorIntervalSeconds {
				return nil, false, false, 0, "sync.interval_seconds",
					fmt.Sprintf("the polling interval must be at least %d seconds", minMirrorIntervalSeconds), false
			}
			if seconds != current.EffectiveSyncInterval() {
				impacts = append(impacts, policyImpact{Field: "sync.interval_seconds", Before: current.EffectiveSyncInterval(),
					After: seconds, Source: intervalSource(current)})
			}
			candidate.Mirror.SyncIntervalSeconds = seconds
		}
	}

	if body.Subscriptions != nil {
		before := s.subscriptionsOf(current)
		next, field, reason := channelsFromSubscriptions(*body.Subscriptions)
		if field != "" {
			return nil, false, false, 0, field, reason, false
		}
		candidate.Mirror.Channels = next
		after := s.subscriptionsOf(candidate)
		if !sameSubscriptions(before, after) {
			impacts = append(impacts, policyImpact{Field: "subscriptions", Before: before, After: after,
				Source: subscriptionsSource(current)})
			resync = subscriptionsAdded(before, after)
			dropsContent = subscriptionsRemoved(before, after) && !candidate.Mirror.Storage.RetainUnlisted
			reclaimable = s.bytesOutsideScope(candidate)
		}
	}

	if body.Storage != nil {
		if body.Storage.RetainUnlisted != nil && *body.Storage.RetainUnlisted != current.Mirror.Storage.RetainUnlisted {
			candidate.Mirror.Storage.RetainUnlisted = *body.Storage.RetainUnlisted
			impacts = append(impacts, policyImpact{Field: "storage.retain_unlisted", Before: current.Mirror.Storage.RetainUnlisted,
				After: *body.Storage.RetainUnlisted, Source: valueSource(current.Mirror.Storage.RetainUnlisted)})
		}
		if body.Storage.AllowMissingDeclared != nil && *body.Storage.AllowMissingDeclared != current.Mirror.Storage.AllowMissingDeclared {
			candidate.Mirror.Storage.AllowMissingDeclared = *body.Storage.AllowMissingDeclared
			impacts = append(impacts, policyImpact{Field: "storage.allow_missing_declared", Before: current.Mirror.Storage.AllowMissingDeclared,
				After: *body.Storage.AllowMissingDeclared, Source: valueSource(current.Mirror.Storage.AllowMissingDeclared)})
		}
		if body.Storage.DiskBudgetBytes != nil {
			budget := *body.Storage.DiskBudgetBytes
			if budget < 0 {
				return nil, false, false, 0, "storage.disk_budget_bytes", "the disk budget must be zero (no budget) or positive", false
			}
			if budget != current.Mirror.Storage.DiskBudgetBytes {
				candidate.Mirror.Storage.DiskBudgetBytes = budget
				impacts = append(impacts, policyImpact{Field: "storage.disk_budget_bytes", Before: current.Mirror.Storage.DiskBudgetBytes,
					After: budget, Source: valueSource(current.Mirror.Storage.DiskBudgetBytes)})
			}
		}
	}

	if body.Website != nil {
		if body.Website.Enabled != nil && *body.Website.Enabled != current.WebsiteExposed() {
			candidate.Website.Enabled = *body.Website.Enabled
			impacts = append(impacts, policyImpact{Field: "website.enabled", Before: current.WebsiteExposed(),
				After: *body.Website.Enabled, Source: valueSource(current.Website.Enabled)})
		}
		if body.Website.Exposure != nil {
			exposure := *body.Website.Exposure
			switch exposure {
			case "full", "upstream", "limited":
			default:
				return nil, false, false, 0, "website.exposure", "exposure must be full, upstream or limited", false
			}
			if exposure != current.WebsiteExposure() {
				candidate.Website.Exposure = exposure
				impacts = append(impacts, policyImpact{Field: "website.exposure", Before: current.WebsiteExposure(),
					After: exposure, Source: valueSource(current.Website.Exposure)})
			}
		}
		if body.Website.Projects != nil {
			projects := *body.Website.Projects
			if !sameStrings(projects, current.Website.Projects) {
				candidate.Website.Projects = projects
				impacts = append(impacts, policyImpact{Field: "website.projects", Before: websiteProjects(current),
					After: projects, Source: valueSource(len(current.Website.Projects))})
			}
		}
	}
	if len(impacts) == 0 && body.Subscriptions != nil {
		// 订阅表整表替换但结果相同：仍报告一次空 diff 之外的显式确认。
		impacts = []policyImpact{}
	}
	return impacts, resync, dropsContent, reclaimable, "", "", true
}

// channelsFromSubscriptions 把订阅表（按项目聚合）翻译回渠道策略表。
func channelsFromSubscriptions(subs []policySubscription) (map[string]config.ChannelPolicy, string, string) {
	next := map[string]config.ChannelPolicy{}
	for _, ch := range []string{"release", "candidate", "ci"} {
		next[ch] = config.ChannelPolicy{Policy: "none"}
	}
	for i, sub := range subs {
		if sub.Project == "" {
			return nil, fmt.Sprintf("subscriptions[%d].project", i), "a subscription needs a project name"
		}
		for j, ch := range sub.Channels {
			if ch.Channel != "release" && ch.Channel != "candidate" && ch.Channel != "ci" {
				return nil, fmt.Sprintf("subscriptions[%d].channels[%d].channel", i, j), "channel must be release, candidate or ci"
			}
			selector := ch.Selector
			if selector == "" {
				selector = "latest"
			}
			if selector != "latest" {
				return nil, fmt.Sprintf("subscriptions[%d].channels[%d].selector", i, j),
					"this node subscribes by newest selectable version; pinned selectors are not implemented"
			}
			policy := next[ch.Channel]
			policy.Projects = append(policy.Projects, sub.Project)
			policy.Policy = "subscribe"
			next[ch.Channel] = policy
		}
	}
	return next, "", ""
}

// renderPreview 组装 MirrorPolicyPreview。
func (s *Server) renderPreview(current string, candidate *config.Config, impacts []policyImpact, resync, dropsContent bool, reclaimable int64) gin.H {
	digest := newPreviewDigest()
	s.registerPreview(digest, &policyPreview{policyDigest: current, created: time.Now()})
	used, _, _ := s.store.Usage()
	budget := candidate.Mirror.Storage.DiskBudgetBytes
	projected := used - reclaimable
	if projected < 0 {
		projected = 0
	}
	within := budget == 0 || projected <= budget
	pub := s.publicationImpact(candidate)
	out := gin.H{
		"digest":                digest,
		"changed_fields":        impacts,
		"storage_impact":        gin.H{"extra_bytes": 0, "reclaimable_bytes": reclaimable, "projected_used_bytes": projected, "within_budget": within},
		"publication_impact":    pub,
		"removes_local_content": dropsContent,
		"requires":              gin.H{"resync": resync, "full_reconcile": resync, "restart": false},
		"can_apply":             true,
		"blockers":              []models.Message{},
	}
	switch {
	case resync:
		out["reason"] = "订阅面新增内容：本轮变更本身不取数据，下一次同步才会补齐；需要立即兑现请带 sync_now 应用。"
		out["reason_code"] = mirror.ResyncRequired
		out["reason_params"] = gin.H{"policy_digest": current}
	case dropsContent:
		out["reason"] = "订阅面缩小：下一轮会删除范围外的本地内容（保留策略未开启），现有指针届时不再可解析。"
		out["reason_code"] = mirror.ResyncRequired
		out["reason_params"] = gin.H{"policy_digest": current, "reclaimable_bytes": reclaimable}
	}
	return out
}

// publicationImpact 报告站点暴露面的后果（只报计数与项目名，不报密钥）。
func (s *Server) publicationImpact(candidate *config.Config) gin.H {
	releases, projects, _ := s.catalogCounts(candidate)
	newlyPublic, newlyPrivate := []string{}, []string{}
	if candidate.Website.Enabled && !s.cfg.Website.Enabled {
		newlyPublic = projects
	}
	if !candidate.Website.Enabled && s.cfg.Website.Enabled {
		newlyPrivate = projects
	}
	return gin.H{
		"stops_serving":  []model.SyncRunFailure{},
		"starts_serving": []model.SyncRunFailure{},
		"newly_public":   newlyPublic,
		"newly_private":  newlyPrivate,
		"releases_total": releases,
		"projects_total": len(projects),
	}
}

// catalogCounts 统计当前订阅范围内本地持有的版本数与项目名。
func (s *Server) catalogCounts(cfg *config.Config) (int, []string, int64) {
	projects := []string{}
	releases := 0
	var bytes int64
	for _, project := range s.knownProjects(cfg) {
		counted := false
		for _, channel := range []string{"release", "candidate", "ci"} {
			if ok, _ := subscriptionOf(cfg, project, channel); !ok {
				continue
			}
			records, err := s.store.ListVersions(project, channel)
			if err != nil {
				continue
			}
			releases += len(records)
			for _, record := range records {
				for _, res := range record.Manifest.Resources {
					bytes += res.Size
				}
			}
			if len(records) > 0 {
				counted = true
			}
		}
		if counted {
			projects = append(projects, project)
		}
	}
	return releases, projects, bytes
}

// bytesOutsideScope 估算订阅面收窄后可回收的本地字节数（不在新范围内的版本）。
func (s *Server) bytesOutsideScope(cfg *config.Config) int64 {
	var total int64
	for _, project := range s.knownProjects(cfg) {
		for _, channel := range []string{"release", "candidate", "ci"} {
			records, err := s.store.ListVersions(project, channel)
			if err != nil {
				continue
			}
			if ok, _ := subscriptionOf(cfg, project, channel); ok {
				continue
			}
			for _, record := range records {
				for _, res := range record.Manifest.Resources {
					total += res.Size
				}
			}
		}
	}
	return total
}

// --- 预览登记表 ---

func newPreviewDigest() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		sum := sha256.Sum256([]byte(time.Now().UTC().Format(time.RFC3339Nano)))
		return "pp_" + hex.EncodeToString(sum[:8])
	}
	return "pp_" + hex.EncodeToString(b[:])
}

func (s *Server) registerPreview(digest string, entry *policyPreview) {
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	if s.previews == nil {
		s.previews = map[string]*policyPreview{}
	}
	for key, existing := range s.previews {
		if time.Since(existing.created) > policyPreviewTTL {
			delete(s.previews, key)
		}
	}
	for len(s.previews) >= maxPolicyPreviews {
		var oldestKey string
		var oldest time.Time
		for key, existing := range s.previews {
			if oldestKey == "" || existing.created.Before(oldest) {
				oldestKey, oldest = key, existing.created
			}
		}
		delete(s.previews, oldestKey)
	}
	s.previews[digest] = entry
}

// lookupPreview 返回 (预览记录, 是否已因策略移动而失效)。
func (s *Server) lookupPreview(digest string) (*policyPreview, bool) {
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	entry, ok := s.previews[digest]
	if !ok {
		return nil, false
	}
	return entry, time.Since(entry.created) > policyPreviewTTL
}

// --- 小工具 ---

// valueSource 判定当前值的来源：仍是零值（未显式声明）= default，否则 = user。
func valueSource[T comparable](current T) string {
	var zero T
	if current == zero {
		return "default"
	}
	return "user"
}

func syncEnabledSource(cfg *config.Config) string {
	if cfg.Mirror.Enabled == nil {
		return "default"
	}
	return "user"
}

func intervalSource(cfg *config.Config) string {
	if cfg.Mirror.SyncIntervalSeconds == 0 {
		return "default"
	}
	return "user"
}

func subscriptionsSource(cfg *config.Config) string {
	if len(cfg.Mirror.Channels) == 0 {
		return "default"
	}
	return "user"
}

func sameSubscriptions(a, b []gin.H) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}

func subscriptionKeys(subs []gin.H) map[string]bool {
	out := map[string]bool{}
	for _, sub := range subs {
		project, _ := sub["project"].(string)
		channels, _ := sub["channels"].([]gin.H)
		for _, ch := range channels {
			channel, _ := ch["channel"].(string)
			out[project+"@"+channel] = true
		}
	}
	return out
}

func subscriptionsAdded(before, after []gin.H) bool {
	old := subscriptionKeys(before)
	for key := range subscriptionKeys(after) {
		if !old[key] {
			return true
		}
	}
	return false
}

func subscriptionsRemoved(before, after []gin.H) bool {
	next := subscriptionKeys(after)
	for key := range subscriptionKeys(before) {
		if !next[key] {
			return true
		}
	}
	return false
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// validateField 把配置校验错误映射到补丁字段路径，供 mirror_policy_invalid 定位。
func validateField(err error) string {
	msg := err.Error()
	switch {
	case strings.HasPrefix(msg, "mirror.sync_interval_seconds"):
		return "sync.interval_seconds"
	case strings.HasPrefix(msg, "mirror.storage.disk_budget_bytes"):
		return "storage.disk_budget_bytes"
	case strings.HasPrefix(msg, "website.exposure"):
		return "website.exposure"
	case strings.HasPrefix(msg, "website.base_path"), strings.HasPrefix(msg, "website.cache_bound_seconds"):
		return "website"
	case strings.HasPrefix(msg, "mirror.channels"):
		return "subscriptions"
	}
	return "patch"
}
