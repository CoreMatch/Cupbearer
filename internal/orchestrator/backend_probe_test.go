package orchestrator

// 存储后端能力面测试（规格 §11 / 契约 1.19.0）：普通目录基线的探测结论、
// 未实装后端的阻断与受限拷贝兜底候选、批量上限与超限拒绝、preflight 与
// status 的后端/保留/上限视图。探测必须只用真实路径与真实挂载，不猜能力。

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"HA-Cupbearer/internal/manifest"
	"HA-Cupbearer/internal/models"
)

// backendEnv 给出一个声明了受保护路径的扁平托管单元（目录已在盘上）。
func backendEnv(t *testing.T) (*Orchestrator, *manifest.Manifest, string) {
	t.Helper()
	o, m, root, _ := newManagedHookEnv(t, "exit 0\n")
	mustMkdir(t, root)
	m.Baremetal.StateRoot = "data"
	m.Baremetal.ProtectedPaths = []string{"config"}
	writeUnitFile(t, root, "config/app.conf", "base")
	return o, m, root
}

func TestBackendCapabilitiesOrdinaryDir(t *testing.T) {
	o, m, _ := backendEnv(t)
	caps := o.BackendCapabilities([]*manifest.Manifest{m})
	if len(caps) != 1 {
		t.Fatalf("capabilities = %+v, want a single selected backend", caps)
	}
	got := caps[0]
	if !got.Selected || got.Backend != string(BackendOrdinaryDir) || got.Project != m.Project {
		t.Fatalf("selected entry = %+v", got)
	}
	if got.Target == "" {
		t.Fatal("target must name the deployment host unit")
	}
	if !got.Supported || got.Blocker != nil {
		t.Fatalf("ordinary_dir baseline must be supported, got %+v", got.Blocker)
	}
	if got.MountProbe == nil || got.MountProbe.Result != MountProbeNotApplicable {
		t.Fatalf("mount_probe = %+v, want not_applicable", got.MountProbe)
	}
	if !got.SameVolume || !got.AtomicRename {
		t.Fatalf("same-volume staging expected on one filesystem: %+v", got)
	}
	if got.BackingFilesystem == "" {
		t.Fatal("backing filesystem must be reported from the real mount table")
	}
	if got.ExpectedCopyBytes <= 0 || got.ExpectedStorageBytes != got.ExpectedCopyBytes*2 ||
		got.ExpectedDurationSeconds < 1 {
		t.Fatalf("budget fields = %+v", got)
	}
	if got.ConsistencyRequirement != ConsistencyWritersGated {
		t.Fatalf("consistency_requirement = %q", got.ConsistencyRequirement)
	}
	if !containsStr(got.SupportedMetadata, "mode") || !containsStr(got.SupportedMetadata, "symlinks") {
		t.Fatalf("supported_metadata = %v", got.SupportedMetadata)
	}
}

// 契约字段名逐一对齐（新增字段绝不允许，缺失字段即漂移）。
func TestBackendCapabilitiesContractShape(t *testing.T) {
	o, m, _ := backendEnv(t)
	data, err := json.Marshal(o.BackendCapabilities([]*manifest.Manifest{m})[0])
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"target", "project", "backend", "supported", "selected",
		"same_volume", "mount_probe", "backing_filesystem", "atomic_rename",
		"expected_storage_bytes", "expected_copy_bytes", "expected_duration_seconds",
		"consistency_requirement", "supported_metadata"} {
		if _, ok := obj[key]; !ok {
			t.Errorf("missing contract field %q in %s", key, data)
		}
	}
	for _, key := range []string{"host", "absolute_path", "payload", "credentials"} {
		if _, ok := obj[key]; ok {
			t.Errorf("unregistered field %q leaked into the view: %s", key, data)
		}
	}
}

func TestBackendCapabilitiesUnimplementedBackend(t *testing.T) {
	o, m, _ := backendEnv(t)
	o.cfg.Orchestration.BaremetalBackend = map[string]string{"*": string(BackendZfsClone)}
	caps := o.BackendCapabilities([]*manifest.Manifest{m})
	if len(caps) != 2 {
		t.Fatalf("capabilities = %+v, want selected backend + bounded-copy candidate", caps)
	}
	primary, fallback := caps[0], caps[1]
	if !primary.Selected || primary.Backend != string(BackendZfsClone) {
		t.Fatalf("primary = %+v", primary)
	}
	if primary.Supported || primary.Blocker == nil {
		t.Fatal("an unimplemented backend must block, never silently degrade")
	}
	if primary.MountProbe == nil || primary.MountProbe.Result == MountProbeNotApplicable {
		t.Fatalf("a mount backend must carry a real probe summary: %+v", primary.MountProbe)
	}
	switch primary.Blocker.ReasonCode {
	case BackendCapabilityUnsupported, BackendMountDenied, BackendSameVolumeRequired, BackendProbeFailed:
	default:
		t.Fatalf("unregistered blocker code %q", primary.Blocker.ReasonCode)
	}
	if primary.Blocker.ReasonParams["backend"] != string(BackendZfsClone) {
		t.Fatalf("blocker params = %v", primary.Blocker.ReasonParams)
	}
	if fallback.Selected || fallback.Backend != string(BackendOrdinaryDir) {
		t.Fatalf("fallback candidate = %+v", fallback)
	}
	if !fallback.Supported {
		t.Fatalf("bounded copy fallback must be usable here: %+v", fallback.Blocker)
	}
	if !primary.Blocker.FallbackAvailable {
		t.Fatal("fallback_available must reflect the fallback's own probe")
	}
}

