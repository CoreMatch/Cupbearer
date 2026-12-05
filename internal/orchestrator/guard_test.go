package orchestrator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"HA-Cupbearer/internal/manifest"
	"HA-Cupbearer/internal/models"
	"HA-Cupbearer/internal/panelguard"
	"HA-Cupbearer/internal/tinyvisor"
)

// newStubGuard 把守卫客户端的 exec 换成记录器：返回客户端与参数流水账。
// replies 按子命令给出插件的信封 JSON，缺省视为 status=true。
func newStubGuard(t *testing.T, replies map[string]string) (*panelguard.Client, *[]string) {
	t.Helper()
	dir := t.TempDir()
	py := filepath.Join(dir, "python")
	plugin := filepath.Join(dir, "plugin")
	if err := os.MkdirAll(plugin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{py, filepath.Join(plugin, "cli.py")} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var calls []string
	c := panelguard.NewWithRunner(panelguard.Options{PythonBin: py, PluginDir: plugin},
		func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
			sub := ""
			if len(args) > 3 {
				sub = args[3]
			}
			calls = append(calls, sub+" "+strings.Join(args[4:], " "))
			body, ok := replies[sub]
			if !ok {
				body = `{"status":true,"msg":"ok","data":{"code":"ok","new_pid":999}}`
			}
			return []byte(body), nil, nil
		})
	return c, &calls
}

