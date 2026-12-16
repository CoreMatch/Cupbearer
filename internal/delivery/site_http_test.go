package delivery

// 站点 HTTP 面（site_http.go）的最小行为测试：
//   - adopt/retire 只派生计划，绝不改面板；
//   - 批准严格绑定 plan_digest；
//   - apply 走真执行器直至 healthy；
//   - 证书 PEM 只经 stdin，绝不落盘。

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"HA-Cupbearer/internal/config"
	"HA-Cupbearer/internal/models"
)

// newSiteHTTPService 构造带站点规则（全放行）与面板替身的站点服务。
func newSiteHTTPService(t *testing.T, panel *applyPanel) (*Service, string) {
	t.Helper()
	dir := t.TempDir()
	plugin := filepath.Join(dir, "ha_service_guard")
	if err := os.MkdirAll(plugin, 0o755); err != nil {
		t.Fatal(err)
	}
	py := filepath.Join(dir, "python")
	for _, path := range []string{py, filepath.Join(plugin, "cli.py")} {
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(plugin, "config.json"), []byte(`{"secret":"test-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	svc, err := New(Options{
		Config: models.DeliveryConfig{
			StateDir: filepath.Join(dir, "deliveries"),
			SiteRules: []models.SiteRule{
				{Name: "allow-all", Decision: RuleAutoApply},
			},
		},
		Credentials: &config.Credentials{GrailReadToken: "read-token"},
		Engine:      newFakeEngine(dir),
		PanelGuard:  models.PanelGuardConfig{Enabled: true, PythonBin: py, PluginDir: plugin},
		SiteRunner:  panel.runner(),
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	return svc, dir
}

// registerTestSite 直接登记一份站点托管状态（模拟签名交付登记）。
func registerTestSite(t *testing.T, svc *Service, dir, siteID string, owned bool) *SiteState {
	t.Helper()
	st := &SiteState{
		SiteID: siteID, Manager: "aapanel", Server: "apache", ContentSource: "grail",
		Ownership: "pending", State: "pending",
		InstallRoot:   filepath.Join(dir, "www", siteID),
		PrimaryDomain: siteID + ".example.test",
		TLSMode:       "http",
		Desired: &SiteDesired{
			Routing: "static", Index: "index.html",
			Probes: []SiteProbeView{{Path: "/", Status: 200, File: "index.html"}},
			TLS:    SiteTLSIntent{Mode: "http"},
			Intent: "present",
		},
	}
	if owned {
		st.Ownership = "owned"
		st.PanelID = 7
		st.ServedRoot = filepath.Join(dir, "www", siteID, "current")
	}
	if err := svc.sites.Save(st); err != nil {
		t.Fatal(err)
	}
	return st
}

// TestSiteAdoptDerivesPlanWithoutPanelWrites 证明 adopt 只做只读比较并
// 落一份待批准计划：面板替身没有被调用过任何变更操作。
func TestSiteAdoptDerivesPlanWithoutPanelWrites(t *testing.T) {
	panel := &applyPanel{}
	svc, dir := newSiteHTTPService(t, panel)
	registerTestSite(t, svc, dir, "portal", false)

	detail, err := svc.Adopt(context.Background(), "portal", SiteAdoptInput{PanelID: 7})
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if panel.created {
		t.Fatal("adopt must never touch the panel")
	}
	if detail.Plan == nil || len(detail.Plan.Steps) == 0 {
		t.Fatalf("adopt must derive a plan: %+v", detail.Plan)
	}
	if detail.PlanOrigin != "adopt" {
		t.Fatalf("plan origin = %q, want adopt", detail.PlanOrigin)
	}
	if !detail.Approval.Required || detail.Approval.Approved {
		t.Fatalf("adopted plan must wait for operator approval: %+v", detail.Approval)
	}

	// 批准严格绑定 plan_digest：错误摘要 409（ErrPlanChanged 携带当前摘要）。
	_, err = svc.ApproveSite("portal", "sha256:wrong", "op")
	var changed *ErrPlanChanged
	if !errors.As(err, &changed) || changed.Current != detail.Plan.PlanDigest {
		t.Fatalf("approve with wrong digest must fail with ErrPlanChanged, got %v", err)
	}
	approved, err := svc.ApproveSite("portal", detail.Plan.PlanDigest, "op")
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if !approved.Approval.Approved || approved.Approval.PlanDigest != detail.Plan.PlanDigest {
		t.Fatalf("approval not bound to the approved plan: %+v", approved.Approval)
	}
}

// TestSiteApplyRunsAdoptionToHealthy 证明批准后的收养计划经真执行器跑完：
// 所有权成立、终验通过、计划清空。
func TestSiteApplyRunsAdoptionToHealthy(t *testing.T) {
	panel := &applyPanel{}
	svc, dir := newSiteHTTPService(t, panel)
	registerTestSite(t, svc, dir, "portal", false)

	detail, err := svc.Adopt(context.Background(), "portal", SiteAdoptInput{PanelID: 7})
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if _, err := svc.ApproveSite("portal", detail.Plan.PlanDigest, "op"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	// 收养的前提是站点本就在服务既有内容：预置 current/index.html。
	current := filepath.Join(dir, "www", "portal", "current")
	if err := os.MkdirAll(current, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(current, "index.html"), []byte("<h1>adopted</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	exec, err := svc.ApplySite(context.Background(), "portal", "127.0.0.1")
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if exec.State != "running" {
		t.Fatalf("apply must return a running record, got %+v", exec)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st, err := svc.siteState("portal")
		if err != nil {
			t.Fatal(err)
		}
		if len(st.Executions) > 0 && st.Executions[len(st.Executions)-1].State != "running" {
			if st.Executions[len(st.Executions)-1].State != "done" {
				t.Fatalf("site apply failed: %+v", st.Executions[len(st.Executions)-1])
			}
			if st.Ownership != "owned" || st.State != "healthy" {
				t.Fatalf("adopted site must be owned and healthy: %+v", st)
			}
			if st.Plan != nil {
				t.Fatal("applied plan must be cleared")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("site apply never finished")
}

// TestSiteRetireRequiresOwnership 证明未托管站点不能退役（fail-closed）。
func TestSiteRetireRequiresOwnership(t *testing.T) {
	panel := &applyPanel{}
	svc, dir := newSiteHTTPService(t, panel)
	registerTestSite(t, svc, dir, "portal", false)

	_, err := svc.Retire(context.Background(), "portal", SiteAdoptInput{PanelID: 7})
	var refused *ErrRefused
	if !errors.As(err, &refused) || refused.Code != "site_removal_unsafe" {
		t.Fatalf("retiring an unowned site must be refused with site_removal_unsafe, got %v", err)
	}
}

// TestSiteCertificateKeepsPEMOffDisk 证明证书 PEM 只经 stdin 到插件：
// 安装成功后状态目录里不存在任何携带私钥字节的文件，只留公开元数据。
func TestSiteCertificateKeepsPEMOffDisk(t *testing.T) {
	panel := &applyPanel{}
	svc, dir := newSiteHTTPService(t, panel)
	registerTestSite(t, svc, dir, "portal", true)

	const certPEM = "-----BEGIN CERTIFICATE-----\nMIIBfake\n-----END CERTIFICATE-----\n"
	const keyPEM = "-----BEGIN PRIVATE KEY-----\nMIIEsupersecret\n-----END PRIVATE KEY-----\n"
	detail, err := svc.InstallCertificate(context.Background(), "portal", certPEM, keyPEM, true)
	if err != nil {
		t.Fatalf("install certificate: %v", err)
	}
	if panel.certCalls != 1 {
		t.Fatalf("plugin cert call count = %d, want 1", panel.certCalls)
	}
	if detail.TLS.Fingerprint != "ab12cd34" || !detail.TLS.RedirectHTTPS || detail.TLS.Mode != "uploaded" {
		t.Fatalf("public TLS metadata must be projected: %+v", detail.TLS)
	}
	if detail.TLS.NotAfter == nil {
		t.Fatal("certificate dates must be parsed when present")
	}
	if err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if strings.Contains(string(raw), "supersecret") {
			t.Errorf("private key material leaked to disk: %s", path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
