package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"HA-Cupbearer/internal/distribution/model"
)

// 运维错误信封的伴生字段（i18n）：既有 success/code/message 内容不变，
// message_code/message_params 为新增。
func TestOperatorErrorEnvelopeMessageCode(t *testing.T) {
	f := newRootFixture(t)
	router := gin.New()
	router.GET("/artifacts", f.srv.ListArtifacts)

	req := httptest.NewRequest(http.MethodGet, "/artifacts?project=demo&channel=nope&cursor=1", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["success"] != false || body["code"] != "invalid_request" {
		t.Fatalf("existing envelope fields changed: %v", body)
	}
	if body["message"] != "valid project and channel are required" {
		t.Fatalf("message drifted: %v", body["message"])
	}
	if body["message_code"] != "dist_artifact_query_required" {
		t.Fatalf("missing message_code: %v", body)
	}
	params, ok := body["message_params"].(map[string]any)
	if !ok || params["channel"] != "nope" {
		t.Fatalf("message_params wrong: %v", body["message_params"])
	}
}

// 非运维面的错误此前只有 {"error": msg}；现在附带顶层 code/params，
// error 原文逐字不变。
func TestNodeErrorEnvelopeCarriesCode(t *testing.T) {
	f := newRootFixture(t)
	resp, raw := doJSON(t, http.MethodGet, f.url+"/v1/projects/demo/channels/nope/versions", "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", resp.StatusCode, raw)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if body["error"] != "unknown channel" {
		t.Fatalf("error text drifted: %v", body["error"])
	}
	if body["code"] != "dist_unknown_channel" {
		t.Fatalf("missing code: %v", body)
	}
	if params, ok := body["params"].(map[string]any); !ok || params["channel"] != "nope" {
		t.Fatalf("params wrong: %v", body["params"])
	}
}

// 运维成功信封同样带 message_code，既有 message/data 不变。
func TestOperatorSuccessEnvelopeMessageCode(t *testing.T) {
	f := newRootFixture(t)
	registerProject(t, f, "coded")
	d := uploadBlob(t, f, "author-tok", []byte("coded payload"))
	if resp, body := publish(t, f, "author-tok", "coded", "release", "1", d, int64(len("coded payload")), model.Provenance{}); resp.StatusCode != http.StatusOK {
		t.Fatalf("publish -> %d: %s", resp.StatusCode, body)
	}

	router := gin.New()
	router.GET("/artifacts", f.srv.ListArtifacts)
	req := httptest.NewRequest(http.MethodGet, "/artifacts", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list projects -> %d: %s", rec.Code, rec.Body)
	}
	var out struct {
		Success     bool           `json:"success"`
		Message     string         `json:"message"`
		MessageCode string         `json:"message_code"`
		Data        map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !out.Success || out.Message != "distribution projects listed" || out.MessageCode != "dist_projects_listed" {
		t.Fatalf("success envelope wrong: %s", rec.Body)
	}

	// 带 project+channel 的目录查询走 dist_artifacts_listed。
	req = httptest.NewRequest(http.MethodGet, "/artifacts?project=coded&channel=release", nil)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.MessageCode != "dist_artifacts_listed" {
		t.Fatalf("artifact list message_code = %q, want dist_artifacts_listed: %s", out.MessageCode, rec.Body)
	}
	params, ok := out.Data["next_cursor"].(string)
	_ = params
	if !ok {
		t.Fatalf("data shape drifted: %v", out.Data)
	}
}

// 维护动作成功信封带 dist_artifact_state_updated。
func TestArtifactStateUpdateMessageCode(t *testing.T) {
	f := newRootFixture(t)
	registerProject(t, f, "coded")
	d := uploadBlob(t, f, "author-tok", []byte("coded payload"))
	if resp, body := publish(t, f, "author-tok", "coded", "release", "1", d, int64(len("coded payload")), model.Provenance{}); resp.StatusCode != http.StatusOK {
		t.Fatalf("publish -> %d: %s", resp.StatusCode, body)
	}

	router := gin.New()
	// ChangeArtifactState 走运维面（operatorRequest 在处理器内设置）。
	router.POST("/artifacts/:project/:channel/:version/:action", f.srv.ChangeArtifactState)
	req := httptest.NewRequest(http.MethodPost, "/artifacts/coded/release/1/yank", nil)
	req.Header.Set("Authorization", "Bearer admin-tok")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("yank -> %d: %s", rec.Code, rec.Body)
	}
	var out struct {
		Success     bool   `json:"success"`
		Message     string `json:"message"`
		MessageCode string `json:"message_code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !out.Success || out.Message != "artifact state updated" || out.MessageCode != "dist_artifact_state_updated" {
		t.Fatalf("maintenance success envelope wrong: %s", rec.Body)
	}
}
