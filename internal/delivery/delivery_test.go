package delivery

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"HA-Cupbearer/internal/config"
	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/distribution/signing"
	"HA-Cupbearer/internal/manifest"
	"HA-Cupbearer/internal/models"
	"HA-Cupbearer/internal/orchestrator"
)

const (
	testArtifactDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	testArtifactSize   = int64(1024)
)

// --- 假的编排引擎（只实现交付侧依赖面） ---

type fakeEngine struct {
	mu sync.Mutex

	views    []orchestrator.ProjectView
	viewsErr error

	pinnedErr error
	// pinnedArtifacts 是清单在册的多产物声明（契约 1.19.0 artifacts[]）。
	pinnedArtifacts []manifest.ArtifactSpec
	preflight       *orchestrator.PreflightReport
	preflightErr    error

	caps []orchestrator.AdapterCapability

	run       *orchestrator.Run
	deployErr error
	retireOut string
	retireErr error

	busy    bool
	retired map[string]bool
	dir     string

	deployCalls []string
	retireCalls []string

	// deriveDelay 复刻计划推导下游（产物解析、面板读、能力核对）的网络往返
	// 耗时：读它要拿 mu，睡它时绝不持有 mu，否则测的就不是推导本身了。
	deriveDelay time.Duration
	// derives 是此刻正在推导的调用数（原子），用于断言推导确实在飞。
	derives atomic.Int32
}

// setDeriveDelay 给推导下游注入假延迟。
func (f *fakeEngine) setDeriveDelay(d time.Duration) {
	f.mu.Lock()
	f.deriveDelay = d
	f.mu.Unlock()
}

// inFlight 返回当前正在推导的调用数。
func (f *fakeEngine) inFlight() int32 { return f.derives.Load() }

// waitDerive 在被锁住的推导路径上模拟一次远端往返。
func (f *fakeEngine) waitDerive(ctx context.Context) error {
	f.mu.Lock()
	delay := f.deriveDelay
	f.mu.Unlock()
	if delay <= 0 {
		return nil
	}
	f.derives.Add(1)
	defer f.derives.Add(-1)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func newFakeEngine(dir string) *fakeEngine {
	return &fakeEngine{
		dir:     dir,
		retired: map[string]bool{},
		preflight: &orchestrator.PreflightReport{
			CheckedAt: time.Now(),
			Mode:      "deploy",
			Results: []orchestrator.CheckResult{
				{Project: "svc-a", Name: "port", Level: "info", OK: true, Detail: "port 8080 (http) is free"},
				{Project: "svc-a", Name: "artifact", Level: "info", OK: true, Detail: "artifact verified"},
			},
		},
		caps: []orchestrator.AdapterCapability{
			{Manager: "tinyvisor", Available: true, Read: true, Create: true, Modify: true, Start: true, Recover: true},
			{Manager: "aapanel", Available: true, Read: true, Create: true, Modify: true, Start: true, Retire: true, Recover: true},
		},
		run: &orchestrator.Run{
			ID:    "20261214-120000",
			State: "done",
			Results: map[string]*orchestrator.ProjectResult{
				"svc-a": {
					Project: "svc-a",
					Outcome: "deployed",
					Steps: []orchestrator.StepRecord{
						{Name: "health", OK: true, Detail: "http probe 200"},
						{Name: "smoke", OK: true, Detail: "smoke ok"},
					},
				},
			},
		},
	}
}

func (f *fakeEngine) Projects() ([]orchestrator.ProjectView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.viewsErr != nil {
		return nil, f.viewsErr
	}
	return append([]orchestrator.ProjectView(nil), f.views...), nil
}

func (f *fakeEngine) Project(project string) (orchestrator.ProjectView, error) {
	views, err := f.Projects()
	if err != nil {
		return orchestrator.ProjectView{}, err
	}
	for _, view := range views {
		if view.Project == project {
			return view, nil
		}
	}
	return orchestrator.ProjectView{}, fmt.Errorf("project %q not found", project)
}

func (f *fakeEngine) PinnedManifest(project, version string) (*manifest.Manifest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pinnedErr != nil {
		return nil, f.pinnedErr
	}
	view, err := f.viewLocked(project)
	if err != nil {
		return nil, err
	}
	return &manifest.Manifest{
		ManifestVersion: manifest.SchemaVersion,
		Kind:            "service",
		Project:         project,
		Group:           view.Group,
		Runtime:         "baremetal",
		Baremetal: manifest.Baremetal{
			Install: manifest.InstallSpec{Root: view.Root, BinaryName: view.BinaryName},
			Artifact: manifest.ArtifactSpec{
				Source: view.ArtifactSource,
				Grail: manifest.GrailSpec{
					BaseURL:  view.Grail.BaseURL,
					Project:  view.Grail.Project,
					Channel:  view.Grail.Channel,
					Version:  version,
					Platform: view.Grail.Platform,
				},
			},
			Artifacts: append([]manifest.ArtifactSpec(nil), f.pinnedArtifacts...),
		},
	}, nil
}

func (f *fakeEngine) viewLocked(project string) (orchestrator.ProjectView, error) {
	for _, view := range f.views {
		if view.Project == project {
			return view, nil
		}
	}
	return orchestrator.ProjectView{}, fmt.Errorf("project %q not found", project)
}

func (f *fakeEngine) PreflightDeploy(ctx context.Context, projects []string, _ string, _ map[string]string) (*orchestrator.PreflightReport, error) {
	if err := f.waitDerive(ctx); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.preflightErr != nil {
		return nil, f.preflightErr
	}
	report := &orchestrator.PreflightReport{CheckedAt: time.Now(), Mode: "deploy", Scope: append([]string(nil), projects...)}
	for _, res := range f.preflight.Results {
		if res.Project == "" {
			report.Results = append(report.Results, res)
			continue
		}
		for _, p := range projects {
			if p == res.Project {
				report.Results = append(report.Results, res)
			}
		}
	}
	return report, nil
}

func (f *fakeEngine) DeployTarget(_ context.Context, project, version string) (*orchestrator.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deployCalls = append(f.deployCalls, project+"@"+version)
	if f.deployErr != nil {
		return nil, f.deployErr
	}
	return f.run, nil
}

func (f *fakeEngine) GetRun(id string) (*orchestrator.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.run != nil && f.run.ID == id {
		return f.run, nil
	}
	return nil, fmt.Errorf("run %s not found", id)
}

func (f *fakeEngine) RetirePanelProject(_ context.Context, project string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retireCalls = append(f.retireCalls, project)
	if f.retireErr != nil {
		return "", f.retireErr
	}
	f.retired[project] = true
	return f.retireOut, nil
}

func (f *fakeEngine) AdapterCapabilities() []orchestrator.AdapterCapability {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]orchestrator.AdapterCapability(nil), f.caps...)
}

func (f *fakeEngine) RunInProgress() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.busy
}

func (f *fakeEngine) StateDir() string { return f.dir }

func (f *fakeEngine) RetireMarkerExists(project string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.retired[project]
}

func (f *fakeEngine) calls() (deploys, retires []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deployCalls...), append([]string(nil), f.retireCalls...)
}

func (f *fakeEngine) setView(project string, mutate func(*orchestrator.ProjectView)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.views {
		if f.views[i].Project == project {
			mutate(&f.views[i])
			return
		}
	}
	panic("unknown project " + project)
}

func serviceView(project, manager string) orchestrator.ProjectView {
	view := orchestrator.ProjectView{
		Project:        project,
		Kind:           "service",
		Group:          "core",
		Runtime:        "baremetal",
		Manager:        manager,
		Managed:        true,
		Root:           "/srv/" + project,
		BinaryName:     project,
		ServiceVersion: "1.0.0",
		ArtifactSource: "grail",
		Grail:          manifest.GrailSpec{BaseURL: "http://upstream.invalid", Project: project, Channel: "release", Platform: "linux-amd64"},
		Ports:          []manifest.Port{{Name: "http", Port: 8080, Exposure: "public"}},
		Health:         manifest.Health{HTTP: &manifest.HTTPProbe{PortName: "http", Path: "/healthz", ExpectStatus: 200}},
		ActiveVersion:  "1.0.0",
	}
	if manager == "aapanel" {
		view.PanelProject = project
		view.PanelProvisioned = true
	}
	return view
}

func testService(project, version string) model.DeliveryService {
	return model.DeliveryService{
		ServiceID: project,
		GitRepo:   "org/" + project,
		PanelName: project,
		Commit:    "abc123",
		Artifact: model.DeliveryArtifact{
			Project:  project,
			Channel:  "release",
			Version:  version,
			Platform: "linux-amd64",
			Resource: project + "-linux-amd64",
			Digest:   testArtifactDigest,
			Size:     testArtifactSize,
		},
		Desired: model.DeliveryDesiredState{
			Manager:     "tinyvisor",
			InstallRoot: "/srv/" + project,
			WorkDir:     "/srv/" + project,
			BinaryName:  project,
			Ports:       []model.DeliveryPort{{Name: "http", Port: 8080}},
			Health:      model.DeliveryHealth{Kind: "http", Target: "/healthz", ExpectStatus: 200},
		},
	}
}

