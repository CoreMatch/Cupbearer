package manifest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// loadManifestText 把清单文本落到临时仓库目录并装载（走真实解析路径，
// 不用结构体字面量绕开 YAML 语义）。
func loadManifestText(t *testing.T, body string) *Manifest {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

const panelManifestHead = `manifest_version: 1
kind: service
project: svc
display_name: Service
group: core
service_version: "1.0.0"
facts:
  ports:
    - name: http
      port: 2778
      exposure: loopback
  health:
    http:
      port_name: http
      path: /healthz
baremetal:
  process:
    manager: aapanel
`

func TestEmptyPanelBlockEnablesGuard(t *testing.T) {
	m := loadManifestText(t, panelManifestHead+`    panel: {}
  install:
    root: /www/wwwroot/svc
    binary_name: svc
  artifact:
    source: local_path
    local_path: build/svc
`)
	if m.Baremetal.Process.Panel == nil {
		t.Fatal("panel: {} parsed as nil — declaration would silently stay read-only")
	}
	if !m.PanelManaged() {
		t.Fatalf("PanelManaged = false, eff = %+v", m.Baremetal.Process)
	}
	if got := m.PanelProjectName(); got != "svc" {
		t.Fatalf("PanelProjectName = %q, want manifest project", got)
	}
	rep := ValidateAggregate([]*Manifest{m}, nil)
	if !rep.OK() {
		t.Fatalf("guard-managed manifest rejected: %v", rep.Errors)
	}
}

func TestGuardManagedManifestStaysStrict(t *testing.T) {
	// 纳管后执行段不再允许 unknown：守卫需要具体的 <root>/current/<bin>。
	m := loadManifestText(t, panelManifestHead+`    panel:
      project_name: SvcPanel
  install:
    root: unknown
    binary_name: unknown
  artifact:
    source: unknown
`)
	rep := ValidateAggregate([]*Manifest{m}, nil)
	var joined string
	for _, e := range rep.Errors {
		joined += e + "\n"
	}
	for _, want := range []string{"install.root", "install.binary_name", "artifact.source"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in errors:\n%s", want, joined)
		}
	}
	if got := m.PanelProjectName(); got != "SvcPanel" {
		t.Fatalf("PanelProjectName = %q", got)
	}
}

func TestPanelValidationEdges(t *testing.T) {
	base := panelManifestHead + `    panel:
      start_mode: %s
  install:
    root: /www/wwwroot/svc
    binary_name: svc
  artifact:
    source: local_path
    local_path: build/svc
`
	for _, mode := range []string{"panel", "native"} {
		m := loadManifestText(t, strings.Replace(base, "%s", mode, 1))
		if rep := ValidateAggregate([]*Manifest{m}, nil); !rep.OK() {
			t.Fatalf("start_mode %s rejected: %v", mode, rep.Errors)
		}
	}
	m := loadManifestText(t, strings.Replace(base, "%s", "systemd", 1))
	rep := ValidateAggregate([]*Manifest{m}, nil)
	if len(rep.Errors) == 0 || !strings.Contains(rep.Errors[0], "start_mode") {
		t.Fatalf("illegal start_mode accepted: %v", rep.Errors)
	}

	// 未声明 panel 的 aapanel 项目仍是只读 foreign：执行段允许 unknown。
	foreign := loadManifestText(t, panelManifestHead+`  install:
    root: unknown
    binary_name: unknown
`)
	if foreign.PanelManaged() {
		t.Fatal("undeclared panel must stay foreign")
	}
	if rep := ValidateAggregate([]*Manifest{foreign}, nil); !rep.OK() {
		t.Fatalf("read-only foreign manifest rejected: %v", rep.Errors)
	}
}

// TestOwnManifestShape 锁住本仓清单与解析器的对应关系：
// 改字段名或改校验严格度时，这里先响。
func TestOwnManifestShape(t *testing.T) {
	path := filepath.Join("..", FileName)
	if _, err := os.Stat(path); err != nil {
		t.Skip("repo manifest not reachable from test working dir")
	}
	m, err := LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if m.Project != "ha-cupbearer" {
		t.Fatalf("project = %q", m.Project)
	}
	// 本服务自更新走面板守卫通道（生产机无 Tinyvisor，进程管理器就是 aaPanel）：
	// 必须声明 panel 接线且项目名指向面板 Go 项目 cupbearer。
	// 见 deploy-manifest.yaml 与 internal/orchestrator/self.go。
	if !m.PanelManaged() {
		t.Fatal("ha-cupbearer missing baremetal.process.panel (guard channel wiring)")
	}
	if m.Baremetal.Process.Manager != "aapanel" {
		t.Fatalf("manager = %q, want aapanel (panel guard channel)", m.Baremetal.Process.Manager)
	}
	if got := m.PanelProjectName(); got != "cupbearer" {
		t.Fatalf("PanelProjectName = %q, want cupbearer", got)
	}
	if rep := ValidateAggregate([]*Manifest{m}, nil); !rep.OK() {
		t.Fatalf("own manifest invalid: %v (warnings: %v)", rep.Errors, rep.Warnings)
	}
}
