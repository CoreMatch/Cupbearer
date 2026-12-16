package server

// 站点端点 HTTP 层最小测试：路由接线、鉴权 fail-closed（deploy/operator
// 双令牌独立）、编排关闭 503、证书请求体上限。

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"HA-Cupbearer/internal/delivery"
	"HA-Cupbearer/internal/models"

	"github.com/gin-gonic/gin"
)

func newSiteTestRouter(t *testing.T, operatorToken string) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	orch, cfg, _ := buildOrchestrationEnv(t)
	svc, err := delivery.New(delivery.Options{
		Config: models.DeliveryConfig{StateDir: t.TempDir()},
		Engine: orch,
	})
	if err != nil {
		t.Fatalf("new delivery service: %v", err)
	}
	return NewRouter(cfg, orch, "test-deploy-token", nil, nil, DistributionStatus{}, nil, svc, operatorToken)
}

func doSiteRequest(t *testing.T, router *gin.Engine, method, path, deployToken, operatorToken, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
	if deployToken != "" {
		req.Header.Set("X-Deploy-Token", deployToken)
	}
	if operatorToken != "" {
		req.Header.Set("X-Operator-Token", operatorToken)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %s %s: %v (body=%s)", method, path, err, rec.Body.String())
	}
	return rec.Code, out
}

func TestSiteReadRoutesWithoutOrchestration(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := NewRouter(&models.Config{}, nil, "test-deploy-token", nil, nil, DistributionStatus{}, nil, nil)
	code, _ := doSiteRequest(t, router, http.MethodGet, "/api/v1/deploy/sites", "", "", "")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("GET /sites without orchestration: status = %d, want 503", code)
	}
	code, _ = doSiteRequest(t, router, http.MethodPost, "/api/v1/deploy/sites/portal/apply", "test-deploy-token", "", "")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("apply without orchestration: status = %d, want 503", code)
	}
}

func TestSiteInventoryAndDetail(t *testing.T) {
	router := newSiteTestRouter(t, "test-operator-token")
	code, body := doSiteRequest(t, router, http.MethodGet, "/api/v1/deploy/sites", "", "", "")
	if code != http.StatusOK || body["success"] != true {
		t.Fatalf("GET /sites: status = %d body = %v", code, body)
	}
	code, body = doSiteRequest(t, router, http.MethodGet, "/api/v1/deploy/sites/portal", "", "", "")
	if code != http.StatusNotFound || body["code"] != "site_not_found" {
		t.Fatalf("unknown site: status = %d body = %v, want 404 site_not_found", code, body)
	}
}

// TestSiteApproveOperatorAuthFailClosed 证明批准端点只认 X-Operator-Token：
// 未配置令牌 503；部署令牌不能满足批准；正确令牌 + 未知站点 404。
func TestSiteApproveOperatorAuthFailClosed(t *testing.T) {
	router := newSiteTestRouter(t, "")
	code, body := doSiteRequest(t, router, http.MethodPost, "/api/v1/deploy/sites/portal/approve",
		"test-deploy-token", "", `{"plan_digest":"sha256:x"}`)
	if code != http.StatusServiceUnavailable || body["code"] != "site_operator_token_not_configured" {
		t.Fatalf("approve without operator token configured: status = %d body = %v", code, body)
	}

	router = newSiteTestRouter(t, "test-operator-token")
	// 只带部署令牌（无操作员令牌）：401，部署令牌无法冒充批准权威。
	code, _ = doSiteRequest(t, router, http.MethodPost, "/api/v1/deploy/sites/portal/approve",
		"test-deploy-token", "", `{"plan_digest":"sha256:x"}`)
	if code != http.StatusUnauthorized {
		t.Fatalf("approve with deploy token only: status = %d, want 401", code)
	}
	code, body = doSiteRequest(t, router, http.MethodPost, "/api/v1/deploy/sites/portal/approve",
		"", "test-operator-token", `{"plan_digest":"sha256:x"}`)
	if code != http.StatusNotFound || body["code"] != "site_not_found" {
		t.Fatalf("approve unknown site with operator token: status = %d body = %v", code, body)
	}
}

func TestSiteMutationsRequireDeployTokenAndPanelGuard(t *testing.T) {
	router := newSiteTestRouter(t, "test-operator-token")
	// 无部署令牌：401（fail-closed）。
	code, _ := doSiteRequest(t, router, http.MethodPost, "/api/v1/deploy/sites/portal/adopt",
		"", "", `{"panel_id":7}`)
	if code != http.StatusUnauthorized {
		t.Fatalf("adopt without deploy token: status = %d, want 401", code)
	}
	// 有令牌但本实例未装配面板守卫站点面：503 site_capability_unsupported。
	code, body := doSiteRequest(t, router, http.MethodPost, "/api/v1/deploy/sites/portal/adopt",
		"test-deploy-token", "", `{"panel_id":7}`)
	if code != http.StatusServiceUnavailable || body["code"] != "site_capability_unsupported" {
		t.Fatalf("adopt without panel guard: status = %d body = %v", code, body)
	}
	// retire 必须携带 panel_id。
	code, body = doSiteRequest(t, router, http.MethodPost, "/api/v1/deploy/sites/portal/retire",
		"test-deploy-token", "", `{}`)
	if code != http.StatusBadRequest || body["message"] != "panel_id is required" {
		t.Fatalf("retire without panel_id: status = %d body = %v", code, body)
	}
}

func TestSiteCertificateBodyLimit(t *testing.T) {
	router := newSiteTestRouter(t, "test-operator-token")
	oversized := `{"cert_pem":"` + strings.Repeat("A", 70<<10) + `","key_pem":"x"}`
	code, body := doSiteRequest(t, router, http.MethodPost, "/api/v1/deploy/sites/portal/certificate",
		"test-deploy-token", "", oversized)
	if code != http.StatusBadRequest || body["code"] != "site_tls_invalid" {
		t.Fatalf("oversized certificate body: status = %d body = %v, want 400 site_tls_invalid", code, body)
	}
}