func testManifest(id string, seq int64, services ...model.DeliveryService) model.DeliveryManifest {
	if len(services) == 0 {
		services = []model.DeliveryService{testService("svc-a", "1.1.0")}
	}
	return model.DeliveryManifest{
		DeliveryID:  id,
		Seq:         seq,
		Issuer:      "ci-publisher",
		IssuedAt:    "2026-12-14T00:00:00Z",
		Environment: "prod",
		EnvManifest: model.DeliveryEnvManifest{Path: "deploy/prod", Revision: "r1", Digest: "sha256:" + strings.Repeat("a", 64)},
		Services:    services,
		Migrations:  []model.MigrationIntent{},
		Constraints: model.DeployConstraints{
			Baseline:             "delivery:none",
			ChangeScope:          []string{"binary"},
			RequiredCapabilities: []string{"read", "modify", "start", "recover"},
		},
	}
}

// --- 假的 Grail 节点（httptest） ---

type nodeEntry struct {
	manifest model.DeliveryManifest
	env      *model.Envelope
}

type fakeNode struct {
	mu        sync.Mutex
	rootPub   ed25519.PublicKey
	rootPriv  ed25519.PrivateKey
	entries   map[string]*nodeEntry
	fetchFail map[string]int
	fetchHits map[string]int
	listHits  []int64
}

func newFakeNode(t *testing.T) *fakeNode {
	t.Helper()
	pub, priv, err := signing.GenerateKey()
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return &fakeNode{
		rootPub:   pub,
		rootPriv:  priv,
		entries:   map[string]*nodeEntry{},
		fetchFail: map[string]int{},
		fetchHits: map[string]int{},
	}
}

func (n *fakeNode) publish(t *testing.T, m model.DeliveryManifest) {
	t.Helper()
	env, err := signing.SignEnvelope(m, "root", n.rootPriv)
	if err != nil {
		t.Fatalf("sign envelope: %v", err)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.entries[m.DeliveryID] = &nodeEntry{manifest: m, env: env}
}

func (n *fakeNode) tamper(id string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	entry := n.entries[id]
	entry.env.Payload = append([]byte(nil), entry.env.Payload...)
	entry.env.Payload = []byte(strings.Replace(string(entry.env.Payload), "1.1.0", "9.9.9", 1))
}

func (n *fakeNode) failFetch(id string, times int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.fetchFail[id] = times
}

func (n *fakeNode) fetches(id string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.fetchHits[id]
}

// lists 返回上游列表接口被调用的次数（按需发现的限速只看这个数）。
func (n *fakeNode) lists() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.listHits)
}

func (n *fakeNode) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/deliveries", func(w http.ResponseWriter, r *http.Request) {
		since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 {
			limit = 50
		}
		n.mu.Lock()
		n.listHits = append(n.listHits, since)
		entries := make([]*nodeEntry, 0, len(n.entries))
		for _, entry := range n.entries {
			if entry.manifest.Seq > since {
				entries = append(entries, entry)
			}
		}
		n.mu.Unlock()
		sortBySeqDesc(entries)
		if len(entries) > limit {
			entries = entries[:limit]
		}
		out := struct {
			Cursor     string            `json:"cursor"`
			Deliveries []UpstreamSummary `json:"deliveries"`
		}{Cursor: strconv.FormatInt(since, 10), Deliveries: []UpstreamSummary{}}
		for _, entry := range entries {
			if entry.manifest.Seq > since {
				out.Cursor = strconv.FormatInt(entry.manifest.Seq, 10)
			}
			var services []string
			for _, svc := range entry.manifest.Services {
				services = append(services, svc.ServiceID)
			}
			out.Deliveries = append(out.Deliveries, UpstreamSummary{
				DeliveryID:  entry.manifest.DeliveryID,
				Seq:         entry.manifest.Seq,
				Issuer:      entry.manifest.Issuer,
				IssuedAt:    entry.manifest.IssuedAt,
				Environment: entry.manifest.Environment,
				Services:    services,
			})
		}
		writeNodeJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("/v1/deliveries/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/v1/deliveries/")
		n.mu.Lock()
		entry := n.entries[id]
		if n.fetchFail[id] > 0 {
			n.fetchFail[id]--
			n.mu.Unlock()
			writeNodeJSON(w, http.StatusInternalServerError, map[string]string{"message": "upstream hiccup"})
			return
		}
		n.fetchHits[id]++
		n.mu.Unlock()
		if entry == nil {
			writeNodeJSON(w, http.StatusNotFound, map[string]string{"message": "delivery not found"})
			return
		}
		writeNodeJSON(w, http.StatusOK, entry.env)
	})
	return mux
}

func sortBySeqDesc(entries []*nodeEntry) {
	for i := 1; i < len(entries); i++ {
		for j := i; j > 0 && entries[j].manifest.Seq > entries[j-1].manifest.Seq; j-- {
			entries[j], entries[j-1] = entries[j-1], entries[j]
		}
	}
}

func writeNodeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// --- 测试夹具 ---

type fixture struct {
	t      *testing.T
	node   *fakeNode
	server *httptest.Server
	engine *fakeEngine
	svc    *Service
	dir    string
}

// baseline 取出当前基线证据快照。derivePlan 不再持有 s.mu 读取存储，直接
// 调用它的用例需要自己把这份证据传进去。
func (f *fixture) baseline() Baseline {
	f.t.Helper()
	b, err := f.svc.baselineSnapshot()
	if err != nil {
		f.t.Fatalf("baseline: %v", err)
	}
	return b
}

