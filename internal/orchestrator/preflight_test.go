package orchestrator

// preflight 测试：覆盖各类失败的组合。
// 注意：本文件内的测试不并行运行（共享 diskSpaceCheck 注入点）。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"HA-Cupbearer/internal/artifact"
	"HA-Cupbearer/internal/config"
	"HA-Cupbearer/internal/manifest"
	"HA-Cupbearer/internal/models"

	"github.com/goccy/go-yaml"
)

// ---------- Tinyvisor 测试桩 ----------

// tinyvisorStub 模拟 Tinyvisor 的关键鉴权与查询行为：
// /ping 免鉴权；/api/* 校验 X-Minivisor-Key，无效返回 401（与真实实现一致）。
type tinyvisorScriptPayload struct {
	WorkDir       string `json:"workDir"`
	Content       string `json:"content"`
	AutoStart     bool   `json:"autoStart"`
	RestartPolicy string `json:"restartPolicy"`
}

type tinyvisorStub struct {
	key      string
	mu       sync.Mutex
	scripts  map[string]string // name -> status
	payloads map[string]tinyvisorScriptPayload
	restarts map[string]int
	server   *httptest.Server
}

func newTinyvisorStub(t *testing.T, key string) *tinyvisorStub {
	t.Helper()
	s := &tinyvisorStub{key: key, scripts: map[string]string{}, payloads: map[string]tinyvisorScriptPayload{}, restarts: map[string]int{}}

	writeJSON := func(w http.ResponseWriter, code int, v interface{}) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	authed := func(r *http.Request) bool { return r.Header.Get("X-Minivisor-Key") == s.key }

	mux := http.NewServeMux()
	mux.HandleFunc("/ping", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"message": "pong"})
	})
	mux.HandleFunc("/api/scripts", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		s.mu.Lock()
		scripts := make([]map[string]interface{}, 0, len(s.scripts))
		for name, status := range s.scripts {
			scripts = append(scripts, map[string]interface{}{"id": name, "name": name, "status": status})
		}
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]interface{}{"scripts": scripts})
	})
	mux.HandleFunc("/api/scripts/by-name/", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, "/api/scripts/by-name/")
		// POST /api/scripts/by-name/<name>/restart —— 原子重启桩。
		if name, ok := strings.CutSuffix(rest, "/restart"); ok {
			if r.Method != http.MethodPost {
				writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
				return
			}
			s.setStatus(name, "running")
			s.mu.Lock()
			s.restarts[name]++
			s.mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"script": map[string]interface{}{"id": name, "name": name, "status": "running"},
			})
			return
		}
		name := rest
		switch r.Method {
		case http.MethodGet:
			s.mu.Lock()
			status, ok := s.scripts[name]
			payload := s.payloads[name]
			s.mu.Unlock()
			if !ok {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"script": map[string]interface{}{"id": name, "name": name, "status": status, "workDir": payload.WorkDir, "content": payload.Content, "autoStart": payload.AutoStart, "restartPolicy": payload.RestartPolicy},
			})
		case http.MethodPut:
			// 按名幂等登记桩：记录即视为成功。
			var payload tinyvisorScriptPayload
			_ = json.NewDecoder(r.Body).Decode(&payload)
			s.mu.Lock()
			_, created := s.scripts[name]
			if _, ok := s.scripts[name]; !ok {
				s.scripts[name] = "stopped"
			}
			s.payloads[name] = payload
			s.mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"script":  map[string]interface{}{"id": name, "name": name, "status": "stopped", "workDir": payload.WorkDir, "content": payload.Content},
				"created": !created,
			})
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})
	s.server = httptest.NewServer(mux)
	t.Cleanup(s.server.Close)
	return s
}

func (s *tinyvisorStub) setStatus(name, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scripts[name] = status
}

func (s *tinyvisorStub) restartCount(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.restarts[name]
}

// ---------- 测试环境 ----------

// preflightEnv 是 preflight 测试环境：
// 一个 tinyvisor 管理的 svc-a（required 依赖 external 的 ext-dep）+ ext-dep。
type preflightEnv struct {
	orch     *Orchestrator
	cfg      *models.Config
	stub     *tinyvisorStub
	scanRoot string
	root     string // svc-a 安装根（初始不存在，验证"将被创建"路径）
	envFile  string
	svcPort  int
	depPort  int
	depLn    net.Listener // ext-dep 的 TCP 可达性桩
}

type envTweak func(cfg *models.Config, creds *config.Credentials, stub *tinyvisorStub)

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

