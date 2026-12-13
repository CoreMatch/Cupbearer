package server_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"HA-Cupbearer/internal/distribution/client"
	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/distribution/signing"
	"HA-Cupbearer/internal/distribution/syncer"
)

func deliveryRequest(id string) model.SubmitDeliveryRequest {
	return model.SubmitDeliveryRequest{
		DeliveryID:  id,
		IssuedAt:    "2026-12-14T00:00:00Z",
		Environment: "prod",
		EnvManifest: model.DeliveryEnvManifest{
			Path:     "deploy/env.yaml",
			Revision: "rev-1",
			Digest:   "sha256:" + strings.Repeat("a", 64),
		},
		Services: []model.DeliveryService{{
			ServiceID: "hrpa",
			GitRepo:   "CoreMatch/Armorial-Core",
			PanelName: "HRPAuth",
			Commit:    "a1b2c3d",
			Artifact: model.DeliveryArtifact{
				Project:  "armorial",
				Channel:  "release",
				Version:  "0.6",
				Platform: "linux-amd64",
				Resource: "armorial",
				Digest:   "sha256:" + strings.Repeat("b", 64),
				Size:     1024,
			},
			Desired: model.DeliveryDesiredState{
				Manager:     "tinyvisor",
				InstallRoot: "/www/wwwroot/hrpa",
				WorkDir:     "/www/wwwroot/hrpa/current",
				BinaryName:  "armorial",
				Ports:       []model.DeliveryPort{{Name: "http", Port: 8080}},
				Domains:     []string{"auth.example.com"},
				DependsOn:   []string{"mysql"},
				Health:      model.DeliveryHealth{Kind: "http", Target: "http://127.0.0.1:8080/healthz", ExpectStatus: 200},
				ConfigRefs:  []string{"deploy/.env"},
			},
		}},
		Migrations: []model.MigrationIntent{},
		Constraints: model.DeployConstraints{
			Baseline:             "prod@rev-0",
			ChangeScope:          []string{"binary"},
			RequiredCapabilities: []string{"modify", "start"},
			Verification:         []string{"health"},
			ApprovalRequired:     true,
		},
	}
}

func decodeEnvelope(t *testing.T, body []byte) model.Envelope {
	t.Helper()
	var env model.Envelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("parse envelope: %v (%s)", err, body)
	}
	return env
}

