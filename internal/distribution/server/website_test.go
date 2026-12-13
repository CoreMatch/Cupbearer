package server_test

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"HA-Cupbearer/internal/distribution/config"
	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/distribution/store"
)

// 公开目录站的页面契约测试（规格 §3、error-codes.md `catalog_*`）：
// 站点是文档面——标准 HTTP 状态 + X-Error-Code 头 + text/html 正文，
// 不套 {success,message,data} 包络。

// sitePages 是挂载点下的六个文档端点。
var sitePages = []string{"/_mirror/", "/_mirror/projects", "/_mirror/projects/app",
	"/_mirror/releases/app/1.0.0", "/_mirror/status", "/_mirror/setup/downstream"}

func siteConfig() *config.Config {
	return &config.Config{
		Node:    config.NodeConfig{Role: "root", Listen: "127.0.0.1:0", Public: true},
		Website: config.WebsiteConfig{Enabled: true},
	}
}

// getPage 请求一个页面，返回状态码、X-Error-Code 与正文。
func getPage(t *testing.T, h http.Handler, path string) (int, string, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Host = "mirror.example.test"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if ct := rec.Header().Get("Content-Type"); rec.Code != http.StatusNotFound && !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("GET %s = %d content-type %q, want text/html: %s", path, rec.Code, ct, head(rec.Body.String()))
	}
	return rec.Code, rec.Header().Get("X-Error-Code"), rec.Body.String()
}

// seedFile 是播种到目录里的一个产物。content 为空表示本节点不持有字节。
type seedFile struct {
	platform string
	content  string
	external string
}

// seedVersion 直接把一条已验证版本写进 store（绕开发布面鉴权，只为造目录数据）。
func seedVersion(t *testing.T, st *store.Store, project, channel, version string, seq int64,
	state model.VersionState, files ...seedFile) {
	t.Helper()
	resources := make([]model.Resource, 0, len(files))
	externals := map[string]string{}
	for _, f := range files {
		digest := "sha256:" + hex.EncodeToString(makeDigest([]byte(project+"/"+version+"/"+f.platform)))
		if f.content != "" {
			digest = "sha256:" + hex.EncodeToString(makeDigest([]byte(f.content)))
			if _, err := st.PutBlob(strings.NewReader(f.content), digest, 1<<20); err != nil {
				t.Fatalf("put blob %s: %v", digest, err)
			}
		}
		if f.external != "" {
			externals[digest] = f.external
		}
		resources = append(resources, model.Resource{
			Name:     project + "-" + f.platform + "-" + version,
			Platform: f.platform,
			Digest:   digest,
			Size:     int64(len(f.content)),
			URL:      "/" + project + "/" + channel + "/" + version + "/" + f.platform,
		})
	}
	rec := &store.VersionRecord{
		Manifest: &model.VersionManifest{
			Project: project, Channel: channel, Version: version, Seq: seq,
			Platforms: []string{"linux-amd64"}, Resources: resources,
			PublishedAt: "2026-12-0" + itoa(int(seq)%9+1) + "T00:00:00Z",
		},
		State: state,
	}
	if len(externals) > 0 {
		rec.Externals = externals
	}
	if err := st.PutVersion(project, channel, version, rec); err != nil {
		t.Fatalf("put version %s/%s/%s: %v", project, channel, version, err)
	}
}

