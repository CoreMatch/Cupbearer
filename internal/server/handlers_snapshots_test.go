package server

// 快照目录端点的 HTTP 面测试（契约 ha-cupbearer.yaml 1.19.0 四条路由）：
// 鉴权 fail-closed、参数校验、错误信封与状态码映射。目录语义本身（捕获、
// 保留、钉住、归档内容）在 internal/orchestrator/snapshot_test.go 覆盖。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"HA-Cupbearer/internal/config"
	"HA-Cupbearer/internal/models"
	"HA-Cupbearer/internal/orchestrator"

	"github.com/gin-gonic/gin"
)

func snapshotRouter(t *testing.T, orch *orchestrator.Orchestrator, token string) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg := &models.Config{}
	cfg.Orchestration.Enabled = true
	cfg.Orchestration.StateDir = t.TempDir()
	return NewRouter(cfg, orch, token, nil, nil, DistributionStatus{}, nil, nil)
}

// doSnapshotReq 发一次快照面请求并返回状态码与解析后的信封。
func doSnapshotReq(t *testing.T, router http.Handler, method, path, token string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if token != "" {
		req.Header.Set("X-Deploy-Token", token)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s %s: body not json: %q", method, path, rec.Body.String())
	}
	return rec.Code, body
}

// requireRefusal 校验契约 DeployRefusal 信封：success=false、message 逐字非空、
// code 是稳定码（code/params 是 1.19.0 部署面拒绝的伴生字段，不是 message_code）。
func requireRefusal(t *testing.T, what string, status int, body map[string]any, wantStatus int, wantCode string) {
	t.Helper()
	if status != wantStatus {
		t.Fatalf("%s = %d, want %d (%v)", what, status, wantStatus, body)
	}
	if body["success"] != false {
		t.Fatalf("%s envelope = %v", what, body)
	}
	if msg, ok := body["message"].(string); !ok || msg == "" {
		t.Fatalf("%s must keep a verbatim message, got %v", what, body)
	}
	if body["code"] != wantCode {
		t.Fatalf("%s code = %v, want %s", what, body["code"], wantCode)
	}
}

var snapshotPaths = []struct{ method, path string }{{http.MethodGet, "/api/v1/deploy/snapshots"},
	{http.MethodGet, "/api/v1/deploy/snapshots/snap-x?project=svc-a"},
	{http.MethodDelete, "/api/v1/deploy/snapshots/snap-x?project=svc-a"},
	{http.MethodGet, "/api/v1/deploy/snapshots/snap-x/download?project=svc-a"},
}

// TestSnapshotRoutesFailClosed 校验编排关闭与令牌未配置都返回 503，
// 绝不退化为无鉴权可读（与部署变更端点同一约束）。
func TestSnapshotRoutesFailClosed(t *testing.T) {
	cases := []struct {
		name  string
		orch  *orchestrator.Orchestrator
		token string
	}{
		{"orchestration disabled", nil, "test-deploy-token"},
		{"token not configured", orchestrator.New(&models.Config{}, &config.Credentials{}), ""},
	}
	for _, tc := range cases {
		router := snapshotRouter(t, tc.orch, tc.token)
		for _, p := range snapshotPaths {
			code, body := doSnapshotReq(t, router, p.method, p.path, tc.token)
			if code != http.StatusServiceUnavailable {
				t.Fatalf("%s: %s %s = %d, want 503 (%v)", tc.name, p.method, p.path, code, body)
			}
			if body["success"] != false {
				t.Fatalf("%s: %s %s envelope = %v", tc.name, p.method, p.path, body)
			}
		}
	}
}

// TestSnapshotRoutesRejectBadToken：缺令牌与错令牌都是 401，不是 403/200。
func TestSnapshotRoutesRejectBadToken(t *testing.T) {
	router := snapshotRouter(t, orchestrator.New(&models.Config{}, &config.Credentials{}), "test-deploy-token")
	for _, p := range snapshotPaths {
		for _, token := range []string{"", "wrong"} {
			code, _ := doSnapshotReq(t, router, p.method, p.path, token)
			if code != http.StatusUnauthorized {
				t.Fatalf("%s %s with token %q = %d, want 401", p.method, p.path, token, code)
			}
		}
	}
}

