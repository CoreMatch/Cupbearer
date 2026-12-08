package server

import (
	"bytes"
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

	"HA-Cupbearer/internal/discovery"
	"HA-Cupbearer/internal/manifest"
)

func TestDiscoveryImportEndpoint(t *testing.T) {
	orch, cfg, _ := buildOrchestrationEnv(t)
	root := t.TempDir()
	directory := filepath.Join(root, "extra-api")
	if err := os.Mkdir(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "extra-api"), []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	health := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer health.Close()
	port := healthPort(t, health)
	if err := os.WriteFile(filepath.Join(directory, "config.yaml"), []byte("server:\n  port: "+strconv.Itoa(port)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.Orchestration.DeploymentRoots = []string{root}
	router := newDeployTestEnv(t, orch, cfg)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/deploy/discovery", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"project":"extra-api"`) {
		t.Fatalf("discovery failed: %d %s", w.Code, w.Body.String())
	}

	payload, err := json.Marshal(discovery.ImportRequest{Root: root, Items: []discovery.ImportItem{{
		Directory: directory, Project: "extra-api", DisplayName: "Extra API", Manager: "manual",
		Port: port, HealthPath: "/healthz", HealthStatus: 200,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	post := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/deploy/discovery/import", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Deploy-Token", token)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		return response
	}
	if response := post(""); response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated import status = %d", response.Code)
	}
	response := post("test-deploy-token")
	if response.Code != http.StatusCreated {
		t.Fatalf("import failed: %d %s", response.Code, response.Body.String())
	}
	manifests, rep := orch.Load()
	if !rep.OK() {
		t.Fatalf("imported manifest invalid: %v", rep.Errors)
	}
	var imported *manifest.Manifest
	for _, m := range manifests {
		if m.Project == "extra-api" {
			imported = m
		}
	}
	if imported == nil || imported.Baremetal.Process.Manager != "manual" {
		t.Fatalf("imported read-only project missing: %+v", manifests)
	}
	if filepath.Dir(imported.SourcePath) != filepath.Join(cfg.Orchestration.StateDir, "imported-manifests") {
		t.Fatalf("manifest written outside state: %s", imported.SourcePath)
	}
}

func TestManifestBatchImportEndpoint(t *testing.T) {
	orch, cfg, _ := buildOrchestrationEnv(t)
	root := t.TempDir()
	writeDiscoveryTestFile(t, filepath.Join(root, "deploy-manifest.yaml"), "discovery:\n  depth: 3\n")
	directory := filepath.Join(root, "team", "services", "demo-api")
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	sourcePath := filepath.Join(directory, "deploy-manifest.yaml")
	source := `manifest_version: 1
kind: service
project: demo-api
display_name: Demo API
group: ops
service_version: unknown
runtime: baremetal
facts:
  ports:
    - {name: http, port: 18081, exposure: loopback}
  health:
    http: {port_name: http, path: /ready, expect_status: 204}
baremetal:
  process: {manager: aapanel}
  install: {root: unknown, binary_name: service, keep_releases: 5}
`
	writeDiscoveryTestFile(t, sourcePath, source)
	duplicateDir := filepath.Join(root, "team", "services", "duplicate-api")
	if err := os.MkdirAll(duplicateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	duplicateSource := strings.ReplaceAll(source, "display_name: Demo API", "display_name: Duplicate API")
	writeDiscoveryTestFile(t, filepath.Join(duplicateDir, "deploy-manifest.yaml"), duplicateSource)
	cfg.Orchestration.DeploymentRoots = []string{root}
	router := newDeployTestEnv(t, orch, cfg)

	payload := []byte(`{"root":` + strconv.Quote(root) + `,"import_manifests":true}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/deploy/discovery/import", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Deploy-Token", "test-deploy-token")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	if response.Code != http.StatusCreated {
		t.Fatalf("manifest batch import failed: %d %s", response.Code, response.Body.String())
	}
	var envelope struct {
		Data discovery.ImportResult `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if len(envelope.Data.Imported) != 1 || len(envelope.Data.Skipped) != 1 || !strings.Contains(envelope.Data.Skipped[0].Reason, "项目名重复") {
		t.Fatalf("duplicate manifest was not skipped: %s", response.Body.String())
	}
	manifests, rep := orch.Load()
	if !rep.OK() {
		t.Fatalf("imported manifest invalid: %v", rep.Errors)
	}
	var imported *manifest.Manifest
	for _, m := range manifests {
		if m.Project == "demo-api" {
			imported = m
		}
	}
	if imported == nil || imported.Baremetal.Process.Manager != "aapanel" || imported.Facts.Health.HTTP.Path != "/ready" || imported.Facts.Health.HTTP.ExpectStatus != 204 {
		t.Fatalf("manifest data not imported: %+v", manifests)
	}
	if filepath.Dir(imported.SourcePath) != filepath.Join(cfg.Orchestration.StateDir, "imported-manifests") {
		t.Fatalf("manifest written outside state: %s", imported.SourcePath)
	}
	unchanged, err := os.ReadFile(sourcePath)
	if err != nil || string(unchanged) != source {
		t.Fatal("source service directory was modified")
	}
}

func writeDiscoveryTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func healthPort(t *testing.T, server *httptest.Server) int {
	t.Helper()
	address, err := net.ResolveTCPAddr("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return address.Port
}

func TestAdoptConfiguredDirectory(t *testing.T) {
	orch, cfg, _ := buildOrchestrationEnv(t)
	root := t.TempDir()
	dir := filepath.Join(root, "arbitrary-folder")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	writeDiscoveryTestFile(t, filepath.Join(dir, "deploy-manifest.yaml"), `manifest_version: 1
kind: service
project: adoption-demo
display_name: Adoption Demo
group: ops
service_version: "2"
facts:
  ports: [{name: http, port: 18081, exposure: loopback}]
  health: {http: {port_name: http, path: /healthz, expect_status: 200}}
  config: [{path: config.yaml, template_version: "1"}]
baremetal:
  process: {manager: manual}
  install: {root: unknown, binary_name: demo}
`)
	configPath := filepath.Join(dir, "config.yaml")
	writeConfig := func(port int) {
		writeDiscoveryTestFile(t, configPath, fmt.Sprintf("server:\n  listen_addr: ':%d'\n  public_url: https://example.test/path?token=hidden\ndatabase:\n  port: 3306\n  password: example-secret\n", port))
	}
	writeConfig(19302)
	cfg.Orchestration.DeploymentRoots = []string{root}
	router := newDeployTestEnv(t, orch, cfg)
	preview := func() discovery.Candidate {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/deploy/discovery", nil))
		var e struct {
			Data struct{ Report discovery.DiscoveryReport }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &e); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(w.Body.String(), "hidden") || strings.Contains(w.Body.String(), "example-secret") {
			t.Fatal("sensitive settings in discovery")
		}
		return e.Data.Report.Roots[0].Candidates[0]
	}
	adopt := func(revision string) *httptest.ResponseRecorder {
		body, err := json.Marshal(discovery.ImportRequest{Root: root, ConfiguredDirectory: dir, SettingsRevision: revision})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", "/api/v1/deploy/discovery/import", bytes.NewReader(body))
		req.Header.Set("X-Deploy-Token", "test-deploy-token")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	c := preview()
	if c.Settings == nil || c.Project != "adoption-demo" || c.Settings.Port != 19302 || c.Settings.PublicOrigin != "https://example.test" {
		t.Fatalf("preview: %+v", c)
	}
	writeConfig(19303)
	if w := adopt(c.Settings.Revision); w.Code != 400 {
		t.Fatalf("stale preview accepted: %d %s", w.Code, w.Body.String())
	}
	if w := adopt(preview().Settings.Revision); w.Code != 201 {
		t.Fatalf("adopt: %d %s", w.Code, w.Body.String())
	}
	ms, _ := orch.Load()
	for _, m := range ms {
		if m.Project == "adoption-demo" {
			if m.ServiceVersion != "2" || m.Facts.Ports[0].Port != 19303 {
				t.Fatalf("wrong registration: %+v", m)
			}
			return
		}
	}
	t.Fatal("registration missing")
}

// TestDiscoveryImportValidationCodePassthrough：ValidationError 的
// 稳定码与参数在序列化处原样透传（data.code/data.params），message 与
// data.field 逐字不变；无码错误只保留既有形状。
func TestDiscoveryImportValidationCodePassthrough(t *testing.T) {
	orch, cfg, _ := buildOrchestrationEnv(t)
	root := t.TempDir()
	ghost := filepath.Join(root, "ghost-api")
	if err := os.Mkdir(ghost, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.Orchestration.DeploymentRoots = []string{root}
	router := newDeployTestEnv(t, orch, cfg)
	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/deploy/discovery/import", bytes.NewReader([]byte(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Deploy-Token", "test-deploy-token")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	var envelope struct {
		Message string `json:"message"`
		Data    struct {
			Field  string         `json:"field"`
			Code   string         `json:"code"`
			Params map[string]any `json:"params"`
		} `json:"data"`
	}

	// 空选择 → discovery_validate_items_required（无参数）。
	w := post(`{"root":` + strconv.Quote(root) + `}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("empty items status = %d, body=%s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Message != "请至少选择一个项目" || envelope.Data.Field != "items" {
		t.Fatalf("既有字段必须逐字保留: %+v", envelope)
	}
	if envelope.Data.Code != "discovery_validate_items_required" {
		t.Fatalf("data.code = %q (%s)", envelope.Data.Code, w.Body.String())
	}
	if envelope.Data.Params != nil {
		t.Errorf("无参数时不应出现 data.params: %v", envelope.Data.Params)
	}

	// 未通过发现的目录 → code + params.directory 透传。
	w = post(`{"root":` + strconv.Quote(root) + `,"items":[{"directory":` + strconv.Quote(ghost) +
		`,"project":"ghost-api","display_name":"Ghost","manager":"manual","port":19997,"health_path":"/healthz","health_status":200}]}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unseen directory status = %d, body=%s", w.Code, w.Body.String())
	}
	envelope = struct {
		Message string `json:"message"`
		Data    struct {
			Field  string         `json:"field"`
			Code   string         `json:"code"`
			Params map[string]any `json:"params"`
		} `json:"data"`
	}{}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Data.Code != "discovery_validate_directory_unseen" {
		t.Fatalf("data.code = %q (%s)", envelope.Data.Code, w.Body.String())
	}
	if envelope.Data.Params["directory"] != ghost {
		t.Fatalf("data.params = %v, want directory=%s", envelope.Data.Params, ghost)
	}
}