// TestDeliverySubmitRoundTrip 覆盖：提交（201）→ 根公钥验签 → 取回同一信封
// → 幂等重试 200 → 同 id 不同内容 409 → 列表倒序与游标 → 鉴权与校验。
func TestDeliverySubmitRoundTrip(t *testing.T) {
	f := newRootFixture(t)
	anchor, err := signing.DecodePublicKey(f.rootPubB64)
	if err != nil {
		t.Fatal(err)
	}

	req := deliveryRequest("rel-20261214-01")
	resp, body := doJSON(t, http.MethodPost, f.url+"/v1/deliveries", "author-tok", req)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("submit -> %d: %s", resp.StatusCode, body)
	}
	created := decodeEnvelope(t, body)
	var manifest model.DeliveryManifest
	if err := signing.VerifyEnvelope(&created, anchor, &manifest); err != nil {
		t.Fatalf("delivery envelope must verify against the pinned root key: %v", err)
	}
	if manifest.DeliveryID != req.DeliveryID || manifest.Issuer != "author" || manifest.Seq != 1 {
		t.Fatalf("origin must assign seq and issuer: %+v", manifest)
	}
	if manifest.Environment != req.Environment || manifest.IssuedAt != req.IssuedAt ||
		len(manifest.Services) != 1 || manifest.Services[0].ServiceID != "hrpa" ||
		manifest.Services[0].Artifact.Digest != req.Services[0].Artifact.Digest ||
		!manifest.Constraints.ApprovalRequired {
		t.Fatalf("submitted content not preserved: %+v", manifest)
	}

	// 取回：与提交响应必须是同一份签名信封（逐字节，不重签）。
	resp, body = doJSON(t, http.MethodGet, f.url+"/v1/deliveries/"+req.DeliveryID, "read-tok", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get delivery -> %d: %s", resp.StatusCode, body)
	}
	fetched := decodeEnvelope(t, body)
	if !bytes.Equal(fetched.Payload, created.Payload) || fetched.Signature != created.Signature {
		t.Fatal("GET must return the stored envelope unchanged")
	}
	var reread model.DeliveryManifest
	if err := signing.VerifyEnvelope(&fetched, anchor, &reread); err != nil {
		t.Fatalf("stored envelope must still verify: %v", err)
	}

	// 幂等重试：同内容 200，原样返回既有信封，不消耗新序号。
	resp, body = doJSON(t, http.MethodPost, f.url+"/v1/deliveries", "author-tok", req)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("identical retry must be 200, got %d: %s", resp.StatusCode, body)
	}
	if retry := decodeEnvelope(t, body); retry.Signature != created.Signature {
		t.Fatal("retry must return the stored envelope")
	}

	// 同一 delivery_id 不同内容：409。
	conflict := deliveryRequest(req.DeliveryID)
	conflict.Services[0].Commit = "deadbee"
	resp, body = doJSON(t, http.MethodPost, f.url+"/v1/deliveries", "author-tok", conflict)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("conflicting delivery_id must be 409, got %d: %s", resp.StatusCode, body)
	}

	// 第二条：列表按 seq 倒序，游标为最高 seq；任一发布令牌均可提交。
	second := deliveryRequest("rel-20261214-02")
	second.Services[0].Artifact.Version = "0.7"
	if resp, body := doJSON(t, http.MethodPost, f.url+"/v1/deliveries", "ci-tok", second); resp.StatusCode != http.StatusCreated {
		t.Fatalf("second submit -> %d: %s", resp.StatusCode, body)
	}
	type summary struct {
		DeliveryID string   `json:"delivery_id"`
		Seq        int64    `json:"seq"`
		Issuer     string   `json:"issuer"`
		Services   []string `json:"services"`
	}
	var list struct {
		Cursor     string    `json:"cursor"`
		Deliveries []summary `json:"deliveries"`
	}
	resp, body = doJSON(t, http.MethodGet, f.url+"/v1/deliveries", "read-tok", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list -> %d: %s", resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Deliveries) != 2 || list.Deliveries[0].DeliveryID != second.DeliveryID ||
		list.Deliveries[0].Seq != 2 || list.Deliveries[0].Issuer != "ci-bot" ||
		len(list.Deliveries[0].Services) != 1 || list.Deliveries[0].Services[0] != "hrpa" ||
		list.Cursor != "2" {
		t.Fatalf("list must be newest-first with the highest seq as cursor: %+v", list)
	}

	// since 之后没有更新：空批 + 原样回显游标。
	resp, body = doJSON(t, http.MethodGet, f.url+"/v1/deliveries?since=2", "read-tok", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list since -> %d: %s", resp.StatusCode, body)
	}
	list.Deliveries = nil
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Deliveries) != 0 || list.Cursor != "2" {
		t.Fatalf("empty batch must echo the submitted cursor: %+v", list)
	}

	// 读侧鉴权：匿名 401；未知交付 404；非法 id 400。
	if resp, _ := doJSON(t, http.MethodGet, f.url+"/v1/deliveries", "", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous list must be 401, got %d", resp.StatusCode)
	}
	if resp, _ := doJSON(t, http.MethodGet, f.url+"/v1/deliveries/"+req.DeliveryID, "", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous get must be 401, got %d", resp.StatusCode)
	}
	if resp, _ := doJSON(t, http.MethodGet, f.url+"/v1/deliveries/unknown", "read-tok", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown delivery must be 404, got %d", resp.StatusCode)
	}
	if resp, _ := doJSON(t, http.MethodGet, f.url+"/v1/deliveries/bad%20id", "read-tok", nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed delivery id must be 400, got %d", resp.StatusCode)
	}

	// 写侧鉴权：未持发布令牌 401；镜像节点 403。
	if resp, _ := doJSON(t, http.MethodPost, f.url+"/v1/deliveries", "", deliveryRequest("rel-anon")); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous submit must be 401, got %d", resp.StatusCode)
	}
	mirror := newDownstream(t, f, f.url, "admin-tok", "delivery-submit-mirror")
	if resp, _ := doJSON(t, http.MethodPost, mirror.url+"/v1/deliveries", "author-tok", deliveryRequest("rel-mirror")); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("submit on a mirror must be 403, got %d", resp.StatusCode)
	}

	// 校验：非法 delivery_id / 空 environment / 无服务 / digest 畸形 / service_id 重复。
	cases := []struct {
		name   string
		mutate func(*model.SubmitDeliveryRequest)
	}{
		{"bad id", func(r *model.SubmitDeliveryRequest) { r.DeliveryID = "bad id/../x" }},
		{"empty environment", func(r *model.SubmitDeliveryRequest) { r.Environment = "" }},
		{"no services", func(r *model.SubmitDeliveryRequest) { r.Services = nil }},
		{"malformed digest", func(r *model.SubmitDeliveryRequest) { r.Services[0].Artifact.Digest = "sha256:zz" }},
		{"malformed env manifest digest", func(r *model.SubmitDeliveryRequest) { r.EnvManifest.Digest = "sha256:zz" }},
		{"env manifest without path", func(r *model.SubmitDeliveryRequest) { r.EnvManifest.Path = "" }},
		{"env manifest without revision", func(r *model.SubmitDeliveryRequest) { r.EnvManifest.Revision = "" }},
		{"duplicate service_id", func(r *model.SubmitDeliveryRequest) {
			r.Services = append(r.Services, r.Services[0])
		}},
	}
	for _, tc := range cases {
		bad := deliveryRequest("rel-20261214-99")
		tc.mutate(&bad)
		resp, body := doJSON(t, http.MethodPost, f.url+"/v1/deliveries", "author-tok", bad)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s must be 400, got %d: %s", tc.name, resp.StatusCode, body)
		}
	}
}

