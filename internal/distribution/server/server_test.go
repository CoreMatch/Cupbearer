package server_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"HA-Cupbearer/internal/artifact"
	deployconfig "HA-Cupbearer/internal/config"
	"HA-Cupbearer/internal/distribution"
	"HA-Cupbearer/internal/distribution/client"
	"HA-Cupbearer/internal/distribution/config"
	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/distribution/server"
	"HA-Cupbearer/internal/distribution/signing"
	"HA-Cupbearer/internal/distribution/store"
	"HA-Cupbearer/internal/distribution/syncer"
	"HA-Cupbearer/internal/manifest"
)

func init() { gin.SetMode(gin.TestMode) }

func digestOf(b []byte) string {
	h := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(h[:])
}

// rootFixture 是一个进程内原站：真实根密钥、真实密钥环与状态文档。
type rootFixture struct {
	srv        *server.Server
	url        string
	network    testNetwork
	store      *store.Store
	rootPubB64 string
}

// testNetwork dispatches actual HTTP requests to the node routers in process.
type testNetwork map[string]http.Handler

func (n testNetwork) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	handler, ok := n[req.URL.Host]
	if !ok {
		return nil, fmt.Errorf("unknown test node %s", req.URL.Host)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

func (n testNetwork) node(host string, s *server.Server) string {
	n[host] = server.NewRouter(s)
	return "http://" + host
}

func newRootFixture(t *testing.T) *rootFixture {
	t.Helper()
	f := newRoot(t)
	f.network = make(testNetwork)
	f.url = f.network.node("origin.test", f.srv)
	previous := http.DefaultTransport
	http.DefaultTransport = f.network
	t.Cleanup(func() { http.DefaultTransport = previous })
	return f
}

func newRoot(t *testing.T) *rootFixture {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, err := signing.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	rootEntry := model.KeyEntry{KeyID: "root-1", Alg: signing.Alg, PublicKey: signing.EncodeKey(pub), Created: "2026-11-12T00:00:00Z"}
	krEnv, err := signing.SignEnvelope(model.KeyringPayload{
		Seq: 1, UpdatedAt: "2026-11-12T00:00:00Z", Root: rootEntry,
		Projects: map[string]model.KeyEntry{},
	}, "root-1", priv)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetKeyring(krEnv); err != nil {
		t.Fatal(err)
	}
	stEnv, err := signing.SignEnvelope(model.StatesPayload{
		Seq: 1, UpdatedAt: "2026-11-12T00:00:00Z",
		Yanked: []model.StateEntry{}, Grace: []model.GraceEntry{},
	}, "root-1", priv)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetStates(stEnv); err != nil {
		t.Fatal(err)
	}
	if err := st.SetNodeMeta(&store.NodeMeta{Role: "root", Name: "test-root"}); err != nil {
		t.Fatal(err)
	}

	creds := &config.Credentials{
		AdminToken:     "admin-tok",
		RootPrivateKey: signing.EncodeKey(priv),
		PublishTokens: []config.TokenEntry{
			{Name: "ci-bot", Token: "ci-tok", Channels: []string{"ci"}},
			{Name: "author", Token: "author-tok", Channels: []string{"candidate", "release"}},
		},
		ReadTokens: []config.TokenEntry{{Name: "reader", Token: "read-tok"}},
	}
	cfg := &config.Config{Node: config.NodeConfig{Role: "root", Public: true, DataDir: dir}}
	srv, err := server.New(cfg, creds, "", st)
	if err != nil {
		t.Fatal(err)
	}
	return &rootFixture{srv: srv, store: st, rootPubB64: signing.EncodeKey(pub)}
}

func doJSON(t *testing.T, method, url, token string, body any) (*http.Response, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp, out
}

func registerProject(t *testing.T, f *rootFixture, name string) {
	t.Helper()
	resp, body := doJSON(t, http.MethodPost, f.url+"/v1/admin/projects", "admin-tok", map[string]string{"name": name})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register project %s -> %d: %s", name, resp.StatusCode, body)
	}
}

func uploadBlob(t *testing.T, f *rootFixture, token string, data []byte) string {
	t.Helper()
	d := digestOf(data)
	req, _ := http.NewRequest(http.MethodPost, f.url+"/v1/blobs", bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Grail-Digest", d)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload blob -> %d: %s", resp.StatusCode, body)
	}
	return d
}

