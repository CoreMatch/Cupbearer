package server_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/distribution/signing"
)

// siteBinding 构造一个合法的 grail 站点绑定（env_manifest.sites 与
// site.binding 必须逐字一致）。
func siteBinding(id string) model.DeliverySiteBinding {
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

func grailSite(id string) model.DeliverySite {
	return model.DeliverySite{
		ServiceID:     id,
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
		Binding: siteBinding(id),
	}
}

// siteDeliveryRequest 构造 schema 2 的混合交付（服务 hrpa + 站点 portal-web）。
func siteDeliveryRequest(id string) model.SubmitDeliveryRequest {
	req := deliveryRequest(id)
	req.SchemaVersion = 2
	req.Services[0].Desired.DependsOn = nil
	site := grailSite("portal-web")
	site.Desired.DependsOn = []string{"hrpa"}
	req.Sites = []model.DeliverySite{site}
	req.EnvManifest.Sites = []model.DeliverySiteBinding{siteBinding("portal-web")}
	return req
}

// legacyManifestShape 冻结 0.5.0 的顶层清单形状（字段与顺序不得改动）：
// 用它独立序列化旧交付，证明新增 schema_version/sites 字段没有改变旧负载
// 的签名字节。
type legacyManifestShape struct {
	DeliveryID  string                    `json:"delivery_id"`
	Seq         int64                     `json:"seq"`
	Issuer      string                    `json:"issuer"`
	IssuedAt    string                    `json:"issued_at"`
	Environment string                    `json:"environment"`
	EnvManifest model.DeliveryEnvManifest `json:"env_manifest"`
	Services    []model.DeliveryService   `json:"services"`
	Migrations  []model.MigrationIntent   `json:"migrations"`
	Constraints model.DeployConstraints   `json:"constraints"`
}

// TestDeliveryLegacyBytesStable 证明旧服务交付的签名负载字节级不变：
// 不含新字段，且与冻结的旧形状序列化逐字节一致。
func TestDeliveryLegacyBytesStable(t *testing.T) {
	f := newRootFixture(t)
	req := deliveryRequest("rel-legacy-bytes")
	resp, body := doJSON(t, http.MethodPost, f.url+"/v1/deliveries", "author-tok", req)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("submit -> %d: %s", resp.StatusCode, body)
	}
	env := decodeEnvelope(t, body)
	if bytes.Contains(env.Payload, []byte("schema_version")) || bytes.Contains(env.Payload, []byte(`"sites"`)) {
		t.Fatalf("legacy payload must not carry the new fields: %s", env.Payload)
	}
	var m model.DeliveryManifest
	anchor, err := signing.DecodePublicKey(f.rootPubB64)
	if err != nil {
		t.Fatal(err)
	}
	if err := signing.VerifyEnvelope(&env, anchor, &m); err != nil {
		t.Fatal(err)
	}
	frozen := legacyManifestShape{
		DeliveryID:  m.DeliveryID,
		Seq:         m.Seq,
		Issuer:      m.Issuer,
		IssuedAt:    m.IssuedAt,
		Environment: m.Environment,
		EnvManifest: m.EnvManifest,
		Services:    m.Services,
		Migrations:  m.Migrations,
		Constraints: m.Constraints,
	}
	want, err := json.Marshal(frozen)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(env.Payload, want) {
		t.Fatalf("legacy signed bytes drifted:\n got %s\nwant %s", env.Payload, want)
	}
	// 显式 schema_version=1 仍是旧形状：接受且负载不带 sites。
	explicit := deliveryRequest("rel-legacy-explicit")
	explicit.SchemaVersion = 1
	resp, body = doJSON(t, http.MethodPost, f.url+"/v1/deliveries", "author-tok", explicit)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("explicit schema 1 must be accepted, got %d: %s", resp.StatusCode, body)
	}
	if p := decodeEnvelope(t, body).Payload; bytes.Contains(p, []byte(`"sites"`)) {
		t.Fatalf("schema 1 payload must not carry sites: %s", p)
	}
}

