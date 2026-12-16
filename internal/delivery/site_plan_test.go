package delivery

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"HA-Cupbearer/internal/config"
	"HA-Cupbearer/internal/distribution/signing"
	"HA-Cupbearer/internal/manifest"
	"HA-Cupbearer/internal/models"
	"HA-Cupbearer/internal/orchestrator"
	"HA-Cupbearer/internal/panelguard"
	"net/http/httptest"
)

// fakeSitePanel 是站点插件的测试替身：ping 报能力，site-inspect 报事实。
type fakeSitePanel struct {
	inspect map[string]map[string]any
	ops     []string
}

func (p *fakeSitePanel) runner(t *testing.T, dir string) panelguard.SiteRunner {
	t.Helper()
	py := filepath.Join(dir, "python")
	plugin := filepath.Join(dir, "ha_service_guard")
	if err := os.MkdirAll(plugin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{py, filepath.Join(plugin, "cli.py")} {
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg, _ := json.Marshal(map[string]any{"secret": "test-secret"})
	if err := os.WriteFile(filepath.Join(plugin, "config.json"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	envelope := func(data map[string]any) []byte {
		raw, _ := json.Marshal(map[string]any{"status": true, "msg": "", "data": data})
		return raw
	}
	return func(_ context.Context, name string, args []string, stdin []byte) ([]byte, []byte, error) {
		if name != py {
			return nil, nil, fmt.Errorf("unexpected interpreter %q", name)
		}
		if len(args) >= 4 && args[3] == "ping" {
			actions := map[string]any{}
			for _, op := range []string{"site-inspect", "site-create", "site-bind", "site-configure", "site-cert", "site-verify", "site-restore", "site-remove"} {
				actions[op] = map[string]any{"enabled": true}
			}
			return envelope(map[string]any{"site_capabilities": map[string]any{
				"schema_version": 1, "server": "apache", "actions": actions,
			}}), nil, nil
		}
		if len(args) < 6 {
			return nil, nil, fmt.Errorf("unexpected argv %v", args)
		}
		op := args[5]
		p.ops = append(p.ops, op)
		var body map[string]any
		if err := json.Unmarshal(stdin, &body); err != nil {
			return nil, nil, err
		}
		switch op {
		case "site-inspect":
			id, _ := body["site_id"].(string)
			data, ok := p.inspect[id]
			if !ok {
				data = map[string]any{
					"site_id": id, "registered": false, "record": nil, "retired": nil,
					"pending_intent": nil, "blocked": nil, "panel": nil, "vhosts": []any{},
					"unmanaged_conflicts": []string{}, "owned_block": false,
				}
			}
			return envelope(data), nil, nil
		default:
			return nil, nil, fmt.Errorf("unexpected site op %q in plan test", op)
		}
	}
}

// newSiteFixture 构造带站点插件替身与站点规则的交付服务。
func newSiteFixture(t *testing.T, siteRules []models.SiteRule, panel *fakeSitePanel) *fixture {
	t.Helper()
	node := newFakeNode(t)
	srv := httptest.NewServer(node.handler())
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	engine := newFakeEngine(dir)
	engine.views = []orchestrator.ProjectView{serviceView("svc-a", "tinyvisor")}
	svc, err := New(Options{
		Config: models.DeliveryConfig{
			UpstreamBaseURL:     srv.URL,
			PollIntervalSeconds: 3600,
			StateDir:            dir + "/deliveries",
			SiteRules:           siteRules,
		},
		Credentials: &config.Credentials{
			GrailRootPublicKey: signing.EncodeKey(node.rootPub),
			GrailReadToken:     "read-token",
		},
		Engine: engine,
		ResolveArtifact: func(_ context.Context, _ *manifest.Manifest, _ *config.Credentials) (ResolvedArtifact, error) {
			return ResolvedArtifact{
				Digest:   "sha256:" + strings.Repeat("c", 64),
				Resource: "web-dist", Size: 2048, Version: "1.0", Channel: "release",
			}, nil
		},
		PanelGuard: models.PanelGuardConfig{
			Enabled: true, PythonBin: filepath.Join(dir, "python"),
			PluginDir: filepath.Join(dir, "ha_service_guard"),
		},
		SiteRunner: panel.runner(t, dir),
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	return &fixture{t: t, node: node, server: srv, engine: engine, svc: svc, dir: dir}
}

func siteApplyRule() models.SiteRule {
	return models.SiteRule{Name: "sites-apply", Manager: "aapanel", Server: "apache", Intent: "present", ContentSource: "grail", Decision: RulePreviewPendingApproval}
}

// TestSitePlanGrailSteps 证明 grail 站点推导出确定性有序步骤：核对→创建→
// 暂存→激活→绑定→配置→终验，且同一输入摘要恒等。
func TestSitePlanGrailSteps(t *testing.T) {
	panel := &fakeSitePanel{inspect: map[string]map[string]any{}}
	f := newSiteFixture(t, []models.SiteRule{siteApplyRule()}, panel)
	m := siteTestManifest("20261216-plan", 1)
	m.Sites[0].Binding.Aliases = []string{"www.portal-web.example.com"}
	m.EnvManifest.Sites[0].Aliases = []string{"www.portal-web.example.com"}
	f.node.publish(t, m)
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	f.waitState("20261216-plan", StatePendingApproval)
	rec, _ := f.svc.store.Load("20261216-plan")
	if rec.Plan == nil || len(rec.Plan.Steps) == 0 {
		t.Fatalf("plan must be derived: %+v", rec)
	}
	var names, actions []string
	for _, step := range rec.Plan.Steps {
		if step.Site == nil {
			continue // 全局核对步骤（能力等）不属于站点切片
		}
		names = append(names, step.Name)
		actions = append(actions, step.Action)
	}
	want := []string{"site_inspect", "site_create", "site_stage", "site_activate", "site_bind", "site_configure", "site_verify"}
	if strings.Join(actions, ",") != strings.Join(want, ",") {
		t.Fatalf("step order mismatch:\n got %v\nwant %v (names %v)", actions, want, names)
	}
	if len(rec.Plan.Blockers) != 0 {
		t.Fatalf("plan must not block: %v", rec.Plan.Blockers)
	}
	// 同一输入重新推导：摘要恒等。
	baseline, _ := f.svc.baselineSnapshot()
	again, err := f.svc.derivePlan(context.Background(), rec, baseline)
	if err != nil {
		t.Fatalf("re-derive: %v", err)
	}
	if again.PlanDigest != rec.Plan.PlanDigest {
		t.Fatalf("plan digest must be deterministic: %s vs %s", again.PlanDigest, rec.Plan.PlanDigest)
	}
	// 观察事实漂移（面板域名变化）必须改变摘要。
	panel.inspect["portal-web"] = map[string]any{
		"site_id": "portal-web", "registered": true,
		"record": map[string]any{"site_id": "portal-web", "panel_id": 7, "panel_name": "portal-web.example.com", "root": "/www/wwwroot/portal-web/current"},
		"panel":  map[string]any{"panel_id": 7, "panel_name": "portal-web.example.com", "docroot": "/www/wwwroot/portal-web/current", "domains": []string{"portal-web.example.com", "stale.example.com"}},
		"vhosts": []any{}, "unmanaged_conflicts": []string{},
	}
	drifted, err := f.svc.derivePlan(context.Background(), rec, baseline)
	if err != nil {
		t.Fatalf("drift derive: %v", err)
	}
	if drifted.PlanDigest == rec.Plan.PlanDigest {
		t.Fatalf("observed drift must change the plan digest")
	}
}

// TestSitePlanForeignOwnershipBlocks 证明面板已有条目而本实例无所有权时
// 部署被阻断（必须走显式 adopt，批准不能覆盖）。
func TestSitePlanForeignOwnershipBlocks(t *testing.T) {
	panel := &fakeSitePanel{inspect: map[string]map[string]any{
		"portal-web": {
			"site_id": "portal-web", "registered": true,
			"record": map[string]any{"site_id": "portal-web", "panel_id": 9, "panel_name": "portal-web.example.com", "root": "/www/wwwroot/portal-web/current"},
			"panel":  map[string]any{"panel_id": 9, "panel_name": "portal-web.example.com", "docroot": "/www/wwwroot/portal-web/current", "domains": []string{"portal-web.example.com"}},
			"vhosts": []any{}, "unmanaged_conflicts": []string{},
		},
	}}
	f := newSiteFixture(t, []models.SiteRule{siteApplyRule()}, panel)
	f.node.publish(t, siteTestManifest("20261216-foreign", 1))
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	detail := f.waitState("20261216-foreign", StatePendingApproval)
	if detail.PendingReasonCode != "delivery_plan_blocked" {
		t.Fatalf("foreign ownership must block, got %q", detail.PendingReasonCode)
	}
	found := false
	for _, step := range detail.Plan.Steps {
		if step.DetailCode == "site_ownership_conflict" {
			found = true
		}
	}
	if !found {
		t.Fatalf("plan must carry a site_ownership_conflict blocker: %+v", detail.Plan.Steps)
	}
}

// TestSitePolicyNoMatchBlocks 证明配置了插件但无站点规则命中时，计划带
// site_policy_denied 阻断（fail-closed，绝不隐式授权）。
func TestSitePolicyNoMatchBlocks(t *testing.T) {
	panel := &fakeSitePanel{inspect: map[string]map[string]any{}}
	f := newSiteFixture(t, nil, panel)
	f.node.publish(t, siteTestManifest("20261216-norule", 1))
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	detail := f.waitState("20261216-norule", StatePendingApproval)
	found := false
	for _, step := range detail.Plan.Steps {
		if step.DetailCode == "site_policy_denied" {
			found = true
		}
	}
	if !found {
		t.Fatalf("plan must carry a site_policy_denied blocker: %+v", detail.Plan.Steps)
	}
}

// TestSiteRetireRequiresHumanApproval 证明即使站点规则 auto-apply，退役
// 意图仍强制人工批准。
func TestSiteRetireRequiresHumanApproval(t *testing.T) {
	panel := &fakeSitePanel{inspect: map[string]map[string]any{
		"portal-web": {
			"site_id": "portal-web", "registered": true,
			"record": map[string]any{"site_id": "portal-web", "panel_id": 9, "panel_name": "portal-web.example.com", "root": "/www/wwwroot/portal-web/current"},
			"panel":  map[string]any{"panel_id": 9, "panel_name": "portal-web.example.com", "docroot": "/www/wwwroot/portal-web/current", "domains": []string{"portal-web.example.com"}},
			"vhosts": []any{}, "unmanaged_conflicts": []string{},
		},
	}}
	rule := siteApplyRule()
	rule.Intent = "retire"
	f := newSiteFixture(t, []models.SiteRule{rule}, panel)
	// 先登记所有权（模拟本实例创建的站点）。
	if err := f.svc.sites.Save(&SiteState{
		SiteID: "portal-web", Ownership: "owned", PanelID: 9,
		PrimaryDomain: "portal-web.example.com", InstallRoot: "/www/wwwroot/portal-web",
		Manager: "aapanel", Server: "apache", ContentSource: "grail",
	}); err != nil {
		t.Fatal(err)
	}
	m := siteTestManifest("20261216-retire", 1)
	m.Sites[0].Binding.Intent = "retire"
	m.EnvManifest.Sites[0].Intent = "retire"
	f.node.publish(t, m)
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	detail := f.waitState("20261216-retire", StatePendingApproval)
	if !detail.Approval.Required || detail.Approval.Approved {
		t.Fatalf("retire must require a human approval: %+v", detail.Approval)
	}
}
