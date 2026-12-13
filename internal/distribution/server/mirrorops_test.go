package server_test

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"HA-Cupbearer/internal/distribution/config"
	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/distribution/server"
	"HA-Cupbearer/internal/distribution/signing"
	"HA-Cupbearer/internal/distribution/store"
)

// opsSurface 复刻 internal/server/router.go 里镜像运维面的挂载
// （同路径、同处理器），让本包能直接对契约响应形状做断言。
func opsSurface(node *server.Server) http.Handler {
	r := gin.New()
	g := r.Group("/api/v1/distribution")
	g.GET("/sync/runs", node.ListSyncRuns)
	g.POST("/sync/runs", node.StartSyncRun)
	g.GET("/mirror/policy", node.GetMirrorPolicy)
	g.POST("/mirror/policy/preview", node.PreviewMirrorPolicy)
	g.POST("/mirror/policy/apply", node.ApplyMirrorPolicy)
	g.GET("/nodes/:node", node.GetNodeDetail)
	return r
}

// newServerNode 建一个把配置落盘的节点并返回实例本身：
// 策略应用必须写回同一份文件，运维面断言也要拿到 *server.Server。
func newServerNode(t *testing.T, cfg *config.Config) (*server.Server, *gin.Engine, string) {
	t.Helper()
	dir := t.TempDir()
	cfg.Node.DataDir = dir
	path := filepath.Join(dir, "node.yaml")
	if err := config.Save(path, cfg); err != nil {
		t.Fatalf("save node config: %v", err)
	}
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	_, priv, err := signing.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	creds := &config.Credentials{
		AdminToken:     "ops-token",
		RootPrivateKey: signing.EncodeKey(priv),
		PublishTokens:  []config.TokenEntry{{Name: "rel", Token: "rel-tok", Channels: []string{"release"}}},
		ReadTokens:     []config.TokenEntry{{Name: "reader", Token: "read-tok"}},
	}
	srv, err := server.New(cfg, creds, filepath.Join(dir, "creds.env"), st)
	if err != nil {
		t.Fatalf("new node: %v", err)
	}
	srv.SetConfigPath(path)
	return srv, server.NewRouter(srv), path
}

// mirrorConfig 是指向不可达上游的镜像节点配置。
func mirrorConfig() *config.Config {
	enabled := true
	return &config.Config{
		Node: config.NodeConfig{Role: "mirror", Listen: "127.0.0.1:0"},
		Mirror: config.MirrorConfig{
			UpstreamBaseURL:     "http://127.0.0.1:1",
			SyncIntervalSeconds: 3600,
			Enabled:             &enabled,
			Channels:            map[string]config.ChannelPolicy{"release": {Policy: "full"}},
		},
	}
}

type opsEnvelope struct {
	Success bool           `json:"success"`
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Params  map[string]any `json:"params"`
	Data    map[string]any `json:"data"`
}

func doOps(t *testing.T, h http.Handler, method, path, body string) (int, string, opsEnvelope) {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var env opsEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode ops response %s %s: %v body=%s", method, path, err, rec.Body.String())
	}
	return rec.Code, rec.Header().Get("X-Error-Code"), env
}

