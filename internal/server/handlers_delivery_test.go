package server

// 交付版本端点的 HTTP 层测试：路由接线、只读面不加鉴权、变更面强制
// X-Deploy-Token、编排关闭时的 503，以及未配置发现上游时的空列表。

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"HA-Cupbearer/internal/delivery"
	"HA-Cupbearer/internal/models"

	"github.com/gin-gonic/gin"
)

func newDeliveryTestRouter(t *testing.T) *gin.Engine {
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
	return NewRouter(cfg, orch, "test-deploy-token", nil, nil, DistributionStatus{}, nil, svc)
}

func doDeliveryRequest(t *testing.T, router *gin.Engine, method, path, token, body string) (int, map[string]any) {
	t.Helper()
	var reader *bytes.Reader
	if body == "" {
		reader = bytes.NewReader(nil)
	} else {
		reader = bytes.NewReader([]byte(body))
	}
	req := httptest.NewRequest(method, path, reader)
	if token != "" {
		req.Header.Set("X-Deploy-Token", token)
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

func TestGetDeployDeliveriesIsEmptyWithoutDiscovery(t *testing.T) {
	router := newDeliveryTestRouter(t)
	code, body := doDeliveryRequest(t, router, http.MethodGet, "/api/v1/deploy/deliveries", "", "")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%v)", code, body)
	}
	if body["success"] != true {
		t.Fatalf("success = %v, want true", body["success"])
	}
	data, ok := body["data"].(map[string]any)
	if !ok {
		t.Fatalf("data = %v", body["data"])
	}
	if data["count"] != float64(0) {
		t.Fatalf("count = %v, want 0", data["count"])
	}
	if deliveries, ok := data["deliveries"].([]any); !ok || len(deliveries) != 0 {
		t.Fatalf("deliveries = %v, want an empty list", data["deliveries"])
	}
}

func TestGetDeployDeliveryNotFound(t *testing.T) {
	router := newDeliveryTestRouter(t)
	code, body := doDeliveryRequest(t, router, http.MethodGet, "/api/v1/deploy/deliveries/20261214-0001", "", "")
	if code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%v)", code, body)
	}
	if body["success"] != false {
		t.Fatalf("success = %v, want false", body["success"])
	}
}

func TestDeployDeliveryMutationsRequireTheDeployToken(t *testing.T) {
	router := newDeliveryTestRouter(t)

	if code, _ := doDeliveryRequest(t, router, http.MethodPost,
		"/api/v1/deploy/deliveries/20261214-0001/approve", "", `{"plan_digest":"sha256:x"}`); code != http.StatusUnauthorized {
		t.Fatalf("approve without token: status = %d, want 401", code)
	}
	if code, _ := doDeliveryRequest(t, router, http.MethodPost,
		"/api/v1/deploy/deliveries/20261214-0001/apply", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("apply without token: status = %d, want 401", code)
	}

	// 带令牌但缺 plan_digest：400（契约：畸形请求体或缺 plan_digest）。
	if code, body := doDeliveryRequest(t, router, http.MethodPost,
		"/api/v1/deploy/deliveries/20261214-0001/approve", "test-deploy-token", `{}`); code != http.StatusBadRequest {
		t.Fatalf("approve without plan_digest: status = %d, want 400 (body=%v)", code, body)
	}
	// 未知交付：404。
	if code, _ := doDeliveryRequest(t, router, http.MethodPost,
		"/api/v1/deploy/deliveries/20261214-0001/approve", "test-deploy-token",
		`{"plan_digest":"sha256:1111111111111111111111111111111111111111111111111111111111111111"}`); code != http.StatusNotFound {
		t.Fatalf("approve unknown delivery: status = %d, want 404", code)
	}
	if code, _ := doDeliveryRequest(t, router, http.MethodPost,
		"/api/v1/deploy/deliveries/20261214-0001/apply", "test-deploy-token", ""); code != http.StatusNotFound {
		t.Fatalf("apply unknown delivery: status = %d, want 404", code)
	}
}

func TestDeployDeliveryRoutesAre503WithoutOrchestration(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := NewRouter(&models.Config{}, nil, "test-deploy-token", nil, nil, DistributionStatus{}, nil, nil)
	cases := []struct {
		method, path, body string
	}{
		{http.MethodGet, "/api/v1/deploy/deliveries", ""},
		{http.MethodGet, "/api/v1/deploy/deliveries/20261214-0001", ""},
		{http.MethodPost, "/api/v1/deploy/deliveries/20261214-0001/approve", `{"plan_digest":"sha256:x"}`},
		{http.MethodPost, "/api/v1/deploy/deliveries/20261214-0001/apply", ""},
	}
	for _, tc := range cases {
		code, body := doDeliveryRequest(t, router, tc.method, tc.path, "test-deploy-token", tc.body)
		if code != http.StatusServiceUnavailable {
			t.Fatalf("%s %s: status = %d, want 503 (body=%v)", tc.method, tc.path, code, body)
		}
	}
}

func TestDeployDeliveryRoutesAre503WithoutADeployToken(t *testing.T) {
	gin.SetMode(gin.TestMode)
	orch, cfg, _ := buildOrchestrationEnv(t)
	router := NewRouter(cfg, orch, "", nil, nil, DistributionStatus{}, nil, nil)
	if code, body := doDeliveryRequest(t, router, http.MethodPost,
		"/api/v1/deploy/deliveries/20261214-0001/apply", "", ""); code != http.StatusServiceUnavailable {
		t.Fatalf("apply without a configured token: status = %d, want 503 (body=%v)", code, body)
	}
}
