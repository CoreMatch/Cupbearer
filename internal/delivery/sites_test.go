package delivery

import (
	"context"
	"strings"
	"testing"

	"HA-Cupbearer/internal/distribution/model"
)

// siteTestBinding 构造合法的 grail 站点绑定。
func siteTestBinding(id string) model.DeliverySiteBinding {
	return model.DeliverySiteBinding{
		ServiceID:     id,
		Manager:       "aapanel",
		Server:        "apache",
		InstallRoot:   "/www/wwwroot/" + id,
		PrimaryDomain: id + ".example.com",
		TLS:           model.DeliverySiteTLS{Mode: "http"},
		Intent:        "present",
	}
}

// siteTestManifest 构造 schema 2 的 sites-only 交付清单。
func siteTestManifest(id string, seq int64) model.DeliveryManifest {
	m := testManifest(id, seq)
	m.Services = nil
	m.SchemaVersion = 2
	binding := siteTestBinding("portal-web")
	m.EnvManifest.Sites = []model.DeliverySiteBinding{binding}
	m.Sites = []model.DeliverySite{{
		ServiceID:     "portal-web",
		ContentSource: "grail",
		GitRepo:       "matchcore/MatchCore-Portal",
		Commit:        "c3d4e5f",
		Artifact: &model.DeliveryArtifact{
			Project:  "portal",
			Channel:  "release",
			Version:  "1.0",
			Platform: "static",
			Resource: "web-dist",
			Digest:   "sha256:" + strings.Repeat("c", 64),
			Size:     2048,
		},
		Desired: model.DeliverySiteDesired{
			Routing: "spa",
			Index:   "index.html",
			Probes:  []model.DeliverySiteProbe{{Path: "/", Status: 200, File: "index.html"}},
		},
		Binding: binding,
	}}
	return m
}

// TestSitesOnlyDeliveryIsAccepted 证明 sites-only 交付能被发现、验签并
// 落盘（旧行为拒绝无服务交付，新形状必须接受）。无站点规则命中时计划
// 如实阻断（绝不隐式授权），记录停在待批准而不是被拒绝。
func TestSitesOnlyDeliveryIsAccepted(t *testing.T) {
	f := newFixture(t)
	f.node.publish(t, siteTestManifest("20261216-sites", 1))
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	detail := f.waitState("20261216-sites", StatePendingApproval)
	if detail.PendingReasonCode != "delivery_plan_blocked" {
		t.Fatalf("sites-only delivery without a site rule must be blocked, got %q", detail.PendingReasonCode)
	}
	rec, err := f.svc.store.Load("20261216-sites")
	if err != nil || rec == nil {
		t.Fatalf("record must persist the sites-only manifest: %+v %v", rec, err)
	}
	if len(rec.Manifest.Sites) != 1 || rec.Manifest.Sites[0].ServiceID != "portal-web" ||
		rec.Manifest.EffectiveSchemaVersion() != 2 {
		t.Fatalf("sites-only manifest must be preserved: %+v", rec.Manifest)
	}
	// 发现即登记：站点绑定必须已写入站点存储。
	st, err := f.svc.sites.Load("portal-web")
	if err != nil || st == nil {
		t.Fatalf("site binding must be registered at discovery: %+v %v", st, err)
	}
	if st.PrimaryDomain != "portal-web.example.com" || st.ContentSource != "grail" || st.Desired == nil {
		t.Fatalf("registered site state must carry the signed binding: %+v", st)
	}
}

// TestSitesDeliverySchemaRejection 证明非法形状在验签后的结构核对里被
// 拒绝并留痕（绝不静默忽略）。
func TestSitesDeliverySchemaRejection(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*model.DeliveryManifest)
		want   string
	}{
		{"unsupported schema", func(m *model.DeliveryManifest) { m.SchemaVersion = 3 }, "schema_version"},
		{"sites without schema 2", func(m *model.DeliveryManifest) { m.SchemaVersion = 0 }, "schema_version 2"},
		{"no targets at all", func(m *model.DeliveryManifest) { m.Sites = nil; m.EnvManifest.Sites = nil }, "no services"},
		{"invalid site binding", func(m *model.DeliveryManifest) { m.EnvManifest.Sites = nil }, "invalid"},
	}
	for _, tc := range cases {
		f := newFixture(t)
		m := siteTestManifest("20261216-bad", 1)
		tc.mutate(&m)
		f.node.publish(t, m)
		if err := f.svc.Discover(context.Background()); err != nil {
			t.Fatalf("%s: discover: %v", tc.name, err)
		}
		detail := f.waitState("20261216-bad", StateRejected)
		if !strings.Contains(detail.PendingReason, tc.want) {
			t.Fatalf("%s: rejection reason must mention %q, got %q", tc.name, tc.want, detail.PendingReason)
		}
	}
}