func publish(t *testing.T, f *rootFixture, token, project, channel, version, digest string, size int64, prov model.Provenance) (*http.Response, []byte) {
	t.Helper()
	req := model.PublishRequest{
		Version: version,
		Resources: []model.PublishResource{{
			Name: project, Platform: "linux-amd64", Digest: digest, Size: size,
		}},
		Provenance: prov,
	}
	return doJSON(t, http.MethodPost,
		fmt.Sprintf("%s/v1/projects/%s/channels/%s/versions", f.url, project, channel), token, req)
}

// TestFullChain 覆盖：登记项目 → 上传 → 发布（血缘）→ 解析验签 → 规范 URL 取件
// → 重试和冲突 → 渠道读权限。
func TestFullChain(t *testing.T) {
	f := newRootFixture(t)
	registerProject(t, f, "demo")

	payload := []byte("demo artifact v1")
	d := uploadBlob(t, f, "author-tok", payload)

	prov := model.Provenance{
		Builder: "test", Commit: "a1b2c3d", SameContent: false,
		DerivedFrom: &model.DerivedFrom{Channel: "candidate", Version: "0.6", Note: "fix per feedback"},
	}
	resp, body := publish(t, f, "author-tok", "demo", "release", "0.6", d, int64(len(payload)), prov)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("publish -> %d: %s", resp.StatusCode, body)
	}

	// Identical artifacts return the existing release.
	resp, _ = publish(t, f, "author-tok", "demo", "release", "0.6", d, int64(len(payload)), prov)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("retry must be 200, got %d", resp.StatusCode)
	}
	other := uploadBlob(t, f, "author-tok", []byte("different artifact"))
	resp, _ = publish(t, f, "author-tok", "demo", "release", "0.6", other, int64(len("different artifact")), prov)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("publishing different bytes at the same version must be 409, got %d", resp.StatusCode)
	}

	resolveArgs := []string{"resolve", "--base-url", f.url, "--project", "demo", "--version", "0.6", "--root-key", f.rootPubB64}
	if err := distribution.Run(t.Context(), resolveArgs); err != nil {
		t.Fatalf("distribution resolve: %v", err)
	}

	// 解析 latest：release 公开，匿名可读。
	var rr model.ResolveResponse
	resp, body = doJSON(t, http.MethodGet, f.url+"/v1/projects/demo/channels/release/resolve?version=latest&platform=linux-amd64", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resolve -> %d: %s", resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, &rr); err != nil {
		t.Fatal(err)
	}
	if rr.Version != "0.6" || rr.ResolvedFrom != "latest" || len(rr.Resources) != 1 {
		t.Fatalf("resolve unexpected: %+v", rr)
	}

	// 端到端验签：锚点 → 密钥环 → 项目密钥 → 清单。
	anchor, err := signing.DecodePublicKey(f.rootPubB64)
	if err != nil {
		t.Fatal(err)
	}
	var krEnv model.Envelope
	resp, body = doJSON(t, http.MethodGet, f.url+"/v1/keyring", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("keyring -> %d", resp.StatusCode)
	}
	if err := json.Unmarshal(body, &krEnv); err != nil {
		t.Fatal(err)
	}
	var kr model.KeyringPayload
	if err := signing.VerifyEnvelope(&krEnv, anchor, &kr); err != nil {
		t.Fatalf("keyring verify: %v", err)
	}
	entry := kr.Projects["demo"]
	projectPub, err := signing.DecodePublicKey(entry.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	var env model.Envelope
	resp, body = doJSON(t, http.MethodGet, f.url+"/v1/projects/demo/channels/release/versions/0.6", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("version envelope -> %d", resp.StatusCode)
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatal(err)
	}
	var manifest model.VersionManifest
	if err := signing.VerifyEnvelope(&env, projectPub, &manifest); err != nil {
		t.Fatalf("manifest verify: %v", err)
	}
	if manifest.Version != rr.Version || manifest.Seq != rr.Seq {
		t.Fatal("resolve/envelope mismatch")
	}

	// 规范取件 URL：200 直供 + digest 一致。
	resp, body = doJSON(t, http.MethodGet, f.url+"/demo/release/0.6/linux-amd64", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("canonical fetch -> %d: %s", resp.StatusCode, body)
	}
	if digestOf(body) != d {
		t.Fatal("canonical fetch digest mismatch")
	}

	// ci 渠道匿名读必须被拒（默认仅节点/读凭据可见）。
	resp, _ = doJSON(t, http.MethodGet, f.url+"/v1/projects/demo/channels/ci/resolve", "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous ci read must be 401, got %d", resp.StatusCode)
	}
	// 读凭据可读 ci（空渠道返回 404 无可选版本，而非 401）。
	resp, _ = doJSON(t, http.MethodGet, f.url+"/v1/projects/demo/channels/ci/resolve", "read-tok", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("ci resolve with read token should be 404 (empty), got %d", resp.StatusCode)
	}

	// ci 令牌不得发布 release（渠道范围）。
	resp, _ = publish(t, f, "ci-tok", "demo", "release", "0.7", d, int64(len(payload)), prov)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("ci token publishing release must be 401, got %d", resp.StatusCode)
	}
}