func writeManifestFile(t *testing.T, path string, m *manifest.Manifest) {
	t.Helper()
	data, err := yaml.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func newPreflightEnv(t *testing.T, tweaks ...envTweak) *preflightEnv {
	t.Helper()
	base := t.TempDir()
	scanRoot := filepath.Join(base, "scan")
	extDir := filepath.Join(base, "ext")

	env := &preflightEnv{
		scanRoot: scanRoot,
		root:     filepath.Join(base, "install", "svc-a"),
		envFile:  filepath.Join(base, "svc-a.env"),
		svcPort:  freePort(t),
		depPort:  freePort(t),
	}
	// 两个声明端口必须不同（聚合校验会拦跨项目端口冲突）。
	for env.depPort == env.svcPort {
		env.depPort = freePort(t)
	}
	if err := os.MkdirAll(filepath.Join(base, "install"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env.envFile, []byte("FOO=bar\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	artifactPath := filepath.Join(base, "svc-a-linux-amd64")
	artifactContent := []byte("binary-v1")
	if err := os.WriteFile(artifactPath, artifactContent, 0o755); err != nil {
		t.Fatal(err)
	}
	// local_path 来源强制 sha256 校验：旁路校验和文件必须同时在。
	sum := sha256.Sum256(artifactContent)
	if err := os.WriteFile(artifactPath+".sha256", []byte(hex.EncodeToString(sum[:])+"  svc-a-linux-amd64\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	depLn, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(env.depPort))
	if err != nil {
		t.Fatal(err)
	}
	env.depLn = depLn
	t.Cleanup(func() { depLn.Close() })

	svc := &manifest.Manifest{
		ManifestVersion: 1,
		Kind:            "service",
		Project:         "svc-a",
		DisplayName:     "Service A",
		Group:           "core",
		ServiceVersion:  "1.0.0",
		Facts: manifest.Facts{
			Ports: []manifest.Port{{Name: "http", Port: env.svcPort, Exposure: "loopback"}},
			Health: manifest.Health{HTTP: &manifest.HTTPProbe{
				PortName: "http", Path: "/healthz", ExpectStatus: 200,
				TimeoutSeconds: 2, IntervalSeconds: 1, Retries: 1,
			}},
			DependsOn: []manifest.Dependency{{Project: "ext-dep", Kind: "required"}},
		},
		Baremetal: manifest.Baremetal{
			Process: manifest.ProcessSpec{
				Manager:   "tinyvisor",
				Tinyvisor: manifest.TinyvisorSpec{EnvFile: env.envFile, AutoStart: true, RestartPolicy: "unless-stopped"},
			},
			Install:  manifest.InstallSpec{Root: env.root, Layout: "releases", BinaryName: "svc-a", KeepReleases: 3},
			Artifact: manifest.ArtifactSpec{Source: "local_path", LocalPath: artifactPath},
		},
	}
	ext := &manifest.Manifest{
		ManifestVersion: 1,
		Kind:            "external",
		Project:         "ext-dep",
		Group:           "infra",
		Facts: manifest.Facts{
			Ports:    []manifest.Port{{Name: "tcp", Port: env.depPort, Exposure: "loopback"}},
			External: &manifest.ExternalFacts{Host: "127.0.0.1"},
		},
	}
	writeManifestFile(t, filepath.Join(scanRoot, "svc-a", "deploy-manifest.yaml"), svc)
	writeManifestFile(t, filepath.Join(extDir, "ext-dep.yaml"), ext)

	env.stub = newTinyvisorStub(t, "test-key")
	cfg := &models.Config{}
	cfg.Orchestration.Enabled = true
	cfg.Orchestration.ScanRoots = []string{scanRoot}
	cfg.Orchestration.ExternalManifests = extDir
	cfg.Orchestration.StateDir = filepath.Join(base, "state")
	cfg.Orchestration.ProbeHost = "127.0.0.1"
	cfg.Orchestration.Tinyvisor.URL = env.stub.server.URL
	cfg.Storage.ArtifactsRoot = filepath.Join(base, "artifacts")
	creds := &config.Credentials{TinyvisorAPIKey: "test-key"}

	for _, tw := range tweaks {
		tw(cfg, creds, env.stub)
	}

	env.cfg = cfg
	env.orch = New(cfg, creds)

	// 聚合校验必须先通过，否则后续断言无意义。
	if _, rep := env.orch.Load(); !rep.OK() {
		t.Fatalf("aggregate validation failed: %v", rep.Errors)
	}
	return env
}

func runPreflight(t *testing.T, env *preflightEnv, mode string) *PreflightReport {
	t.Helper()
	report, err := env.orch.Preflight(context.Background(), nil, "", mode)
	if err != nil {
		t.Fatalf("preflight error: %v", err)
	}
	return report
}

func findResults(report *PreflightReport, name string) []CheckResult {
	var out []CheckResult
	for _, r := range report.Results {
		if r.Name == name {
			out = append(out, r)
		}
	}
	return out
}

func assertNoFindings(t *testing.T, report *PreflightReport) {
	t.Helper()
	if report.HasBlockers() {
		t.Fatalf("unexpected blockers: %+v", report.Blockers)
	}
	if len(report.Warnings) > 0 {
		t.Fatalf("unexpected warnings: %+v", report.Warnings)
	}
}

// ---------- 测试 ----------

func TestPreflightAllGreen(t *testing.T) {
	env := newPreflightEnv(t)
	report := runPreflight(t, env, "deploy")
	assertNoFindings(t, report)

	// 一次查全：每个检查面都要有结果。
	for _, name := range []string{"tinyvisor", "install-root", "version-dir", "current-link", "workdir", "env-file", "port", "disk-space", "dependency", "reachability"} {
		if len(findResults(report, name)) == 0 {
			t.Errorf("check %q produced no result; results=%+v", name, report.Results)
		}
	}
	// 安装根初始不存在：结论必须是"将被创建"而不是报错。
	rootRes := findResults(report, "install-root")
	if !rootRes[0].OK || !strings.Contains(rootRes[0].Detail, "will be created") {
		t.Errorf("install-root should be creatable, got %+v", rootRes[0])
	}
}

func TestPreflightPortOccupiedByOther(t *testing.T) {
	env := newPreflightEnv(t)
	occ, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(env.svcPort))
	if err != nil {
		t.Fatal(err)
	}
	defer occ.Close()

	report := runPreflight(t, env, "deploy")
	if !report.HasBlockers() {
		t.Fatal("expected blocker for occupied port")
	}
	ports := findResults(report, "port")
	if len(ports) != 1 || ports[0].OK || ports[0].Level != LevelBlocker {
		t.Fatalf("port check should be a single blocker, got %+v", ports)
	}
	if !strings.Contains(ports[0].Detail, strconv.Itoa(env.svcPort)) {
		t.Errorf("blocker detail must carry the port number: %s", ports[0].Detail)
	}
}

func TestPreflightPortHeldBySelfIsSkipped(t *testing.T) {
	env := newPreflightEnv(t)
	env.stub.setStatus("svc-a", "running")
	occ, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(env.svcPort))
	if err != nil {
		t.Fatal(err)
	}
	defer occ.Close()

	report := runPreflight(t, env, "deploy")
	assertNoFindings(t, report)
	ports := findResults(report, "port")
	if len(ports) != 1 || !ports[0].OK || !strings.Contains(ports[0].Detail, "itself") {
		t.Fatalf("port held by the project itself must be OK, got %+v", ports)
	}
}

func TestPreflightPortRemapByOverride(t *testing.T) {
	remap := freePort(t)
	env := newPreflightEnv(t, func(cfg *models.Config, creds *config.Credentials, stub *tinyvisorStub) {
		cfg.Orchestration.Overrides = map[string]models.ProjectOverride{
			"svc-a": {Ports: map[string]int{"http": remap}},
		}
	})
	// 声明端口被占：隔离环境里重映射后的端口才是检查对象。
	occ, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(env.svcPort))
	if err != nil {
		t.Fatal(err)
	}
	defer occ.Close()

	report := runPreflight(t, env, "deploy")
	ports := findResults(report, "port")
	if len(ports) != 1 || !ports[0].OK {
		t.Fatalf("remapped free port must pass, got %+v (blockers=%+v)", ports, report.Blockers)
	}
	if !strings.Contains(ports[0].Detail, strconv.Itoa(remap)) {
		t.Errorf("detail must carry the remapped port: %s", ports[0].Detail)
	}

	// 重映射目标被占 → 阻断，且报的是重映射后的端口。
	occ2, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(remap))
	if err != nil {
		t.Fatal(err)
	}
	defer occ2.Close()
	report = runPreflight(t, env, "deploy")
	ports = findResults(report, "port")
	if len(ports) != 1 || ports[0].OK || ports[0].Level != LevelBlocker {
		t.Fatalf("occupied remapped port must block, got %+v", ports)
	}
	if !strings.Contains(ports[0].Detail, strconv.Itoa(remap)) {
		t.Errorf("blocker must name the remapped port: %s", ports[0].Detail)
	}
}

func TestPreflightEnvFileMissingIsWarning(t *testing.T) {
	env := newPreflightEnv(t)
	os.Remove(env.envFile)

	report := runPreflight(t, env, "deploy")
	if report.HasBlockers() {
		t.Fatalf("missing env file must not block: %+v", report.Blockers)
	}
	envs := findResults(report, "env-file")
	if len(envs) != 1 || envs[0].OK || envs[0].Level != LevelWarning {
		t.Fatalf("env-file should be a single warning, got %+v", envs)
	}
	if !strings.Contains(envs[0].Detail, env.envFile) {
		t.Errorf("warning detail must carry the path: %s", envs[0].Detail)
	}
}

func TestPreflightEnvFileUnreadableIsBlocker(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("permission checks are ineffective as root")
	}
	env := newPreflightEnv(t)
	if err := os.Chmod(env.envFile, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(env.envFile, 0o600) })

	report := runPreflight(t, env, "deploy")
	envs := findResults(report, "env-file")
	if len(envs) != 1 || envs[0].OK || envs[0].Level != LevelBlocker {
		t.Fatalf("unreadable env file must be a blocker, got %+v", envs)
	}
	if !strings.Contains(envs[0].Detail, env.envFile) {
		t.Errorf("blocker detail must carry the path: %s", envs[0].Detail)
	}
}