// TestSyncRunTriggerSerializesAndPersists 覆盖规格 §2：手动触发记为 manual、
// 在飞互斥（重复触发返回同一轮而不是并发第二轮）、历史分页与过滤可读，
// 完成后落盘为 succeeded。
func TestSyncRunTriggerSerializesAndPersists(t *testing.T) {
	srv, _, _ := newServerNode(t, mirrorConfig())
	ops := opsSurface(srv)

	release := make(chan struct{})
	started := make(chan struct{})
	srv.OnSyncOnce = func(_ context.Context, _ model.SyncOptions) (*model.SyncOutcome, error) {
		close(started)
		<-release
		return &model.SyncOutcome{Applied: 1, ItemsTotal: 1}, nil
	}

	status, _, env := doOps(t, ops, http.MethodPost, "/api/v1/distribution/sync/runs",
		`{"scope":{"projects":["app"],"channels":["release"]}}`)
	if status != http.StatusAccepted || !env.Success {
		t.Fatalf("start sync run = %d %+v, want 202 success", status, env)
	}
	run, _ := env.Data["run"].(map[string]any)
	runID, _ := run["run_id"].(string)
	if runID == "" || run["trigger"] != "manual" || run["state"] != "running" {
		t.Fatalf("started run = %+v, want manual running with id", run)
	}

	<-started
	// 在飞互斥。
	status, _, env = doOps(t, ops, http.MethodPost, "/api/v1/distribution/sync/runs", `{}`)
	if status != http.StatusOK {
		t.Fatalf("second trigger = %d %+v, want 200 already_active", status, env)
	}
	second, _ := env.Data["run"].(map[string]any)
	if env.Data["already_active"] != true || second["detail_code"] != "sync_run_already_active" || second["run_id"] != runID {
		t.Fatalf("second trigger = %+v, want same run flagged already_active", env.Data)
	}

	// 在飞期间历史能看到它。
	status, _, env = doOps(t, ops, http.MethodGet, "/api/v1/distribution/sync/runs?state=running", "")
	if status != http.StatusOK {
		t.Fatalf("list running = %d %+v", status, env)
	}
	if env.Data["active_run_id"] != runID {
		t.Fatalf("active_run_id = %v, want %s", env.Data["active_run_id"], runID)
	}
	if total, _ := env.Data["total"].(float64); total < 1 {
		t.Fatalf("total = %v, want >= 1", env.Data["total"])
	}

	close(release)
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, _, env = doOps(t, ops, http.MethodGet, "/api/v1/distribution/sync/runs", "")
		if env.Data["active_run_id"] == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sync run did not settle within 3s")
		}
		time.Sleep(20 * time.Millisecond)
	}
	runs, _ := env.Data["runs"].([]any)
	if len(runs) != 1 {
		t.Fatalf("persisted runs = %d, want 1", len(runs))
	}
	done, _ := runs[0].(map[string]any)
	if done["run_id"] != runID || done["state"] != "succeeded" || done["outcome_class"] != "ok" {
		t.Fatalf("persisted run = %+v, want succeeded/ok", done)
	}
	if scope, _ := done["scope"].(map[string]any); scope == nil || !strings.Contains(mustJSON(scope), "app") {
		t.Fatalf("persisted scope = %v, want project app", done["scope"])
	}
	// 非法过滤参数必须显式拒绝，而不是静默返回全量。
	if status, code, _ := doOps(t, ops, http.MethodGet, "/api/v1/distribution/sync/runs?state=bogus", ""); status != http.StatusBadRequest || code != "invalid_request" {
		t.Fatalf("bad state filter = %d %s, want 400 invalid_request", status, code)
	}
	// 过滤按契约登记维度：范围外的项目看不到这一轮。
	if _, _, env = doOps(t, ops, http.MethodGet, "/api/v1/distribution/sync/runs?project=other", ""); env.Data["total"] != float64(0) {
		t.Fatalf("project=other runs = %v, want 0 (这一轮只覆盖 app)", env.Data["total"])
	}
	if status, code, _ := doOps(t, ops, http.MethodGet, "/api/v1/distribution/sync/runs?limit=0", ""); status != http.StatusBadRequest || code != "invalid_request" {
		t.Fatalf("bad limit = %d %s, want 400 invalid_request", status, code)
	}
}

func mustJSON(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}

// TestSyncRunReconciledAfterRestart 覆盖重启存活：落盘的在飞记录不会永远挂在
// 运行中，节点重新打开时按中断失败收口。
func TestSyncRunReconciledAfterRestart(t *testing.T) {
	cfg := mirrorConfig()
	dir := t.TempDir()
	cfg.Node.DataDir = dir
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := st.PutSyncRun(&model.SyncRun{
		RunID:     "run-stale-1",
		Trigger:   model.SyncTriggerScheduled,
		State:     model.SyncRunStateRunning,
		Active:    true,
		StartedAt: time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano),
		Scope:     &model.SyncRunScope{Projects: []string{"app"}},
	}); err != nil {
		t.Fatalf("put in-flight run: %v", err)
	}

	srv, _ := newServerNodeOver(t, cfg, st)
	_ = srv
	runs, err := st.ListSyncRuns()
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("runs = %d, want 1", len(runs))
	}
	got := runs[0]
	if got.State != model.SyncRunStateFailed || got.Active || got.DetailCode != "sync_run_transfer_interrupted" {
		t.Fatalf("reconciled run = %+v, want failed / inactive / sync_run_transfer_interrupted", got)
	}
}

