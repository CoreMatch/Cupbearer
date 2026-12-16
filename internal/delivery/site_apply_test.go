package delivery

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"HA-Cupbearer/internal/config"
	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/manifest"
	"HA-Cupbearer/internal/models"
	"HA-Cupbearer/internal/panelguard"
)

// applyPanel 是站点执行器的有状态测试替身（failing test doubles，§8 Stage 3）。
type applyPanel struct {
	mu sync.Mutex
	// 行为开关
	createTransportFail bool // 首次 site-create 传输层失败（无信封）
	verifyOutcomes      []bool
	restoreFails        bool
	// 面板侧事实
	created       bool
	root, domain  string
	domains       []string
	backupDir     string
	restoreDirs   []string
	retirement    map[string]any
	retiredMarker bool
	certCalls     int
}

func (p *applyPanel) runner() panelguard.SiteRunner {
	envelope := func(data map[string]any) []byte {
		raw, _ := json.Marshal(map[string]any{"status": true, "msg": "", "data": data})
		return raw
	}
	return func(_ context.Context, _ string, args []string, stdin []byte) ([]byte, []byte, error) {
		if len(args) >= 4 && args[3] == "ping" {
			actions := map[string]any{}
			for _, op := range []string{"site-inspect", "site-create", "site-bind", "site-configure",
				"site-cert", "site-verify", "site-restore", "site-remove"} {
				actions[op] = map[string]any{"enabled": true}
			}
			return envelope(map[string]any{"site_capabilities": map[string]any{
				"schema_version": 1, "server": "apache", "actions": actions,
			}}), nil, nil
		}
		var body map[string]any
		if err := json.Unmarshal(stdin, &body); err != nil {
			return nil, nil, err
		}
		op := args[len(args)-1]
		p.mu.Lock()
		defer p.mu.Unlock()
		switch op {
		case "site-inspect":
			var retired any
			if p.retiredMarker {
				retired = map[string]any{"execution_id": "retire-1", "plan_digest": "sha256:plan"}
			}
			if !p.created {
				return envelope(map[string]any{"registered": false, "record": nil, "retired": retired,
					"panel": nil, "vhosts": []any{}}), nil, nil
			}
			return envelope(map[string]any{
				"registered": true, "retired": retired,
				"record": map[string]any{"panel_id": 7, "panel_name": p.domain, "root": p.root},
				"panel":  map[string]any{"panel_id": 7, "panel_name": p.domain, "docroot": p.root, "domains": p.domains},
				"vhosts": []any{},
			}), nil, nil
		case "site-create":
			if p.createTransportFail {
				p.createTransportFail = false
				return nil, []byte("plugin process died mid-call"), fmt.Errorf("signal: killed")
			}
			p.created = true
			p.root, _ = body["root"].(string)
			p.domain, _ = body["domain"].(string)
			p.domains = []string{p.domain}
			return envelope(map[string]any{"action": "created", "panel_id": 7,
				"panel_name": p.domain, "root": p.root, "domains": p.domains}), nil, nil
		case "site-bind":
			for _, a := range body["add"].([]any) {
				if s, _ := a.(string); s != "" {
					p.domains = append(p.domains, s)
				}
			}
			return envelope(map[string]any{"action": "bound", "domains": p.domains}), nil, nil
		case "site-configure":
			p.backupDir = "/fake/recovery/" + filepath.Base(filepath.Dir(p.root))
			return envelope(map[string]any{"action": "configured",
				"backup_dir": p.backupDir, "reload": "apachectl"}), nil, nil
		case "site-verify":
			ok := true
			if len(p.verifyOutcomes) > 0 {
				ok = p.verifyOutcomes[0]
				p.verifyOutcomes = p.verifyOutcomes[1:]
			}
			failures := []string{}
			if !ok {
				failures = []string{"status"}
			}
			return envelope(map[string]any{"ok": ok, "results": []any{
				map[string]any{"ok": ok, "domain": p.domain, "path": "/", "port": 443, "failures": failures},
			}}), nil, nil
		case "site-restore":
			dir, _ := body["backup_dir"].(string)
			p.restoreDirs = append(p.restoreDirs, dir)
			if p.restoreFails {
				raw, _ := json.Marshal(map[string]any{"status": false, "msg": "restore boom",
					"data": map[string]any{"code": "site_recovery_failed"}})
				return raw, nil, nil
			}
			return envelope(map[string]any{"action": "restored"}), nil, nil
		case "site-remove":
			p.retirement, _ = body["retirement"].(map[string]any)
			p.created = false
			return envelope(map[string]any{"action": "removed", "panel_id": 7,
				"content_preserved": true}), nil, nil
		case "site-cert":
			p.certCalls++
			return envelope(map[string]any{"action": "installed", "domains": p.domains,
				"backup_dir": "/fake/recovery/cert",
				"certificate": map[string]any{
					"public_key_sha256": "ab12cd34", "san": p.domains,
					"not_before": "Jan  1 00:00:05 2026 GMT",
					"not_after":  "Jan  1 00:00:05 2027 GMT",
				}}), nil, nil
		}
		return nil, nil, fmt.Errorf("apply fake: unexpected op %q", op)
	}
}