// 容器/插件/external 单元没有裸机后端可言，不出现在探测结果里。
func TestBackendCapabilitiesSkipsNonBaremetal(t *testing.T) {
	o, m, _ := backendEnv(t)
	external := &manifest.Manifest{ManifestVersion: 1, Kind: "external", Project: "ext"}
	plugin := &manifest.Manifest{ManifestVersion: 1, Kind: "plugin", Project: "plg"}
	container := *m
	container.Project = "svc-c"
	container.Runtime = "container"
	if caps := o.BackendCapabilities([]*manifest.Manifest{external, plugin, &container, m}); len(caps) != 1 {
		t.Fatalf("capabilities = %+v, want only the bare-metal unit", caps)
	}
}

func TestOrchestrationLimitsAndBatchGuard(t *testing.T) {
	o, m, _ := backendEnv(t)
	if got := o.OrchestrationLimits(); got.MaxBatch != DefaultMaxBatch || got.Source != "default" {
		t.Fatalf("default limits = %+v", got)
	}
	o.cfg.Orchestration.Limits = models.LimitsConfig{MaxBatch: 2}
	got := o.OrchestrationLimits()
	if got.MaxBatch != 2 || got.Source != "config" {
		t.Fatalf("configured limits = %+v", got)
	}
	if err := o.BatchGuard([]string{m.Project, m.Project}); err != nil {
		t.Fatalf("scope at the limit must pass: %v", err)
	}
	err := o.BatchGuard([]string{"a", "b", "c"})
	var batch *ErrBatchTooLarge
	if !errors.As(err, &batch) {
		t.Fatalf("over-limit scope error = %v, want *ErrBatchTooLarge", err)
	}
	if batch.Code() != "run_batch_too_large" {
		t.Fatalf("stable code = %q", batch.Code())
	}
	if batch.RefusalParams()["projects"] != 3 || batch.RefusalParams()["max_batch"] != 2 {
		t.Fatalf("refusal params = %v", batch.RefusalParams())
	}
}

func TestBackendViewsInPreflightAndStatus(t *testing.T) {
	o, m, _ := backendEnv(t)
	report := o.preflightScope(context.Background(), []*manifest.Manifest{m},
		[]string{m.Project}, "deploy", nil, "")
	if report.Limits == nil || report.Limits.MaxBatch != DefaultMaxBatch {
		t.Fatalf("preflight limits = %+v", report.Limits)
	}
	if len(report.Backends) != 1 || !report.Backends[0].Selected {
		t.Fatalf("preflight backends = %+v", report.Backends)
	}
	found := false
	for _, res := range report.Results {
		if res.Name == "baremetal_backend" {
			found = true
			if !res.OK || res.Project != m.Project {
				t.Fatalf("backend check = %+v", res)
			}
		}
	}
	if !found {
		t.Fatalf("preflight must report the backend face: %+v", report.Results)
	}

	// 选中未实装后端 → 该单元在改动任何交付状态之前就被阻断（不是失败）。
	o.cfg.Orchestration.BaremetalBackend = map[string]string{"*": string(BackendApfsClone)}
	blocked := o.preflightScope(context.Background(), []*manifest.Manifest{m},
		[]string{m.Project}, "deploy", nil, "")
	var hit *CheckResult
	for i := range blocked.Blockers {
		if blocked.Blockers[i].Name == "baremetal_backend" {
			hit = &blocked.Blockers[i]
		}
	}
	if hit == nil {
		t.Fatalf("blocked backend must be a preflight blocker: %+v", blocked.Blockers)
	}
	if hit.DetailCode != BackendCapabilityUnsupported || hit.DetailParams["backend"] != string(BackendApfsClone) {
		t.Fatalf("blocker stable fields = %+v", hit)
	}

	status, err := o.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status.Limits == nil || status.Limits.Source != "default" {
		t.Fatalf("status limits = %+v", status.Limits)
	}
	if len(status.Backends) != 0 {
		t.Fatalf("status without a scan root has no unit to probe: %+v", status.Backends)
	}

	// 清单进入扫描范围后，状态面按真实声明探测该目标。
	writeManifestFile(t, m.SourcePath, m)
	o.cfg.Orchestration.ScanRoots = []string{filepath.Dir(filepath.Dir(m.SourcePath))}
	status, err = o.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Backends) != 2 || status.Backends[0].Backend != string(BackendApfsClone) {
		t.Fatalf("status backends = %+v", status.Backends)
	}
	if !status.Backends[0].Selected || status.Backends[0].Supported || status.Backends[0].Blocker == nil {
		t.Fatalf("status must report the selected backend as blocked, not silently switched: %+v",
			status.Backends[0])
	}
	fallback := status.Backends[1]
	if fallback.Selected || fallback.Backend != string(BackendOrdinaryDir) || !fallback.Supported {
		t.Fatalf("bounded-copy candidate = %+v", fallback)
	}
	if !status.Backends[0].Blocker.FallbackAvailable {
		t.Fatalf("fallback_available must reflect the candidate probe: %+v", status.Backends[0].Blocker)
	}
}