// newServerNodeOver 在既有 store 上重建节点（模拟重启）。
func newServerNodeOver(t *testing.T, cfg *config.Config, st *store.Store) (*server.Server, *gin.Engine) {
	t.Helper()
	_, priv, err := signing.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(cfg, &config.Credentials{AdminToken: "ops-token", RootPrivateKey: signing.EncodeKey(priv)},
		filepath.Join(cfg.Node.DataDir, "creds.env"), st)
	if err != nil {
		t.Fatalf("new node: %v", err)
	}
	return srv, server.NewRouter(srv)
}

// newRootNodeServer 建一个已完成初始化（密钥环 + 状态已落盘）的原站节点，
// 用于打既有分发管理面 /v1/admin/nodes 与运维面节点详情。
func newRootNodeServer(t *testing.T, cfg *config.Config) (*server.Server, *gin.Engine, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	cfg.Node.DataDir = dir
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	pub, priv, err := signing.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	entry := model.KeyEntry{KeyID: "root-1", Alg: signing.Alg, PublicKey: signing.EncodeKey(pub), Created: "2026-11-12T00:00:00Z"}
	krEnv, err := signing.SignEnvelope(model.KeyringPayload{Seq: 1, UpdatedAt: "2026-11-12T00:00:00Z",
		Root: entry, Projects: map[string]model.KeyEntry{}}, "root-1", priv)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetKeyring(krEnv); err != nil {
		t.Fatal(err)
	}
	stEnv, err := signing.SignEnvelope(model.StatesPayload{Seq: 1, UpdatedAt: "2026-11-12T00:00:00Z",
		Yanked: []model.StateEntry{}, Grace: []model.GraceEntry{}}, "root-1", priv)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetStates(stEnv); err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(cfg, &config.Credentials{AdminToken: "ops-token", RootPrivateKey: signing.EncodeKey(priv)},
		filepath.Join(dir, "creds.env"), st)
	if err != nil {
		t.Fatalf("new root node: %v", err)
	}
	return srv, server.NewRouter(srv), st
}