// newApplyService 构造带面板替身与本地归档注入的执行器服务；
// 返回的 *[]byte 可在两次 stage 之间换内容。
func newApplyService(t *testing.T, panel *applyPanel) (*Service, string, *[]byte) {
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
	var archive []byte
	svc, err := New(Options{
		Config:      models.DeliveryConfig{StateDir: filepath.Join(dir, "deliveries")},
		Credentials: &config.Credentials{GrailReadToken: "read-token"},
		Engine:      newFakeEngine(dir),
		PanelGuard:  models.PanelGuardConfig{Enabled: true, PythonBin: py, PluginDir: plugin},
		SiteRunner:  panel.runner(),
		FetchSiteArtifact: func(_ context.Context, _ *manifest.Manifest, _ *config.Credentials, dst string) error {
			return os.WriteFile(dst, archive, 0o644)
		},
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	return svc, dir, &archive
}

func testDigest(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func grailSpec(base, digest string) *SiteStepSpec {
	return &SiteStepSpec{
		SiteID: "portal", Domain: "portal.example.test",
		Base: base, Root: filepath.Join(base, "current"),
		Artifact: &model.DeliveryArtifact{Project: "portal", Channel: "release", Version: "1.0.0",
			Resource: "web-dist", Digest: digest, Size: 4096},
		Spec:       map[string]any{"routing": "static", "index": "index.html"},
		SpecDigest: testDigest("spec"),
		Checks:     []SiteProbe{{Path: "/", Status: 200, File: "index.html"}},
	}
}

func siteArchive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for name, content := range files {
		hdr := &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content))}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	tw.Close()
	zw.Close()
	return buf.Bytes()
}