// TestYankAndGrace 覆盖：yank 即时不可选、宽限期默认跳过/钉住可用、
// 被引用版本拒绝清理。
func TestYankAndGrace(t *testing.T) {
	f := newRootFixture(t)
	registerProject(t, f, "demo")

	payload := []byte("demo artifact")
	d := uploadBlob(t, f, "author-tok", payload)
	prov := model.Provenance{}
	if resp, body := publish(t, f, "author-tok", "demo", "release", "0.6", d, int64(len(payload)), prov); resp.StatusCode != http.StatusOK {
		t.Fatalf("publish: %s", body)
	}

	// yank：latest 立刻选不中；钉住仍可取且带标记。
	resp, _ := doJSON(t, http.MethodPost, f.url+"/v1/projects/demo/channels/release/versions/0.6/yank", "admin-tok", map[string]string{"reason": "suspect"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("yank -> %d", resp.StatusCode)
	}
	resp, _ = doJSON(t, http.MethodGet, f.url+"/v1/projects/demo/channels/release/resolve?version=latest", "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("latest after yank must be 404, got %d", resp.StatusCode)
	}
	resp, _ = doJSON(t, http.MethodGet, f.url+"/demo/release/0.6/linux-amd64", "", nil)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Grail-Yanked") != "true" {
		t.Fatalf("pinned yanked fetch must be 200 + marker, got %d %q", resp.StatusCode, resp.Header.Get("X-Grail-Yanked"))
	}

	// unyank 恢复可选。
	if resp, _ := doJSON(t, http.MethodDelete, f.url+"/v1/projects/demo/channels/release/versions/0.6/yank", "admin-tok", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("unyank -> %d", resp.StatusCode)
	}
	if resp, _ := doJSON(t, http.MethodGet, f.url+"/v1/projects/demo/channels/release/resolve?version=latest", "", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("latest after unyank must be 200, got %d", resp.StatusCode)
	}

	// 宽限期：latest 跳过、钉住可用带标记。
	resp, _ = doJSON(t, http.MethodPost, f.url+"/v1/projects/demo/channels/release/versions/0.6/deprecate", "admin-tok", map[string]int64{"grace_seconds": 3600})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("deprecate -> %d", resp.StatusCode)
	}
	if resp, _ := doJSON(t, http.MethodGet, f.url+"/v1/projects/demo/channels/release/resolve?version=latest", "", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("latest during grace must be 404, got %d", resp.StatusCode)
	}
	var rr model.ResolveResponse
	resp, body := doJSON(t, http.MethodGet, f.url+"/v1/projects/demo/channels/release/resolve?version=0.6", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pinned grace resolve -> %d", resp.StatusCode)
	}
	if err := json.Unmarshal(body, &rr); err != nil {
		t.Fatal(err)
	}
	if rr.Grace == nil || rr.Grace.RemoveAt == "" {
		t.Fatal("grace marker missing on pinned resolve")
	}

	// 被血缘引用的版本拒绝清理（409 + 引用清单）。
	if resp, body := publish(t, f, "author-tok", "demo", "candidate", "0.6", d, int64(len(payload)), prov); resp.StatusCode != http.StatusOK {
		t.Fatalf("publish candidate: %s", body)
	}
	provRelease := model.Provenance{DerivedFrom: &model.DerivedFrom{Channel: "candidate", Version: "0.6"}}
	payload2 := []byte("demo artifact rebuilt")
	d2 := uploadBlob(t, f, "author-tok", payload2)
	if resp, body := publish(t, f, "author-tok", "demo", "release", "1.0", d2, int64(len(payload2)), provRelease); resp.StatusCode != http.StatusOK {
		t.Fatalf("publish release 1.0: %s", body)
	}
	resp, body = doJSON(t, http.MethodPost, f.url+"/v1/projects/demo/channels/candidate/versions/0.6/deprecate", "admin-tok", nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("deprecate referenced candidate must be 409, got %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "referenced_by") {
		t.Fatalf("409 must carry reference list: %s", body)
	}
}