// TestMirrorPolicyPreviewBindsApply 覆盖规格 §4：预览摘要绑定 apply；
// 缺预览/外来预览都不能改策略；应用成功只写回既有配置文件；
// 校验失败点名字段与原因，且旧策略原样在效。
func TestMirrorPolicyPreviewBindsApply(t *testing.T) {
	srv, _, path := newServerNode(t, mirrorConfig())
	ops := opsSurface(srv)

	status, _, env := doOps(t, ops, http.MethodGet, "/api/v1/distribution/mirror/policy", "")
	if status != http.StatusOK || !env.Success {
		t.Fatalf("get policy = %d %+v", status, env)
	}
	// 契约把 MirrorPolicyView 直接放在 data 上（不再套一层 policy）。
	policy := env.Data
	for _, section := range []string{"sync", "subscriptions", "storage", "website", "registration"} {
		if policy[section] == nil {
			t.Fatalf("policy view missing section %q: %s", section, mustJSON(policy))
		}
	}
	baseDigest, _ := env.Data["digest"].(string)
	if !strings.HasPrefix(baseDigest, "sha256:") {
		t.Fatalf("policy_digest = %q, want sha256 prefixed", baseDigest)
	}
	reg, _ := policy["registration"].(map[string]any)
	if reg["distribution_base_url"] == "" {
		t.Fatalf("registration view missing distribution_base_url: %s", mustJSON(reg))
	}

	// 非法字段：轮询周期低于本节点下限，必须点名并拒绝。
	status, code, env := doOps(t, ops, http.MethodPost, "/api/v1/distribution/mirror/policy/preview", `{"sync":{"interval_seconds":30}}`)
	if status != http.StatusBadRequest || code != "mirror_policy_invalid" {
		t.Fatalf("bad interval = %d %s, want 400 mirror_policy_invalid", status, code)
	}
	if params := env.Params; params["field"] != "sync.interval_seconds" || params["reason"] == "" {
		t.Fatalf("invalid params = %s, want field + reason", mustJSON(params))
	}

	// 有效补丁：先预览。
	patch := `{"sync":{"interval_seconds":900},"subscriptions":[{"project":"app","channels":[{"channel":"release","selector":"latest"}]}],"website":{"enabled":true,"exposure":"limited","projects":["app"]}}`
	status, _, env = doOps(t, ops, http.MethodPost, "/api/v1/distribution/mirror/policy/preview", patch)
	if status != http.StatusOK {
		t.Fatalf("preview = %d %s", status, mustJSON(env))
	}
	// MirrorPolicyPreview 同样直接铺在 data 上。
	preview := env.Data
	digest, _ := preview["digest"].(string)
	if digest == "" || preview["can_apply"] != true {
		t.Fatalf("preview = %s, want digest + can_apply", mustJSON(preview))
	}
	changed := mustJSON(preview["changed_fields"])
	for _, want := range []string{"sync.interval_seconds", "subscriptions", "website.enabled", "website.exposure"} {
		if !strings.Contains(changed, want) {
			t.Fatalf("changed_fields = %s, want %s listed", changed, want)
		}
	}

	// 没有预览：digest 匹配不到任何本节点发出的预览（error-codes 里
	// mirror_policy_digest_mismatch 的语义），旧策略原样在效。
	if status, code, _ = doOps(t, ops, http.MethodPost, "/api/v1/distribution/mirror/policy/apply",
		`{"sync":{"interval_seconds":900}}`); status != http.StatusConflict || code != "mirror_policy_digest_mismatch" {
		t.Fatalf("apply without preview = %d %s, want 409 mirror_policy_digest_mismatch", status, code)
	}
	if status, code, _ = doOps(t, ops, http.MethodPost, "/api/v1/distribution/mirror/policy/apply",
		`{"preview_digest":"sha256:`+strings.Repeat("0", 64)+`","sync":{"interval_seconds":900}}`); status != http.StatusConflict || code != "mirror_policy_digest_mismatch" {
		t.Fatalf("apply with foreign digest = %d %s, want 409 mirror_policy_digest_mismatch", status, code)
	}
	// 失败路径保留旧策略。
	if before, err := os.ReadFile(path); err != nil || !strings.Contains(string(before), "3600") {
		t.Fatalf("config after refused apply = %q err=%v, want old interval 3600 kept", before, err)
	}

	status, _, env = doOps(t, ops, http.MethodPost, "/api/v1/distribution/mirror/policy/apply",
		strings.TrimSuffix(patch, "}")+`,"preview_digest":"`+digest+`"}`)
	if status != http.StatusOK || !env.Success {
		t.Fatalf("apply = %d %s", status, mustJSON(env))
	}
	if env.Data["config_path"] != path || env.Data["previous_digest"] != baseDigest || env.Data["policy"] == nil {
		t.Fatalf("apply data = %s, want policy + config_path + previous_digest", mustJSON(env.Data))
	}

	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if reloaded.Mirror.SyncIntervalSeconds != 900 {
		t.Fatalf("reloaded interval = %d, want 900 written back to the same file", reloaded.Mirror.SyncIntervalSeconds)
	}
	if !reloaded.Website.Enabled || reloaded.Website.Exposure != "limited" || len(reloaded.Website.Projects) != 1 {
		t.Fatalf("reloaded website = %+v, want limited allow-list", reloaded.Website)
	}
	if pol := reloaded.Mirror.Channels["release"]; pol.Policy != "subscribe" || len(pol.Projects) != 1 {
		t.Fatalf("reloaded release channel = %+v, want subscribe/app", pol)
	}

	// 生效策略已变，这条预览描述的是旧变更：按 error-codes 归 stale。
	if status, code, _ = doOps(t, ops, http.MethodPost, "/api/v1/distribution/mirror/policy/apply",
		strings.TrimSuffix(patch, "}")+`,"preview_digest":"`+digest+`"}`); status != http.StatusConflict || code != "mirror_policy_preview_stale" {
		t.Fatalf("replay stale preview = %d %s, want 409 mirror_policy_preview_stale", status, code)
	}
}