// TestSiteApplyGrailFlowCommitsFacts 走通 grail 全链：创建→staged→激活→
// 配置→终验，验证不可变发布目录、current 指针、事实提交与意图清空。
func TestSiteApplyGrailFlowCommitsFacts(t *testing.T) {
	panel := &applyPanel{}
	svc, dir, archive := newApplyService(t, panel)
	*archive = siteArchive(t, map[string]string{"index.html": "<html>home</html>", "assets/app.js": "console.log(1);\n"})
	base := filepath.Join(dir, "srv", "portal")
	digest := testDigest("release-a")
	spec := grailSpec(base, digest)
	ctx := context.Background()
	for _, check := range []string{"site:create", "site:stage", "site:activate", "site:configure", "site:verify"} {
		res := svc.runSiteStep(ctx, Step{Name: "s-" + check, Check: check, Site: spec}, "exec-1", "")
		if !res.OK {
			t.Fatalf("%s failed: %s (%s)", check, res.Detail, res.DetailCode)
		}
	}
	relDir := filepath.Join(base, "releases", strings.TrimPrefix(digest, "sha256:"))
	if _, err := os.Stat(filepath.Join(relDir, "index.html")); err != nil {
		t.Fatalf("release content missing: %v", err)
	}
	if link, err := os.Readlink(filepath.Join(base, "current")); err != nil || link != relDir {
		t.Fatalf("current pointer wrong: %v -> %s", err, link)
	}
	fi, err := os.Stat(filepath.Join(relDir, "index.html"))
	if err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("release file mode: %v %v", fi, err)
	}
	st, err := svc.siteState("portal")
	if err != nil || st == nil {
		t.Fatalf("state missing: %v", err)
	}
	if st.State != "healthy" || st.Ownership != "owned" || st.ArtifactDigest != digest {
		t.Fatalf("committed facts wrong: %+v", st)
	}
	if st.ActivationIntent != nil || st.CreationIntent != nil || st.PendingBackupDir != "" {
		t.Fatalf("intents not cleared: %+v", st)
	}
	if len(st.Releases) != 1 || !st.Releases[0].Active {
		t.Fatalf("releases: %+v", st.Releases)
	}
}

// TestSiteVerifyFailureRecoversPointerAndConfig 终验失败必须 commit-or-recover：
// 指针回旧发布、恢复本次 configure 备份、复核通过，状态 degraded、错误如实。
func TestSiteVerifyFailureRecoversPointerAndConfig(t *testing.T) {
	panel := &applyPanel{}
	svc, dir, archive := newApplyService(t, panel)
	base := filepath.Join(dir, "srv", "portal")
	digestA, digestB := testDigest("a"), testDigest("b")
	ctx := context.Background()
	*archive = siteArchive(t, map[string]string{"index.html": "<html>a</html>"})
	specA := grailSpec(base, digestA)
	for _, check := range []string{"site:create", "site:stage", "site:activate", "site:configure", "site:verify"} {
		if res := svc.runSiteStep(ctx, Step{Name: check, Check: check, Site: specA}, "e1", ""); !res.OK {
			t.Fatalf("baseline %s: %s (%s)", check, res.Detail, res.DetailCode)
		}
	}
	*archive = siteArchive(t, map[string]string{"index.html": "<html>b</html>"})
	specB := grailSpec(base, digestB)
	for _, check := range []string{"site:stage", "site:activate", "site:configure"} {
		if res := svc.runSiteStep(ctx, Step{Name: check, Check: check, Site: specB}, "e2", ""); !res.OK {
			t.Fatalf("second %s: %s (%s)", check, res.Detail, res.DetailCode)
		}
	}
	panel.verifyOutcomes = []bool{false, true} // 终验失败 → 恢复后复核通过
	res := svc.runSiteStep(ctx, Step{Name: "site:verify", Check: "site:verify", Site: specB}, "e2", "")
	if res.OK {
		t.Fatal("verify failure must never be recorded as success")
	}
	if res.DetailCode != "site_verify_failed" {
		t.Fatalf("detail code: %s (%s)", res.DetailCode, res.Detail)
	}
	oldDir := filepath.Join(base, "releases", strings.TrimPrefix(digestA, "sha256:"))
	if link, err := os.Readlink(filepath.Join(base, "current")); err != nil || link != oldDir {
		t.Fatalf("current not restored: %v -> %s", err, link)
	}
	if len(panel.restoreDirs) == 0 || panel.restoreDirs[len(panel.restoreDirs)-1] != panel.backupDir {
		t.Fatalf("config restore not called with pending backup: %v vs %s", panel.restoreDirs, panel.backupDir)
	}
	st, _ := svc.siteState("portal")
	if st.State != "degraded" || st.PendingReasonCode != "site_verify_failed" || st.ActivationIntent != nil {
		t.Fatalf("state after failed verify: %+v", st)
	}
}