func makeDigest(b []byte) []byte {
	sum := sha256.Sum256(b)
	return sum[:]
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

// seedCatalog 播四类版本：可下载、已撤销、宽限期、上游兜底。
func seedCatalog(t *testing.T, st *store.Store) {
	t.Helper()
	seedVersion(t, st, "app", "release", "1.0.0", 1, model.VersionState{},
		seedFile{platform: "linux-amd64", content: "bytes-of-app-1.0.0"})
	seedVersion(t, st, "app", "release", "1.1.0", 2, model.VersionState{Yanked: true, Reason: "回归"},
		seedFile{platform: "linux-amd64", content: "bytes-of-app-1.1.0"})
	seedVersion(t, st, "app", "release", "1.2.0", 3,
		model.VersionState{Grace: true, RemoveAt: "2026-12-20T00:00:00Z"},
		seedFile{platform: "linux-amd64", content: "bytes-of-app-1.2.0"})
	seedVersion(t, st, "app", "release", "1.3.0", 4, model.VersionState{},
		seedFile{platform: "linux-amd64", external: "https://files.upstream.test/app-1.3.0.tar.gz"})
	seedVersion(t, st, "internal-tool", "release", "0.9.0", 1, model.VersionState{},
		seedFile{platform: "linux-amd64", content: "internal-bytes"})
}

// TestWebsiteDisabledByDefaultIsFourOhFour 覆盖开关默认关：六个页面路径
// 一律 404 + catalog_website_not_exposed，且不留任何目录线索。
func TestWebsiteDisabledByDefaultIsFourOhFour(t *testing.T) {
	srv, r, st := newRootNodeServer(t, &config.Config{
		Node: config.NodeConfig{Role: "root", Listen: "127.0.0.1:0", Public: true},
	})
	seedCatalog(t, st)
	if srv.SiteSummary().Enabled {
		t.Fatal("SiteSummary reports the site exposed with website.enabled unset")
	}
	for _, p := range sitePages {
		code, header, body := getPage(t, r, p)
		if code != http.StatusNotFound || header != "catalog_website_not_exposed" {
			t.Fatalf("GET %s (site off) = %d %q, want 404 catalog_website_not_exposed", p, code, header)
		}
		if strings.Contains(body, "internal-tool") {
			t.Fatalf("GET %s leaked catalogue entries while the site is off: %s", p, body)
		}
	}
}

// TestWebsitePagesRenderCatalogStates 覆盖六个页面渲染与三态区分：
// 本地可得（给链接）、上游/外部兜底（不给链接）、不存在（404）；
// 已撤销项不进列表但详情页可达并标注撤销；宽限期显示 remove_at。
func TestWebsitePagesRenderCatalogStates(t *testing.T) {
	srv, r, st := newRootNodeServer(t, siteConfig())
	seedCatalog(t, st)
	if !srv.SiteSummary().Enabled || !srv.SiteSummary().AnonymousReads {
		t.Fatalf("site summary = %+v, want enabled with anonymous reads", srv.SiteSummary())
	}

	// 首页与项目索引：按项目名列出，带项目页链接。
	code, _, home := getPage(t, r, "/_mirror/")
	if code != http.StatusOK || !strings.Contains(home, "app") || !strings.Contains(home, "/_mirror/projects/app") {
		t.Fatalf("home = %d, want 200 listing app: %s", code, head(home))
	}
	if strings.Contains(home, "已撤销") {
		t.Fatal("home lists a withdrawn version; withdrawn belongs to the detail page only")
	}
	code, _, projects := getPage(t, r, "/_mirror/projects")
	if code != http.StatusOK || !strings.Contains(projects, "internal-tool") {
		t.Fatalf("projects = %d, want 200 with both projects: %s", code, head(projects))
	}

	// 项目页：可浏览列表排除已撤销，但显式说明详情页仍可达。
	code, _, project := getPage(t, r, "/_mirror/projects/app")
	if code != http.StatusOK {
		t.Fatalf("project page = %d %s", code, head(project))
	}
	if !strings.Contains(project, "1.0.0") || !strings.Contains(project, "1.2.0") {
		t.Fatalf("project page missing listed versions: %s", head(project))
	}
	if strings.Contains(project, "/_mirror/releases/app/1.1.0") {
		t.Fatal("withdrawn 1.1.0 appears in the browse list; it must be excluded")
	}
	if !strings.Contains(project, "已撤销版本不在下方列表里") {
		t.Fatalf("project page does not explain the withdrawn exclusion: %s", head(project))
	}
	// 宽限期版本在列表里带上 remove_at。
	if !strings.Contains(project, "宽限期至 2026-12-20T00:00:00Z") {
		t.Fatalf("project page does not show the grace remove_at: %s", head(project))
	}
	// 上游兜底版本在列表里标出「部分文件需回源」。
	if !strings.Contains(project, "部分文件需回源") {
		t.Fatalf("project listing did not flag the need to fall back upstream: %s", head(project))
	}
	// 渠道过滤可用。
	if _, _, filtered := getPage(t, r, "/_mirror/projects/app?channel=candidate"); !strings.Contains(filtered, "渠道 candidate") {
		t.Fatal("channel filter did not render the requested channel")
	}

	// 详情页三态。
	code, _, rel := getPage(t, r, "/_mirror/releases/app/1.0.0")
	if code != http.StatusOK || !strings.Contains(rel, `href="/app/release/1.0.0/linux-amd64"`) {
		t.Fatalf("available release = %d, want 200 with a canonical download link: %s", code, head(rel))
	}
	if !strings.Contains(rel, "本节点") || strings.Contains(rel, "上游/外部兜底") {
		t.Fatalf("available release file source label wrong: %s", head(rel))
	}

	code, _, withdrawn := getPage(t, r, "/_mirror/releases/app/1.1.0")
	if code != http.StatusOK || !strings.Contains(withdrawn, "已被撤销（yanked）") {
		t.Fatalf("withdrawn release detail = %d, want 200 marked as revoked: %s", code, head(withdrawn))
	}

	code, _, grace := getPage(t, r, "/_mirror/releases/app/1.2.0")
	if code != http.StatusOK || !strings.Contains(grace, "宽限期") || !strings.Contains(grace, "2026-12-20T00:00:00Z") {
		t.Fatalf("grace release detail = %d, want remove_at disclosed: %s", code, head(grace))
	}

	code, _, upstream := getPage(t, r, "/_mirror/releases/app/1.3.0")
	if code != http.StatusOK || !strings.Contains(upstream, "上游/外部兜底") {
		t.Fatalf("upstream-only release = %d, want 上游/外部兜底 label: %s", code, head(upstream))
	}
	if strings.Contains(upstream, `href="/app/release/1.3.0/linux-amd64"`) {
		t.Fatal("upstream-only file was rendered as a download link although this node holds no bytes")
	}

	// 不存在的版本 / 项目：显式 404，不与空目录混同。
	if code, header, _ := getPage(t, r, "/_mirror/releases/app/9.9.9"); code != http.StatusNotFound || header != "catalog_release_not_found" {
		t.Fatalf("unknown version = %d %s, want 404 catalog_release_not_found", code, header)
	}
	if code, header, _ := getPage(t, r, "/_mirror/projects/nope"); code != http.StatusNotFound || header != "catalog_project_not_found" {
		t.Fatalf("unknown project = %d %s, want 404 catalog_project_not_found", code, header)
	}

	// 状态页给出目录计数；接入页给出指引且不泄露密钥。
	code, _, status := getPage(t, r, "/_mirror/status")
	if code != http.StatusOK || !strings.Contains(status, "原站") {
		t.Fatalf("status page = %d: %s", code, head(status))
	}
	code, _, setup := getPage(t, r, "/_mirror/setup/downstream")
	if code != http.StatusOK || !strings.Contains(setup, "upstream_base_url") {
		t.Fatalf("setup page = %d: %s", code, head(setup))
	}
	// 页面里不能出现真实凭据值或密钥材料（提到 /v1/admin/nodes 这个路由名是合法的）。
	for name, page := range map[string]string{"status": status, "setup": setup} {
		if strings.Contains(page, "ops-token") {
			t.Fatalf("%s page leaked the admin token", name)
		}
		if run := secretRun(page); run != "" {
			t.Fatalf("%s page looks like it leaked key material: %q", name, run)
		}
	}
	// 缓存上界既进 Cache-Control，也印在状态页。
	if !strings.Contains(status, "秒") {
		t.Fatal("status page does not state the cache bound")
	}
}

// secretRun 返回页面里第一段像密钥材料的连续 base64 串（≥40 字符），没有则空。
// 目录页只该出现短摘要与规范 URL，出现这种长度即视为泄密。
func secretRun(page string) string {
	start := -1
	for i := 0; i <= len(page); i++ {
		base64Char := i < len(page) && (page[i] >= 'A' && page[i] <= 'Z' ||
			page[i] >= 'a' && page[i] <= 'z' || page[i] >= '0' && page[i] <= '9' ||
			page[i] == '+' || page[i] == '/' || page[i] == '=')
		if !base64Char {
			if start >= 0 && i-start >= 40 {
				return page[start:i]
			}
			start = -1
			continue
		}
		if start < 0 {
			start = i
		}
	}
	return ""
}

// head 截断页面正文，避免失败输出把整个 HTML 打进日志。
func head(s string) string {
	if len(s) > 600 {
		return s[:600] + "…"
	}
	return s
}

// TestWebsitePrivateNodeGivesNoAnonymousLinks 覆盖规格 §3：站点开关与匿名
// 读取彼此独立——node.public 关闭时页面照常公开，但不把产物渲染成下载链接。
func TestWebsitePrivateNodeGivesNoAnonymousLinks(t *testing.T) {
	cfg := siteConfig()
	cfg.Node.Public = false
	srv, r, st := newRootNodeServer(t, cfg)
	seedCatalog(t, st)
	if srv.SiteSummary().AnonymousReads {
		t.Fatal("SiteSummary.AnonymousReads must follow node.public")
	}

	code, _, body := getPage(t, r, "/_mirror/releases/app/1.0.0")
	if code != http.StatusOK {
		t.Fatalf("private node release page = %d", code)
	}
	if strings.Contains(body, `href="/app/release/1.0.0/linux-amd64"`) {
		t.Fatal("private node rendered an executable download link for anonymous visitors")
	}
	if !strings.Contains(body, "本节点（取件需凭据）") || !strings.Contains(body, "未开放匿名取件") {
		t.Fatalf("private node page does not say why there is no link: %s", head(body))
	}
	// 页面宣称"取件需凭据"必须是真的：匿名打规范 URL 拿不到字节。
	req := httptest.NewRequest(http.MethodGet, "/app/release/1.0.0/linux-amd64", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatal("anonymous artifact read succeeded on a private node")
	}
	// 目录仍然公开可浏览（只有下载面受限）。
	if code, _, _ := getPage(t, r, "/_mirror/projects/app"); code != http.StatusOK {
		t.Fatalf("private node project page = %d, want 200", code)
	}
}

// TestWebsiteLimitedExposure 覆盖 limited 白名单：名单外项目既不在索引里出现，
// 直达路径也按 catalog_project_not_found 拒绝（不区分“隐藏”与“不存在”）。
func TestWebsiteLimitedExposure(t *testing.T) {
	cfg := siteConfig()
	cfg.Website.Exposure = "limited"
	cfg.Website.Projects = []string{"app"}
	srv, r, st := newRootNodeServer(t, cfg)
	seedCatalog(t, st)
	if got := srv.SiteSummary().Exposure; got != "limited" {
		t.Fatalf("exposure = %q, want limited", got)
	}

	code, _, projects := getPage(t, r, "/_mirror/projects")
	if code != http.StatusOK {
		t.Fatalf("projects page = %d", code)
	}
	if !strings.Contains(projects, "app") || strings.Contains(projects, "internal-tool") {
		t.Fatalf("limited exposure listed the wrong projects: %s", head(projects))
	}
	if code, header, _ := getPage(t, r, "/_mirror/projects/internal-tool"); code != http.StatusNotFound || header != "catalog_project_not_found" {
		t.Fatalf("hidden project = %d %s, want 404 catalog_project_not_found", code, header)
	}
	if code, header, _ := getPage(t, r, "/_mirror/releases/internal-tool/0.9.0"); code != http.StatusNotFound || header != "catalog_project_not_found" {
		t.Fatalf("hidden project release = %d %s, want 404 catalog_project_not_found", code, header)
	}
}
