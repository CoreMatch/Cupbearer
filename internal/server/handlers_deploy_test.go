package server

// 部署编排端点的 HTTP 层测试：preflight 端点接线、运行入口的
// preflight 拒绝映射（400 + 完整报告）、编排关闭时的 503。

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"HA-Cupbearer/internal/config"
	"HA-Cupbearer/internal/discovery"
	"HA-Cupbearer/internal/manifest"
	"HA-Cupbearer/internal/models"
	"HA-Cupbearer/internal/orchestrator"

	"github.com/gin-gonic/gin"
	"github.com/goccy/go-yaml"
)

// startTinyvisorStub 提供 preflight 所需的最小 Tinyvisor 桩（/ping 免鉴权，
// /api/* 校验 X-Minivisor-Key，无效 401——与真实实现一致）。
func startTinyvisorStub(t *testing.T, key string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	writeJSON := func(w http.ResponseWriter, code int, v interface{}) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	authed := func(r *http.Request) bool { return r.Header.Get("X-Minivisor-Key") == key }
	mux.HandleFunc("/ping", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"message": "pong"})
	})
	mux.HandleFunc("/api/scripts", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"scripts": []interface{}{}})
	})
	mux.HandleFunc("/api/scripts/by-name/", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// newDeployTestEnv 构造启用了编排的 Router 测试环境：
// 单个 tinyvisor 管理的 svc-a，无依赖。返回 router 与其声明端口。
func newDeployTestEnv(t *testing.T, orch *orchestrator.Orchestrator, cfg *models.Config) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	return NewRouter(cfg, orch, "test-deploy-token", nil, nil, DistributionStatus{}, nil, nil)
}