func TestPreflightRootNotWritableIsBlocker(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("permission checks are ineffective as root")
	}
	env := newPreflightEnv(t)
	parent := filepath.Dir(env.root)
	if err := os.Chmod(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(parent, 0o755) })

	report := runPreflight(t, env, "deploy")
	// 安装根、版本目录、workdir 同源失败，必须一次全部报出。
	for _, name := range []string{"install-root", "version-dir", "workdir"} {
		res := findResults(report, name)
		if len(res) != 1 || res[0].OK || res[0].Level != LevelBlocker {
			t.Errorf("%s must be a blocker, got %+v", name, res)
		} else if !strings.Contains(res[0].Detail, "not writable") {
			t.Errorf("%s detail must name the unwritable path: %s", name, res[0].Detail)
		}
	}
	if len(report.Blockers) < 3 {
		t.Errorf("all three write checks must be reported at once, blockers=%+v", report.Blockers)
	}
}

func TestPreflightSharedDataDirChecked(t *testing.T) {
	env := newPreflightEnv(t)
	// 给 svc-a 声明 shared_data（Load 每次从磁盘重读）。
	svcPath := filepath.Join(env.scanRoot, "svc-a", "deploy-manifest.yaml")
	data, err := os.ReadFile(svcPath)
	if err != nil {
		t.Fatal(err)
	}
	var m manifest.Manifest
	if err := yaml.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	m.Baremetal.Install.SharedData = "shared"
	writeManifestFile(t, svcPath, &m)

	// 目录尚不存在：结论必须是"将被创建"且放行。
	report := runPreflight(t, env, "deploy")
	assertNoFindings(t, report)
	shared := findResults(report, "shared-data")
	if len(shared) != 1 || !shared[0].OK || !strings.Contains(shared[0].Detail, "will be created") {
		t.Fatalf("shared-data should be creatable, got %+v", shared)
	}
	// rollback 模式同样检查（回滚后进程同样读写共享目录）。
	report = runPreflight(t, env, "rollback")
	if shared = findResults(report, "shared-data"); len(shared) != 1 || !shared[0].OK {
		t.Fatalf("rollback mode must still check shared-data, got %+v", shared)
	}

	// 普通文件占据共享目录 → 阻断（无法作为目录使用）。
	if err := os.MkdirAll(env.root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.root, "shared"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	report = runPreflight(t, env, "deploy")
	shared = findResults(report, "shared-data")
	if len(shared) != 1 || shared[0].OK || shared[0].Level != LevelBlocker {
		t.Fatalf("shared path occupied by a file must be a blocker, got %+v", shared)
	}
	if !strings.Contains(shared[0].Detail, filepath.Join(env.root, "shared")) {
		t.Errorf("blocker detail must carry the path: %s", shared[0].Detail)
	}
}

func TestPreflightCurrentNotSymlinkIsBlocker(t *testing.T) {
	env := newPreflightEnv(t)
	// 历史布局（盘上有 releases/）才由 current 软链承担原子切换，
	// 此时 current 不是软链必须阻断。
	if err := os.MkdirAll(filepath.Join(env.root, "releases"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(env.root, "current"), 0o755); err != nil {
		t.Fatal(err)
	}

	report := runPreflight(t, env, "deploy")
	links := findResults(report, "current-link")
	if len(links) != 1 || links[0].OK || links[0].Level != LevelBlocker {
		t.Fatalf("current as a real directory must be a blocker, got %+v", links)
	}
	if !strings.Contains(links[0].Detail, "not a symlink") {
		t.Errorf("detail must explain the shape problem: %s", links[0].Detail)
	}
	if !strings.Contains(findResults(report, "version-dir")[0].Detail, filepath.Join("releases")) {
		t.Errorf("legacy unit version-dir must probe the release directory: %+v", findResults(report, "version-dir"))
	}
}

// 扁平 runtime-dir 原地激活，不经 current 指针：历史残留的同名文件只提示，
// 且版本目录判据不得指向 releases/（否则按历史布局误判"原子切换不可能"）。
func TestPreflightFlatLayoutIgnoresStrayCurrent(t *testing.T) {
	env := newPreflightEnv(t)
	if err := os.MkdirAll(env.root, 0o755); err != nil {
		t.Fatal(err)
	}
	// 既无 releases/ 也无 current 软链：detectLayout 判为扁平 runtime-dir。
	if err := os.WriteFile(filepath.Join(env.root, "current"), []byte("leftover"), 0o644); err != nil {
		t.Fatal(err)
	}

	report := runPreflight(t, env, "deploy")
	links := findResults(report, "current-link")
	if len(links) != 1 {
		t.Fatalf("flat unit must still report the current-link surface, got %+v", links)
	}
	for _, b := range report.Blockers {
		if b.Project == "svc-a" && (b.Name == "current-link" || b.Name == "version-dir") {
			t.Fatalf("flat layout must not be blocked by legacy path shape: %+v", b)
		}
	}
	if links[0].Level != LevelWarning || !strings.Contains(links[0].Detail, "flat runtime dir") {
		t.Errorf("stray current file in a flat unit is a warning, got %+v", links[0])
	}
	if vd := findResults(report, "version-dir"); len(vd) != 1 || strings.Contains(vd[0].Detail, filepath.Join("releases")) {
		t.Errorf("flat unit version-dir must not reference releases/: %+v", vd)
	}
}

func TestPreflightTinyvisorUnreachableIsBlocker(t *testing.T) {
	env := newPreflightEnv(t, func(cfg *models.Config, creds *config.Credentials, stub *tinyvisorStub) {
		cfg.Orchestration.Tinyvisor.URL = "http://127.0.0.1:1" // 立即拒绝
	})

	report := runPreflight(t, env, "deploy")
	tvs := findResults(report, "tinyvisor")
	if len(tvs) != 1 || tvs[0].OK || tvs[0].Level != LevelBlocker {
		t.Fatalf("unreachable tinyvisor must be a blocker, got %+v", tvs)
	}
	if !strings.Contains(tvs[0].Detail, "unreachable") || !strings.Contains(tvs[0].Detail, "http://127.0.0.1:1") {
		t.Errorf("detail must carry the URL: %s", tvs[0].Detail)
	}
}

func TestPreflightTinyvisorBadKeyIsBlocker(t *testing.T) {
	env := newPreflightEnv(t, func(cfg *models.Config, creds *config.Credentials, stub *tinyvisorStub) {
		creds.TinyvisorAPIKey = "wrong-key"
	})

	report := runPreflight(t, env, "deploy")
	tvs := findResults(report, "tinyvisor")
	if len(tvs) != 1 || tvs[0].OK || tvs[0].Level != LevelBlocker {
		t.Fatalf("invalid apiKey must be a blocker, got %+v", tvs)
	}
	if !strings.Contains(tvs[0].Detail, "apiKey is invalid") {
		t.Errorf("detail must say the key is invalid: %s", tvs[0].Detail)
	}
}

func TestPreflightRequiredDependencyDownIsBlocker(t *testing.T) {
	env := newPreflightEnv(t)
	env.depLn.Close() // ext-dep 不可达

	report := runPreflight(t, env, "deploy")
	deps := findResults(report, "dependency")
	if len(deps) != 1 || deps[0].OK || deps[0].Level != LevelBlocker {
		t.Fatalf("unreachable required dependency must be a blocker, got %+v", deps)
	}
	if !strings.Contains(deps[0].Detail, "ext-dep") {
		t.Errorf("detail must name the dependency: %s", deps[0].Detail)
	}
	// ext-dep 自身在范围内，其可达性检查也必须独立报出。
	reach := findResults(report, "reachability")
	if len(reach) != 1 || reach[0].OK || reach[0].Level != LevelBlocker {
		t.Fatalf("external project self-reachability must be a blocker, got %+v", reach)
	}
}

func TestPreflightOptionalDependencyDownIsWarning(t *testing.T) {
	env := newPreflightEnv(t)
	env.depLn.Close()

	// 把依赖改写为 optional（Load 每次从磁盘重读）。
	svcPath := filepath.Join(env.scanRoot, "svc-a", "deploy-manifest.yaml")
	data, err := os.ReadFile(svcPath)
	if err != nil {
		t.Fatal(err)
	}
	var m manifest.Manifest
	if err := yaml.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	m.Facts.DependsOn[0].Kind = "optional"
	writeManifestFile(t, svcPath, &m)

	report := runPreflight(t, env, "deploy")
	deps := findResults(report, "dependency")
	if len(deps) != 1 || deps[0].OK || deps[0].Level != LevelWarning {
		t.Fatalf("unreachable optional dependency must be a warning, got %+v", deps)
	}
	if report.HasBlockers() {
		// ext-dep 自身可达性仍是阻断；依赖边本身必须是警告。
		for _, b := range report.Blockers {
			if b.Name == "dependency" {
				t.Fatalf("optional dependency must not block: %+v", b)
			}
		}
	}
}

func TestPreflightDiskInsufficientIsBlocker(t *testing.T) {
	env := newPreflightEnv(t)
	orig := diskSpaceCheck
	diskSpaceCheck = func(ctx context.Context, m *manifest.Manifest, destDir string, creds *config.Credentials) (bool, error) {
		return true, fmt.Errorf("insufficient disk space at %s: need 2.0 GiB, available 1.0 GiB, short by 1.0 GiB", destDir)
	}
	defer func() { diskSpaceCheck = orig }()

	report := runPreflight(t, env, "deploy")
	disks := findResults(report, "disk-space")
	if len(disks) != 1 || disks[0].OK || disks[0].Level != LevelBlocker {
		t.Fatalf("insufficient disk must be a blocker, got %+v", disks)
	}
	if !strings.Contains(disks[0].Detail, "short by") {
		t.Errorf("detail must carry the shortfall: %s", disks[0].Detail)
	}
}

func TestPreflightDiskUnknownSizeIsWarning(t *testing.T) {
	env := newPreflightEnv(t)
	orig := diskSpaceCheck
	diskSpaceCheck = func(ctx context.Context, m *manifest.Manifest, destDir string, creds *config.Credentials) (bool, error) {
		return false, nil
	}
	defer func() { diskSpaceCheck = orig }()

	report := runPreflight(t, env, "deploy")
	if report.HasBlockers() {
		t.Fatalf("unknown size must not block: %+v", report.Blockers)
	}
	disks := findResults(report, "disk-space")
	if len(disks) != 1 || disks[0].OK || disks[0].Level != LevelWarning {
		t.Fatalf("unknown artifact size must be a warning, got %+v", disks)
	}
}

func TestPreflightGrailUnresolvedSizeIsDiskWarning(t *testing.T) {
	// 同一根因不得双报：grail 解析失败由 artifact 项阻断，磁盘项只报"未预检"。
	env := newPreflightEnv(t)
	orig := diskSpaceCheck
	diskSpaceCheck = func(ctx context.Context, m *manifest.Manifest, destDir string, creds *config.Credentials) (bool, error) {
		return false, fmt.Errorf("%w: no grail root public key in credentials file", artifact.ErrGrailSizeUnresolved)
	}
	defer func() { diskSpaceCheck = orig }()

	report := runPreflight(t, env, "deploy")
	disks := findResults(report, "disk-space")
	if len(disks) != 1 || disks[0].OK || disks[0].Level != LevelWarning {
		t.Fatalf("unresolved grail size must be a warning, not a blocker: %+v", disks)
	}
	if disks[0].DetailCode != "preflight_disk_space_unknown" {
		t.Errorf("detail code = %q, want preflight_disk_space_unknown", disks[0].DetailCode)
	}
	if !strings.Contains(disks[0].Detail, "grail root public key") {
		t.Errorf("detail must still carry the real cause: %s", disks[0].Detail)
	}
}

func TestPreflightReportsAllFailuresAtOnce(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("permission checks are ineffective as root")
	}
	env := newPreflightEnv(t)
	// 同时制造三类互不相关的失败：端口被占 + env 不可读 + 依赖不可达。
	occ, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(env.svcPort))
	if err != nil {
		t.Fatal(err)
	}
	defer occ.Close()
	if err := os.Chmod(env.envFile, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(env.envFile, 0o600) })
	env.depLn.Close()

	report := runPreflight(t, env, "deploy")
	names := map[string]bool{}
	for _, b := range report.Blockers {
		names[b.Name] = true
	}
	for _, want := range []string{"port", "env-file", "dependency", "reachability"} {
		if !names[want] {
			t.Errorf("blocker %q missing from one-pass report; blockers=%+v", want, report.Blockers)
		}
	}
}