// TestSiteVerifyFailureRecoveryBrokenReportsRecoveryFailed 恢复本身失败时
// 必须升级为 site_recovery_failed，绝不粉饰。
func TestSiteVerifyFailureRecoveryBrokenReportsRecoveryFailed(t *testing.T) {
	panel := &applyPanel{}
	svc, dir, archive := newApplyService(t, panel)
	base := filepath.Join(dir, "srv", "portal")
	ctx := context.Background()
	*archive = siteArchive(t, map[string]string{"index.html": "<html>a</html>"})
	specA := grailSpec(base, testDigest("a"))
	for _, check := range []string{"site:create", "site:stage", "site:activate", "site:configure", "site:verify"} {
		if res := svc.runSiteStep(ctx, Step{Name: check, Check: check, Site: specA}, "e1", ""); !res.OK {
			t.Fatalf("baseline %s: %s", check, res.Detail)
		}
	}
	*archive = siteArchive(t, map[string]string{"index.html": "<html>b</html>"})
	specB := grailSpec(base, testDigest("b"))
	for _, check := range []string{"site:stage", "site:activate", "site:configure"} {
		if res := svc.runSiteStep(ctx, Step{Name: check, Check: check, Site: specB}, "e2", ""); !res.OK {
			t.Fatalf("second %s: %s", check, res.Detail)
		}
	}
	panel.verifyOutcomes = []bool{false, false} // 终验失败，恢复后复核也失败
	res := svc.runSiteStep(ctx, Step{Name: "site:verify", Check: "site:verify", Site: specB}, "e2", "")
	if res.OK || res.DetailCode != "site_recovery_failed" {
		t.Fatalf("broken recovery must report site_recovery_failed, got ok=%v code=%s", res.OK, res.DetailCode)
	}
	st, _ := svc.siteState("portal")
	if st.State != "degraded" || st.PendingReasonCode != "site_recovery_failed" {
		t.Fatalf("state: %+v", st)
	}
}

// TestSiteCreateTransportFailureReadBackRecovers 传输层失败后只读回查：
// 插件登记与意图完全一致才认领（action=recovered），绝不盲目重建。
func TestSiteCreateTransportFailureReadBackRecovers(t *testing.T) {
	panel := &applyPanel{createTransportFail: true}
	svc, dir, _ := newApplyService(t, panel)
	base := filepath.Join(dir, "srv", "portal")
	spec := grailSpec(base, testDigest("a"))
	// 模拟插件实际已创建成功（响应丢失）：回查应认出归属。
	panel.created = true
	panel.root = spec.Root
	panel.domain = spec.Domain
	res := svc.runSiteStep(context.Background(), Step{Name: "create", Check: "site:create", Site: spec}, "e1", "")
	if !res.OK {
		t.Fatalf("read-back recovery failed: %s (%s)", res.Detail, res.DetailCode)
	}
	if !strings.Contains(res.Detail, "recovered") {
		t.Fatalf("unexpected detail: %s", res.Detail)
	}
	st, _ := svc.siteState("portal")
	if st.Ownership != "owned" || st.CreationIntent != nil {
		t.Fatalf("state after read-back: %+v", st)
	}
}

// TestSiteCreateTransportFailureWithoutProofKeepsIntent 回查证明不了归属时
// 保留创建意图交人工核对，绝不认领也绝不重建。
func TestSiteCreateTransportFailureWithoutProofKeepsIntent(t *testing.T) {
	panel := &applyPanel{createTransportFail: true}
	svc, dir, _ := newApplyService(t, panel)
	spec := grailSpec(filepath.Join(dir, "srv", "portal"), testDigest("a"))
	res := svc.runSiteStep(context.Background(), Step{Name: "create", Check: "site:create", Site: spec}, "e1", "")
	if res.OK || res.DetailCode != "site_recovery_failed" {
		t.Fatalf("unproven create outcome must fail honestly: %+v", res)
	}
	st, _ := svc.siteState("portal")
	if st == nil || st.CreationIntent == nil {
		t.Fatalf("creation intent must be kept for read-back, got: %+v", st)
	}
}