func buildOrchestrationEnv(t *testing.T) (*orchestrator.Orchestrator, *models.Config, int) {
	t.Helper()
	base := t.TempDir()
	scanRoot := filepath.Join(base, "scan")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	artifactPath := filepath.Join(base, "svc-a-linux-amd64")
	artifactContent := []byte("binary-v1")
	if err := os.WriteFile(artifactPath, artifactContent, 0o755); err != nil {
		t.Fatal(err)
	}
	// local_path 来源强制 sha256 校验：旁路校验和文件必须同时在
	// （preflight 的 artifact 检查与部署流水线都硬要求）。
	sum := sha256.Sum256(artifactContent)
	if err := os.WriteFile(artifactPath+".sha256", []byte(hex.EncodeToString(sum[:])+"  svc-a-linux-amd64\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	svc := &manifest.Manifest{
		ManifestVersion: 1,
		Kind:            "service",
		Project:         "svc-a",
		DisplayName:     "Service A",
		Group:           "core",
		ServiceVersion:  "1.0.0",
		Facts: manifest.Facts{
			Ports: []manifest.Port{{Name: "http", Port: port, Exposure: "loopback"}},
			Health: manifest.Health{HTTP: &manifest.HTTPProbe{
				PortName: "http", Path: "/healthz", ExpectStatus: 200,
				TimeoutSeconds: 2, IntervalSeconds: 1, Retries: 1,
			}},
		},
		Baremetal: manifest.Baremetal{
			Process:  manifest.ProcessSpec{Manager: "tinyvisor"},
			Install:  manifest.InstallSpec{Root: filepath.Join(base, "install", "svc-a"), Layout: "releases", BinaryName: "svc-a", KeepReleases: 3},
			Artifact: manifest.ArtifactSpec{Source: "local_path", LocalPath: artifactPath},
		},
	}
	data, err := yaml.Marshal(svc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(scanRoot, "svc-a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scanRoot, "svc-a", "deploy-manifest.yaml"), data, 0o644); err != nil {
		t.Fatal(err)
	}

	stub := startTinyvisorStub(t, "test-key")
	cfg := &models.Config{}
	cfg.Orchestration.Enabled = true
	cfg.Orchestration.ScanRoots = []string{scanRoot}
	cfg.Orchestration.StateDir = filepath.Join(base, "state")
	cfg.Orchestration.ProbeHost = "127.0.0.1"
	cfg.Orchestration.Tinyvisor.URL = stub.URL
	cfg.Storage.ArtifactsRoot = filepath.Join(base, "artifacts")
	creds := &config.Credentials{TinyvisorAPIKey: "test-key"}

	orch := orchestrator.New(cfg, creds)
	if _, rep := orch.Load(); !rep.OK() {
		t.Fatalf("aggregate validation failed: %v", rep.Errors)
	}
	return orch, cfg, port
}

// TestGetDeployManifestsArtifactSource：聚合清单视图暴露产物来源与
// 文件更新动作数量；external 类项目的两者都为零值。
func TestGetDeployManifestsArtifactSource(t *testing.T) {
	base := t.TempDir()
	scanRoot := filepath.Join(base, "scan")

	svc := &manifest.Manifest{
		ManifestVersion: 1,
		Kind:            "service",
		Project:         "svc-a",
		DisplayName:     "Service A",
		Group:           "core",
		ServiceVersion:  "1.0.0",
		Facts: manifest.Facts{
			Ports: []manifest.Port{{Name: "http", Port: 19999, Exposure: "loopback"}},
			Health: manifest.Health{HTTP: &manifest.HTTPProbe{
				PortName: "http", Path: "/healthz", ExpectStatus: 200,
				TimeoutSeconds: 2, IntervalSeconds: 1, Retries: 1,
			}},
		},
		Baremetal: manifest.Baremetal{
			Process:  manifest.ProcessSpec{Manager: "tinyvisor"},
			Install:  manifest.InstallSpec{Root: filepath.Join(base, "install", "svc-a"), Layout: "releases", BinaryName: "svc-a", KeepReleases: 3},
			Artifact: manifest.ArtifactSpec{Source: "local_path", LocalPath: filepath.Join(base, "svc-a-linux-amd64")},
		},
		Hooks: manifest.Hooks{AfterFileUpdate: []manifest.FileUpdateAction{{Name: "notify", Type: "http", URL: "https://example.invalid/hook"}}},
	}
	data, err := yaml.Marshal(svc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(scanRoot, "svc-a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scanRoot, "svc-a", "deploy-manifest.yaml"), data, 0o644); err != nil {
		t.Fatal(err)
	}

	// external 依赖声明：无进程、无产物来源。
	extDir := filepath.Join(base, "external")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ext := `manifest_version: 1
kind: external
project: mysql
display_name: MySQL
group: infra
facts:
  ports:
    - name: mysql
      port: 3306
      exposure: loopback
  external:
    host: 127.0.0.1
`
	if err := os.WriteFile(filepath.Join(extDir, "mysql.yaml"), []byte(ext), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := &models.Config{}
	cfg.Orchestration.Enabled = true
	cfg.Orchestration.ScanRoots = []string{scanRoot}
	cfg.Orchestration.ExternalManifests = extDir
	cfg.Orchestration.StateDir = filepath.Join(base, "state")
	cfg.Orchestration.ImportedManifests = filepath.Join(base, "custom-imports")
	legacy, err := discovery.BuildImportedManifest(discovery.ImportItem{
		Project: "legacy", DisplayName: "Legacy", Manager: "manual", Port: 19998, HealthPath: "/healthz",
	}, filepath.Join(base, "install", "legacy"), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := discovery.WriteBatch(cfg.Orchestration.ImportedManifests, []*manifest.Manifest{legacy}); err != nil {
		t.Fatal(err)
	}
	cfg.Storage.ArtifactsRoot = filepath.Join(base, "artifacts")
	orch := orchestrator.New(cfg, &config.Credentials{})
	if _, rep := orch.Load(); !rep.OK() {
		t.Fatalf("aggregate validation failed: %v", rep.Errors)
	}
	router := newDeployTestEnv(t, orch, cfg)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/deploy/manifests", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	var out struct {
		Data struct {
			Count    int `json:"count"`
			Projects []struct {
				Project             string `json:"project"`
				Imported            bool   `json:"imported"`
				Manager             string `json:"manager"`
				ArtifactSource      string `json:"artifact_source"`
				FileUpdateHookCount int    `json:"file_update_hook_count"`
			} `json:"projects"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Data.Count != 3 {
		t.Fatalf("count = %d, want 3: %s", out.Data.Count, w.Body.String())
	}
	got := map[string]string{}
	hooks := map[string]int{}
	for _, p := range out.Data.Projects {
		if p.Imported != (p.Project == "legacy") {
			t.Errorf("%s imported = %t", p.Project, p.Imported)
		}
		got[p.Project] = p.ArtifactSource
		hooks[p.Project] = p.FileUpdateHookCount
	}
	if got["svc-a"] != "local_path" {
		t.Errorf("svc-a artifact_source = %q, want local_path", got["svc-a"])
	}
	if got["mysql"] != "" {
		t.Errorf("external artifact_source = %q, want empty", got["mysql"])
	}
	if hooks["svc-a"] != 1 || hooks["mysql"] != 0 {
		t.Errorf("file_update_hook_count = %v, want svc-a=1 mysql=0", hooks)
	}
}

func TestGetDeployPreflight(t *testing.T) {
	orch, cfg, port := buildOrchestrationEnv(t)
	router := newDeployTestEnv(t, orch, cfg)

	// 全绿：200 + 无阻断项。
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/deploy/preflight", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	var out struct {
		Success bool `json:"success"`
		Data    struct {
			Mode     string `json:"mode"`
			Blockers []struct {
				Name   string `json:"name"`
				Detail string `json:"detail"`
			} `json:"blockers"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !out.Success || out.Data.Mode != "deploy" || len(out.Data.Blockers) != 0 {
		t.Fatalf("unexpected report: %s", w.Body.String())
	}

	// 端口被占：报告接口仍 200，但阻断项必须带上端口号。
	occ, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	defer occ.Close()
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/deploy/preflight", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), strconv.Itoa(port)) {
		t.Errorf("blocker detail must carry the port number: %s", w.Body.String())
	}

	// 范围参数生效。
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/deploy/preflight?projects=svc-a", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"scope"`) {
		t.Fatalf("scoped preflight failed: %d %s", w.Code, w.Body.String())
	}

	// 未知项目 → 400。
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/deploy/preflight?projects=nope", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad scope status = %d", w.Code)
	}
}

func TestGetDeployPreflightDisabled(t *testing.T) {
	_, cfg, _ := buildOrchestrationEnv(t)
	gin.SetMode(gin.TestMode)
	router := NewRouter(cfg, nil, "", nil, nil, DistributionStatus{}, nil, nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/deploy/preflight", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", w.Code)
	}
}

// TestPostDeployRunPreflightBlocked：运行入口发现阻断项时 400 拒绝，
// 响应体携带完整分级报告（每条带具体路径/端口）。
func TestPostDeployRunPreflightBlocked(t *testing.T) {
	orch, cfg, port := buildOrchestrationEnv(t)
	router := newDeployTestEnv(t, orch, cfg)

	occ, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	defer occ.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/deploy/run",
		bytes.NewReader([]byte(`{"projects":["svc-a"]}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Deploy-Token", "test-deploy-token")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "preflight blocked") {
		t.Errorf("message must say preflight blocked: %s", body)
	}
	var out struct {
		Data struct {
			Preflight struct {
				Blockers []struct {
					Name   string `json:"name"`
					Detail string `json:"detail"`
				} `json:"blockers"`
			} `json:"preflight"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.Data.Preflight.Blockers) == 0 {
		t.Fatal("refusal must carry the graded report")
	}
	found := false
	for _, b := range out.Data.Preflight.Blockers {
		if b.Name == "port" && strings.Contains(b.Detail, fmt.Sprintf("%d", port)) {
			found = true
		}
	}
	if !found {
		t.Errorf("report must contain the port blocker with its number: %+v", out.Data.Preflight.Blockers)
	}
}

// TestDeployReleaseChannelEndpoints：全局发布通道 GET/POST 的接线——
// 词表回显、鉴权 fail-closed、非法值 400、编排关闭 503。
func TestDeployReleaseChannelEndpoints(t *testing.T) {
	orch, cfg, _ := buildOrchestrationEnv(t)
	router := newDeployTestEnv(t, orch, cfg)

	decode := func(body []byte) (string, []string) {
		var out struct {
			Success bool `json:"success"`
			Data    struct {
				Channel   string   `json:"channel"`
				Available []string `json:"available"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode: %v body=%s", err, body)
		}
		return out.Data.Channel, out.Data.Available
	}
	post := func(channel, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/deploy/release-channel",
			bytes.NewReader([]byte(`{"channel":"`+channel+`"}`)))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("X-Deploy-Token", token)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	// GET 初始态：default + 完整词表。
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/deploy/release-channel", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET status = %d, body=%s", w.Code, w.Body.String())
	}
	ch, avail := decode(w.Body.Bytes())
	if ch != "default" {
		t.Errorf("initial channel = %q, want default", ch)
	}
	want := map[string]bool{"default": true, "release": true, "candidate": true, "ci": true}
	if len(avail) != len(want) {
		t.Errorf("available = %v, want %v", avail, want)
	}
	for _, a := range avail {
		if !want[a] {
			t.Errorf("unexpected channel in available: %q", a)
		}
	}

	// POST 无 token → 401（fail-closed），值不变。
	if w = post("release", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("no-token POST status = %d, want 401", w.Code)
	}
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/deploy/release-channel", nil))
	if ch, _ = decode(w.Body.Bytes()); ch != "default" {
		t.Errorf("channel = %q after unauthorized POST, want default", ch)
	}

	// 合法值：200 回显并生效。
	if w = post("candidate", "test-deploy-token"); w.Code != http.StatusOK {
		t.Fatalf("POST candidate status = %d, body=%s", w.Code, w.Body.String())
	}
	if ch, _ = decode(w.Body.Bytes()); ch != "candidate" {
		t.Errorf("echo channel = %q, want candidate", ch)
	}

	// 非法值：400 且原值保持；带稳定码伴生（message 逐字保留中文原文）。
	if w = post("beta", "test-deploy-token"); w.Code != http.StatusBadRequest {
		t.Fatalf("POST beta status = %d, want 400", w.Code)
	}
	var channelRefusal struct {
		Message string         `json:"message"`
		Code    string         `json:"code"`
		Params  map[string]any `json:"params"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &channelRefusal); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(channelRefusal.Message, "非法发布通道") {
		t.Errorf("refusal message must keep the orchestrator text verbatim: %q", channelRefusal.Message)
	}
	if channelRefusal.Code != "release_channel_invalid" {
		t.Errorf("refusal code = %q, want release_channel_invalid (%s)", channelRefusal.Code, w.Body.String())
	}
	if channelRefusal.Params["channel"] != "beta" {
		t.Errorf("refusal params = %v, want channel=beta", channelRefusal.Params)
	}
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/deploy/release-channel", nil))
	if ch, _ = decode(w.Body.Bytes()); ch != "candidate" {
		t.Errorf("channel = %q after rejected POST, want candidate", ch)
	}

	// 编排关闭：GET/POST 均 503，不 panic。
	gin.SetMode(gin.TestMode)
	offRouter := NewRouter(cfg, nil, "test-deploy-token", nil, nil, DistributionStatus{}, nil, nil)
	w = httptest.NewRecorder()
	offRouter.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/deploy/release-channel", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled GET status = %d, want 503", w.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/deploy/release-channel",
		bytes.NewReader([]byte(`{"channel":"release"}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Deploy-Token", "test-deploy-token")
	w = httptest.NewRecorder()
	offRouter.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled POST status = %d, want 503", w.Code)
	}
}

// TestPostDeployRollbackNotAvailableCode：回滚目标不可用（只有当前版本、
// 没有可回滚的前一版本）时，400 拒绝在既有 message 之外带稳定码
// rollback_not_available 与端点已知的 params；message 逐字不变。
func TestPostDeployRollbackNotAvailableCode(t *testing.T) {
	orch, cfg, _ := buildOrchestrationEnv(t)
	router := newDeployTestEnv(t, orch, cfg)

	// svc-a 部署到 1.0.0 并激活：候选版本仅此一个 → 无回滚目标。
	base := filepath.Dir(cfg.Orchestration.StateDir)
	root := filepath.Join(base, "install", "svc-a")
	if err := os.MkdirAll(filepath.Join(root, "releases", "1.0.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("releases", "1.0.0"), filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/deploy/rollback",
		bytes.NewReader([]byte(`{"project":"svc-a"}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Deploy-Token", "test-deploy-token")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	var out struct {
		Success bool           `json:"success"`
		Message string         `json:"message"`
		Code    string         `json:"code"`
		Params  map[string]any `json:"params"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Success {
		t.Fatalf("refusal must be success=false: %s", w.Body.String())
	}
	if !strings.Contains(out.Message, "no previous version to roll back to") {
		t.Fatalf("message must keep the orchestrator refusal verbatim: %q", out.Message)
	}
	if out.Code != "rollback_not_available" {
		t.Fatalf("code = %q, want rollback_not_available (%s)", out.Code, w.Body.String())
	}
	if out.Params["project"] != "svc-a" {
		t.Errorf("params = %v, want project=svc-a", out.Params)
	}
	if _, has := out.Params["target"]; has {
		t.Errorf("empty requested target must not appear in params: %v", out.Params)
	}
}

// TestPostDeployRollbackUncodedRefusalStaysPlain：非目标不可用类拒绝
// （unknown project）不带码——归因宁可缺码也不误标。
func TestPostDeployRollbackUncodedRefusalStaysPlain(t *testing.T) {
	orch, cfg, _ := buildOrchestrationEnv(t)
	router := newDeployTestEnv(t, orch, cfg)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/deploy/rollback",
		bytes.NewReader([]byte(`{"project":"nope"}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Deploy-Token", "test-deploy-token")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	var out struct {
		Message string         `json:"message"`
		Code    *string        `json:"code"`
		Params  map[string]any `json:"params"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Code != nil {
		t.Errorf("unclassified refusal must stay uncoded, got %q", *out.Code)
	}
}

// TestDeployBatchLimitRefusal 覆盖契约 1.19.0 的批量上限面：清单视图回显真正
// 生效的 limits；范围超限的运行在生成运行 ID、写日志、改动状态之前被 400
// run_batch_too_large 拒绝（带 params），且不留任何运行记录。
func TestDeployBatchLimitRefusal(t *testing.T) {
	orch, cfg, _ := buildOrchestrationEnv(t)
	scanRoot := cfg.Orchestration.ScanRoots[0]
	sideDir := filepath.Join(scanRoot, "ext-side")
	if err := os.MkdirAll(sideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 静态可达：桩应答 /healthz，preflight 的 external 检查会真探一次。
	sideSrv := startTinyvisorStub(t, "unused-sidecar-key")
	t.Cleanup(sideSrv.Close)
	sideHost, sideHostPort, err := net.SplitHostPort(strings.TrimPrefix(sideSrv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	sideNum, err := strconv.Atoi(sideHostPort)
	if err != nil {
		t.Fatal(err)
	}
	side := &manifest.Manifest{
		ManifestVersion: 1,
		Kind:            "external",
		Project:         "ext-side",
		Group:           "infra",
		Facts: manifest.Facts{
			Ports:    []manifest.Port{{Name: "tcp", Port: sideNum, Exposure: "loopback"}},
			External: &manifest.ExternalFacts{Host: sideHost},
		},
	}
	body, err := yaml.Marshal(side)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sideDir, "deploy-manifest.yaml"), body, 0o644); err != nil {
		t.Fatal(err)
	}

	router := newDeployTestEnv(t, orch, cfg)
	get := func(path string) []byte {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", path, rr.Code)
		}
		return rr.Body.Bytes()
	}

	// 缺省上限 500 与来源层如实上报。
	var manifests struct {
		Data struct {
			Limits struct {
				MaxBatch int    `json:"max_batch"`
				Source   string `json:"source"`
			} `json:"limits"`
		} `json:"data"`
	}
	if err := json.Unmarshal(get("/api/v1/deploy/manifests"), &manifests); err != nil {
		t.Fatal(err)
	}
	if manifests.Data.Limits.MaxBatch != orchestrator.DefaultMaxBatch ||
		manifests.Data.Limits.Source != "default" {
		t.Fatalf("manifests limits = %+v", manifests.Data.Limits)
	}

	cfg.Orchestration.Limits = models.LimitsConfig{MaxBatch: 1}
	if err := json.Unmarshal(get("/api/v1/deploy/manifests"), &manifests); err != nil {
		t.Fatal(err)
	}
	if manifests.Data.Limits.MaxBatch != 1 || manifests.Data.Limits.Source != "config" {
		t.Fatalf("configured limits = %+v", manifests.Data.Limits)
	}

	post := func(path, payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte(payload)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Deploy-Token", "test-deploy-token")
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		return rr
	}

	// 范围内两个单元、上限 1 → 超限拒绝（无 projects 即全范围）。
	rr := post("/api/v1/deploy/run", `{}`)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("over-limit run status = %d body=%s", rr.Code, rr.Body)
	}
	var refusal struct {
		Success bool           `json:"success"`
		Code    string         `json:"code"`
		Params  map[string]any `json:"params"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &refusal); err != nil {
		t.Fatal(err)
	}
	if refusal.Success || refusal.Code != "run_batch_too_large" {
		t.Fatalf("refusal body = %s", rr.Body)
	}
	if refusal.Params["projects"] != float64(2) || refusal.Params["max_batch"] != float64(1) {
		t.Fatalf("refusal params = %v", refusal.Params)
	}
	// 拒绝发生在任何副作用之前：没有运行记录、状态页也看不到运行。
	var runs struct {
		Data struct {
			Runs []json.RawMessage `json:"runs"`
		} `json:"data"`
	}
	if err := json.Unmarshal(get("/api/v1/deploy/runs"), &runs); err != nil {
		t.Fatal(err)
	}
	if len(runs.Data.Runs) != 0 {
		t.Fatalf("refused run must leave no record, got %d", len(runs.Data.Runs))
	}
	if cur := orch.CurrentRun(); cur != nil {
		t.Fatalf("refused run must not occupy the single-flight slot: %+v", cur.ID)
	}
}

// legacy 迁移面走 HTTP：只读计划、显式 dry_run、以及冻结在 run 面上的体现。
func TestDeployMigrateHandlers(t *testing.T) {
	orch, cfg, _ := buildOrchestrationEnv(t)
	router := newDeployTestEnv(t, orch, cfg)

	ms, _ := orch.Load()
	var root string
	for _, m := range ms {
		if m.Project == "svc-a" {
			root = m.Baremetal.Install.Root
		}
	}
	if root == "" {
		t.Fatal("svc-a install root missing")
	}
	dir := filepath.Join(root, "releases", "0.9.0")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "svc-a"), []byte("old bytes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("releases", "0.9.0"), filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}

	do := func(method, path, payload string, token bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, bytes.NewReader([]byte(payload)))
		req.Header.Set("Content-Type", "application/json")
		if token {
			req.Header.Set("X-Deploy-Token", "test-deploy-token")
		}
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		return rr
	}

	// 部署面 fail-closed：没有令牌进不来。
	if rr := do(http.MethodGet, "/api/v1/deploy/migrations", "", false); rr.Code == http.StatusOK {
		t.Fatalf("migrations view accepted an unauthenticated request")
	}

	// 只读计划：布局判定与可迁移性如实上报。
	rr := do(http.MethodGet, "/api/v1/deploy/migrations?project=svc-a", "", true)
	if rr.Code != http.StatusOK {
		t.Fatalf("migrations status = %d body=%s", rr.Code, rr.Body)
	}
	var view struct {
		Success bool `json:"success"`
		Data    struct {
			Migrations []map[string]any `json:"migrations"`
			Plan       struct {
				Layout     string   `json:"layout"`
				Migratable bool     `json:"migratable"`
				Steps      []string `json:"steps"`
			} `json:"plan"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Data.Plan.Layout != "legacy_releases_current" || !view.Data.Plan.Migratable ||
		len(view.Data.Plan.Steps) != 6 || len(view.Data.Migrations) != 0 {
		t.Fatalf("migrations view = %+v", view.Data)
	}

	// 缺 project → 400，不猜单元。
	if rr := do(http.MethodPost, "/api/v1/deploy/migrate", `{}`, true); rr.Code != http.StatusBadRequest {
		t.Fatalf("empty project status = %d body=%s", rr.Code, rr.Body)
	}

	// dry_run 只出计划：旧布局原样。
	rr = do(http.MethodPost, "/api/v1/deploy/migrate", `{"project":"svc-a","dry_run":true}`, true)
	if rr.Code != http.StatusOK {
		t.Fatalf("dry run status = %d body=%s", rr.Code, rr.Body)
	}
	var planned struct {
		Success bool `json:"success"`
		Data    struct {
			State            string   `json:"state"`
			LayoutBefore     string   `json:"layout_before"`
			RecordedReleases []string `json:"recorded_releases"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &planned); err != nil {
		t.Fatal(err)
	}
	if !planned.Success || planned.Data.State != "planned" ||
		planned.Data.LayoutBefore != "legacy_releases_current" || len(planned.Data.RecordedReleases) != 1 {
		t.Fatalf("dry run payload = %+v", planned.Data)
	}
	if _, err := os.Stat(filepath.Join(root, "svc-a")); err == nil {
		t.Fatal("dry run must not flatten the executable")
	}

	// 冻结在 run 面上的体现：全范围 run 被 preflight 阻断，稳定码可辨。
	frozen := do(http.MethodPost, "/api/v1/deploy/run", `{}`, true)
	if frozen.Code != http.StatusBadRequest {
		t.Fatalf("frozen run status = %d body=%s", frozen.Code, frozen.Body)
	}
	if !strings.Contains(frozen.Body.String(), "layout_migration_required") {
		t.Fatalf("frozen run body must carry the layout code: %s", frozen.Body)
	}
}