func newFixture(t *testing.T, rules ...models.DeliveryRule) *fixture {
	t.Helper()
	node := newFakeNode(t)
	srv := httptest.NewServer(node.handler())
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	engine := newFakeEngine(dir)
	engine.views = []orchestrator.ProjectView{serviceView("svc-a", "tinyvisor")}

	creds := &config.Credentials{
		GrailRootPublicKey: signing.EncodeKey(node.rootPub),
		GrailReadToken:     "read-token",
	}
	svc, err := New(Options{
		Config: models.DeliveryConfig{
			UpstreamBaseURL:     srv.URL,
			PollIntervalSeconds: 3600,
			StateDir:            dir + "/deliveries",
			Rules:               rules,
		},
		Credentials: creds,
		Engine:      engine,
		ResolveArtifact: func(_ context.Context, _ *manifest.Manifest, _ *config.Credentials) (ResolvedArtifact, error) {
			return ResolvedArtifact{Digest: testArtifactDigest, Resource: "svc-a-linux-amd64", Size: testArtifactSize}, nil
		},
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	return &fixture{t: t, node: node, server: srv, engine: engine, svc: svc, dir: dir}
}

// detail 读一次本地详情（不经按需发现）：用例都已先显式 Discover，
// 走 Get 会让轮询式断言反复触发发现，把限速窗口搅浑。
func (f *fixture) detail(id string) Detail {
	f.t.Helper()
	detail, err := f.svc.getOnce(id)
	if err != nil {
		f.t.Fatalf("get %s: %v", id, err)
	}
	return *detail
}

func (f *fixture) waitState(id string, want State) Detail {
	f.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		detail, err := f.svc.getOnce(id)
		if err == nil && detail.State == want {
			return *detail
		}
		time.Sleep(10 * time.Millisecond)
	}
	detail, err := f.svc.getOnce(id)
	f.t.Fatalf("delivery %s never reached state %s (last=%+v err=%v)", id, want, detail, err)
	return Detail{}
}

func approveRule(decision string) models.DeliveryRule {
	return models.DeliveryRule{
		Name:        "prod-binary",
		Environment: "prod",
		ChangeClass: []string{"binary"},
		Decision:    decision,
	}
}

// --- 发现与重启恢复 ---

func TestApproveRegisterOnlyIsANoOp(t *testing.T) {
	f := newFixture(t)
	f.node.publish(t, testManifest("20261214-0001", 1))
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	detail, err := f.svc.Approve(context.Background(), "20261214-0001", "sha256:"+strings.Repeat("0", 64), "tester", "")
	if err != nil {
		t.Fatalf("approve of a delivery that needs no approval must be a no-op: %v", err)
	}
	if detail.State != StateRegistered || detail.Approval.Approved || detail.Plan != nil {
		t.Fatalf("register-only approval must not change anything: %+v", detail)
	}
}

func TestDetailViewMatchesTheContractShape(t *testing.T) {
	now := time.Now()
	rec := &Record{
		DeliveryID:   "20261214-0001",
		Seq:          1,
		Issuer:       "ci",
		IssuedAt:     "2026-12-14T00:00:00Z",
		Environment:  "prod",
		DiscoveredAt: now,
		State:        StateApproved,
		Policy:       Policy{Decision: DecisionWait, MatchedRule: "prod-binary", PendingReason: "waiting", PendingReasonCode: "delivery_awaiting_approval", PendingReasonParams: map[string]any{"plan_digest": "sha256:x"}},
		Manifest:     testManifest("20261214-0001", 1),
		Plan: &Plan{
			PlanDigest:    "sha256:" + strings.Repeat("b", 64),
			Baseline:      "none",
			PolicyVersion: "sha256:" + strings.Repeat("c", 64),
			CreatedAt:     now,
			Blockers:      []string{"internal"},
			Steps: []Step{{
				Name: "switch-svc-a", Action: "modify", Target: "svc-a", Detail: "switch",
				Rollbackable: true, Downtime: true, Project: "svc-a", Version: "1.1.0", Check: "deploy",
			}},
		},
		Approval: Approval{Required: true, Approved: true, PlanDigest: "sha256:" + strings.Repeat("b", 64), ApprovedAt: &now, ApprovedBy: "tester"},
		Executions: []Execution{{
			ID: "20261214-000000", PlanDigest: "sha256:" + strings.Repeat("b", 64), State: "done",
			StartedAt: now, FinishedAt: &now, Notes: []string{"note"},
			Steps: []ExecutionStep{{ID: "exec-1", Name: "switch-svc-a", OK: true, Detail: "ok"}},
		}},
		RequiresHumanApproval: true,
		Notes:                 []string{"internal note"},
	}

	raw, err := json.Marshal(rec.DetailOf())
	if err != nil {
		t.Fatalf("marshal detail: %v", err)
	}
	var view map[string]any
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	wantKeys(t, "detail", view, []string{
		"delivery_id", "seq", "environment", "issued_at", "discovered_at", "state",
		"policy_decision", "matched_rule", "pending_reason", "pending_reason_code",
		"pending_reason_params", "services", "plan", "approval", "executions",
	}, []string{"artifacts"})
	if _, ok := view["artifacts"]; ok {
		t.Fatal("只声明单产物的交付不得出现 artifacts 键（旧响应逐字节不变）")
	}
	wantKeys(t, "plan", view["plan"].(map[string]any), []string{"plan_digest", "baseline", "policy_version", "created_at", "steps"}, nil)
	step := view["plan"].(map[string]any)["steps"].([]any)[0].(map[string]any)
	wantKeys(t, "plan step", step, []string{"name", "action", "rollbackable", "downtime", "data", "manual_recovery"},
		[]string{"target", "detail", "detail_code", "detail_params", "project", "version", "check"})
	wantKeys(t, "approval", view["approval"].(map[string]any), []string{"required", "approved"},
		[]string{"plan_digest", "approved_at", "approved_by"})
	exec := view["executions"].([]any)[0].(map[string]any)
	wantKeys(t, "execution", exec, []string{"id", "plan_digest", "state", "started_at", "finished_at", "steps", "notes"}, nil)
	wantKeys(t, "execution step", exec["steps"].([]any)[0].(map[string]any), []string{"name", "ok"},
		[]string{"detail", "detail_code", "detail_params", "id"})
}

// wantKeys 断言 JSON 视图：required 全部在、其余键只能是 allowed 里的（内部字段
// 一律不得出现）。
func wantKeys(t *testing.T, what string, view map[string]any, required, allowed []string) {
	t.Helper()
	permitted := map[string]bool{}
	for _, key := range required {
		permitted[key] = true
	}
	for _, key := range allowed {
		permitted[key] = true
	}
	for key := range view {
		if !permitted[key] {
			t.Fatalf("%s carries key %q, which is not part of the contract view (keys=%v)", what, key, view)
		}
	}
	for _, key := range required {
		if _, ok := view[key]; !ok {
			t.Fatalf("%s is missing required key %q (keys=%v)", what, key, view)
		}
	}
}

func TestDiscoverPersistsAndRestartFindsEveryDelivery(t *testing.T) {
	f := newFixture(t)
	f.node.publish(t, testManifest("20261214-0001", 1))
	f.node.publish(t, testManifest("20261214-0002", 2))

	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	summaries, err := f.svc.List()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(summaries) != 2 {
		t.Fatalf("discovered %d deliveries, want 2", len(summaries))
	}
	if summaries[0].DeliveryID != "20261214-0002" || summaries[1].DeliveryID != "20261214-0001" {
		t.Fatalf("list order = %s, %s; want newest first", summaries[0].DeliveryID, summaries[1].DeliveryID)
	}
	if summaries[0].State != StateRegistered {
		t.Fatalf("default posture state = %s, want %s", summaries[0].State, StateRegistered)
	}

	// 重启：同状态目录的新服务必须看得见全部已发现交付，且不再重复取件。
	restarted, err := New(Options{
		Config:      models.DeliveryConfig{UpstreamBaseURL: f.server.URL, StateDir: f.dir + "/deliveries"},
		Credentials: &config.Credentials{GrailRootPublicKey: signing.EncodeKey(f.node.rootPub)},
		Engine:      f.engine,
	})
	if err != nil {
		t.Fatalf("restart service: %v", err)
	}
	if err := restarted.Discover(context.Background()); err != nil {
		t.Fatalf("discover after restart: %v", err)
	}
	after, err := restarted.List()
	if err != nil {
		t.Fatalf("list after restart: %v", err)
	}
	if len(after) != 2 {
		t.Fatalf("after restart %d deliveries, want 2 (same delivery_id = same local record)", len(after))
	}
	if got := f.node.fetches("20261214-0001"); got != 1 {
		t.Fatalf("fetched delivery 0001 %d times, want 1 (idempotent discovery)", got)
	}
	cursor, err := restarted.store.Cursor()
	if err != nil {
		t.Fatalf("cursor: %v", err)
	}
	if cursor != 2 {
		t.Fatalf("cursor = %d, want 2", cursor)
	}
}

func TestDiscoverNeverLosesAnUnprocessedDelivery(t *testing.T) {
	f := newFixture(t)
	f.node.publish(t, testManifest("20261214-0001", 1))
	f.node.publish(t, testManifest("20261214-0002", 2))
	f.node.failFetch("20261214-0002", 1)

	if err := f.svc.Discover(context.Background()); err == nil {
		t.Fatal("discover must fail when the newest delivery cannot be fetched")
	}
	cursor, err := f.svc.store.Cursor()
	if err != nil {
		t.Fatalf("cursor: %v", err)
	}
	if cursor >= 2 {
		t.Fatalf("cursor = %d after a failed fetch, want < 2 (未处理项不得被跳过)", cursor)
	}

	// 下一轮重试：未处理的交付必须被发现。
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover retry: %v", err)
	}
	summaries, err := f.svc.List()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(summaries) != 2 {
		t.Fatalf("retry discovered %d deliveries, want 2", len(summaries))
	}
}

func TestCursorNeverJumpsPastAHoleInTheBatch(t *testing.T) {
	f := newFixture(t)
	f.node.publish(t, testManifest("20261214-0001", 1))
	f.node.publish(t, testManifest("20261214-0002", 2))
	f.node.publish(t, testManifest("20261214-0003", 3))
	// 上游按最新在前返回：按降序处理时 3 先落盘把水位抬到 3，随后 2 取件失败，
	// 游标便越过了未处理的 2——该交付从此永不被发现（线上表现为详情持续 404）。
	f.node.failFetch("20261214-0002", 1)

	if err := f.svc.Discover(context.Background()); err == nil {
		t.Fatal("discover must fail when a mid-sequence delivery cannot be fetched")
	}
	cursor, err := f.svc.store.Cursor()
	if err != nil {
		t.Fatalf("cursor: %v", err)
	}
	if cursor >= 2 {
		t.Fatalf("cursor = %d after failing seq 2, want < 2 (游标不得越过未处理项)", cursor)
	}

	// 下一轮重试：被跳过的那条必须补上，游标才推进到位。
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover retry: %v", err)
	}
	summaries, err := f.svc.List()
	if err != nil {
		t.Fatalf("list after retry: %v", err)
	}
	if len(summaries) != 3 {
		t.Fatalf("retry discovered %d deliveries, want 3", len(summaries))
	}
	if cursor, err = f.svc.store.Cursor(); err != nil || cursor != 3 {
		t.Fatalf("cursor = %d (err %v) after full retry, want 3", cursor, err)
	}
}

func TestSignatureFailureIsRejectedNotIgnored(t *testing.T) {
	f := newFixture(t)
	f.node.publish(t, testManifest("20261214-0001", 1))
	f.node.tamper("20261214-0001")

	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	detail := f.detail("20261214-0001")
	if detail.State != StateRejected {
		t.Fatalf("state = %s, want %s", detail.State, StateRejected)
	}
	if detail.PolicyDecision != DecisionReject {
		t.Fatalf("policy_decision = %q, want %q", detail.PolicyDecision, DecisionReject)
	}
	if !strings.Contains(detail.PendingReason, "signature verification failed") {
		t.Fatalf("pending_reason = %q, want the signature failure", detail.PendingReason)
	}
	if detail.Plan != nil {
		t.Fatal("a rejected delivery must not carry a plan")
	}
}