// TestSiteRemoveRequiresApprovalEvidence 退役必须携带审批证据（plan_digest），
// 且 retire-verify 要同时证明登记缺席与受控退役标记在位。
func TestSiteRemoveRequiresApprovalEvidence(t *testing.T) {
	panel := &applyPanel{}
	svc, dir, archive := newApplyService(t, panel)
	*archive = siteArchive(t, map[string]string{"index.html": "<html>a</html>"})
	base := filepath.Join(dir, "srv", "portal")
	spec := grailSpec(base, testDigest("a"))
	ctx := context.Background()
	res := svc.runSiteStep(ctx, Step{Name: "remove", Check: "site:remove", Site: spec}, "e1", "")
	if res.OK || res.DetailCode != "site_approval_required" {
		t.Fatalf("remove without plan digest must require approval: %+v", res)
	}
	for _, check := range []string{"site:create", "site:stage", "site:activate", "site:configure", "site:verify"} {
		if r := svc.runSiteStep(ctx, Step{Name: check, Check: check, Site: spec}, "e1", ""); !r.OK {
			t.Fatalf("setup %s: %s", check, r.Detail)
		}
	}
	res = svc.runSiteStep(ctx, Step{Name: "remove", Check: "site:remove", Site: spec}, "e1", "sha256:plan")
	if !res.OK {
		t.Fatalf("remove with evidence failed: %s (%s)", res.Detail, res.DetailCode)
	}
	if panel.retirement["plan_digest"] != "sha256:plan" {
		t.Fatalf("retirement evidence not forwarded: %v", panel.retirement)
	}
	st, _ := svc.siteState("portal")
	if !st.Retired || st.State != "retired" {
		t.Fatalf("state after remove: %+v", st)
	}
	// 登记缺席但退役标记缺失 → 无法证明受控退役
	res = svc.runSiteStep(ctx, Step{Name: "retire-verify", Check: "site:retire-verify", Site: spec}, "e1", "")
	if res.OK || res.DetailCode != "site_removal_unsafe" {
		t.Fatalf("missing retirement marker must block: %+v", res)
	}
	panel.retiredMarker = true
	res = svc.runSiteStep(ctx, Step{Name: "retire-verify", Check: "site:retire-verify", Site: spec}, "e1", "")
	if !res.OK {
		t.Fatalf("retire-verify with marker failed: %s", res.Detail)
	}
}