// TestDeliverySitesOnly 覆盖 sites-only 交付：201 → 验签 → 原样取回 →
// 摘要列出 sites → 镜像级联字节不变。
func TestDeliverySitesOnly(t *testing.T) {
	f := newRootFixture(t)
	anchor, err := signing.DecodePublicKey(f.rootPubB64)
	if err != nil {
		t.Fatal(err)
	}
	req := siteDeliveryRequest("rel-sites-only")
	req.Services = nil
	req.Sites[0].Desired.DependsOn = nil

	resp, body := doJSON(t, http.MethodPost, f.url+"/v1/deliveries", "author-tok", req)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("sites-only submit -> %d: %s", resp.StatusCode, body)
	}
	created := decodeEnvelope(t, body)
	var m model.DeliveryManifest
	if err := signing.VerifyEnvelope(&created, anchor, &m); err != nil {
		t.Fatalf("sites-only envelope must verify: %v", err)
	}
	if m.EffectiveSchemaVersion() != 2 || len(m.Services) != 0 || len(m.Sites) != 1 ||
		m.Sites[0].ServiceID != "portal-web" || m.Sites[0].Artifact == nil ||
		len(m.EnvManifest.Sites) != 1 {
		t.Fatalf("sites-only content not preserved: %+v", m)
	}

	// 取回逐字节一致（镜像路径绝不重序列化签名负载）。
	resp, body = doJSON(t, http.MethodGet, f.url+"/v1/deliveries/"+req.DeliveryID, "read-tok", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get -> %d: %s", resp.StatusCode, body)
	}
	fetched := decodeEnvelope(t, body)
	if !bytes.Equal(fetched.Payload, created.Payload) || fetched.Signature != created.Signature {
		t.Fatal("GET must return the stored envelope byte-for-byte")
	}

	// 摘要带 sites 投影。
	resp, body = doJSON(t, http.MethodGet, f.url+"/v1/deliveries", "read-tok", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list -> %d: %s", resp.StatusCode, body)
	}
	var list struct {
		Deliveries []struct {
			DeliveryID string   `json:"delivery_id"`
			Services   []string `json:"services"`
			Sites      []string `json:"sites"`
		} `json:"deliveries"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Deliveries) != 1 || len(list.Deliveries[0].Sites) != 1 || list.Deliveries[0].Sites[0] != "portal-web" {
		t.Fatalf("summary must project site ids: %+v", list)
	}

	// 镜像与下级镜像：sites-only 交付照常同步，信封字节不变。
	mirror := newDownstream(t, f, f.url, "admin-tok", "sites-mirror")
	leaf := newDownstream(t, f, mirror.url, mirror.creds.AdminToken, "sites-leaf")
	mirror.sync(t)
	rec, err := mirror.store.GetDelivery(req.DeliveryID)
	if err != nil || rec == nil {
		t.Fatalf("mirror must accept a sites-only delivery: %+v %v", rec, err)
	}
	// 镜像对外给出的签名负载必须与原站逐字节一致（磁盘记录是缩进排版，
	// 线上信封的 RawMessage 原样紧凑输出，绝不从解析结果重序列化）。
	var served model.Envelope
	if err := mirror.cl.GetJSON(t.Context(), "/v1/deliveries/"+req.DeliveryID, nil, &served); err != nil {
		t.Fatalf("mirror must serve the sites-only delivery: %v", err)
	}
	if !bytes.Equal(served.Payload, created.Payload) || served.Signature != created.Signature {
		t.Fatal("mirror must keep the signed payload bytes verbatim")
	}
	leaf.sync(t)
	if rec, err := leaf.store.GetDelivery(req.DeliveryID); err != nil || rec == nil {
		t.Fatalf("leaf must receive the cascaded sites-only delivery: %+v %v", rec, err)
	}
}

// TestDeliverySchemaAndSitesValidation 覆盖 schema 拒绝与 sites 非法形状。
func TestDeliverySchemaAndSitesValidation(t *testing.T) {
	f := newRootFixture(t)

	// 不支持的 schema 版本 → dist_delivery_schema_unsupported。
	bad := siteDeliveryRequest("rel-schema-3")
	bad.SchemaVersion = 3
	resp, body := doJSON(t, http.MethodPost, f.url+"/v1/deliveries", "author-tok", bad)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "dist_delivery_schema_unsupported") {
		t.Fatalf("schema 3 must be 400 dist_delivery_schema_unsupported, got %d: %s", resp.StatusCode, body)
	}

	// 旧形状携带 sites → dist_delivery_sites_invalid。
	legacyWithSites := siteDeliveryRequest("rel-legacy-sites")
	legacyWithSites.SchemaVersion = 0
	resp, body = doJSON(t, http.MethodPost, f.url+"/v1/deliveries", "author-tok", legacyWithSites)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "dist_delivery_sites_invalid") {
		t.Fatalf("schema 1 with sites must be 400 dist_delivery_sites_invalid, got %d: %s", resp.StatusCode, body)
	}

	cases := []struct {
		name   string
		mutate func(*model.SubmitDeliveryRequest)
	}{
		{"duplicate id across namespace", func(r *model.SubmitDeliveryRequest) {
			r.Sites[0].ServiceID = "hrpa"
			r.Sites[0].Binding.ServiceID = "hrpa"
			r.EnvManifest.Sites[0].ServiceID = "hrpa"
		}},
		{"grail site without artifact", func(r *model.SubmitDeliveryRequest) { r.Sites[0].Artifact = nil }},
		{"grail site non-static platform", func(r *model.SubmitDeliveryRequest) { r.Sites[0].Artifact.Platform = "linux-amd64" }},
		{"producer site with artifact", func(r *model.SubmitDeliveryRequest) {
			r.Sites[0].ContentSource = "producer"
			r.Sites[0].ProducerServiceID = "hrpa"
		}},
		{"producer names unknown service", func(r *model.SubmitDeliveryRequest) {
			r.Sites[0].ContentSource = "producer"
			r.Sites[0].Artifact = nil
			r.Sites[0].ProducerServiceID = "ghost"
			r.Sites[0].Binding.InstallRoot = ""
		}},
		{"missing env binding", func(r *model.SubmitDeliveryRequest) { r.EnvManifest.Sites = nil }},
		{"ambiguous env binding", func(r *model.SubmitDeliveryRequest) {
			r.EnvManifest.Sites = append(r.EnvManifest.Sites, r.EnvManifest.Sites[0])
		}},
		{"binding differs from env entry", func(r *model.SubmitDeliveryRequest) {
			r.Sites[0].Binding.PrimaryDomain = "other.example.com"
		}},
		{"unknown depends_on", func(r *model.SubmitDeliveryRequest) { r.Sites[0].Desired.DependsOn = []string{"ghost"} }},
		{"dependency cycle", func(r *model.SubmitDeliveryRequest) {
			r.Services[0].Desired.DependsOn = []string{"portal-web"}
		}},
		{"bad routing enum", func(r *model.SubmitDeliveryRequest) { r.Sites[0].Desired.Routing = "proxy" }},
		{"bad tls mode", func(r *model.SubmitDeliveryRequest) {
			r.Sites[0].Binding.TLS.Mode = "acme"
			r.EnvManifest.Sites[0].TLS.Mode = "acme"
		}},
		{"http mode with redirect_https", func(r *model.SubmitDeliveryRequest) {
			r.Sites[0].Binding.TLS.RedirectHTTPS = true
			r.EnvManifest.Sites[0].TLS.RedirectHTTPS = true
		}},
		{"external redirect target", func(r *model.SubmitDeliveryRequest) {
			r.Sites[0].Desired.Redirects = []model.DeliverySiteRedirect{{From: "/old", To: "https://evil.example.com/", Status: 301}}
		}},
		{"bad redirect status", func(r *model.SubmitDeliveryRequest) {
			r.Sites[0].Desired.Redirects = []model.DeliverySiteRedirect{{From: "/old", To: "/new", Status: 303}}
		}},
		{"bad intent", func(r *model.SubmitDeliveryRequest) {
			r.Sites[0].Binding.Intent = "destroy"
			r.EnvManifest.Sites[0].Intent = "destroy"
		}},
		{"bad manager", func(r *model.SubmitDeliveryRequest) {
			r.Sites[0].Binding.Manager = "nginx"
			r.EnvManifest.Sites[0].Manager = "nginx"
		}},
		{"grail binding without install_root", func(r *model.SubmitDeliveryRequest) {
			r.Sites[0].Binding.InstallRoot = ""
			r.EnvManifest.Sites[0].InstallRoot = ""
		}},
	}
	for _, tc := range cases {
		req := siteDeliveryRequest("rel-sites-bad")
		tc.mutate(&req)
		resp, body := doJSON(t, http.MethodPost, f.url+"/v1/deliveries", "author-tok", req)
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "dist_delivery_sites_invalid") {
			t.Fatalf("%s must be 400 dist_delivery_sites_invalid, got %d: %s", tc.name, resp.StatusCode, body)
		}
	}

	// producer 站点合法形状：指名同交付服务、无产物坐标、绑定不带独立根。
	producer := siteDeliveryRequest("rel-producer-site")
	producer.Sites[0].ContentSource = "producer"
	producer.Sites[0].ProducerServiceID = "hrpa"
	producer.Sites[0].Artifact = nil
	producer.Sites[0].GitRepo = ""
	producer.Sites[0].Commit = ""
	producer.Sites[0].Binding.InstallRoot = ""
	producer.EnvManifest.Sites[0].InstallRoot = ""
	resp, body = doJSON(t, http.MethodPost, f.url+"/v1/deliveries", "author-tok", producer)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("valid producer site must be accepted, got %d: %s", resp.StatusCode, body)
	}
}
