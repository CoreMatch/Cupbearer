package manifest

import (
	"strings"
	"testing"
)

// producerSiteManifest 在合法服务清单上叠加 producer 静态站点声明。
const producerSiteManifest = `
manifest_version: 1
project: svc-a
display_name: Service A
group: core
service_version: "1.2.0"
facts:
  ports:
    - { name: http, port: 2778, exposure: public }
  health:
    http: { port_name: http, path: /health, expect_status: 200, timeout_seconds: 3, interval_seconds: 1, retries: 5 }
  migration: { mode: auto_on_startup }
  data_dirs: [data]
  static_assets: dist
  static_site:
    service_id: portal-web
    content_source: producer
    routing: spa
    index: index.html
    probes:
      - { path: /, status: 200, file: index.html }
baremetal:
  process:
    manager: tinyvisor
    tinyvisor: { restart_policy: unless-stopped, auto_start: true }
  install: { root: /opt/svc-a, layout: releases, binary_name: svc-a, keep_releases: 3 }
  artifact:
    source: local_path
    local_path: /tmp/svc-a-linux-amd64
`

const staticSiteKindManifest = `
manifest_version: 1
kind: static_site
project: portal-web
group: web
service_version: "1.0.0"
facts:
  static_site:
    service_id: portal-web
    content_source: grail
    routing: static
    index: index.html
    probes:
      - { path: /, status: 200, file: index.html }
`

func hasErrorCode(rep *Report, code string) bool {
	for _, m := range rep.ErrorMessages {
		if m.Code == code {
			return true
		}
	}
	return false
}

// TestStaticSiteFactsParsed 证明 producer 声明被完整解析（字段名与 Grail
// 侧一致），且裸 static_assets 不产生站点事实。
func TestStaticSiteFactsParsed(t *testing.T) {
	rep := validateSingleManifestYAML(t, producerSiteManifest)
	if !rep.OK() {
		t.Fatalf("producer static_site manifest must validate: %v", rep.Errors)
	}
	var m *Manifest
	for _, cand := range rep.Manifests {
		if cand.Project == "svc-a" {
			m = cand
		}
	}
	if m == nil || m.Facts.StaticSite == nil {
		t.Fatal("facts.static_site must be parsed")
	}
	ss := m.Facts.StaticSite
	if ss.ServiceID != "portal-web" || ss.ContentSource != "producer" ||
		ss.Routing != "spa" || ss.Index != "index.html" || len(ss.Probes) != 1 ||
		ss.Probes[0].Path != "/" || ss.Probes[0].Status != 200 || ss.Probes[0].File != "index.html" {
		t.Fatalf("static_site facts not preserved: %+v", ss)
	}
	if m.Facts.StaticAssets != "dist" {
		t.Fatalf("static_assets must be preserved: %q", m.Facts.StaticAssets)
	}

	// 裸 static_assets：合法但不产生站点。
	bare := strings.Replace(producerSiteManifest, `  static_site:
    service_id: portal-web
    content_source: producer
    routing: spa
    index: index.html
    probes:
      - { path: /, status: 200, file: index.html }
`, "", 1)
	rep = validateSingleManifestYAML(t, bare)
	if !rep.OK() {
		t.Fatalf("bare static_assets must stay valid: %v", rep.Errors)
	}
	for _, cand := range rep.Manifests {
		if cand.Project == "svc-a" && cand.Facts.StaticSite != nil {
			t.Fatal("bare static_assets must not produce site facts")
		}
	}
}

// TestStaticSiteKindManifest 证明 kind=static_site 条目被接受且只登记。
func TestStaticSiteKindManifest(t *testing.T) {
	rep := validateSingleManifestYAML(t, staticSiteKindManifest)
	if !rep.OK() {
		t.Fatalf("static_site kind manifest must validate: %v", rep.Errors)
	}
	for _, m := range rep.Manifests {
		if m.Project == "portal-web" {
			if !m.IsStaticSite() || m.Facts.StaticSite == nil || m.Facts.StaticSite.ContentSource != "grail" {
				t.Fatalf("static_site entry must carry grail site facts: %+v", m)
			}
			return
		}
	}
	t.Fatal("portal-web manifest missing")
}

// TestStaticSiteFactsRejections 覆盖非法声明（形状与 Grail 侧规则对齐）。
func TestStaticSiteFactsRejections(t *testing.T) {
	cases := []struct {
		name    string
		content string
		code    string
	}{
		{"service facts must be producer", strings.Replace(producerSiteManifest, "content_source: producer", "content_source: grail", 1), "validate_static_site_content_source"},
		{"missing probes", strings.Replace(producerSiteManifest, `    probes:
      - { path: /, status: 200, file: index.html }
`, "", 1), "validate_static_site_probes_required"},
		{"bad routing", strings.Replace(producerSiteManifest, "routing: spa", "routing: proxy", 1), "validate_static_site_routing"},
		{"missing service_id", strings.Replace(producerSiteManifest, "    service_id: portal-web\n", "", 1), "validate_static_site_service_id"},
		{"missing static_assets", strings.Replace(producerSiteManifest, "  static_assets: dist\n", "", 1), "validate_static_site_assets_required"},
		{"absolute static_assets", strings.Replace(producerSiteManifest, "static_assets: dist", "static_assets: /var/www/dist", 1), "validate_static_site_assets_absolute"},
		{"bad probe status", strings.Replace(producerSiteManifest, "status: 200, file", "status: 999, file", 1), "validate_static_site_probe_status"},
		{"probe path not local", strings.Replace(producerSiteManifest, "path: /, status", "path: index.html, status", 1), "validate_static_site_probe_path"},
		{"static_site kind without facts", strings.Replace(staticSiteKindManifest, `  static_site:
    service_id: portal-web
    content_source: grail
    routing: static
    index: index.html
    probes:
      - { path: /, status: 200, file: index.html }
`, "", 1), "validate_static_site_facts_required"},
	}
	for _, tc := range cases {
		rep := validateSingleManifestYAML(t, tc.content)
		if rep.OK() || !hasErrorCode(rep, tc.code) {
			t.Fatalf("%s must fail with %s, got errors=%v codes=%v", tc.name, tc.code, rep.Errors, rep.ErrorMessages)
		}
	}
}