func TestReleaseRetentionKeepsLatestAndRollback(t *testing.T) {
	f := newRootFixture(t)
	registerProject(t, f, "demo")

	payload := []byte("retention fixture")
	digest := uploadBlob(t, f, "author-tok", payload)
	publishVersion := func(channel, version string, provenance model.Provenance) {
		t.Helper()
		resp, body := publish(t, f, "author-tok", "demo", channel, version, digest, int64(len(payload)), provenance)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("publish %s/%s: %s", channel, version, body)
		}
	}
	for _, version := range []string{"1.0", "1.1", "1.2", "1.3"} {
		publishVersion("candidate", version, model.Provenance{})
	}
	publishVersion("release", "1.0", model.Provenance{
		DerivedFrom: &model.DerivedFrom{Channel: "candidate", Version: "1.0"},
	})
	for range 2 {
		if err := f.srv.SweepExpiredGrace(); err != nil {
			t.Fatal(err)
		}
	}

	for _, version := range []string{"1.0", "1.1", "1.2", "1.3"} {
		rec, err := f.store.GetVersion("demo", "candidate", version)
		if err != nil || rec == nil {
			t.Fatalf("candidate %s should still be present during grace: %v", version, err)
		}
		if rec.State.Grace != (version == "1.1") {
			t.Errorf("candidate %s grace = %t", version, rec.State.Grace)
		}
	}
	var state model.StatesPayload
	if err := json.Unmarshal(f.store.States().Payload, &state); err != nil {
		t.Fatal(err)
	}
	if len(state.Grace) != 1 || state.Grace[0].Version != "1.1" {
		t.Fatalf("expected a single signed grace entry for candidate 1.1, got %+v", state.Grace)
	}
}

