package orchestrator

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"HA-Cupbearer/internal/manifest"
	"HA-Cupbearer/internal/models"
)

func TestPanelProjectRemovalExcludesFutureDeploys(t *testing.T) {
	env := newPreflightEnv(t)
	path := filepath.Join(env.scanRoot, "svc-a", manifest.FileName)
	m, err := manifest.LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	m.Baremetal.Process.Manager = "aapanel"
	m.Baremetal.Process.Panel = &manifest.PanelSpec{ProjectName: "SvcPanel"}
	writeManifestFile(t, path, m)
	env.cfg.Orchestration.PanelGuard.Enabled = true
	env.cfg.Orchestration.PanelGuard.Provision = map[string]models.PanelProjectConfig{"svc-a": {Port: 2778}}
	guard, calls := newStubGuard(t, map[string]string{
		"ensure-project": `{"status":true,"data":{"action":"unchanged","panel_id":42}}`,
		"remove-project": `{"status":true,"data":{"action":"removed","panel_id":42}}`,
	})
	env.orch.guard = guard

	if _, err := env.orch.SetPanelProjectEnabled(context.Background(), m.Project, false, 17); err == nil {
		t.Fatal("accepted the wrong panel ID")
	}
	if got, err := env.orch.SetPanelProjectEnabled(context.Background(), m.Project, false, 42); err != nil || got != "removed" {
		t.Fatalf("remove outcome = %q, error = %v", got, err)
	}
	if !strings.Contains(strings.Join(*calls, "\n"), "remove-project --project SvcPanel") {
		t.Fatalf("panel removal not called: %v", *calls)
	}
	if ms, _ := env.orch.Load(); slices.ContainsFunc(ms, func(m *manifest.Manifest) bool { return m.Project == "svc-a" }) {
		t.Fatal("retired project is still eligible for deployment")
	}
	if _, err := env.orch.SetPanelProjectEnabled(context.Background(), m.Project, true, 0); err != nil {
		t.Fatal(err)
	}
	if ms, _ := env.orch.Load(); !slices.ContainsFunc(ms, func(m *manifest.Manifest) bool { return m.Project == "svc-a" }) {
		t.Fatal("explicitly enabled project did not return to deployment scope")
	}
}