func TestUntrustedIssuerAndEnvironmentAreRejected(t *testing.T) {
	f := newFixture(t)
	f.svc.policy.trustedIssuers = []string{"someone-else"}
	f.node.publish(t, testManifest("20261214-0001", 1))

	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	detail := f.detail("20261214-0001")
	if detail.State != StateRejected || !strings.Contains(detail.PendingReason, "trusted_issuers") {
		t.Fatalf("untrusted issuer: state=%s reason=%q", detail.State, detail.PendingReason)
	}
}

// TestEnvManifestMustBePinned 覆盖：契约要求交付钉住环境清单（path + revision +
// sha256:<64hex> digest）。缺项或畸形 digest 的交付必须被拒收并给出具体理由，
// 而不是带着无法核对的基线进入计划。
func TestEnvManifestMustBePinned(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*model.DeliveryManifest)
		want   string
	}{
		{"no path", func(m *model.DeliveryManifest) { m.EnvManifest.Path = "" }, "environment manifest"},
		{"no revision", func(m *model.DeliveryManifest) { m.EnvManifest.Revision = "" }, "environment manifest"},
		{"malformed digest", func(m *model.DeliveryManifest) { m.EnvManifest.Digest = "sha256:zz" }, "not sha256:<64hex>"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			m := testManifest("20261214-0001", 1)
			tc.mutate(&m)
			f.node.publish(t, m)
			if err := f.svc.Discover(context.Background()); err != nil {
				t.Fatalf("discover: %v", err)
			}
			detail := f.detail("20261214-0001")
			if detail.State != StateRejected || detail.PolicyDecision != DecisionReject {
				t.Fatalf("state=%s decision=%s, want rejected/reject", detail.State, detail.PolicyDecision)
			}
			if !strings.Contains(detail.PendingReason, tc.want) {
				t.Fatalf("pending_reason = %q, want it to mention %q", detail.PendingReason, tc.want)
			}
			if detail.Plan != nil {
				t.Fatal("a rejected delivery must not carry a plan")
			}
		})
	}
}

// --- 策略 ---

func TestPolicyDefaultIsRegisterOnly(t *testing.T) {
	f := newFixture(t)
	f.node.publish(t, testManifest("20261214-0001", 1))
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	detail := f.detail("20261214-0001")
	if detail.State != StateRegistered || detail.PolicyDecision != DecisionRegisterOnly {
		t.Fatalf("state=%s decision=%s, want registered/register-only", detail.State, detail.PolicyDecision)
	}
	if detail.MatchedRule != "" {
		t.Fatalf("matched_rule = %q, want empty (no rule matched)", detail.MatchedRule)
	}
	if detail.Plan != nil {
		t.Fatal("register-only must not derive a plan")
	}
}

func TestPolicyRuleMatching(t *testing.T) {
	cases := []struct {
		name     string
		rule     models.DeliveryRule
		want     string
		wantRule string
	}{
		{
			name:     "environment and change class match",
			rule:     approveRule(RulePreviewPendingApproval),
			want:     DecisionWait,
			wantRule: "prod-binary",
		},
		{
			name: "channel and project group match",
			rule: models.DeliveryRule{
				Name: "release-core", Channel: "release", ProjectGroup: "core", Issuer: "ci-publisher",
				ChangeClass: []string{"binary"}, Decision: RuleAutoApply,
			},
			want:     DecisionApply,
			wantRule: "release-core",
		},
		{
			name: "wrong environment falls through to default",
			rule: models.DeliveryRule{Name: "staging", Environment: "staging", Decision: RuleAutoApply},
			want: DecisionRegisterOnly,
		},
		{
			name: "wrong project group falls through to default",
			rule: models.DeliveryRule{Name: "satellite", ProjectGroup: "satellite", Decision: RuleAutoApply},
			want: DecisionRegisterOnly,
		},
		{
			name: "change class must cover the whole scope",
			rule: models.DeliveryRule{Name: "data-only", ChangeClass: []string{"data"}, Decision: RuleAutoApply},
			want: DecisionRegisterOnly,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.rule)
			f.node.publish(t, testManifest("20261214-0001", 1))
			if err := f.svc.Discover(context.Background()); err != nil {
				t.Fatalf("discover: %v", err)
			}
			detail := f.detail("20261214-0001")
			if detail.PolicyDecision != tc.want {
				t.Fatalf("policy_decision = %q, want %q", detail.PolicyDecision, tc.want)
			}
			if detail.MatchedRule != tc.wantRule {
				t.Fatalf("matched_rule = %q, want %q", detail.MatchedRule, tc.wantRule)
			}
			if tc.want == DecisionApply {
				// auto-apply 由发现轮次自己启动；等它收尾，别把执行协程留给下一个用例。
				f.waitState("20261214-0001", StateApplied)
			}
		})
	}
}

func TestPolicyRejectsUnknownDecision(t *testing.T) {
	_, err := New(Options{
		Config: models.DeliveryConfig{Rules: []models.DeliveryRule{{Name: "bad", Decision: "yolo"}}},
		Engine: newFakeEngine(t.TempDir()),
	})
	if err == nil || !strings.Contains(err.Error(), "unknown decision") {
		t.Fatalf("err = %v, want an unknown-decision error", err)
	}
}

// --- 计划 ---

func TestPlanIsDeterministicAndDriftChangesTheDigest(t *testing.T) {
	f := newFixture(t, approveRule(RulePreviewPendingApproval))
	f.node.publish(t, testManifest("20261214-0001", 1))
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	rec, err := f.svc.load("20261214-0001")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	first, err := f.svc.derivePlan(context.Background(), rec, f.baseline())
	if err != nil {
		t.Fatalf("derive: %v", err)
	}
	second, err := f.svc.derivePlan(context.Background(), rec, f.baseline())
	if err != nil {
		t.Fatalf("derive again: %v", err)
	}
	if first.PlanDigest != second.PlanDigest {
		t.Fatalf("plan digest is not deterministic: %s vs %s", first.PlanDigest, second.PlanDigest)
	}
	if len(first.Steps) == 0 || first.Blockers != nil {
		t.Fatalf("plan steps=%d blockers=%v, want steps and no blockers", len(first.Steps), first.Blockers)
	}
	if first.Baseline != "none" {
		t.Fatalf("baseline = %q, want none", first.Baseline)
	}

	// 现实漂移：在位版本变了 → 同一交付的计划摘要必须变。
	f.engine.setView("svc-a", func(v *orchestrator.ProjectView) { v.ActiveVersion = "1.0.9" })
	drifted, err := f.svc.derivePlan(context.Background(), rec, f.baseline())
	if err != nil {
		t.Fatalf("derive after drift: %v", err)
	}
	if drifted.PlanDigest == first.PlanDigest {
		t.Fatal("plan digest must change when the actual state drifts")
	}
}

func TestPlanBlocksOnMissingCapability(t *testing.T) {
	f := newFixture(t, approveRule(RulePreviewPendingApproval))
	m := testManifest("20261214-0001", 1)
	m.Constraints.RequiredCapabilities = []string{"read", "modify", "stop"}
	f.node.publish(t, m)

	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	detail := f.detail("20261214-0001")
	if detail.State != StatePendingApproval {
		t.Fatalf("state = %s, want %s", detail.State, StatePendingApproval)
	}
	if detail.Plan == nil || !strings.Contains(detail.Plan.Steps[0].Detail, `cannot "stop"`) {
		t.Fatalf("plan must name the missing capability: %+v", detail.Plan)
	}
	if !strings.Contains(detail.PendingReason, "blocker") {
		t.Fatalf("pending_reason = %q, want the blocker", detail.PendingReason)
	}

	// 计划有阻断项：批准可以（契约只允许 400 缺摘要/409 漂移），应用必须拒绝。
	if _, err := f.svc.Approve(context.Background(), "20261214-0001", detail.Plan.PlanDigest, "tester", ""); err != nil {
		t.Fatalf("approve blocked plan: %v", err)
	}
	if _, err := f.svc.Apply(context.Background(), "20261214-0001", "tester"); err == nil {
		t.Fatal("apply must refuse a plan the adapter cannot execute")
	} else if refused, ok := err.(*ErrRefused); !ok || !strings.Contains(refused.Reason, "blocked") {
		t.Fatalf("apply err = %v, want a blocked refusal", err)
	}
	if deploys, _ := f.engine.calls(); len(deploys) != 0 {
		t.Fatalf("no change may happen on a blocked plan, deploys = %v", deploys)
	}
}

func TestPlanBlocksOnUnresolvableService(t *testing.T) {
	f := newFixture(t, approveRule(RulePreviewPendingApproval))
	f.node.publish(t, testManifest("20261214-0001", 1, testService("ghost", "1.1.0")))
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	detail := f.detail("20261214-0001")
	if detail.State != StatePendingApproval || !strings.Contains(detail.PendingReason, "blocker") {
		t.Fatalf("unresolved service must block: state=%s reason=%q", detail.State, detail.PendingReason)
	}
}