// TestMirrorPolicyManagedExternallyIsReadOnly 覆盖外部管理：只报告来源，
// 写面一律 409 mirror_managed_externally，配置文件不被触碰。
func TestMirrorPolicyManagedExternallyIsReadOnly(t *testing.T) {
	cfg := mirrorConfig()
	cfg.Node.ManagedBy = "external"
	srv, _, path := newServerNode(t, cfg)
	ops := opsSurface(srv)

	// 契约的只读信号是 MirrorPolicyView.managed_by = external（配 config_source 指路）。
	status, _, env := doOps(t, ops, http.MethodGet, "/api/v1/distribution/mirror/policy", "")
	if status != http.StatusOK || env.Data["managed_by"] != "external" || env.Data["config_source"] == "" {
		t.Fatalf("get policy = %d %s, want managed_by external + config_source", status, mustJSON(env))
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if status, code, _ := doOps(t, ops, http.MethodPost, "/api/v1/distribution/mirror/policy/apply",
		`{"preview_digest":"sha256:`+strings.Repeat("1", 64)+`","sync":{"interval_seconds":900}}`); status != http.StatusConflict || code != "mirror_managed_externally" {
		t.Fatalf("apply = %d %s, want 409 mirror_managed_externally", status, code)
	}
	if after, err := os.ReadFile(path); err != nil || string(before) != string(after) {
		t.Fatalf("refused apply touched config: err=%v changed=%v", err, string(before) != string(after))
	}
}

// TestMirrorPolicyOnUnconfiguredNode 覆盖 mirror_not_configured：没有上游配置的
// 镜像节点读不到策略，也触发不了同步。
func TestMirrorPolicyOnUnconfiguredNode(t *testing.T) {
	cfg := &config.Config{Node: config.NodeConfig{Role: "mirror", Listen: "127.0.0.1:0"}}
	srv, _, _ := newServerNode(t, cfg)
	ops := opsSurface(srv)

	if status, code, _ := doOps(t, ops, http.MethodGet, "/api/v1/distribution/mirror/policy", ""); status != http.StatusNotFound || code != "mirror_not_configured" {
		t.Fatalf("policy on unconfigured node = %d %s, want 404 mirror_not_configured", status, code)
	}
	if status, code, _ := doOps(t, ops, http.MethodPost, "/api/v1/distribution/sync/runs", `{}`); status != http.StatusConflict || code != "mirror_not_configured" {
		t.Fatalf("trigger on unconfigured node = %d %s, want 409 mirror_not_configured", status, code)
	}
}

// TestNodeDetailShapeAndRevocationFailsOldCredentials 覆盖规格 §4 节点详情：
// 详情给出渠道、撤销预览与最近拉取观测；撤销后旧凭据必须被显式拒绝。
func TestNodeDetailShapeAndRevocationFailsOldCredentials(t *testing.T) {
	srv, r, _ := newRootNodeServer(t, &config.Config{
		Node: config.NodeConfig{Role: "root", Listen: "127.0.0.1:0", Public: true},
	})
	ops := opsSurface(srv)

	rec := nodeAdmin(t, r, http.MethodPost, "/v1/admin/nodes", "ops-token",
		model.RegisterNodeRequest{Name: "child-1", Channels: []string{"release"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("register node = %d %s", rec.Code, rec.Body.String())
	}
	var reg model.RegisterNodeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &reg); err != nil {
		t.Fatal(err)
	}
	key, err := signing.DecodePrivateKey(reg.PrivateKey)
	if err != nil {
		t.Fatalf("decode node key: %v", err)
	}

	status, _, env := doOps(t, ops, http.MethodGet, "/api/v1/distribution/nodes/"+reg.NodeID, "")
	if status != http.StatusOK {
		t.Fatalf("node detail = %d %s", status, mustJSON(env))
	}
	detail := env.Data
	if detail["node_id"] != reg.NodeID || detail["revoked"] == true || detail["public_key"] == "" {
		t.Fatalf("node detail = %s", mustJSON(detail))
	}
	if !strings.Contains(mustJSON(detail["channels"]), "release") {
		t.Fatalf("node channels = %v, want release", detail["channels"])
	}
	preview, _ := detail["revocation_preview"].(map[string]any)
	for _, field := range []string{"loses_channels", "held_content_action", "next_pull_effect"} {
		if preview[field] == nil {
			t.Fatalf("revocation preview missing %q: %s", field, mustJSON(detail))
		}
	}
	if preview["affects_other_nodes"] != false {
		t.Fatalf("affects_other_nodes = %v, want false", preview["affects_other_nodes"])
	}
	if strings.Contains(mustJSON(detail), reg.PrivateKey) {
		t.Fatal("node detail leaked the private key")
	}

	// 撤销前：该节点凭据能轮询增量，详情页随后给出拉取观测。
	if code := pullChanges(r, reg.NodeID, key); code != http.StatusOK {
		t.Fatalf("sync/changes before revoke = %d, want 200", code)
	}
	_, _, env = doOps(t, ops, http.MethodGet, "/api/v1/distribution/nodes/"+reg.NodeID, "")
	if env.Data["last_pull_at"] == "" || env.Data["last_pull_outcome"] != model.SyncOutcomeOK {
		t.Fatalf("pull observation not recorded: %s", mustJSON(env.Data))
	}

	if rec := nodeAdmin(t, r, http.MethodDelete, "/v1/admin/nodes/"+reg.NodeID, "ops-token", nil); rec.Code != http.StatusOK {
		t.Fatalf("revoke = %d %s", rec.Code, rec.Body.String())
	}
	if code := pullChanges(r, reg.NodeID, key); code != http.StatusUnauthorized {
		t.Fatalf("sync/changes after revoke = %d, want 401 (revoked credentials must fail explicitly)", code)
	}
	status, _, env = doOps(t, ops, http.MethodGet, "/api/v1/distribution/nodes/"+reg.NodeID, "")
	if status != http.StatusOK {
		t.Fatalf("detail after revoke = %d %s", status, mustJSON(env))
	}
	detail = env.Data
	if detail["revoked"] != true {
		t.Fatalf("detail after revoke = %s", mustJSON(detail))
	}
	preview, _ = detail["revocation_preview"].(map[string]any)
	if channels, _ := preview["loses_channels"].([]any); len(channels) != 0 {
		t.Fatalf("loses_channels after revoke = %v, want empty", preview["loses_channels"])
	}
	if preview["held_content_action"] != "orphaned" {
		t.Fatalf("held_content_action = %v, want orphaned", preview["held_content_action"])
	}

	// 未知节点：404 mirror_downstream_node_not_found。
	if status, code, _ := doOps(t, ops, http.MethodGet, "/api/v1/distribution/nodes/unknown-node", ""); status != http.StatusNotFound || code != "mirror_downstream_node_not_found" {
		t.Fatalf("unknown node = %d %s", status, code)
	}
	// 不支持登记的角色：409 mirror_registration_unsupported。
	mirrorSrv, _, _ := newServerNode(t, &config.Config{Node: config.NodeConfig{Role: "standalone", Listen: "127.0.0.1:0"}})
	if status, code, _ := doOps(t, opsSurface(mirrorSrv), http.MethodGet, "/api/v1/distribution/nodes/whatever", ""); status != http.StatusConflict || code != "mirror_registration_unsupported" {
		t.Fatalf("unsupported role detail = %d %s, want 409 mirror_registration_unsupported", status, code)
	}
}

// nodeAdmin 直接打分发监听器的既有管理面（/v1/admin/nodes 归 grail.yaml 所有，
// 本任务不迁路由，只在运维面读它的细节）。
func nodeAdmin(t *testing.T, r *gin.Engine, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = strings.NewReader(string(data))
	}
	req := httptest.NewRequest(method, path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// pullChanges 以节点身份请求一次增量，返回状态码。
func pullChanges(r *gin.Engine, nodeID string, key ed25519.PrivateKey) int {
	const path = "/v1/sync/changes?since=0&limit=10"
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	msg := nodeID + "\n" + ts + "\n" + http.MethodGet + "\n" + path
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("X-Grail-Node-Id", nodeID)
	req.Header.Set("X-Grail-Timestamp", ts)
	req.Header.Set("X-Grail-Signature", base64.StdEncoding.EncodeToString(ed25519.Sign(key, []byte(msg))))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec.Code
}
