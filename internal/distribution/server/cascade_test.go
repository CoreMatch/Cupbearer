package server_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"HA-Cupbearer/internal/distribution/client"
	"HA-Cupbearer/internal/distribution/config"
	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/distribution/server"
	"HA-Cupbearer/internal/distribution/signing"
	"HA-Cupbearer/internal/distribution/store"
	"HA-Cupbearer/internal/distribution/syncer"
)

type mirrorFixture struct {
	srv   *server.Server
	url   string
	store *store.Store
	cfg   *config.Config
	creds *config.Credentials
	cl    *client.Client
}

func newDownstream(t *testing.T, root *rootFixture, parentURL, parentToken, name string) *mirrorFixture {
	t.Helper()
	node := registerDownstream(t, parentURL, parentToken, name, "release")
	key, err := signing.DecodePrivateKey(node.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Node:   config.NodeConfig{Role: "mirror", Public: true, DataDir: dir},
		Mirror: config.MirrorConfig{UpstreamBaseURL: parentURL},
	}
	creds := &config.Credentials{
		NodeID: node.NodeID, NodePrivateKey: node.PrivateKey, RootPublicKey: root.rootPubB64,
		AdminToken: name + "-admin",
	}
	srv, err := server.New(cfg, creds, "", st)
	if err != nil {
		t.Fatal(err)
	}
	return &mirrorFixture{
		srv: srv, url: root.network.node(name+".test", srv), store: st, cfg: cfg, creds: creds,
		cl: client.New(parentURL).WithNodeIdentity(node.NodeID, key),
	}
}

func TestArtifactCatalogReadsSyncedKeyring(t *testing.T) {
	f := newRootFixture(t)
	mirror := newDownstream(t, f, f.url, "admin-tok", "catalog-mirror")
	router := gin.New()
	router.GET("/artifacts", mirror.srv.ListArtifacts)

	catalog := func() string {
		t.Helper()
		res := httptest.NewRecorder()
		router.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/artifacts", nil))
		if res.Code != http.StatusOK {
			t.Fatalf("artifact catalog: %d %s", res.Code, res.Body.String())
		}
		return res.Body.String()
	}

	if !strings.Contains(catalog(), `"projects":[]`) {
		t.Fatal("a fresh mirror should start with an empty project catalog")
	}
	registerProject(t, f, "catalog-demo")
	mirror.sync(t)
	if !strings.Contains(catalog(), `"projects":["catalog-demo"]`) {
		t.Fatal("artifact catalog did not pick up the mirror's synced keyring")
	}
}

func (m *mirrorFixture) sync(t *testing.T) *syncer.Summary {
	t.Helper()
	sum, err := syncer.RunOnce(t.Context(), m.cfg, m.creds, m.store, m.cl)
	if err != nil {
		t.Fatalf("sync %s from %s: %v", m.url, m.cl.BaseURL, err)
	}
	return sum
}

func TestDownstreamPollLimit(t *testing.T) {
	f := newRootFixture(t)
	relay := newDownstream(t, f, f.url, "admin-tok", "relay")
	relay.cfg.Node.Limits.SyncMinIntervalSeconds = 60
	relay.sync(t)
	a := newDownstream(t, f, relay.url, relay.creds.AdminToken, "a")
	b := newDownstream(t, f, relay.url, relay.creds.AdminToken, "b")
	a.sync(t)
	resp, err := a.cl.Do(t.Context(), http.MethodGet, "/v1/sync/changes", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("expected 429 with Retry-After, got %d %v", resp.StatusCode, resp.Header)
	}
	b.sync(t)
}

func TestMirrorCascade(t *testing.T) {
	f := newRootFixture(t)
	registerProject(t, f, "demo")
	payload := []byte("cascading mirror artifact")
	digest := uploadBlob(t, f, "author-tok", payload)
	ref := model.VersionRef{Project: "demo", Channel: "release", Version: "1"}
	if resp, body := publish(t, f, "author-tok", ref.Project, ref.Channel, ref.Version, digest, int64(len(payload)), model.Provenance{}); resp.StatusCode != http.StatusOK {
		t.Fatalf("publish: %d %s", resp.StatusCode, body)
	}
	a := newDownstream(t, f, f.url, "admin-tok", "a")
	b := newDownstream(t, f, a.url, a.creds.AdminToken, "b")
	c := newDownstream(t, f, b.url, b.creds.AdminToken, "c")
	sibling := newDownstream(t, f, a.url, a.creds.AdminToken, "sibling")
	if sum := a.sync(t); sum.Applied != 1 || sum.BlobsFetched != 1 {
		t.Fatalf("initial sync: %+v", sum)
	}
	if err := a.store.DeleteBlob(digest); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*mirrorFixture{b, c} {
		if sum := m.sync(t); sum.Applied != 1 || len(sum.BlobFailures) != 1 || sum.Cursor == "" {
			t.Fatalf("%s should advance metadata even before its parent has bytes: %+v", m.url, sum)
		}
	}
	chain := []*mirrorFixture{a, b, c}
	for _, m := range chain {
		if sum := m.sync(t); sum.Applied != 0 || sum.BlobsFetched != 1 || len(sum.BlobFailures) != 0 {
			t.Fatalf("%s should retrieve missing bytes without a new manifest: %+v", m.url, sum)
		}
	}
	if sum := sibling.sync(t); sum.BlobsFetched != 1 {
		t.Fatalf("sibling should pull from the same upstream: %+v", sum)
	}
	if resp, body := doJSON(t, http.MethodGet, c.url+"/healthz", "", nil); resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"tier":3`)) {
		t.Fatalf("leaf health should report its actual tier: %d %s", resp.StatusCode, body)
	}
	path := c.url + "/demo/release/1/linux-amd64"
	if resp, body := doJSON(t, http.MethodGet, path, "", nil); resp.StatusCode != http.StatusOK || resp.Request.URL.Host != "c.test" || !bytes.Equal(body, payload) {
		t.Fatalf("leaf should serve verified local bytes: %d %q", resp.StatusCode, body)
	}

	versionURL := f.url + "/v1/projects/demo/channels/release/versions/1"
	if resp, body := doJSON(t, http.MethodPost, versionURL+"/yank", "admin-tok", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("yank: %d %s", resp.StatusCode, body)
	}
	for _, m := range chain {
		m.sync(t)
	}
	if resp, _ := doJSON(t, http.MethodGet, path, "", nil); resp.Header.Get("X-Grail-Yanked") != "true" {
		t.Fatalf("leaf missed revocation: %d", resp.StatusCode)
	}

	if err := f.store.DeleteVersion(ref.Project, ref.Channel, ref.Version); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.AppendJournal("remove", ref); err != nil {
		t.Fatal(err)
	}
	for _, m := range chain {
		if sum := m.sync(t); sum.Removed != 1 || m.store.HasBlob(digest) {
			t.Fatalf("%s missed removal or kept an orphan blob: %+v", m.url, sum)
		}
	}

	if resp, body := doJSON(t, http.MethodDelete, b.url+"/v1/admin/nodes/c", b.creds.AdminToken, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke leaf access: %d %s", resp.StatusCode, body)
	}
	if _, err := c.cl.SyncChanges(t.Context(), ""); err == nil || !strings.Contains(err.Error(), "-> 401") {
		t.Fatalf("removed downstream should lose sync access: %v", err)
	}
	if _, err := b.cl.SyncChanges(t.Context(), ""); err != nil {
		t.Fatalf("leaf revocation must leave its relay authorized upstream: %v", err)
	}
}