func TestRetireAndDataCleanupAreSeparateSteps(t *testing.T) {
	f := newFixture(t, approveRule(RulePreviewPendingApproval))
	f.engine.views = append(f.engine.views, serviceView("svc-old", "aapanel"))
	m := testManifest("20261214-0001", 1)
	m.Migrations = []model.MigrationIntent{{
		Kind:         "retire",
		From:         []string{"svc-old"},
		RetireWhen:   "no active release references svc-old",
		DataHandling: "drop after the cutover window",
		Recovery:     "restore from the snapshot",
	}}
	f.node.publish(t, m)
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}

	detail := f.detail("20261214-0001")
	if detail.Plan == nil {
		t.Fatal("plan missing")
	}
	var retire *StepView
	var data *StepView
	switchIdx, retireIdx, dataIdx := -1, -1, -1
	for i := range detail.Plan.Steps {
		step := detail.Plan.Steps[i]
		switch {
		case strings.HasPrefix(step.Name, "switch-"):
			switchIdx = i
		case step.Action == "retire":
			retire = &detail.Plan.Steps[i]
			retireIdx = i
		case step.Action == "data":
			data = &detail.Plan.Steps[i]
			dataIdx = i
		}
	}
	if retire == nil || data == nil {
		t.Fatalf("plan must carry explicit retire and data steps: %+v", detail.Plan.Steps)
	}
	if switchIdx < 0 || retireIdx < switchIdx || dataIdx < retireIdx {
		t.Fatalf("retire/data steps must come after the version switch (switch=%d retire=%d data=%d)", switchIdx, retireIdx, dataIdx)
	}
	if retire.Rollbackable || !retire.ManualRecovery || retire.Data {
		t.Fatalf("retire flags = %+v, want non-rollbackable, manual recovery, no data", retire)
	}
	if !data.Data || !data.ManualRecovery || data.Rollbackable {
		t.Fatalf("data flags = %+v, want data + manual recovery, not rollbackable", data)
	}
	if !strings.Contains(data.Detail, "separately authorized") {
		t.Fatalf("data step detail = %q", data.Detail)
	}
	// 数据清理是独立授权动作：整份计划因此被阻断，应用不得把它并进版本切换。
	if detail.State != StatePendingApproval || !strings.Contains(detail.PendingReason, "blocker") {
		t.Fatalf("data cleanup must block the apply: state=%s reason=%q", detail.State, detail.PendingReason)
	}
}