func TestManifestBaremetalFace(t *testing.T) {
	o, m, root := backendEnv(t)
	face := o.ManifestBaremetalFace(m)
	if face.RuntimeDir != root || face.Layout != string(LayoutFlatRuntimeDir) || face.BinaryPath == "" {
		t.Fatalf("face = %+v", face)
	}
	if face.MigrationRequired {
		t.Fatal("a flat unit must not demand migration")
	}
	if len(face.ProtectedPaths) != 2 || face.ProtectedPaths[0] != "data" || face.ProtectedPaths[1] != "config" {
		t.Fatalf("protected paths = %v", face.ProtectedPaths)
	}
	if face := o.ManifestBaremetalFace(&manifest.Manifest{Kind: "external", Project: "ext"}); face.RuntimeDir != "" {
		t.Fatalf("external unit must have no bare-metal face: %+v", face)
	}
}

// 首次部署之前单元目录并不存在，容量取样必须落在真正承载它的文件系统上：
// 后端面绝不能把一个可安装的单元报成阻断（缺失目录另有专门检查负责）。
func TestBackendCapabilitiesMissingInstallRoot(t *testing.T) {
	o, m, root := backendEnv(t)
	m.Baremetal.Install.Root = filepath.Join(root, "not-yet-created", "svc-a")
	caps := o.BackendCapabilities([]*manifest.Manifest{m})
	if len(caps) != 1 || !caps[0].Supported {
		t.Fatalf("capabilities = %+v, want a supported ordinary_dir baseline", caps)
	}
}

func TestNearestExistingDirFallsBackToParent(t *testing.T) {
	base := t.TempDir()
	missing := filepath.Join(base, "install", "svc-a", "releases", "1.0.0")
	if got := nearestExistingDir(missing); got != base {
		t.Fatalf("nearest existing dir = %q, want %q", got, base)
	}
	if got := nearestExistingDir(base); got != filepath.Clean(base) {
		t.Fatalf("an existing dir must be returned as is: %q", got)
	}
}

// jsonKeys 序列化后回读键集合，用于断言可选键的出现与否。
func jsonKeys(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	view := map[string]any{}
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return view
}

// 契约 1.19.0：多产物清单的面视图逐条上报在册产物；只声明单产物时该键不出现
// （旧响应逐字节不变）。
func TestManifestBaremetalFaceArtifacts(t *testing.T) {
	o, m, root := backendEnv(t)
	face := o.ManifestBaremetalFace(m)
	if len(face.Artifacts) != 0 {
		t.Fatalf("单产物清单不得上报 artifacts: %+v", face.Artifacts)
	}
	if _, ok := jsonKeys(t, face)["artifacts"]; ok {
		t.Fatal("单产物清单的面视图 JSON 不得新增 artifacts 键")
	}
	m.Baremetal.Artifacts = []manifest.ArtifactSpec{
		m.Baremetal.Artifact,
		{Source: "local_path", LocalPath: filepath.Join(root, "worker"), Unit: "worker"},
	}
	face = o.ManifestBaremetalFace(m)
	if len(face.Artifacts) != 2 {
		t.Fatalf("artifacts = %+v, want 两条在册产物", face.Artifacts)
	}
	if face.Artifacts[0].Unit != "" || face.Artifacts[1].Unit != "worker" {
		t.Fatalf("单元标识 = %q / %q, want 主单元在前", face.Artifacts[0].Unit, face.Artifacts[1].Unit)
	}
	if face.Artifacts[1].Source != "local_path" || face.Artifacts[1].URL == "" {
		t.Fatalf("附属条目 = %+v, want 如实上报来源与位置", face.Artifacts[1])
	}
	if _, ok := jsonKeys(t, face)["artifacts"]; !ok {
		t.Fatal("多产物清单的面视图必须带 artifacts 键")
	}
}