func TestExpiredVersionPreservesVerifiableEvidence(t *testing.T) {
	f := newRootFixture(t)
	registerProject(t, f, "demo")
	payload := []byte("artifact eligible for removal")
	digest := uploadBlob(t, f, "author-tok", payload)
	resp, body := publish(t, f, "author-tok", "demo", "release", "1.0", digest, int64(len(payload)), model.Provenance{Commit: "test-commit"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("publish: %s", body)
	}
	resp, body = doJSON(t, http.MethodPost, f.url+"/v1/projects/demo/channels/release/versions/1.0/deprecate", "admin-tok", map[string]int64{"grace_seconds": 1})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("deprecate: %s", body)
	}
	rec, err := f.store.GetVersion("demo", "release", "1.0")
	if err != nil || rec == nil {
		t.Fatalf("read version before removal: %v", err)
	}
	removeAt, err := time.Parse(time.RFC3339, rec.State.RemoveAt)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Until(removeAt))
	if err := f.srv.SweepExpiredGrace(); err != nil {
		t.Fatal(err)
	}
	if rec, err := f.store.GetVersion("demo", "release", "1.0"); err != nil || rec != nil || f.store.HasBlob(digest) {
		t.Fatalf("version or blob remains selectable after removal: %v", err)
	}

	readEnvelope := func(parts ...string) *model.Envelope {
		t.Helper()
		entries, err := filepath.Glob(filepath.Join(append([]string{f.store.DataDir(), "evidence"}, parts...)...))
		if err != nil || len(entries) != 1 {
			t.Fatalf("expected one preserved envelope, got %v: %v", entries, err)
		}
		raw, err := os.ReadFile(entries[0])
		if err != nil {
			t.Fatal(err)
		}
		var envelope model.Envelope
		if err := json.Unmarshal(raw, &envelope); err != nil {
			t.Fatal(err)
		}
		// The store indents RawMessages on disk, so recover the signed bytes.
		var compact bytes.Buffer
		if err := json.Compact(&compact, envelope.Payload); err != nil {
			t.Fatal(err)
		}
		envelope.Payload = compact.Bytes()
		return &envelope
	}
	root, err := signing.DecodePublicKey(f.rootPubB64)
	if err != nil {
		t.Fatal(err)
	}
	var ring model.KeyringPayload
	if err := signing.VerifyEnvelope(readEnvelope("keyrings", "*.json"), root, &ring); err != nil {
		t.Fatal(err)
	}
	key, err := signing.DecodePublicKey(ring.Projects["demo"].PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	var manifest model.VersionManifest
	if err := signing.VerifyEnvelope(readEnvelope("versions", "demo", "release", "1.0", "*.json"), key, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Provenance.Commit != "test-commit" || len(manifest.Resources) != 1 || manifest.Resources[0].Digest != digest {
		t.Fatalf("incomplete preserved provenance: %+v", manifest)
	}
}

// TestMirrorSync 覆盖：节点登记 → 真实同步（清单验签入库 + 字节真拉下来）
// → 镜像直供 → 未持有时 302 回上级。
func TestMirrorSync(t *testing.T) {
	f := newRootFixture(t)
	registerProject(t, f, "demo")
	payload := []byte("mirror sync payload")
	d := uploadBlob(t, f, "author-tok", payload)
	if resp, body := publish(t, f, "author-tok", "demo", "release", "0.6", d, int64(len(payload)), model.Provenance{}); resp.StatusCode != http.StatusOK {
		t.Fatalf("publish: %s", body)
	}

	// 登记下游节点（私钥只出现一次）。
	resp, body := doJSON(t, http.MethodPost, f.url+"/v1/admin/nodes", "admin-tok", model.RegisterNodeRequest{Name: "mirror-1"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register node -> %d: %s", resp.StatusCode, body)
	}
	var nodeResp model.RegisterNodeResponse
	if err := json.Unmarshal(body, &nodeResp); err != nil {
		t.Fatal(err)
	}
	nodeKey, err := signing.DecodePrivateKey(nodeResp.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}

	// 组装镜像节点。
	mirrorDir := t.TempDir()
	mirrorStore, err := store.Open(mirrorDir)
	if err != nil {
		t.Fatal(err)
	}
	mirrorCfg := &config.Config{
		Node: config.NodeConfig{Role: "mirror", Public: true, DataDir: mirrorDir},
		Mirror: config.MirrorConfig{
			UpstreamBaseURL: f.url,
			Channels: map[string]config.ChannelPolicy{
				"release": {Policy: "full"},
			},
		},
	}
	mirrorCreds := &config.Credentials{
		NodeID:         "mirror-1",
		NodePrivateKey: nodeResp.PrivateKey,
		RootPublicKey:  f.rootPubB64,
	}
	cl := client.New(f.url).WithNodeIdentity("mirror-1", nodeKey)

	sum, err := syncer.RunOnce(context.Background(), mirrorCfg, mirrorCreds, mirrorStore, cl)
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if sum.Applied != 1 || sum.BlobsFetched != 1 || len(sum.BlobFailures) != 0 {
		t.Fatalf("sync summary unexpected: %+v", sum)
	}
	if !mirrorStore.HasBlob(d) {
		t.Fatal("mirror did not store the bytes (must fetch, not just record URL)")
	}

	// 镜像直供（200）。
	mirrorSrv, err := server.New(mirrorCfg, mirrorCreds, "", mirrorStore)
	if err != nil {
		t.Fatal(err)
	}
	mirrorURL := f.network.node("mirror.test", mirrorSrv)

	resp2, body2 := doJSON(t, http.MethodGet, mirrorURL+"/demo/release/0.6/linux-amd64", "", nil)
	if resp2.StatusCode != http.StatusOK || digestOf(body2) != d {
		t.Fatalf("mirror canonical fetch -> %d digest=%s", resp2.StatusCode, digestOf(body2))
	}

	// Stage from the actual mirror using the deployment consumer and trust anchor.
	deployManifest := &manifest.Manifest{Project: "demo", ServiceVersion: "0.6"}
	deployManifest.Baremetal.Install.BinaryName = "demo"
	deployManifest.Baremetal.Artifact.Source = "grail"
	deployManifest.Baremetal.Artifact.Grail = manifest.GrailSpec{
		BaseURL: mirrorURL, Project: "demo", Channel: "release", Version: "0.6",
	}
	dest := t.TempDir()
	deployCreds := &deployconfig.Credentials{GrailRootPublicKey: f.rootPubB64}
	if _, err := artifact.Stage(t.Context(), deployManifest, dest, deployCreds); err != nil {
		t.Fatalf("stage signed mirror artifact: %v", err)
	}
	staged, err := os.ReadFile(filepath.Join(dest, "demo"))
	if err != nil || !bytes.Equal(staged, payload) {
		t.Fatalf("stage bytes: %q, %v", staged, err)
	}

	// 幂等：二次同步不重复计数。
	sum2, err := syncer.RunOnce(context.Background(), mirrorCfg, mirrorCreds, mirrorStore, cl)
	if err != nil {
		t.Fatal(err)
	}
	if sum2.Applied != 0 || sum2.BlobsFetched != 0 {
		t.Fatalf("second sync must be no-op: %+v", sum2)
	}

	// 删除本地字节后：302 回上级（跳链可追溯）。
	if err := mirrorStore.DeleteBlob(d); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, mirrorURL+"/demo/release/0.6/linux-amd64", nil)
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp3, err := noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusFound {
		t.Fatalf("mirror without bytes must 302, got %d", resp3.StatusCode)
	}
	if loc := resp3.Header.Get("Location"); !strings.HasPrefix(loc, f.url+"/demo/release/0.6/linux-amd64") {
		t.Fatalf("redirect must point at upstream canonical URL, got %q", loc)
	}

	// Revocation reaches a mirror even when no new manifests are published.
	yankPath := f.url + "/v1/projects/demo/channels/release/versions/0.6/yank"
	if resp, body := doJSON(t, http.MethodPost, yankPath, "admin-tok", map[string]string{"reason": "test"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("yank: %d %s", resp.StatusCode, body)
	}
	if _, err := syncer.RunOnce(t.Context(), mirrorCfg, mirrorCreds, mirrorStore, cl); err != nil {
		t.Fatalf("sync yank: %v", err)
	}
	if _, err := artifact.VerifyGrailSource(t.Context(), deployManifest, deployCreds); err == nil || !strings.Contains(err.Error(), "yanked") {
		t.Fatalf("expected the deployment consumer to reject the yanked release, got %v", err)
	}

	// 未登记节点不得同步。
	badCl := client.New(f.url).WithNodeIdentity("ghost", nodeKey)
	if _, err := badCl.SyncChanges(context.Background(), ""); err == nil {
		t.Fatal("unregistered node sync must fail")
	}
}

// Mirrors manage their direct downstreams while publication stays on the origin.
func TestMirrorRefusedWriteSurface(t *testing.T) {
	f := newRootFixture(t)
	registerProject(t, f, "demo")

	mirrorDir := t.TempDir()
	mirrorStore, err := store.Open(mirrorDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := mirrorStore.SetNodeMeta(&store.NodeMeta{Role: "mirror"}); err != nil {
		t.Fatal(err)
	}
	mirrorCfg := &config.Config{
		Node:   config.NodeConfig{Role: "mirror", Public: true, DataDir: mirrorDir},
		Mirror: config.MirrorConfig{UpstreamBaseURL: f.url},
	}
	mirrorSrv, err := server.New(mirrorCfg, &config.Credentials{AdminToken: "mirror-admin"}, "", mirrorStore)
	if err != nil {
		t.Fatal(err)
	}
	mirrorURL := f.network.node("mirror.test", mirrorSrv)

	resp, _ := doJSON(t, http.MethodPost, mirrorURL+"/v1/projects/demo/channels/release/versions", "author-tok", model.PublishRequest{Version: "0.6"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("publish on mirror must be 403, got %d", resp.StatusCode)
	}
	resp, _ = doJSON(t, http.MethodPost, mirrorURL+"/v1/admin/projects", "admin-tok", map[string]string{"name": "x"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("admin on mirror must be 403, got %d", resp.StatusCode)
	}

	path := mirrorURL + "/v1/admin/nodes"
	child := model.RegisterNodeRequest{Name: "child", Channels: []string{"release"}}
	if resp, _ := doJSON(t, http.MethodPost, path, "admin-tok", child); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("origin admin token must not authorize mirror registration: %d", resp.StatusCode)
	}
	if resp, body := doJSON(t, http.MethodPost, path, "mirror-admin", child); resp.StatusCode != http.StatusOK {
		t.Fatalf("register mirror child: %d %s", resp.StatusCode, body)
	}
	if resp, body := doJSON(t, http.MethodGet, path, "mirror-admin", nil); resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"child"`)) {
		t.Fatalf("list mirror children: %d %s", resp.StatusCode, body)
	}
	if resp, body := doJSON(t, http.MethodDelete, path+"/child", "mirror-admin", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke mirror child: %d %s", resp.StatusCode, body)
	}
}

func registerDownstream(t *testing.T, parentURL, adminToken, name string, channels ...string) model.RegisterNodeResponse {
	t.Helper()
	resp, body := doJSON(t, http.MethodPost, parentURL+"/v1/admin/nodes", adminToken, model.RegisterNodeRequest{Name: name, Channels: channels})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register %s on %s: %d %s", name, parentURL, resp.StatusCode, body)
	}
	var node model.RegisterNodeResponse
	if err := json.Unmarshal(body, &node); err != nil {
		t.Fatal(err)
	}
	return node
}

func TestSyncBlobRequiresAuthorizedVersion(t *testing.T) {
	f := newRootFixture(t)
	registerProject(t, f, "demo")
	release, ci := []byte("public artifact"), []byte("private artifact")
	releaseDigest := uploadBlob(t, f, "author-tok", release)
	ciDigest := uploadBlob(t, f, "ci-tok", ci)
	if resp, body := publish(t, f, "ci-tok", "demo", "ci", "1", ciDigest, int64(len(ci)), model.Provenance{}); resp.StatusCode != http.StatusOK {
		t.Fatalf("publish CI: %d %s", resp.StatusCode, body)
	}
	if resp, body := publish(t, f, "author-tok", "demo", "release", "1", releaseDigest, int64(len(release)), model.Provenance{}); resp.StatusCode != http.StatusOK {
		t.Fatalf("publish release: %d %s", resp.StatusCode, body)
	}
	node := registerDownstream(t, f.url, "admin-tok", "release-only", "release")
	key, err := signing.DecodePrivateKey(node.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	cl := client.New(f.url).WithNodeIdentity(node.NodeID, key)
	ref := model.VersionRef{Project: "demo", Channel: "ci", Version: "1"}
	if _, _, err := cl.FetchBlob(t.Context(), ref, ciDigest); err == nil || !strings.Contains(err.Error(), "-> 401") {
		t.Fatalf("expected unauthorized CI download, got %v", err)
	}
	ref.Channel = "release"
	if _, _, err := cl.FetchBlob(t.Context(), ref, ciDigest); err == nil || !strings.Contains(err.Error(), "-> 404") {
		t.Fatalf("expected unreferenced digest to be denied, got %v", err)
	}
	body, _, err := cl.FetchBlob(t.Context(), ref, releaseDigest)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	data, err := io.ReadAll(body)
	if err != nil || !bytes.Equal(data, release) {
		t.Fatalf("release bytes: %q, %v", data, err)
	}
}

func TestPublishRetryWithoutSocket(t *testing.T) {
	f := newRoot(t)
	router := server.NewRouter(f.srv)
	request := func(method, path, token string, body []byte, digest string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Grail-Digest", digest)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, rec.Code, want, rec.Body)
		}
		return rec
	}
	request(http.MethodPost, "/v1/admin/projects", "admin-tok", []byte(`{"name":"demo"}`), "", http.StatusOK)
	payload := []byte("compiled artifact")
	digest := digestOf(payload)
	request(http.MethodPost, "/v1/blobs", "author-tok", payload, digest, http.StatusOK)
	path := "/v1/projects/demo/channels/release/versions"
	publish := func(digest string, size, status int) {
		body, err := json.Marshal(model.PublishRequest{Version: "1.0", Resources: []model.PublishResource{
			{Name: "demo", Platform: "linux-amd64", Digest: digest, Size: int64(size)},
		}})
		if err != nil {
			t.Fatal(err)
		}
		request(http.MethodPost, path, "author-tok", body, "", status)
	}
	publish(digest, len(payload)+1, http.StatusBadRequest)
	publish(digest, len(payload), http.StatusOK)
	publish(digest, len(payload), http.StatusOK)
	publish(digestOf([]byte("different")), len(payload), http.StatusConflict)
	rec := request(http.MethodGet, "/demo/release/1.0/linux-amd64", "", nil, "", http.StatusOK)
	if !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatal("download bytes differ from uploaded artifact")
	}
	// An expired release may be physically removed, but its version cannot be reused.
	ref := model.VersionRef{Project: "demo", Channel: "release", Version: "1.0"}
	if err := f.store.DeleteVersion(ref.Project, ref.Channel, ref.Version); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.AppendJournal("remove", ref); err != nil {
		t.Fatal(err)
	}
	publish(digest, len(payload), http.StatusConflict)
}