func TestRetireRunsOnlyThroughTheExplicitAction(t *testing.T) {
	f := newFixture(t, approveRule(RulePreviewPendingApproval))
	f.engine.views = append(f.engine.views, serviceView("svc-old", "aapanel"))
	f.engine.retireOut = "panel project svc-old removed"
	m := testManifest("20261214-0001", 1)
	m.Migrations = []model.MigrationIntent{{
		Kind:       "retire",
		From:       []string{"svc-old"},
		RetireWhen: "no active release references svc-old",
	}}
	f.node.publish(t, m)
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	detail := f.detail("20261214-0001")
	if detail.State != StatePendingApproval {
		t.Fatalf("state = %s, want %s", detail.State, StatePendingApproval)
	}
	if _, err := f.svc.Approve(context.Background(), "20261214-0001", detail.Plan.PlanDigest, "tester", ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, err := f.svc.Apply(context.Background(), "20261214-0001", "tester"); err != nil {
		t.Fatalf("apply: %v", err)
	}
	f.waitState("20261214-0001", StateApplied)
	deploys, retires := f.engine.calls()
	if len(deploys) != 1 || len(retires) != 1 {
		t.Fatalf("deploys=%v retires=%v, want exactly one of each", deploys, retires)
	}
	if !f.engine.RetireMarkerExists("svc-old") {
		t.Fatal("retire must go through the explicit panel retire action")
	}
}

// --- 批准绑定与漂移 ---

func TestApproveBindsToThePlanDigest(t *testing.T) {
	f := newFixture(t, approveRule(RulePreviewPendingApproval))
	f.node.publish(t, testManifest("20261214-0001", 1))
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	detail := f.detail("20261214-0001")
	if detail.State != StatePendingApproval || detail.Plan == nil {
		t.Fatalf("state=%s plan=%v, want pending-approval with a plan", detail.State, detail.Plan)
	}
	if !detail.Approval.Required || detail.Approval.Approved {
		t.Fatalf("approval = %+v, want required and not yet approved", detail.Approval)
	}

	stale := "sha256:" + strings.Repeat("0", 64)
	if _, err := f.svc.Approve(context.Background(), "20261214-0001", stale, "tester", ""); err == nil {
		t.Fatal("approving with a stale plan_digest must be refused")
	} else if changed, ok := err.(*ErrPlanChanged); !ok {
		t.Fatalf("err = %v, want *ErrPlanChanged", err)
	} else if changed.Current != detail.Plan.PlanDigest {
		t.Fatalf("current digest = %s, want %s", changed.Current, detail.Plan.PlanDigest)
	}

	approved, err := f.svc.Approve(context.Background(), "20261214-0001", detail.Plan.PlanDigest, "tester", "looks good")
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if approved.State != StateApproved || !approved.Approval.Approved {
		t.Fatalf("state=%s approval=%+v, want approved", approved.State, approved.Approval)
	}
	if approved.Approval.PlanDigest != detail.Plan.PlanDigest || approved.Approval.ApprovedBy != "tester" {
		t.Fatalf("approval = %+v", approved.Approval)
	}
	if approved.PendingReason != "" {
		t.Fatalf("pending_reason = %q, want empty once actionable", approved.PendingReason)
	}
}

func TestApplyRefusesWhenRealityDrifted(t *testing.T) {
	f := newFixture(t, approveRule(RulePreviewPendingApproval))
	f.node.publish(t, testManifest("20261214-0001", 1))
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	detail := f.detail("20261214-0001")
	if _, err := f.svc.Approve(context.Background(), "20261214-0001", detail.Plan.PlanDigest, "tester", ""); err != nil {
		t.Fatalf("approve: %v", err)
	}

	// 批准之后现实漂移：在位版本被人工换掉。
	f.engine.setView("svc-a", func(v *orchestrator.ProjectView) { v.ActiveVersion = "1.0.9" })

	exec, err := f.svc.Apply(context.Background(), "20261214-0001", "tester")
	if err == nil {
		t.Fatal("apply must refuse when reality drifted from the approved plan")
	}
	if exec != nil {
		t.Fatalf("no execution may start on drift: %+v", exec)
	}
	refused, ok := err.(*ErrRefused)
	if !ok || !refused.Drift || refused.Current == "" {
		t.Fatalf("err = %v, want a drift refusal carrying the current digest", err)
	}
	if deploys, _ := f.engine.calls(); len(deploys) != 0 {
		t.Fatalf("no change may happen on drift, deploys = %v", deploys)
	}

	after := f.detail("20261214-0001")
	if after.Approval.Approved || !after.Approval.Required {
		t.Fatalf("approval must be invalidated after drift: %+v", after.Approval)
	}
	if after.State != StatePendingApproval {
		t.Fatalf("state = %s, want %s (re-approval required)", after.State, StatePendingApproval)
	}
	if after.Plan == nil || after.Plan.PlanDigest != refused.Current {
		t.Fatalf("the recomputed plan must be the current one: %+v", after.Plan)
	}
}

func TestApplyRefusesUnapprovedPlan(t *testing.T) {
	f := newFixture(t, approveRule(RulePreviewPendingApproval))
	f.node.publish(t, testManifest("20261214-0001", 1))
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	if _, err := f.svc.Apply(context.Background(), "20261214-0001", "tester"); err == nil {
		t.Fatal("apply must refuse a plan that is not approved")
	} else if refused, ok := err.(*ErrRefused); !ok || !strings.Contains(refused.Reason, "not approved") {
		t.Fatalf("err = %v, want a not-approved refusal", err)
	}
}

func TestApplyRefusedForRegisterOnly(t *testing.T) {
	f := newFixture(t)
	f.node.publish(t, testManifest("20261214-0001", 1))
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	if _, err := f.svc.Apply(context.Background(), "20261214-0001", "tester"); err == nil {
		t.Fatal("register-only deliveries are never applied")
	}
}

// --- 执行 ---

func TestApplyExecutesAndRecordsSteps(t *testing.T) {
	f := newFixture(t, approveRule(RulePreviewPendingApproval))
	f.node.publish(t, testManifest("20261214-0001", 1))
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	detail := f.detail("20261214-0001")
	if _, err := f.svc.Approve(context.Background(), "20261214-0001", detail.Plan.PlanDigest, "tester", ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	exec, err := f.svc.Apply(context.Background(), "20261214-0001", "tester")
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if exec.State != "running" || exec.ID == "" {
		t.Fatalf("execution = %+v, want a running record with an id", exec)
	}

	applied := f.waitState("20261214-0001", StateApplied)
	if len(applied.Executions) != 1 {
		t.Fatalf("executions = %d, want 1", len(applied.Executions))
	}
	record := applied.Executions[0]
	if record.State != "done" || record.FinishedAt == nil {
		t.Fatalf("execution = %+v, want done and finished", record)
	}
	if len(record.Steps) != len(applied.Plan.Steps) {
		t.Fatalf("recorded %d steps for %d plan steps", len(record.Steps), len(applied.Plan.Steps))
	}
	for _, step := range record.Steps {
		if !step.OK {
			t.Fatalf("step %s recorded as failed: %s", step.Name, step.Detail)
		}
	}
	deploys, _ := f.engine.calls()
	if len(deploys) != 1 || deploys[0] != "svc-a@1.1.0" {
		t.Fatalf("deploys = %v, want one pinned deploy of svc-a@1.1.0", deploys)
	}
	baseline, err := f.svc.store.Baseline()
	if err != nil {
		t.Fatalf("baseline: %v", err)
	}
	if baseline.DeliveryID != "20261214-0001" || baseline.Seq != 1 {
		t.Fatalf("baseline = %+v, want the applied delivery", baseline)
	}
}

func TestFailedStepIsNeverDowngradedToSuccess(t *testing.T) {
	f := newFixture(t, approveRule(RulePreviewPendingApproval))
	f.node.publish(t, testManifest("20261214-0001", 1))
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	detail := f.detail("20261214-0001")
	if _, err := f.svc.Approve(context.Background(), "20261214-0001", detail.Plan.PlanDigest, "tester", ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	f.engine.deployErr = fmt.Errorf("tinyvisor unreachable")

	if _, err := f.svc.Apply(context.Background(), "20261214-0001", "tester"); err != nil {
		t.Fatalf("apply: %v", err)
	}
	failed := f.waitState("20261214-0001", StateFailed)
	record := failed.Executions[len(failed.Executions)-1]
	if record.State != "failed" {
		t.Fatalf("execution state = %s, want failed", record.State)
	}
	var sawFailure bool
	for _, step := range record.Steps {
		if strings.HasPrefix(step.Name, "switch-") {
			sawFailure = true
			if step.OK {
				t.Fatal("a failed step must never be recorded as ok")
			}
		}
	}
	if !sawFailure {
		t.Fatal("the failing step must be recorded")
	}
	if !strings.Contains(failed.PendingReason, "switch-svc-a failed") {
		t.Fatalf("pending_reason = %q, want the concrete failure", failed.PendingReason)
	}
}

func TestRetriedApplyNeverReexecutesASucceededStep(t *testing.T) {
	f := newFixture(t, approveRule(RulePreviewPendingApproval))
	f.node.publish(t, testManifest("20261214-0001", 1))
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	detail := f.detail("20261214-0001")
	if _, err := f.svc.Approve(context.Background(), "20261214-0001", detail.Plan.PlanDigest, "tester", ""); err != nil {
		t.Fatalf("approve: %v", err)
	}

	// 模拟"执行到一半进程被打断"：记录停在 applying、执行记录仍是 running，
	// 版本切换那一步已经成功落盘。重试事件必须续跑，而不是重放。
	f.svc.mu.Lock()
	rec, err := f.svc.load("20261214-0001")
	if err != nil {
		f.svc.mu.Unlock()
		t.Fatalf("load: %v", err)
	}
	switchIdx := -1
	for i, step := range rec.Plan.Steps {
		if strings.HasPrefix(step.Name, "switch-") {
			switchIdx = i
		}
	}
	if switchIdx < 0 {
		f.svc.mu.Unlock()
		t.Fatal("plan has no switch step")
	}
	step := rec.Plan.Steps[switchIdx]
	rec.Executions = append(rec.Executions, Execution{
		ID:         "20261214-000000",
		PlanDigest: rec.Plan.PlanDigest,
		State:      "running",
		StartedAt:  time.Now(),
		Steps: []ExecutionStep{{
			ID:           stepExecutionID(rec.Plan.PlanDigest, switchIdx, step),
			Name:         step.Name,
			OK:           true,
			Detail:       "deployed before the crash",
			DetailParams: map[string]any{"run_id": "20261214-120000"},
		}},
	})
	rec.State = StateApplying
	if err := f.svc.store.Save(rec); err != nil {
		f.svc.mu.Unlock()
		t.Fatalf("save: %v", err)
	}
	f.svc.mu.Unlock()

	if _, err := f.svc.Apply(context.Background(), "20261214-0001", "tester"); err != nil {
		t.Fatalf("resume apply: %v", err)
	}
	f.waitState("20261214-0001", StateApplied)

	deploys, _ := f.engine.calls()
	if len(deploys) != 0 {
		t.Fatalf("deploys = %v, want the already-succeeded step never re-executed", deploys)
	}
	resumed := f.detail("20261214-0001")
	record := resumed.Executions[len(resumed.Executions)-1]
	if record.ID != "20261214-000000" {
		t.Fatalf("execution id = %s, want the interrupted one resumed", record.ID)
	}
	var skipped bool
	for _, step := range record.Steps {
		if step.DetailCode == "delivery_step_already_executed" {
			skipped = true
		}
	}
	if !skipped {
		t.Fatalf("resumed execution must record the skipped steps: %+v", record.Steps)
	}
}

func TestAutoApplyRunsWithoutAHumanCall(t *testing.T) {
	f := newFixture(t, approveRule(RuleAutoApply))
	f.node.publish(t, testManifest("20261214-0001", 1))
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	applied := f.waitState("20261214-0001", StateApplied)
	if applied.PolicyDecision != DecisionApply {
		t.Fatalf("policy_decision = %q, want %q", applied.PolicyDecision, DecisionApply)
	}
	if deploys, _ := f.engine.calls(); len(deploys) != 1 {
		t.Fatalf("deploys = %v, want the auto-applied change", deploys)
	}
}

// --- 未命中定向补拉（refill） ---

// TestWakeDiscoversAnUnknownDelivery 复现"上游刚提交、本地一个轮询 tick 都没
// 跑到"：查一个未知 ID 不再是 404——先按 ID 定向补拉这一条（不打全量 List），
// 第二轮必须拿到这条记录。
func TestWakeDiscoversAnUnknownDelivery(t *testing.T) {
	f := newFixture(t, approveRule(RulePreviewPendingApproval))
	f.node.publish(t, testManifest("20261214-0001", 1))

	detail, err := f.svc.Get(context.Background(), "20261214-0001")
	if err != nil {
		t.Fatalf("get an undiscovered delivery: %v", err)
	}
	if detail.State != StatePendingApproval || detail.Plan == nil {
		t.Fatalf("补拉后的详情 = %+v, want pending-approval 且带计划", detail)
	}
	if got := f.node.lists(); got != 0 {
		t.Fatalf("upstream list calls = %d, want 0（定向补拉不打全量发现）", got)
	}
	if got := f.node.fetches("20261214-0001"); got != 1 {
		t.Fatalf("fetched %d times, want 1（补拉幂等）", got)
	}
	summaries, err := f.svc.List()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(summaries) != 1 || summaries[0].DeliveryID != "20261214-0001" {
		t.Fatalf("list = %+v, want 补拉的这条交付已经落盘", summaries)
	}

	// 上游确实没有的 ID：补拉仍然是 ErrNotFound，绝不伪造成功。
	if _, err := f.svc.Get(context.Background(), "20261214-9999"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get a delivery that does not exist = %v, want ErrNotFound", err)
	}
	if got := f.node.fetches("20261214-9999"); got != 1 {
		t.Fatalf("fetches of a nonexistent id = %d, want 1（只按 ID 试一次）", got)
	}
}

// TestTargetedRefillHealsACursorHole 游标越洞后（比失败项更新的成功项把水位抬
// 过洞），全量发现永远不会回填洞里那条：详情未命中仍要能按 ID 单独补拉自愈，
// 且不动游标。
func TestTargetedRefillHealsACursorHole(t *testing.T) {
	f := newFixture(t, approveRule(RulePreviewPendingApproval))
	f.node.publish(t, testManifest("20261214-0001", 1))
	f.node.publish(t, testManifest("20261214-0002", 2))
	f.node.failFetch("20261214-0002", 1)
	if err := f.svc.Discover(context.Background()); err == nil {
		t.Fatal("discover must report the failed ingest")
	}
	if cursor, err := f.svc.store.Cursor(); err != nil || cursor != 1 {
		t.Fatalf("cursor = %d (err %v), want 1（失败即停，不越洞）", cursor, err)
	}
	// 复刻事故形态：游标被抬到 2，0002 从此不在任何全量发现的窗口里。
	if err := f.svc.store.SaveCursor(2); err != nil {
		t.Fatalf("save cursor: %v", err)
	}
	detail, err := f.svc.Get(context.Background(), "20261214-0002")
	if err != nil {
		t.Fatalf("get a delivery hidden behind a cursor hole: %v", err)
	}
	if detail.DeliveryID != "20261214-0002" {
		t.Fatalf("refilled detail = %s, want 20261214-0002", detail.DeliveryID)
	}
	if cursor, err := f.svc.store.Cursor(); err != nil || cursor != 2 {
		t.Fatalf("cursor = %d (err %v), want 2（补拉不动游标）", cursor, err)
	}
}

// TestWakeReachesApproveAndApply 批准与应用同样经定向补拉：未命中时先把这一条
// 交付拉下来再按各自语义判定，调用方拿到的是 409 的理由而不是 404。
func TestWakeReachesApproveAndApply(t *testing.T) {
	f := newFixture(t, approveRule(RulePreviewPendingApproval))
	f.node.publish(t, testManifest("20261214-0001", 1))

	_, approveErr := f.svc.Approve(context.Background(), "20261214-0001",
		"sha256:"+strings.Repeat("0", 64), "tester", "")
	changed, ok := approveErr.(*ErrPlanChanged)
	if !ok || changed.Current == "" {
		t.Fatalf("approve an undiscovered delivery = %v, want 补拉后按摘要判定而不是 404", approveErr)
	}
	if _, err := f.svc.Apply(context.Background(), "20261214-0001", "tester"); err == nil {
		t.Fatal("apply must refuse a plan that is not approved")
	} else if errors.Is(err, ErrNotFound) {
		t.Fatalf("apply an undiscovered delivery = %v, want 补拉后按计划语义拒绝而不是 404", err)
	}
	if got := f.node.lists(); got != 0 {
		t.Fatalf("upstream list calls = %d, want 0（定向补拉不打全量发现）", got)
	}
	if got := f.node.fetches("20261214-0001"); got != 1 {
		t.Fatalf("fetches = %d, want 1（补拉一次落盘，后续全走本地）", got)
	}

	approved, err := f.svc.Approve(context.Background(), "20261214-0001", changed.Current, "tester", "")
	if err != nil {
		t.Fatalf("approve after wake: %v", err)
	}
	if approved.State != StateApproved {
		t.Fatalf("state = %s, want %s", approved.State, StateApproved)
	}
	if _, err := f.svc.Apply(context.Background(), "20261214-0001", "tester"); err != nil {
		t.Fatalf("apply after wake: %v", err)
	}
	f.waitState("20261214-0001", StateApplied)
}

// TestRefillIsRateLimited 同一不存在的 ID 连打十次，只允许第一次打下游：
// 提交后调用方会紧轮询，限速窗口（refillMinInterval）内的重复补拉不再取件。
// 限速按 ID 独立——刚提交到上游的交付第一次查询就立刻拿到，不等任何全局窗口。
func TestRefillIsRateLimited(t *testing.T) {
	f := newFixture(t)
	f.node.publish(t, testManifest("20261214-0001", 1))

	for i := 0; i < 10; i++ {
		if _, err := f.svc.Get(context.Background(), "20261214-0009"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("get miss %d = %v, want ErrNotFound", i, err)
		}
	}
	if got := f.node.fetches("20261214-0009"); got != 1 {
		t.Fatalf("upstream fetches of a missing id = %d after 10 misses, want 1（窗口内不打下游）", got)
	}
	if got := f.node.lists(); got != 0 {
		t.Fatalf("upstream list calls = %d, want 0（未命中不触发全量发现）", got)
	}

	// 新提交的交付不受别的 ID 限速影响：第一次查询即补拉落盘，后续走本地。
	f.node.publish(t, testManifest("20261214-0002", 2))
	if _, err := f.svc.Get(context.Background(), "20261214-0002"); err != nil {
		t.Fatalf("get a freshly published delivery: %v", err)
	}
	if _, err := f.svc.Get(context.Background(), "20261214-0002"); err != nil {
		t.Fatalf("get after the refill: %v", err)
	}
	if got := f.node.fetches("20261214-0002"); got != 1 {
		t.Fatalf("fetches = %d, want 1（落盘后不再打上游）", got)
	}
}

func TestDiscoveryDisabledWithoutUpstream(t *testing.T) {
	engine := newFakeEngine(t.TempDir())
	svc, err := New(Options{Config: models.DeliveryConfig{}, Engine: engine})
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	if svc.Enabled() {
		t.Fatal("service must stay disabled without an upstream")
	}
	if err := svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover must be a no-op: %v", err)
	}
	if _, err := svc.Get(context.Background(), "20261214-0001"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get without an upstream = %v, want ErrNotFound（不重试、不打下游）", err)
	}
	summaries, err := svc.List()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(summaries) != 0 {
		t.Fatalf("list = %v, want empty", summaries)
	}
}

// --- 契约 0.4.0 / 1.19.0：多产物交付 ---

func jsonView(t *testing.T, v any) map[string]any {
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

func TestDeliveryArtifactRefsAndJSON(t *testing.T) {
	single := testService("svc-a", "1.1.0")
	if _, ok := jsonView(t, single)["artifacts"]; ok {
		t.Fatal("单产物序列不得新增 artifacts 键")
	}
	if got := single.ArtifactRefs(); len(got) != 1 || got[0] != single.Artifact {
		t.Fatalf("ArtifactRefs = %+v, want 只有单数 artifact", got)
	}
	multi := single
	worker := model.DeliveryArtifact{Project: "svc-a-worker", Channel: "release", Version: "0.9.0", Digest: testArtifactDigest}
	multi.Artifacts = []model.DeliveryArtifact{single.Artifact, worker}
	if got := multi.ArtifactRefs(); len(got) != 2 || got[1].Project != "svc-a-worker" {
		t.Fatalf("ArtifactRefs = %+v, want 按声明顺序两条", got)
	}
	round := model.DeliveryService{}
	raw, err := json.Marshal(multi)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := json.Unmarshal(raw, &round); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(round.Artifacts) != 2 || round.Artifact.Project != "svc-a" {
		t.Fatalf("round trip = %+v", round)
	}
}

// companionService 给出多产物交付的一条服务声明：主产物之外再钉一条附属产物。
func companionService() model.DeliveryService {
	svc := testService("svc-a", "1.1.0")
	worker := model.DeliveryArtifact{Project: "svc-a-worker", Channel: "release", Version: "0.9.0", Digest: testArtifactDigest}
	svc.Artifacts = []model.DeliveryArtifact{svc.Artifact, worker}
	return svc
}

func companionSpecs() []manifest.ArtifactSpec {
	return []manifest.ArtifactSpec{
		{Source: "grail", Grail: manifest.GrailSpec{BaseURL: "http://upstream.invalid", Project: "svc-a", Channel: "release", Platform: "linux-amd64"}},
		{Source: "grail", Unit: "worker", Grail: manifest.GrailSpec{BaseURL: "http://upstream.invalid", Project: "svc-a-worker", Channel: "release"}},
	}
}

func stepByName(steps []Step, name string) (Step, bool) {
	for _, st := range steps {
		if st.Name == name {
			return st, true
		}
	}
	return Step{}, false
}

func TestPlanVerifiesEveryDeclaredArtifact(t *testing.T) {
	f := newFixture(t, approveRule(RulePreviewPendingApproval))
	f.engine.pinnedArtifacts = companionSpecs()
	f.engine.setView("svc-a", func(v *orchestrator.ProjectView) { v.Artifacts = companionSpecs() })
	f.node.publish(t, testManifest("20261214-0001", 1, companionService()))

	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	rec, err := f.svc.load("20261214-0001")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	pl, err := f.svc.derivePlan(context.Background(), rec, f.baseline())
	if err != nil {
		t.Fatalf("derive: %v", err)
	}
	if len(pl.Blockers) != 0 {
		t.Fatalf("blockers = %v, want none", pl.Blockers)
	}
	primary, ok := stepByName(pl.Steps, "verify-artifact-svc-a")
	if !ok || primary.DetailCode != "" || !strings.Contains(primary.Detail, "svc-a/release@1.1.0") {
		t.Fatalf("主单元步骤必须沿用既有名字与文案: %+v", primary)
	}
	companion, ok := stepByName(pl.Steps, "verify-artifact-svc-a[1]")
	if !ok {
		t.Fatalf("附属产物必须各自成步, steps = %+v", pl.Steps)
	}
	if companion.DetailCode != "" || companion.Version != "0.9.0" ||
		!strings.Contains(companion.Detail, "svc-a-worker/release@0.9.0") {
		t.Fatalf("附属步骤 = %+v, want 按自己的声明核对", companion)
	}

	detail := f.detail("20261214-0001")
	if len(detail.Artifacts) != 2 {
		t.Fatalf("detail.artifacts = %+v, want 两条", detail.Artifacts)
	}
	if detail.Artifacts[0].Unit != "" || detail.Artifacts[0].RuntimeDir != "/srv/svc-a" {
		t.Fatalf("主单元视图 = %+v, want 无 unit 且带运行时目录", detail.Artifacts[0])
	}
	if detail.Artifacts[1].Unit != "worker" || detail.Artifacts[1].Service != "svc-a" ||
		detail.Artifacts[1].DeliveryID != "20261214-0001" {
		t.Fatalf("附属单元视图 = %+v", detail.Artifacts[1])
	}
	if _, ok := jsonView(t, detail)["artifacts"]; !ok {
		t.Fatal("多产物交付的详情必须带 artifacts 键")
	}
	for i := range detail.Artifacts {
		wantKeys(t, "delivery artifact", jsonView(t, detail.Artifacts[i]),
			[]string{"service", "unit", "version"},
			[]string{"source", "platform", "digest", "size_bytes", "runtime_dir", "binary_path", "channel", "delivery_id"})
	}
}

// 本地清单只声明一条产物、交付却钉了两条：附属条目必须阻断，不得悄悄放行。
func TestPlanBlocksUndeclaredCompanion(t *testing.T) {
	f := newFixture(t, approveRule(RulePreviewPendingApproval))
	f.node.publish(t, testManifest("20261214-0001", 1, companionService()))
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	rec, err := f.svc.load("20261214-0001")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	pl, err := f.svc.derivePlan(context.Background(), rec, f.baseline())
	if err != nil {
		t.Fatalf("derive: %v", err)
	}
	companion, ok := stepByName(pl.Steps, "verify-artifact-svc-a[1]")
	if !ok {
		t.Fatalf("附属产物必须成步, steps = %+v", pl.Steps)
	}
	if companion.DetailCode != "delivery_artifact_unavailable" ||
		!strings.Contains(companion.Detail, "declares 1 artifact(s)") {
		t.Fatalf("附属步骤 = %+v, want 阻断并说明本地未在册", companion)
	}
	if len(pl.Blockers) == 0 {
		t.Fatal("未在册的附属产物必须进阻断项")
	}
	if detail := f.detail("20261214-0001"); detail.State != StatePendingApproval {
		t.Fatalf("state = %s, want %s", detail.State, StatePendingApproval)
	}
}

// --- preflight 分级与计划组装 ---

// setPreflightResults 覆盖假引擎给出的前置检查结论。
func (f *fixture) setPreflightResults(results ...orchestrator.CheckResult) {
	f.t.Helper()
	f.engine.mu.Lock()
	defer f.engine.mu.Unlock()
	f.engine.preflight.Results = results
}

// warning 是提醒不是阻断（如编排器自身的 self-update）：必须落成非阻断步骤，
// 交付仍可批准并应用，否则这类交付被永久堵死在 pending。
func TestPlanKeepsPreflightWarningNonBlocking(t *testing.T) {
	f := newFixture(t, approveRule(RulePreviewPendingApproval))
	f.setPreflightResults(
		orchestrator.CheckResult{Project: "svc-a", Name: "port", Level: "info", OK: true, Detail: "port 8080 (http) is free"},
		orchestrator.CheckResult{Project: "svc-a", Name: "self-update", Level: orchestrator.LevelWarning,
			Detail: "deploying this project restarts the orchestrator itself", DetailCode: "preflight_self_update"},
	)
	f.node.publish(t, testManifest("20261214-0001", 1))
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	rec, err := f.svc.load("20261214-0001")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	pl, err := f.svc.derivePlan(context.Background(), rec, f.baseline())
	if err != nil {
		t.Fatalf("derive: %v", err)
	}
	if len(pl.Blockers) != 0 {
		t.Fatalf("warning 不得升格为阻断项, blockers = %v", pl.Blockers)
	}
	warn, ok := stepByName(pl.Steps, "preflight-self-update")
	if !ok {
		t.Fatalf("warning 必须留在计划里留痕, steps = %+v", pl.Steps)
	}
	if !strings.HasPrefix(warn.Detail, "warning: ") || warn.DetailCode != "preflight_self_update" {
		t.Fatalf("warning 步骤 = %+v, want \"warning: \" 前缀与原始 detail_code", warn)
	}
	if warn.Downtime || warn.Data || warn.ManualRecovery {
		t.Fatalf("warning 步骤不得带上阻断标记: %+v", warn)
	}

	detail := f.detail("20261214-0001")
	if strings.Contains(detail.PendingReason, "blocker") {
		t.Fatalf("pending_reason = %q, want 无阻断措辞", detail.PendingReason)
	}
	if _, err := f.svc.Approve(context.Background(), "20261214-0001", detail.Plan.PlanDigest, "tester", ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, err := f.svc.Apply(context.Background(), "20261214-0001", "tester"); err != nil {
		t.Fatalf("apply must accept a warning-only plan: %v", err)
	}
	applied := f.waitState("20261214-0001", StateApplied)
	for _, step := range applied.Executions[0].Steps {
		if !step.OK {
			t.Fatalf("步骤 %s 记为失败: %s", step.Name, step.Detail)
		}
	}
}

// blocker 与未分级的失败维持原语义：进阻断项、应用被拒。
func TestPlanStillBlocksOnPreflightBlocker(t *testing.T) {
	for _, tc := range []struct {
		name  string
		level orchestrator.CheckLevel
	}{
		{"显式 blocker", orchestrator.LevelBlocker},
		{"未分级失败", ""},
	} {
		f := newFixture(t, approveRule(RulePreviewPendingApproval))
		f.setPreflightResults(orchestrator.CheckResult{Project: "svc-a", Name: "env-file",
			Level: tc.level, Detail: "/srv/svc-a/.env is missing", DetailCode: "preflight_env_file_missing"})
		f.node.publish(t, testManifest("20261214-0001", 1))
		if err := f.svc.Discover(context.Background()); err != nil {
			t.Fatalf("%s: discover: %v", tc.name, err)
		}
		rec, err := f.svc.load("20261214-0001")
		if err != nil {
			t.Fatalf("%s: load: %v", tc.name, err)
		}
		pl, err := f.svc.derivePlan(context.Background(), rec, f.baseline())
		if err != nil {
			t.Fatalf("%s: derive: %v", tc.name, err)
		}
		found := false
		for _, blocker := range pl.Blockers {
			if strings.HasPrefix(blocker, "preflight-env-file: ") {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s: blockers = %v, want preflight-env-file", tc.name, pl.Blockers)
		}
		detail := f.detail("20261214-0001")
		if _, err := f.svc.Approve(context.Background(), "20261214-0001", detail.Plan.PlanDigest, "tester", ""); err != nil {
			t.Fatalf("%s: approve: %v", tc.name, err)
		}
		if _, err := f.svc.Apply(context.Background(), "20261214-0001", "tester"); err == nil {
			t.Fatalf("%s: apply must refuse a blocked plan", tc.name)
		}
		if deploys, _ := f.engine.calls(); len(deploys) != 0 {
			t.Fatalf("%s: 阻断计划不得产生变更, deploys = %v", tc.name, deploys)
		}
	}
}

// --- 锁纪律：推导不得占用记录锁（多仓并行交付的排队风暴回归） ---

// TestDerivationRunsOutsideTheRecordLock 复刻生产瓶颈：一次多仓并行交付里，
// refreshPending 要为每条待批准交付做网络推导。旧实现把整批推导锁在 s.mu 内，
// 上游秒级轮询的 List / Get / Approve 只能排队（实测 /apply 排队 1m41s）。
// 现在推导在锁外进行：一条正在推导时，其余端点的耗时只能来自它自己的推导。
func TestDerivationRunsOutsideTheRecordLock(t *testing.T) {
	f := newFixture(t, approveRule(RulePreviewPendingApproval))
	f.node.publish(t, testManifest("20261214-0001", 1))
	f.node.publish(t, testManifest("20261214-0002", 2))
	if err := f.svc.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	for _, id := range []string{"20261214-0001", "20261214-0002"} {
		if got := f.detail(id).State; got != StatePendingApproval {
			t.Fatalf("%s state = %s, want %s", id, got, StatePendingApproval)
		}
	}

	// 注入推导下游的假延迟：整批刷新至少 2×derive，读端点不得跟着等。
	const derive = 1200 * time.Millisecond
	f.engine.setDeriveDelay(derive)
	// 绕开冷却窗口：本测试验证的是推导的锁纪律，不是节流本身。
	f.svc.refreshedMu.Lock()
	f.svc.refreshedAt = map[string]time.Time{}
	f.svc.refreshedMu.Unlock()

	refreshed := make(chan error, 1)
	go func() { refreshed <- f.svc.refreshPending(context.Background()) }()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && f.engine.inFlight() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if f.engine.inFlight() == 0 {
		t.Fatal("the derivation never started, this test proves nothing")
	}

	for _, probe := range []struct {
		name string
		call func() error
	}{
		{"List", func() error { _, err := f.svc.List(); return err }},
		{"Get", func() error { _, err := f.svc.Get(context.Background(), "20261214-0001"); return err }},
	} {
		done := make(chan error, 1)
		go func(call func() error) { done <- call() }(probe.call)
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s: %v", probe.name, err)
			}
		case <-time.After(derive / 4):
			t.Fatalf("%s is queued behind the in-flight derivation: 推导必须在 s.mu 之外进行", probe.name)
		}
	}

	// 另一条的批准同样不能被整批刷新拖住：它只该等自己那一次推导。
	start := time.Now()
	digest := f.detail("20261214-0002").Plan.PlanDigest
	if _, err := f.svc.Approve(context.Background(), "20261214-0002", digest, "tester", ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= 2*derive {
		t.Fatalf("approve took %v, it waited for the whole refresh batch (one derivation is only %v)", elapsed, derive)
	}

	if err := <-refreshed; err != nil {
		t.Fatalf("refreshPending: %v", err)
	}
	// 刷新不得覆盖推导期间落下的批准结论。
	if got := f.detail("20261214-0002").State; got != StateApproved {
		t.Fatalf("state after the refresh = %s, want %s", got, StateApproved)
	}
}