// guardTestManifest 造一个面板纳管项目：安装根在临时目录，current 已指向 1.0.0。
func guardTestManifest(t *testing.T) (*manifest.Manifest, string, string) {
	t.Helper()
	root := t.TempDir()
	rel := releaseDir(root, "1.0.0")
	if err := os.MkdirAll(rel, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(rel, "svc")
	if err := os.WriteFile(bin, []byte("binary-v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("binary-v1"))
	if err := os.Symlink(filepath.Join("releases", "1.0.0"), filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}
	m := &manifest.Manifest{
		ManifestVersion: 1,
		Kind:            "service",
		Project:         "svc",
		ServiceVersion:  "1.0.0",
		Baremetal: manifest.Baremetal{
			Process: manifest.ProcessSpec{
				Manager: "aapanel",
				Panel:   &manifest.PanelSpec{ProjectName: "SvcPanel", StartMode: "native"},
			},
			Install:  manifest.InstallSpec{Root: root, BinaryName: "svc"},
			Artifact: manifest.ArtifactSpec{Source: "local_path"},
		},
		Facts: manifest.Facts{
			Ports: []manifest.Port{{Name: "http", Port: 2778, Exposure: "loopback"}},
			Health: manifest.Health{HTTP: &manifest.HTTPProbe{
				PortName: "http", Path: "/healthz", ExpectStatus: 204, TimeoutSeconds: 400,
			}},
		},
	}
	return m, root, hex.EncodeToString(sum[:])
}

func TestEffectivePanelGating(t *testing.T) {
	m, _, _ := guardTestManifest(t)
	o := &Orchestrator{cfg: &models.Config{}}

	// 开关未开：即便清单声明了 panel，也保持只读 foreign。
	if eff := o.effective(m); eff.panelProject != "" {
		t.Fatalf("panelProject=%q with panel_guard disabled, want empty", eff.panelProject)
	}
	o.cfg.Orchestration.PanelGuard.Enabled = true
	if eff := o.effective(m); eff.panelProject != "SvcPanel" || eff.panelStartMode != "native" {
		t.Fatalf("effective = %+v", eff)
	}

	// 未声明 panel 的 aapanel 项目仍只读。
	plain := *m
	plain.Baremetal.Process.Panel = nil
	if eff := o.effective(&plain); eff.panelProject != "" {
		t.Fatalf("undeclared aapanel became guard-managed: %+v", eff)
	}

	// 容器形态不接守卫。
	container := *m
	container.Runtime = "container"
	if eff := o.effective(&container); eff.panelProject != "" {
		t.Fatalf("container project wired to panel guard: %+v", eff)
	}
}

func TestOverrideInjectsPanelWiring(t *testing.T) {
	m, _, _ := guardTestManifest(t)
	m.Baremetal.Process.Panel = nil
	o := &Orchestrator{cfg: &models.Config{}}
	o.cfg.Orchestration.PanelGuard.Enabled = true
	o.cfg.Orchestration.Overrides = map[string]models.ProjectOverride{
		"svc": {Manager: "aapanel", PanelManaged: true},
	}
	resolved := o.resolveManifest(m)
	if resolved.Baremetal.Process.Panel == nil {
		t.Fatal("override did not inject baremetal.process.panel")
	}
	if m.Baremetal.Process.Panel != nil {
		t.Fatal("override mutated the source manifest")
	}
	eff := o.effective(resolved)
	if eff.panelProject != "svc" {
		t.Fatalf("panelProject = %q, want manifest project name", eff.panelProject)
	}
}

func TestGuardRequestComposition(t *testing.T) {
	m, root, wantSHA := guardTestManifest(t)
	o := &Orchestrator{cfg: &models.Config{}}
	o.cfg.Orchestration.PanelGuard.Enabled = true
	o.guard, _ = newStubGuard(t, nil)
	eff := o.effective(m)

	req, err := o.guardRequest(m, eff, "20261206-101112", "")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, "current", "svc"); req.ExpectedExe != want {
		t.Fatalf("ExpectedExe = %q, want %q", req.ExpectedExe, want)
	}
	if req.ExpectedSha256 != wantSHA {
		t.Fatalf("ExpectedSha256 = %q, want on-disk %q", req.ExpectedSha256, wantSHA)
	}
	if req.Project != "SvcPanel" || req.StartMode != "native" {
		t.Fatalf("panel wiring = %+v", req)
	}
	if req.HealthURL != "http://127.0.0.1:2778/healthz" || req.HealthExpect != 204 {
		t.Fatalf("health wiring = %q %d", req.HealthURL, req.HealthExpect)
	}
	// 120s 的 CLI 调用预算要为停机和收尾预留时间。
	if req.StartTimeout != 100*time.Second {
		t.Fatalf("StartTimeout = %v, want clamped 100s", req.StartTimeout)
	}
	if req.StopTimeout > 60*time.Second || req.StopTimeout <= 0 {
		t.Fatalf("StopTimeout = %v outside plugin bounds", req.StopTimeout)
	}
	if req.RequestID != "20261206-101112/svc" {
		t.Fatalf("RequestID = %q", req.RequestID)
	}

	// 无健康声明时不传 health_url，插件跳过该步骤。
	noHealth := *m
	noHealth.Facts.Health.HTTP = nil
	nh, err := o.guardRequest(&noHealth, o.effective(&noHealth), "r", strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	if nh.HealthURL != "" || nh.HealthExpect != 0 {
		t.Fatalf("health must stay unset: %+v", nh)
	}
	if nh.ExpectedSha256 != strings.Repeat("a", 64) {
		t.Fatalf("explicit sha ignored: %q", nh.ExpectedSha256)
	}
}

func TestGuardRequestRejectsUnwiredProject(t *testing.T) {
	m, _, _ := guardTestManifest(t)
	o := &Orchestrator{cfg: &models.Config{}, guard: nil}
	if _, err := o.guardRequest(m, o.effective(m), "r", ""); err == nil {
		t.Fatal("unwired project accepted by guard request builder")
	}
}

func TestRestartBaremetalRoutesByChannel(t *testing.T) {
	m, _, wantSHA := guardTestManifest(t)
	o := &Orchestrator{cfg: &models.Config{}}
	o.cfg.Orchestration.PanelGuard.Enabled = true

	// tinyvisor 侧任何命中都视为路由错误。
	var tvHits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tvHits++
		http.Error(w, "tinyvisor must not be used", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	o.tv = tinyvisor.New(srv.URL, "key")

	guard, calls := newStubGuard(t, nil)
	o.guard = guard
	eff := o.effective(m)
	detail, err := o.restartBaremetal(context.Background(), "run-1", m, eff, wantSHA)
	if err != nil {
		t.Fatalf("guard restart: %v (%s)", err, detail)
	}
	if tvHits != 0 {
		t.Fatalf("tinyvisor hit %d times for a guard-managed project", tvHits)
	}
	if !strings.Contains(detail, "panel guard SvcPanel") || !strings.Contains(detail, "pid 999") {
		t.Fatalf("detail = %q", detail)
	}
	joined := strings.Join(*calls, " | ")
	if !strings.Contains(joined, "restart --project SvcPanel") {
		t.Fatalf("guard call args = %q", joined)
	}

	// 未纳管项目回到 tinyvisor 通道。
	plain := *m
	plain.Baremetal.Process.Panel = nil
	detail, err = o.restartBaremetal(context.Background(), "run-1", &plain, o.effective(&plain), wantSHA)
	if tvHits == 0 {
		t.Fatalf("tinyvisor untouched; detail=%q err=%v", detail, err)
	}
	if strings.Contains(detail, "panel guard") {
		t.Fatalf("undeclared project routed to guard: %q", detail)
	}
}

func TestAutoRollbackUsesItsOwnGuardRequestID(t *testing.T) {
	m, _, sha := guardTestManifest(t)
	o := &Orchestrator{cfg: &models.Config{}}
	o.cfg.Orchestration.PanelGuard.Enabled = true
	var calls *[]string
	o.guard, calls = newStubGuard(t, nil)
	eff := o.effective(m)
	ctx := context.Background()

	if _, err := o.restartBaremetal(ctx, "run-1", m, eff, sha); err != nil {
		t.Fatal(err)
	}
	res := &ProjectResult{}
	o.autoRollback(ctx, "run-1", m, eff, res, readActiveVersion(eff.root))
	if len(*calls) != 2 {
		t.Fatalf("expected two guard calls, got %v, result %+v", *calls, res)
	}
	if !strings.Contains((*calls)[0], "--request-id run-1/svc ") ||
		!strings.Contains((*calls)[1], "--request-id run-1/auto-rollback/svc ") {
		t.Fatalf("unexpected request IDs: %v", *calls)
	}
}

func TestRestartViaGuardReportsPluginCode(t *testing.T) {
	m, _, wantSHA := guardTestManifest(t)
	o := &Orchestrator{cfg: &models.Config{}}
	o.cfg.Orchestration.PanelGuard.Enabled = true
	o.guard, _ = newStubGuard(t, map[string]string{
		"restart": `{"status":false,"msg":"拒绝重启","data":{"code":"exe_mismatch","project_exe":"/other/path"}}`,
	})
	_, err := o.restartViaGuard(context.Background(), m, o.effective(m), "run-1", wantSHA)
	if !panelguard.IsCode(err, panelguard.CodeExeMismatch) {
		t.Fatalf("err = %v, want exe_mismatch failure", err)
	}
	if txt := guardFailureText(err); !strings.Contains(txt, "exe_mismatch") {
		t.Fatalf("guardFailureText = %q", txt)
	}
}

func TestCheckPanelProject(t *testing.T) {
	m, root, _ := guardTestManifest(t)
	o := &Orchestrator{cfg: &models.Config{}}
	o.cfg.Orchestration.PanelGuard.Enabled = true
	eff := o.effective(m)
	exe := filepath.Join(root, "current", "svc")

	cases := []struct {
		name    string
		list    string
		wantOK  bool
		wantSub string
	}{
		{"missing", `{"status":true,"msg":"ok","data":{"projects":[]}}`, false, "not found"},
		{"not-allowlisted", `{"status":true,"msg":"ok","data":{"projects":[{"name":"SvcPanel","allowlisted":false,"exe":"` + exe + `","status":"stopped"}]}}`, false, "not allowlisted"},
		{"exe-drift", `{"status":true,"msg":"ok","data":{"projects":[{"name":"SvcPanel","allowlisted":true,"exe":"/www/wwwroot/other/current/svc","status":"running"}]}}`, false, "point the panel at the current symlink"},
		{"aligned", `{"status":true,"msg":"ok","data":{"projects":[{"name":"SvcPanel","allowlisted":true,"exe":"` + exe + `","status":"running"}]}}`, true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o.guard, _ = newStubGuard(t, map[string]string{"list-projects": tc.list})
			report := &PreflightReport{}
			o.checkPanelProject(context.Background(), m, eff, report)
			if len(report.Results) != 1 {
				t.Fatalf("results = %+v", report.Results)
			}
			got := report.Results[0]
			if got.OK != tc.wantOK {
				t.Fatalf("OK = %v, want %v (%s)", got.OK, tc.wantOK, got.Detail)
			}
			if !tc.wantOK && got.Level != LevelBlocker {
				t.Fatalf("level = %q, want blocker", got.Level)
			}
			if tc.wantSub != "" && !strings.Contains(got.Detail, tc.wantSub) {
				t.Fatalf("detail = %q, want substring %q", got.Detail, tc.wantSub)
			}
		})
	}
}

func TestCheckPanelGuardUnavailable(t *testing.T) {
	o := &Orchestrator{cfg: &models.Config{}}
	dir := t.TempDir()
	o.guard = panelguard.New(panelguard.Options{
		PythonBin: filepath.Join(dir, "missing-python"),
		PluginDir: filepath.Join(dir, "missing-plugin"),
	})
	report := &PreflightReport{}
	o.checkPanelGuard(context.Background(), report, "panel")
	if len(report.Results) != 1 || report.Results[0].OK || report.Results[0].Level != LevelBlocker {
		t.Fatalf("report = %+v", report.Results)
	}
	if !strings.Contains(report.Results[0].Detail, "missing-plugin") {
		t.Fatalf("detail must name the plugin path: %q", report.Results[0].Detail)
	}
}

func TestCheckPanelGuardBlocksIncompatibleLauncher(t *testing.T) {
	o := &Orchestrator{}
	var calls *[]string
	o.guard, calls = newStubGuard(t, map[string]string{
		"self-test": `{"status":false,"msg":"self-test failed","data":{"checks":[{"name":"panel_launcher","ok":false,"detail":"goModel unavailable"}]}}`,
	})
	report := &PreflightReport{}
	o.checkPanelGuard(context.Background(), report, "panel")
	if len(*calls) != 1 || (*calls)[0] != "self-test --start-mode panel" {
		t.Fatalf("guard calls = %v", *calls)
	}
	if len(report.Blockers) != 1 || !strings.Contains(report.Blockers[0].Detail, "goModel unavailable") {
		t.Fatalf("report = %+v", report.Results)
	}
}

func TestPanelExePathAndID(t *testing.T) {
	m, root, _ := guardTestManifest(t)
	eff := effective{runtime: "baremetal", manager: "aapanel", root: root, panelProject: "SvcPanel"}
	if got := panelExePath(m, eff); got != filepath.Join(root, "current", "svc") {
		t.Fatalf("panelExePath = %q", got)
	}
	if got := guardRequestID(strings.Repeat("r", 200), "svc"); len(got) > guardRequestIDMax || !strings.HasPrefix(got, "sha256:") {
		t.Fatalf("long request id must be hashed into the %d-char limit, got %q (len %d)", guardRequestIDMax, got, len(got))
	}
	if a, b := guardRequestID(strings.Repeat("r", 200), "svc"), guardRequestID(strings.Repeat("r", 200), "other"); a == b {
		t.Fatalf("request ID must stay distinct per project: %q", a)
	}
	if got := guardRequestID("run-1", "svc"); got != "run-1/svc" {
		t.Fatalf("short request id = %q, want %q", got, "run-1/svc")
	}
	if got := restartChannel(eff); got != "panel guard SvcPanel" {
		t.Fatalf("restartChannel = %q", got)
	}
	if got := restartChannel(effective{manager: "tinyvisor"}); got != "tinyvisor" {
		t.Fatalf("restartChannel = %q", got)
	}
}