// TestDeliveryMirrorSync 覆盖：镜像同步带出交付记录（跨渠道的下游也收得到）
// → 旧上游不带 deliveries 字段时同步照常成功 → 篡改的交付信封被拒收。
func TestDeliveryMirrorSync(t *testing.T) {
	f := newRootFixture(t)
	anchor, err := signing.DecodePublicKey(f.rootPubB64)
	if err != nil {
		t.Fatal(err)
	}
	mirror := newDownstream(t, f, f.url, "admin-tok", "delivery-mirror")
	leaf := newDownstream(t, f, mirror.url, mirror.creds.AdminToken, "delivery-leaf")

	req := deliveryRequest("rel-20261214-sync")
	resp, body := doJSON(t, http.MethodPost, f.url+"/v1/deliveries", "author-tok", req)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("submit -> %d: %s", resp.StatusCode, body)
	}
	created := decodeEnvelope(t, body)

	// 镜像（只登记了 release 渠道）照样拿到交付记录：交付跨渠道。
	if sum := mirror.sync(t); sum.Applied != 0 {
		t.Fatalf("delivery-only sync must not apply manifests: %+v", sum)
	}
	rec, err := mirror.store.GetDelivery(req.DeliveryID)
	if err != nil || rec == nil {
		t.Fatalf("mirror must store the synced delivery: %+v %v", rec, err)
	}
	if rec.Manifest.DeliveryID != req.DeliveryID || rec.Manifest.Issuer != "author" || rec.Manifest.Seq != 1 {
		t.Fatalf("mirror record drifted: %+v", rec.Manifest)
	}

	// 镜像对外给出的信封仍可用钉住的根公钥验签（节点身份可读交付）。
	var served model.Envelope
	if err := leaf.cl.GetJSON(t.Context(), "/v1/deliveries/"+req.DeliveryID, nil, &served); err != nil {
		t.Fatalf("mirror must serve the delivery to a registered node identity: %v", err)
	}
	var mirrored model.DeliveryManifest
	if err := signing.VerifyEnvelope(&served, anchor, &mirrored); err != nil {
		t.Fatalf("mirror must keep the origin-signed envelope verifiable: %v", err)
	}
	if mirrored.Environment != req.Environment || len(mirrored.Services) != 1 ||
		mirrored.Services[0].Artifact.Digest != req.Services[0].Artifact.Digest {
		t.Fatalf("mirrored content drifted: %+v", mirrored)
	}

	// 镜像把交付记进自己的变更日志，下级镜像同样收得到。
	leaf.sync(t)
	if rec, err := leaf.store.GetDelivery(req.DeliveryID); err != nil || rec == nil {
		t.Fatalf("leaf mirror must receive the cascaded delivery: %+v %v", rec, err)
	}

	// 二次同步不重复入库（幂等）。
	mirror.sync(t)
	recs, err := mirror.store.ListDeliveries(0, 0)
	if err != nil || len(recs) != 1 {
		t.Fatalf("resync must stay idempotent: %+v %v", recs, err)
	}

	// 旧上游不带 deliveries 字段：同步照常成功，什么都不入库。
	legacy := newDownstream(t, f, f.url, "admin-tok", "legacy-mirror")
	legacyBody, err := json.Marshal(map[string]any{
		"cursor":    "0",
		"tier":      0,
		"keyring":   f.store.Keyring(),
		"states":    f.store.States(),
		"manifests": []model.Envelope{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(legacyBody, []byte("deliveries")) {
		t.Fatal("legacy fixture must not carry the deliveries field")
	}
	legacy.cl = client.New(fakeUpstream(t, f, "legacy.test", legacyBody))
	if _, err := syncer.RunOnce(t.Context(), legacy.cfg, legacy.creds, legacy.store, legacy.cl); err != nil {
		t.Fatalf("upstream without the deliveries field must keep working: %v", err)
	}
	if recs, err := legacy.store.ListDeliveries(0, 0); err != nil || len(recs) != 0 {
		t.Fatalf("nothing should be stored without the field: %+v %v", recs, err)
	}

	// 篡改：负载被改而签名保持原样，镜像必须整体失败且不落盘。
	tamperedMirror := newDownstream(t, f, f.url, "admin-tok", "tampered-mirror")
	var forged model.DeliveryManifest
	if err := json.Unmarshal(created.Payload, &forged); err != nil {
		t.Fatal(err)
	}
	forged.Environment = "staging"
	tampered := created
	if tampered.Payload, err = json.Marshal(forged); err != nil {
		t.Fatal(err)
	}
	tamperedBody, err := json.Marshal(model.SyncChanges{
		Cursor:     "1",
		Tier:       0,
		Keyring:    f.store.Keyring(),
		States:     f.store.States(),
		Manifests:  []model.Envelope{},
		Deliveries: []model.Envelope{tampered},
	})
	if err != nil {
		t.Fatal(err)
	}
	tamperedMirror.cl = client.New(fakeUpstream(t, f, "tampered.test", tamperedBody))
	if _, err := syncer.RunOnce(t.Context(), tamperedMirror.cfg, tamperedMirror.creds, tamperedMirror.store, tamperedMirror.cl); err == nil ||
		!strings.Contains(err.Error(), "delivery signature") {
		t.Fatalf("tampered delivery envelope must fail sync, got %v", err)
	}
	if rec, err := tamperedMirror.store.GetDelivery(req.DeliveryID); err != nil || rec != nil {
		t.Fatalf("tampered delivery must not be stored: %+v %v", rec, err)
	}
}

// fakeUpstream 在测试网络里注册一个只服务 /v1/sync/changes 的上游。
func fakeUpstream(t *testing.T, f *rootFixture, host string, body []byte) string {
	t.Helper()
	f.network[host] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/sync/changes" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(body)
	})
	return "http://" + host
}