// 重名清单（并行 worktree 副本）不得瘫痪部署链路：
// 取装载顺序第一个，警告列全路径，运行照常。
func TestDuplicateManifestsWarnButRunProceeds(t *testing.T) {
	env := newPreflightEnv(t)
	// 造一个与 svc-a 同项目名的 worktree 副本（同根内目录名排序在后）。
	src := filepath.Join(env.scanRoot, "svc-a", "deploy-manifest.yaml")
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	dupPath := filepath.Join(env.scanRoot, "svc-a-worktree", "deploy-manifest.yaml")
	if err := os.MkdirAll(filepath.Dir(dupPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dupPath, data, 0o644); err != nil {
		t.Fatal(err)
	}

	ms, rep := env.orch.Load()
	if !rep.OK() {
		t.Fatalf("duplicate must not block validation: %v", rep.Errors)
	}
	count := 0
	for _, m := range ms {
		if m.Project == "svc-a" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("effective list must keep exactly one svc-a, got %d", count)
	}

	// 警告必须列全重名涉及的所有路径。
	var warn string
	for _, w := range rep.Warnings {
		if strings.Contains(w, `"svc-a"`) {
			warn = w
		}
	}
	if warn == "" {
		t.Fatalf("missing duplicate warning: %+v", rep.Warnings)
	}
	if !strings.Contains(warn, filepath.Join("svc-a", "deploy-manifest.yaml")) ||
		!strings.Contains(warn, filepath.Join("svc-a-worktree", "deploy-manifest.yaml")) {
		t.Errorf("warning must list every path involved: %s", warn)
	}

	// 运行不被拒绝（等待运行结束，避免执行协程与测试清理竞态）。
	snap, err := env.orch.StartRun(RunOptions{DryRun: true})
	if err != nil {
		t.Fatalf("run must proceed despite duplicate manifests: %v", err)
	}
	run := waitForRunFile(t, env.orch, snap.ID)
	if res, ok := run.Results["svc-a"]; !ok || res.Outcome != OutcomeDryRun {
		t.Fatalf("svc-a dry-run outcome missing: %+v", run.Results)
	}
}

// strict_project_names 开启时重名即失败：校验不过、运行被拒。
func TestStrictProjectNamesRefusesRun(t *testing.T) {
	env := newPreflightEnv(t, func(cfg *models.Config, creds *config.Credentials, stub *tinyvisorStub) {
		cfg.Orchestration.StrictProjectNames = true
	})
	src := filepath.Join(env.scanRoot, "svc-a", "deploy-manifest.yaml")
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	dupPath := filepath.Join(env.scanRoot, "svc-a-worktree", "deploy-manifest.yaml")
	if err := os.MkdirAll(filepath.Dir(dupPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dupPath, data, 0o644); err != nil {
		t.Fatal(err)
	}

	_, rep := env.orch.Load()
	if rep.OK() {
		t.Fatal("strict mode must treat duplicate project names as failure")
	}
	joined := strings.Join(rep.Errors, "\n")
	if !strings.Contains(joined, `"svc-a"`) || !strings.Contains(joined, "strict_project_names") {
		t.Errorf("strict duplicate error must name the project and the switch: %v", rep.Errors)
	}

	_, err = env.orch.StartRun(RunOptions{DryRun: true})
	var verr *ErrValidation
	if !errors.As(err, &verr) {
		t.Fatalf("strict duplicate must refuse the run with ErrValidation, got %v", err)
	}
}

func TestStartRunRefusedOnPreflightBlockers(t *testing.T) {
	env := newPreflightEnv(t)
	occ, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(env.svcPort))
	if err != nil {
		t.Fatal(err)
	}
	defer occ.Close()

	for _, dryRun := range []bool{false, true} {
		_, err := env.orch.StartRun(RunOptions{DryRun: dryRun})
		var perr *ErrPreflightBlocked
		if !errors.As(err, &perr) {
			t.Fatalf("dry_run=%v: expected ErrPreflightBlocked, got %v", dryRun, err)
		}
		if len(perr.Report.Blockers) == 0 {
			t.Fatalf("dry_run=%v: error must carry the graded report", dryRun)
		}
		if cur := env.orch.CurrentRun(); cur != nil {
			t.Fatalf("dry_run=%v: refused run must not start, current=%+v", dryRun, cur)
		}
	}
}

// waitForRunFile 轮询运行记录文件直至完成（避免与执行协程并发读同一内存结构）。
func waitForRunFile(t *testing.T, o *Orchestrator, id string) *Run {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if run, err := o.store.LoadRun(id); err == nil && run.FinishedAt != nil && run.State != "running" {
			return run
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("run %s did not finish in time", id)
	return nil
}

func TestDryRunRecordsPreflightReport(t *testing.T) {
	env := newPreflightEnv(t)

	snap, err := env.orch.StartRun(RunOptions{DryRun: true})
	if err != nil {
		t.Fatalf("dry run refused: %v", err)
	}
	run := waitForRunFile(t, env.orch, snap.ID)

	if run.Preflight == nil {
		t.Fatal("run record must carry the preflight report")
	}
	if run.Preflight.HasBlockers() {
		t.Fatalf("passing preflight stored with blockers: %+v", run.Preflight.Blockers)
	}
	if run.State != "done" {
		t.Fatalf("dry run state = %s", run.State)
	}
	res, ok := run.Results["svc-a"]
	if !ok || res.Outcome != OutcomeDryRun {
		t.Fatalf("svc-a outcome = %+v", res)
	}
	// dry_run 必须把计划步骤打出来。
	if len(res.Steps) == 0 {
		t.Error("dry run must list planned steps")
	}
}

func TestPreflightRollbackModeSkipsArtifactChecks(t *testing.T) {
	env := newPreflightEnv(t)
	orig := diskSpaceCheck
	diskSpaceCheck = func(ctx context.Context, m *manifest.Manifest, destDir string, creds *config.Credentials) (bool, error) {
		return true, errors.New("disk check must not run in rollback mode")
	}
	defer func() { diskSpaceCheck = orig }()

	report := runPreflight(t, env, "rollback")
	assertNoFindings(t, report)
	for _, name := range []string{"disk-space", "version-dir", "artifact"} {
		if res := findResults(report, name); len(res) != 0 {
			t.Errorf("rollback mode must skip %s, got %+v", name, res)
		}
	}
	// 其余检查面仍然在。
	for _, name := range []string{"install-root", "current-link", "env-file", "port", "tinyvisor"} {
		if len(findResults(report, name)) == 0 {
			t.Errorf("rollback mode must still check %s", name)
		}
	}
}

// svcAArtifactPath 从装载的清单解析 svc-a 的 local_path 产物路径。
func svcAArtifactPath(t *testing.T, env *preflightEnv) string {
	t.Helper()
	ms, rep := env.orch.Load()
	if !rep.OK() {
		t.Fatalf("aggregate validation failed: %v", rep.Errors)
	}
	for _, m := range ms {
		if m.Project == "svc-a" {
			return m.ResolveLocalPath()
		}
	}
	t.Fatal("svc-a manifest not found")
	return ""
}

func TestPreflightArtifactMissingIsBlocker(t *testing.T) {
	env := newPreflightEnv(t)
	p := svcAArtifactPath(t, env)
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}

	report := runPreflight(t, env, "deploy")
	results := findResults(report, "artifact")
	if len(results) != 1 || results[0].OK || results[0].Level != LevelBlocker {
		t.Fatalf("expected exactly one artifact blocker, got %+v", results)
	}
	if !strings.Contains(results[0].Detail, p) {
		t.Fatalf("detail must name the missing artifact path %s: %s", p, results[0].Detail)
	}
}

func TestPreflightArtifactSidecarMissingIsBlocker(t *testing.T) {
	env := newPreflightEnv(t)
	p := svcAArtifactPath(t, env)
	if err := os.Remove(p + ".sha256"); err != nil {
		t.Fatal(err)
	}

	report := runPreflight(t, env, "deploy")
	results := findResults(report, "artifact")
	if len(results) != 1 || results[0].OK || results[0].Level != LevelBlocker {
		t.Fatalf("expected exactly one artifact blocker, got %+v", results)
	}
	if !strings.Contains(results[0].Detail, p+".sha256") {
		t.Fatalf("detail must name the missing sidecar %s.sha256: %s", p, results[0].Detail)
	}
}

func TestPreflightArtifactChecksumMismatchIsBlocker(t *testing.T) {
	env := newPreflightEnv(t)
	p := svcAArtifactPath(t, env)
	// 64 位十六进制但与实际内容不符：模拟"旁路过期/产物被改"。
	stale := strings.Repeat("0", 64)
	if err := os.WriteFile(p+".sha256", []byte(stale+"  svc-a-linux-amd64\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	report := runPreflight(t, env, "deploy")
	results := findResults(report, "artifact")
	if len(results) != 1 || results[0].OK || results[0].Level != LevelBlocker {
		t.Fatalf("expected exactly one artifact blocker, got %+v", results)
	}
	if !strings.Contains(results[0].Detail, "mismatch") {
		t.Fatalf("detail must report the mismatch: %s", results[0].Detail)
	}
}

func TestPreflightArtifactPresentIsReportedOK(t *testing.T) {
	env := newPreflightEnv(t)
	report := runPreflight(t, env, "deploy")
	results := findResults(report, "artifact")
	if len(results) != 1 || !results[0].OK {
		t.Fatalf("expected exactly one ok artifact result, got %+v", results)
	}
}

// TestPluginManifestsRegisteredNotDeployed 覆盖 kind=plugin 条目的全链路：
// 聚合校验通过、preflight 只报登记结论、运行（哪怕 dry-run）不产生
// 部署动作而是 OutcomePlugin、回滚被明确拒绝。
func TestPluginManifestsRegisteredNotDeployed(t *testing.T) {
	env := newPreflightEnv(t)
	pluginYAML := `manifest_version: 1
kind: plugin
project: plug-a
display_name: Plugin A
group: edge
service_version: "1.0.0"
facts:
  depends_on:
    - { project: svc-a, kind: required }
  migration: { mode: none }
plugin:
  runtime: velocity-proxy
  plugins_dir: plugins
  artifact: { source: local_path, local_path: target/plug-a.jar }
`
	path := filepath.Join(env.scanRoot, "plug-a", "deploy-manifest.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(pluginYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, rep := env.orch.Load(); !rep.OK() {
		t.Fatalf("plugin manifest must pass aggregate validation: %v", rep.Errors)
	}

	report := runPreflight(t, env, "deploy")
	results := findResults(report, "plugin")
	if len(results) != 1 || !results[0].OK || results[0].Project != "plug-a" {
		t.Fatalf("expected one ok plugin result, got %+v", results)
	}
	if !strings.Contains(results[0].Detail, "velocity-proxy") {
		t.Fatalf("plugin detail must name the install target runtime: %s", results[0].Detail)
	}

	run, err := env.orch.StartRun(RunOptions{Projects: []string{"svc-a", "plug-a"}, DryRun: true})
	if err != nil {
		t.Fatalf("start run: %v", err)
	}
	for run.State == "running" {
		time.Sleep(10 * time.Millisecond)
		run = env.orch.CurrentRun()
	}
	plugRes, ok := run.Results["plug-a"]
	if !ok || plugRes.Outcome != OutcomePlugin {
		t.Fatalf("plug-a outcome = %+v, want plugin", plugRes)
	}
	if len(plugRes.Steps) != 0 {
		t.Fatalf("plugin entry must not produce deploy steps, got %+v", plugRes.Steps)
	}
	if svcRes := run.Results["svc-a"]; svcRes == nil || svcRes.Outcome != OutcomeDryRun {
		t.Fatalf("svc-a outcome = %+v, want dry-run", svcRes)
	}

	if _, err := env.orch.Rollback("plug-a", "", false); err == nil ||
		!strings.Contains(err.Error(), "plugin artifact") {
		t.Fatalf("rollback of plugin entry must be refused with reason, got %v", err)
	}
}
