package orchestrator

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"HA-Cupbearer/internal/manifest"
)

func TestRegisteredVersionDeployAndRollback(t *testing.T) {
	for _, manager := range []string{"tinyvisor", "aapanel"} {
		t.Run(manager, func(t *testing.T) {
			env := newPreflightEnv(t)
			path := filepath.Join(env.scanRoot, "svc-a", manifest.FileName)
			m, err := manifest.LoadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			m.Baremetal.Process.Manager = manager
			if manager == "aapanel" {
				m.Baremetal.Process.Panel = &manifest.PanelSpec{ProjectName: "SvcPanel", StartMode: "native"}
				if caps, _ := env.orch.DeploymentOptions(m); caps.CanDeploy || caps.CanRollback {
					t.Fatalf("guard disabled: %+v", caps)
				}
				env.cfg.Orchestration.PanelGuard.Enabled = true
				env.orch.guard, _ = newStubGuard(t, map[string]string{
					"list-projects": fmt.Sprintf(`{"status":true,"data":{"projects":[{"name":"SvcPanel","allowlisted":true,"exe":%q,"status":"running"}]}}`,
						flatExePath(m, env.orch.effective(m))),
				})
			}
			const candidate = "1.0.1-candidate"
			candidatePath := filepath.Join(filepath.Dir(path), "candidate")
			binary := []byte("new binary")
			write := func(path string, data []byte) {
				t.Helper()
				if err := os.WriteFile(path, data, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			write(candidatePath, binary)
			write(candidatePath+".sha256", fmt.Appendf(nil, "%x  candidate\n", sha256.Sum256(binary)))
			m.Baremetal.Artifact.LocalVersions = map[string]string{candidate: "candidate"}
			m.Facts.Smoke = []manifest.SmokeCheck{functionalSmokeCheck()}
			writeManifestFile(t, path, m)
			oldDir := releaseDir(env.root, "1.0.0")
			if err := os.MkdirAll(oldDir, 0o755); err != nil {
				t.Fatal(err)
			}
			write(filepath.Join(oldDir, "svc-a"), []byte("binary-v1"))
			if err := switchSymlink(env.root, "1.0.0"); err != nil {
				t.Fatal(err)
			}
			startSvcServer(t, env, true)
			env.stub.setStatus("svc-a", "running")
			// legacy 单元的常规更新被冻结（规格 §5）：先显式迁移，历史版本随
			// 迁移收进 Cupbearer 存储，之后的部署与回滚都走扁平布局。
			mrec, err := env.orch.MigrateLegacy(context.Background(), "svc-a", false)
			if err != nil {
				t.Fatalf("migration failed: %v rec=%+v", err, mrec)
			}
			if mrec.State != MigrationVerified || mrec.Frozen || len(mrec.RecordedReleases) != 1 ||
				mrec.RecordedReleases[0] != "1.0.0" {
				t.Fatalf("migration record = %+v", mrec)
			}
			caps, versions := env.orch.DeploymentOptions(m)
			if !caps.CanDeploy || !caps.CanRollback || len(versions) != 1 || versions[0] != candidate {
				t.Fatalf("capabilities=%+v versions=%v", caps, versions)
			}
			opts := RunOptions{Projects: []string{"svc-a"}, TargetVersions: map[string]string{"svc-a": candidate}}
			report, err := env.orch.PreflightDeploy(context.Background(), opts.Projects, "", opts.TargetVersions)
			if err != nil || report.HasBlockers() {
				t.Fatalf("preflight = %+v, error = %v", report, err)
			}
			if manager == "aapanel" && len(findResults(report, "tinyvisor")) != 0 {
				t.Fatalf("panel deploy required Tinyvisor: %+v", report.Results)
			}
			if _, err := env.orch.StartRun(RunOptions{Projects: opts.Projects, TargetVersions: map[string]string{"svc-a": "unknown"}}); err == nil {
				t.Fatal("unregistered version was accepted")
			}
			run, err := env.orch.StartRun(opts)
			if err != nil {
				t.Fatal(err)
			}
			result := waitForRunFile(t, env.orch, run.ID).Results["svc-a"]
			if result.Outcome != OutcomeDeployed || result.ActiveVersion != candidate {
				t.Fatalf("deploy result = %+v", result)
			}
			exe := flatExePath(m, env.orch.effective(m))
			got, err := os.ReadFile(exe)
			if err != nil || string(got) != string(binary) {
				t.Fatalf("active binary = %q, error = %v", got, err)
			}
			if _, err := os.Stat(filepath.Join(env.root, "current")); !os.IsNotExist(err) {
				t.Fatalf("migrated unit must not keep the legacy current link: %v", err)
			}
			run, err = env.orch.Rollback("svc-a", "1.0.0", false)
			if err != nil {
				t.Fatal(err)
			}
			result = waitForRunFile(t, env.orch, run.ID).Results["svc-a"]
			if result.Outcome != OutcomeRolledBack || result.ActiveVersion != "1.0.0" {
				t.Fatalf("rollback result = %+v", result)
			}
			write(candidatePath, []byte("different binary"))
			write(candidatePath+".sha256", fmt.Appendf(nil, "%x  candidate\n", sha256.Sum256([]byte("different binary"))))
			report, err = env.orch.PreflightDeploy(context.Background(), opts.Projects, "", opts.TargetVersions)
			// 迁移验证通过后常规更新恢复：preflight 不再有 layout_migration 阻断。
			// 已安装版本保存在 Cupbearer 存储里，覆盖本地候选文件不会动摇历史。
			if err != nil || report.HasBlockers() {
				t.Fatalf("migrated unit must resume regular updates: %+v, %v", report, err)
			}
			for _, r := range report.Results {
				if r.Name == "layout_migration" {
					t.Fatalf("layout blocker must disappear after migration: %+v", r)
				}
			}
			if _, err := os.Stat(env.orch.storageReleaseDir("svc-a", "1.0.0")); err != nil {
				t.Fatalf("migrated history lost its rollback bytes: %v", err)
			}
		})
	}
}

func TestStatusReportsManagersInUse(t *testing.T) {
	for _, test := range []struct {
		name, manager           string
		panelEnabled, reachable bool
		want                    []ProcessManagerStatus
	}{
		{"tinyvisor", "tinyvisor", false, true, []ProcessManagerStatus{{Manager: "tinyvisor", Reachable: true}}},
		{"panel guard", "aapanel", true, true, []ProcessManagerStatus{{Manager: "aapanel", Reachable: true}}},
		{"panel guard unreachable", "aapanel", true, false, []ProcessManagerStatus{{Manager: "aapanel", Reachable: false}}},
		{"panel guard disabled", "aapanel", false, false, []ProcessManagerStatus{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			env := newPreflightEnv(t)
			path := filepath.Join(env.scanRoot, "svc-a", manifest.FileName)
			m, err := manifest.LoadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			m.Baremetal.Process.Manager = test.manager
			if test.manager == "aapanel" {
				m.Baremetal.Process.Panel = &manifest.PanelSpec{ProjectName: "SvcPanel"}
			}
			writeManifestFile(t, path, m)
			env.cfg.Orchestration.PanelGuard.Enabled = test.panelEnabled
			if test.panelEnabled {
				reply := fmt.Sprintf(`{"status":%t,"msg":"test"}`, test.reachable)
				env.orch.guard, _ = newStubGuard(t, map[string]string{"ping": reply})
			}
			report, err := env.orch.Status(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(report.ProcessManagers, test.want) {
				t.Fatalf("process managers = %+v, want %+v", report.ProcessManagers, test.want)
			}
		})
	}
}

func TestGrailTargetPinsAnExactVersion(t *testing.T) {
	m, _, _ := guardTestManifest(t)
	m.Baremetal.Process.Manager = "tinyvisor"
	m.Baremetal.Artifact.Source = "grail"
	m.Baremetal.Artifact.Grail = manifest.GrailSpec{Channel: "ci", Version: "latest"}
	env := newPreflightEnv(t)
	targets := map[string]string{m.Project: "git-abc123"}
	if err := env.orch.validateTargets([]*manifest.Manifest{m}, []string{m.Project}, targets); err != nil {
		t.Fatal(err)
	}
	resolved := env.orch.resolveManifest(m)
	applyTarget(resolved, targets[m.Project])
	if got := resolved.EffectiveGrailVersion(); got != "git-abc123" || m.EffectiveGrailVersion() != "latest" {
		t.Fatalf("resolved version = %q, manifest version = %q", got, m.EffectiveGrailVersion())
	}
	for _, invalid := range []string{"latest", "../latest"} {
		targets[m.Project] = invalid
		if err := env.orch.validateTargets([]*manifest.Manifest{m}, []string{m.Project}, targets); err == nil {
			t.Fatalf("accepted version %q", invalid)
		}
	}
}