// TestSiteActivateGuardsCurrentPointer current 是非空真实目录（非本实例
// staged 内容）时拒绝接管；空真实目录（面板创建）则替换为符号链接。
func TestSiteActivateGuardsCurrentPointer(t *testing.T) {
	panel := &applyPanel{}
	svc, dir, archive := newApplyService(t, panel)
	*archive = siteArchive(t, map[string]string{"index.html": "<html>a</html>"})
	base := filepath.Join(dir, "srv", "portal")
	spec := grailSpec(base, testDigest("a"))
	ctx := context.Background()
	if res := svc.runSiteStep(ctx, Step{Name: "create", Check: "site:create", Site: spec}, "e1", ""); !res.OK {
		t.Fatalf("create: %s", res.Detail)
	}
	if res := svc.runSiteStep(ctx, Step{Name: "stage", Check: "site:stage", Site: spec}, "e1", ""); !res.OK {
		t.Fatalf("stage: %s", res.Detail)
	}
	// 非空真实目录 → 拒绝（模拟面板在 root 处创建了带内容的真实目录）
	current := filepath.Join(base, "current")
	if err := os.MkdirAll(current, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(current, "foreign.html"), []byte("not mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := svc.runSiteStep(ctx, Step{Name: "activate", Check: "site:activate", Site: spec}, "e1", "")
	if res.OK || res.DetailCode != "site_ownership_conflict" {
		t.Fatalf("must refuse to replace foreign content: %+v", res)
	}
	// 清空后（面板创建的空目录）→ 替换为指针
	if err := os.Remove(filepath.Join(current, "foreign.html")); err != nil {
		t.Fatal(err)
	}
	res = svc.runSiteStep(ctx, Step{Name: "activate", Check: "site:activate", Site: spec}, "e1", "")
	if !res.OK {
		t.Fatalf("activate over empty panel dir failed: %s (%s)", res.Detail, res.DetailCode)
	}
	if link, err := os.Readlink(current); err != nil || !strings.HasSuffix(link, strings.TrimPrefix(spec.Artifact.Digest, "sha256:")) {
		t.Fatalf("current not pointed at release: %v -> %s", err, link)
	}
}

// TestExtractSiteArchiveSafety 解包硬防线（§5 stage）：逃逸/链接/隐藏控制
// 文件/可执行处理器/特权位/重复条目一律拒绝；落盘权限不信任归档位。
func TestExtractSiteArchiveSafety(t *testing.T) {
	cases := []struct {
		name    string
		headers []tar.Header
		wantErr bool
	}{
		{"traversal", []tar.Header{{Name: "../evil.txt", Typeflag: tar.TypeReg, Size: 2}}, true},
		{"absolute", []tar.Header{{Name: "/etc/evil.txt", Typeflag: tar.TypeReg, Size: 2}}, true},
		{"hidden control", []tar.Header{{Name: ".htaccess", Typeflag: tar.TypeReg, Size: 2}}, true},
		{"php handler", []tar.Header{{Name: "index.php", Typeflag: tar.TypeReg, Size: 2}}, true},
		{"symlink", []tar.Header{{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}}, true},
		{"hardlink", []tar.Header{{Name: "hl", Typeflag: tar.TypeLink, Linkname: "index.html"}}, true},
		{"setuid", []tar.Header{{Name: "tool.sh", Typeflag: tar.TypeReg, Mode: 0o4755, Size: 2}}, true},
		{"duplicate", []tar.Header{
			{Name: "a.txt", Typeflag: tar.TypeReg, Size: 2},
			{Name: "./a.txt", Typeflag: tar.TypeReg, Size: 2},
		}, true},
		{"deep escape", []tar.Header{{Name: "x/../../y.txt", Typeflag: tar.TypeReg, Size: 2}}, true},
		{"good", []tar.Header{
			{Name: "assets/", Typeflag: tar.TypeDir, Mode: 0o777},
			{Name: "index.html", Typeflag: tar.TypeReg, Mode: 0o666, Size: 2},
			{Name: "assets/app.js", Typeflag: tar.TypeReg, Mode: 0o755, Size: 2},
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			zw := gzip.NewWriter(&buf)
			tw := tar.NewWriter(zw)
			for _, h := range tc.headers {
				if err := tw.WriteHeader(&h); err != nil {
					t.Fatal(err)
				}
				if h.Typeflag == tar.TypeReg {
					if _, err := tw.Write([]byte("xy")); err != nil {
						t.Fatal(err)
					}
				}
			}
			tw.Close()
			zw.Close()
			path := filepath.Join(t.TempDir(), "a.tar.gz")
			if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
				t.Fatal(err)
			}
			dst := filepath.Join(t.TempDir(), "content")
			if err := os.Mkdir(dst, 0o755); err != nil {
				t.Fatal(err)
			}
			_, _, err := extractSiteArchive(path, dst)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("unsafe archive accepted: %+v", tc.headers)
				}
				return
			}
			if err != nil {
				t.Fatalf("safe archive rejected: %v", err)
			}
			fi, err := os.Stat(filepath.Join(dst, "index.html"))
			if err != nil || fi.Mode().Perm() != 0o644 {
				t.Fatalf("file mode must be forced 0644: %v %v", fi, err)
			}
			di, err := os.Stat(filepath.Join(dst, "assets"))
			if err != nil || di.Mode().Perm() != 0o755 {
				t.Fatalf("dir mode must be forced 0755: %v %v", di, err)
			}
		})
	}
}