// TestSnapshotRoutesEmptyCatalogue：没有快照时列表是成功的空集，
// 按 id 寻址不存在/越界/未知单元都是 404 snapshot_not_found。
func TestSnapshotRoutesEmptyCatalogue(t *testing.T) {
	router := snapshotRouter(t, orchestrator.New(&models.Config{}, &config.Credentials{}), "test-deploy-token")
	code, body := doSnapshotReq(t, router, http.MethodGet, "/api/v1/deploy/snapshots", "test-deploy-token")
	if code != http.StatusOK || body["success"] != true {
		t.Fatalf("empty list = %d %v", code, body)
	}
	data, _ := body["data"].(map[string]any)
	if data == nil || data["total"] != float64(0) {
		t.Fatalf("empty list data = %v", body["data"])
	}
	if items, ok := data["snapshots"].([]any); !ok || len(items) != 0 {
		t.Fatalf("snapshots must be an empty array, got %v", data["snapshots"])
	}

	for _, path := range []string{
		"/api/v1/deploy/snapshots/snap-x?project=no-such-unit",
		"/api/v1/deploy/snapshots/snap-x/download?project=no-such-unit",
	} {
		code, body = doSnapshotReq(t, router, http.MethodGet, path, "test-deploy-token")
		requireRefusal(t, path, code, body, http.StatusNotFound, "snapshot_not_found")
		data, _ := body["data"].(map[string]any)
		if data == nil || data["kind"] != "deployment_target" || data["hint"] == "" {
			t.Fatalf("404 envelope must carry the deployment_target hint, got %v", body["data"])
		}
		if params, _ := body["params"].(map[string]any); params["project"] != "no-such-unit" {
			t.Fatalf("404 params = %v, want the addressed unit", body["params"])
		}
	}
	code, body = doSnapshotReq(t, router, http.MethodDelete, "/api/v1/deploy/snapshots/snap-x?project=no-such-unit", "test-deploy-token")
	requireRefusal(t, "delete unknown", code, body, http.StatusNotFound, "snapshot_not_found")
}

// TestSnapshotRoutesBadRequests：project 缺失、分页参数非法、游标非法都是 400
// 并带稳定码（不与 404 混淆）。
func TestSnapshotRoutesBadRequests(t *testing.T) {
	router := snapshotRouter(t, orchestrator.New(&models.Config{}, &config.Credentials{}), "test-deploy-token")
	const token = "test-deploy-token"
	for _, path := range []string{
		"/api/v1/deploy/snapshots/snap-x",
		"/api/v1/deploy/snapshots/snap-x/download",
		"/api/v1/deploy/snapshots/snap-x?project=%20%20",
	} {
		code, body := doSnapshotReq(t, router, http.MethodGet, path, token)
		requireRefusal(t, path, code, body, http.StatusBadRequest, "snapshot_project_required")
		if params, _ := body["params"].(map[string]any); params["snapshot"] != "snap-x" {
			t.Fatalf("%s params = %v, want snapshot=snap-x", path, body["params"])
		}
	}
	for _, path := range []string{
		"/api/v1/deploy/snapshots?limit=0",
		"/api/v1/deploy/snapshots?limit=501",
		"/api/v1/deploy/snapshots?limit=abc",
		"/api/v1/deploy/snapshots?availability=bogus",
	} {
		code, body := doSnapshotReq(t, router, http.MethodGet, path, token)
		requireRefusal(t, path, code, body, http.StatusBadRequest, "snapshot_filter_invalid")
	}
	code, body := doSnapshotReq(t, router, http.MethodGet, "/api/v1/deploy/snapshots?cursor=not-a-cursor", token)
	requireRefusal(t, "bad cursor", code, body, http.StatusBadRequest, "snapshot_cursor_invalid")
}
