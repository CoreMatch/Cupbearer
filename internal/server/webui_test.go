package server

// 面板监督状态端点的结构化接线测试：GetWebUIStatus 在既有信封与 data
// 字段之外透传 webuimanager 的 panel_* 稳定码（message_code/
// message_params 伴生字段）；未实现伴生接口的源与未装配时回退旧形状。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"HA-Cupbearer/internal/models"

	"github.com/gin-gonic/gin"
)

// detailSource 是带结构化面板细节的监督源（webUIAdapter 的测试替身）。
type detailSource struct{}

func (detailSource) Status(ctx context.Context) WebUIStatus {
	v, _ := detailSource{}.StatusDetail(ctx)
	return v
}

func (detailSource) StatusDetail(ctx context.Context) (WebUIStatus, *models.Message) {
	detail := models.Msg("panel_ports_occupied", "端口被占用，无法拉起面板", map[string]any{"listen": "127.0.0.1:28080"})
	return WebUIStatus{
		Mode: "unavailable", Address: "127.0.0.1:28080", PID: 4242,
		Healthy: ptrTrue(), BinaryPath: "/opt/cupbearer-webui", Detail: detail.Text,
	}, detail.Ref()
}

// plainSource 只实现旧接口（WebUIStatusSource），不带伴生。
type plainSource struct{}

func (plainSource) Status(ctx context.Context) WebUIStatus {
	return WebUIStatus{Mode: "managed", Detail: "受管子进程（配置自动生成，凭据服务端持有）"}
}

func ptrTrue() *bool { v := true; return &v }

func getWebUI(t *testing.T, webui WebUIStatusSource) map[string]any {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := NewRouter(&models.Config{}, nil, "", nil, webui, DistributionStatus{}, nil, nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/deploy/webui", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v body=%s", err, w.Body.String())
	}
	return out
}

func TestGetWebUIStatusPanelCodeCompanion(t *testing.T) {
	out := getWebUI(t, detailSource{})
	if out["success"] != true || out["code"] != "bootstrap_webui_status_ok" || out["message"] != "webui status" {
		t.Fatalf("既有信封字段必须逐字保留: %v", out)
	}
	if out["message_code"] != "panel_ports_occupied" {
		t.Fatalf("message_code = %v, want panel_ports_occupied (%v)", out["message_code"], out)
	}
	params, ok := out["message_params"].(map[string]any)
	if !ok || params["listen"] != "127.0.0.1:28080" {
		t.Fatalf("message_params = %v, want listen param", out["message_params"])
	}
	data, ok := out["data"].(map[string]any)
	if !ok {
		t.Fatalf("data missing: %v", out)
	}
	for key, want := range map[string]any{
		"mode": "unavailable", "address": "127.0.0.1:28080", "pid": float64(4242),
		"healthy": true, "binary_path": "/opt/cupbearer-webui",
		"detail": "端口被占用，无法拉起面板",
	} {
		if data[key] != want {
			t.Errorf("data.%s = %v, want %v", key, data[key], want)
		}
	}
}

func TestGetWebUIStatusFallbackShapes(t *testing.T) {
	// 源未实现伴生接口：与旧 GetWebUI 形状逐字一致，无 message_code。
	out := getWebUI(t, plainSource{})
	if out["code"] != "bootstrap_webui_status_ok" || out["message_code"] != nil {
		t.Fatalf("plain source must keep the legacy envelope: %v", out)
	}
	data := out["data"].(map[string]any)
	if data["mode"] != "managed" || data["detail"] != "受管子进程（配置自动生成，凭据服务端持有）" {
		t.Fatalf("既有 data 字段必须逐字保留: %v", data)
	}

	// 未装配监督源：保持 bootstrap_webui_not_wired 既有形状。
	out = getWebUI(t, nil)
	if out["code"] != "bootstrap_webui_not_wired" || out["message_code"] != nil {
		t.Fatalf("unwired source must keep the legacy envelope: %v", out)
	}
	if data := out["data"].(map[string]any); data["mode"] != "disabled" {
		t.Fatalf("unwired data = %v", data)
	}
}
