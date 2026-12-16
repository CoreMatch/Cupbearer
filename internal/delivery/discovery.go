package delivery

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"sort"
	"strconv"
	"sync"
	"time"

	"HA-Cupbearer/internal/config"
	"HA-Cupbearer/internal/distribution/client"
	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/distribution/signing"
	diststore "HA-Cupbearer/internal/distribution/store"
)

// listLimit 是每批发现的上限（节点侧 1-500，越界回落默认值）。
const listLimit = 500

// UpstreamSummary 是节点列表接口给出的交付摘要（未验签，仅用于定位与回显）。
type UpstreamSummary struct {
	DeliveryID  string   `json:"delivery_id"`
	Seq         int64    `json:"seq"`
	Issuer      string   `json:"issuer"`
	IssuedAt    string   `json:"issued_at"`
	Environment string   `json:"environment"`
	Services    []string `json:"services"`
	Sites       []string `json:"sites,omitempty"` // schema 2 起的站点 id 投影
}

// Upstream 是交付记录的发现源（生产实现走 Grail 节点的 /v1/deliveries）。
type Upstream interface {
	// List 返回 seq 大于 since 的交付摘要（最新在前）。
	List(ctx context.Context, since int64, limit int) ([]UpstreamSummary, error)
	// Fetch 返回一条交付记录的签名信封（原样，不重新序列化）。
	Fetch(ctx context.Context, id string) (*model.Envelope, error)
}

// nodeUpstream 经现有 Grail 客户端读交付记录（读凭据来自凭据文件）。
type nodeUpstream struct{ c *client.Client }

func newNodeUpstream(baseURL string, creds *config.Credentials) Upstream {
	c := client.New(baseURL)
	if creds != nil && creds.GrailReadToken != "" {
		c = c.WithBearer(creds.GrailReadToken)
	}
	return &nodeUpstream{c: c}
}

func (n *nodeUpstream) List(ctx context.Context, since int64, limit int) ([]UpstreamSummary, error) {
	q := url.Values{"limit": {strconv.Itoa(limit)}}
	if since > 0 {
		q.Set("since", strconv.FormatInt(since, 10))
	}
	var out struct {
		Cursor     string            `json:"cursor"`
		Deliveries []UpstreamSummary `json:"deliveries"`
	}
	if err := n.c.GetJSON(ctx, "/v1/deliveries", q, &out); err != nil {
		return nil, err
	}
	return out.Deliveries, nil
}

func (n *nodeUpstream) Fetch(ctx context.Context, id string) (*model.Envelope, error) {
	var env model.Envelope
	if err := n.c.GetJSON(ctx, "/v1/deliveries/"+url.PathEscape(id), nil, &env); err != nil {
		return nil, err
	}
	return &env, nil
}

// Discover 从上游发现比本地游标更新的交付记录：验签 → 落盘 → 策略处置。
// 幂等：已落盘的 delivery_id 不再取件，同一交付永远是同一条本地记录。
// 游标只推进到"其上全部记录都已落盘"的位置——取件失败即停，绝不跳过
// 未处理项（重启后按同一游标重新发现）。
func (s *Service) Discover(ctx context.Context) error {
	if !s.Enabled() {
		return nil
	}
	s.discoverMu.Lock()
	defer s.discoverMu.Unlock()

	if s.creds == nil || s.creds.GrailRootPublicKey == "" {
		return fmt.Errorf("delivery discovery requires grail_root_public_key in the credentials file (trust anchor)")
	}
	cursor, err := s.store.Cursor()
	if err != nil {
		return err
	}
	summaries, err := s.upstream.List(ctx, cursor, listLimit)
	if err != nil {
		return fmt.Errorf("list deliveries since %d: %w", cursor, err)
	}

	// 上游按最新在前返回，而失败即停的水位是 running max：降序处理时，比失败
	// 项更新的成功项会把游标推过失败项，留下永不回填的洞（该交付从此查不到）。
	// 必须按 seq 升序处理，游标才只会沿无洞前缀推进。
	sort.Slice(summaries, func(i, j int) bool { return summaries[i].Seq < summaries[j].Seq })
	safe := cursor // 可安全推进到的游标
	for _, sum := range summaries {
		if sum.Seq <= cursor {
			continue
		}
		known, err := s.store.Load(sum.DeliveryID)
		if err != nil {
			return err
		}
		if known != nil {
			if sum.Seq > safe {
				safe = sum.Seq
			}
			continue
		}
		if err := s.ingest(ctx, sum); err != nil {
			// 本条未落盘：游标不得越过它，先返回错误等下一轮重试。
			if saveErr := s.store.SaveCursor(safe); saveErr != nil {
				log.Printf("delivery: save cursor: %v", saveErr)
			}
			return fmt.Errorf("ingest delivery %s: %w", sum.DeliveryID, err)
		}
		if sum.Seq > safe {
			safe = sum.Seq
		}
	}
	if safe > cursor {
		if err := s.store.SaveCursor(safe); err != nil {
			return err
		}
	}
	if len(summaries) == listLimit {
		log.Printf("delivery: discovery batch hit the node bound (%d records); older records below the window are only reachable via a full-backlog sync", listLimit)
	}
	if err := s.refreshPending(ctx); err != nil {
		return err
	}
	s.autoApply(ctx)
	return nil
}

// refill 是未命中时的定向补拉：只按交付 ID 从上游客拉这一条信封、验签落盘，
// 不打全量 List，也不动游标。全量发现一次要逐条读盘加待批准批次重导（多秒
// 起步），而调用方轮询未命中往往只需要这一条——尤其游标已经越洞时，升序发现
// 永远不会回填洞里的交付，定向补拉是唯一自愈路径。同一 ID 两次补拉至少间隔
// refillMinInterval：确实不存在的交付被持续轮询时不会反复打下游。
func (s *Service) refill(ctx context.Context, id string) error {
	if !s.Enabled() {
		return fmt.Errorf("delivery refill %s: no upstream configured", id)
	}
	s.refillMu.Lock()
	now := time.Now()
	if seen, ok := s.refillAt[id]; ok && now.Sub(seen) < refillMinInterval {
		s.refillMu.Unlock()
		return fmt.Errorf("delivery refill %s is rate-limited until %s", id, seen.Add(refillMinInterval).Format(time.RFC3339))
	}
	s.refillAt[id] = now
	s.refillMu.Unlock()
	env, err := s.upstream.Fetch(ctx, id)
	if err != nil {
		return err
	}
	return s.ingestEnvelope(ctx, UpstreamSummary{DeliveryID: id}, env)
}

// autoApply 对策略判定为 auto-apply 且计划无阻断项的交付启动应用。
// 应用本身仍是异步执行（单飞）；被占用（ErrBusy）时留待下一轮。
// 走 applyOnce：这里的 ID 全部来自本地记录，不经按需发现（否则会与本层
// 发现嵌套重入）。
func (s *Service) autoApply(ctx context.Context) {
	s.mu.Lock()
	records, err := s.store.List()
	if err != nil {
		s.mu.Unlock()
		log.Printf("delivery: read records: %v", err)
		return
	}
	type pending struct{ id, rule string }
	var ready []pending
	for _, rec := range records {
		if rec.State == StateApproved && rec.Policy.Decision == DecisionApply {
			ready = append(ready, pending{id: rec.DeliveryID, rule: rec.Policy.MatchedRule})
		}
	}
	s.mu.Unlock()

	for _, item := range ready {
		if _, err := s.applyOnce(ctx, item.id, "policy:"+item.rule); err != nil {
			if errors.Is(err, ErrBusy) {
				continue
			}
			log.Printf("delivery: auto-apply %s: %v", item.id, err)
		}
	}
}

// ingest 取一条交付的签名信封、验签、落盘并做策略处置。
func (s *Service) ingest(ctx context.Context, sum UpstreamSummary) error {
	env, err := s.upstream.Fetch(ctx, sum.DeliveryID)
	if err != nil {
		return err
	}
	return s.ingestEnvelope(ctx, sum, env)
}

// ingestEnvelope 从已取回的信封开始落盘与处置（字段来源与理由见 ingest）。
func (s *Service) ingestEnvelope(ctx context.Context, sum UpstreamSummary, env *model.Envelope) error {
	rec := &Record{
		DeliveryID:   sum.DeliveryID,
		Seq:          sum.Seq,
		Issuer:       sum.Issuer,
		IssuedAt:     sum.IssuedAt,
		Environment:  sum.Environment,
		DiscoveredAt: time.Now(),
		State:        StateDiscovered,
	}

	manifestValue, digest, verr := s.verify(sum.DeliveryID, env)
	if verr != nil {
		// 验签/结构不过关的交付必须留痕并拒绝，绝不静默忽略。
		s.reject(rec, verr.Error())
		return s.saveNew(ctx, rec)
	}
	rec.Manifest = manifestValue
	rec.Digest = digest
	rec.Issuer = manifestValue.Issuer
	rec.IssuedAt = manifestValue.IssuedAt
	rec.Environment = manifestValue.Environment
	rec.Seq = manifestValue.Seq
	if reason := s.policy.trust(rec.Issuer, rec.Environment); reason != "" {
		s.reject(rec, reason)
		return s.saveNew(ctx, rec)
	}
	return s.saveNew(ctx, rec)
}

// verify 用钉住的根公钥验证信封并核对结构；失败返回具体理由。
func (s *Service) verify(id string, env *model.Envelope) (model.DeliveryManifest, string, error) {
	var m model.DeliveryManifest
	if env == nil {
		return m, "", fmt.Errorf("empty delivery envelope")
	}
	pub, err := signing.DecodePublicKey(s.creds.GrailRootPublicKey)
	if err != nil {
		return m, "", fmt.Errorf("grail trust anchor: %w", err)
	}
	if err := signing.VerifyEnvelope(env, pub, &m); err != nil {
		return m, "", fmt.Errorf("signature verification failed: %w", err)
	}
	if m.DeliveryID != id {
		return m, "", fmt.Errorf("signed payload is for delivery %q, not %q", m.DeliveryID, id)
	}
	if m.Environment == "" {
		return m, "", fmt.Errorf("delivery declares no environment")
	}
	// schema 2 起允许 sites-only 交付；旧形状（缺省/1）仍要求至少一个
	// 服务且不得携带 sites。验签只用信封原始字节，绝不重序列化。
	sv := m.EffectiveSchemaVersion()
	if sv != 1 && sv != 2 {
		return m, "", fmt.Errorf("delivery declares unsupported schema_version %d", m.SchemaVersion)
	}
	if sv == 1 && (len(m.Sites) > 0 || len(m.EnvManifest.Sites) > 0) {
		return m, "", fmt.Errorf("delivery carries sites without schema_version 2")
	}
	if len(m.Services) == 0 && !(sv == 2 && len(m.Sites) > 0) {
		return m, "", fmt.Errorf("delivery declares no services")
	}
	if sv == 2 && len(m.Sites) > 0 {
		if siteID, reason, ok := model.ValidateSiteTargets(m.Services, m.Sites, m.EnvManifest); !ok {
			return m, "", fmt.Errorf("delivery site %s invalid: %s", siteID, reason)
		}
	}
	if m.EnvManifest.Path == "" || m.EnvManifest.Revision == "" {
		return m, "", fmt.Errorf("delivery pins no environment manifest (path %q, revision %q)", m.EnvManifest.Path, m.EnvManifest.Revision)
	}
	if !diststore.DigestRe.MatchString(m.EnvManifest.Digest) {
		return m, "", fmt.Errorf("environment manifest digest %q is not sha256:<64hex>", m.EnvManifest.Digest)
	}
	seen := map[string]bool{}
	for _, svc := range m.Services {
		if svc.ServiceID == "" {
			return m, "", fmt.Errorf("delivery carries a service without service_id")
		}
		if seen[svc.ServiceID] {
			return m, "", fmt.Errorf("delivery carries service_id %q twice", svc.ServiceID)
		}
		seen[svc.ServiceID] = true
		if !diststore.DigestRe.MatchString(svc.Artifact.Digest) {
			return m, "", fmt.Errorf("service %q artifact digest %q is not sha256:<64hex>", svc.ServiceID, svc.Artifact.Digest)
		}
	}
	return m, payloadDigest(env.Payload), nil
}

// reject 把记录置为 rejected 并记录理由（原文 + 结构化伴生）。
func (s *Service) reject(rec *Record, reason string) {
	rec.State = StateRejected
	rec.Policy.Decision = DecisionReject
	rec.Policy.setPending(reason, "delivery_rejected", map[string]any{"delivery_id": rec.DeliveryID})
}

// saveNew 落盘一条新记录并做策略处置（取件与验签已完成）。
// 处置含计划推导（网络往返），因此在 s.mu 之外进行；rec 是本次 ingest 现场
// 构造的本地对象，别处看不到它，锁外改写安全，只在最后短锁落盘。
func (s *Service) saveNew(ctx context.Context, rec *Record) error {
	if rec.State != StateRejected {
		if err := s.evaluate(ctx, rec); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.store.Save(rec)
}

// evaluate 对一条新发现且已验签的交付做策略处置：不持有 s.mu，只在需要
// 基线证据时短锁读一次快照，推导全程在锁外进行。
func (s *Service) evaluate(ctx context.Context, rec *Record) error {
	groups, err := s.serviceGroups(rec.Manifest)
	if err != nil {
		// 本地清单不可用：分组维度无从匹配，按默认 register-only 处置并留痕。
		rec.State = StateRegistered
		rec.Policy.Decision = DecisionRegisterOnly
		rec.Policy.MatchedRule = ""
		rec.Policy.setPending("local manifests are unavailable: "+err.Error(), "delivery_manifests_unavailable", nil)
		return nil
	}
	in := policyInput{
		Environment: rec.Environment,
		Issuer:      rec.Issuer,
		ChangeScope: rec.Manifest.Constraints.ChangeScope,
	}
	for _, svc := range rec.Manifest.Services {
		in.Services = append(in.Services, serviceFacts{
			ID:      svc.ServiceID,
			Channel: svc.Artifact.Channel,
			Group:   groups[svc.ServiceID],
		})
	}
	var decision, rule string
	if len(rec.Manifest.Services) > 0 {
		decision, rule = s.policy.decide(in)
	}
	// 站点面：发现即登记绑定；站点规则独立裁决，与服务结论取最严格者。
	// 旧服务规则绝不隐式授权站点（无命中 → wait + 计划阻断）。
	if len(rec.Manifest.Sites) > 0 {
		if err := s.registerSites(rec); err != nil {
			return err
		}
		siteDecision, siteRule := s.siteAggregateDecision(rec)
		if moreRestrictive(siteDecision, decision) {
			decision, rule = siteDecision, siteRule
		}
	}
	rec.Policy.Decision = decision
	rec.Policy.MatchedRule = rule

	if decision == DecisionRegisterOnly {
		rec.State = StateRegistered
		rec.Policy.setPending(registerOnlyReason(rule), "delivery_register_only", map[string]any{"rule": rule})
		return nil
	}

	baseline, err := s.baselineSnapshot()
	if err != nil {
		return err
	}
	plan, err := s.derivePlan(ctx, rec, baseline)
	if err != nil {
		return err
	}
	rec.Plan = plan
	s.disposition(rec, plan)
	return nil
}

func registerOnlyReason(rule string) string {
	if rule == "" {
		return "no policy rule matched; default posture records this delivery only (no change will be applied)"
	}
	return fmt.Sprintf("policy rule %q records this delivery only (no change will be applied)", rule)
}

// refreshPending 重新推导仍待批准的交付计划，使详情端点呈现的计划与现实一致。
// 计划摘要变化即撤销旧批准（批准只对一份计划有效）。
//
// 锁纪律：短锁只取仍处于待批准的 ID 清单；逐条处理时先短锁读出记录与基线，
// 锁外推导（单条网络往返可达数十秒），再短锁重载复核后才处置落库。旧写法
// 把整批推导锁在 s.mu 里，13 条 pending 能把所有交付端点排队几分钟。
//
// 节流与并行：每条记录在 refreshCooldown 内只重新推导一次（按需发现会被
// 详情/批准/应用的高频轮询反复触发，全量串行重导会让单次 wake 停近两分钟）；
// 本批需要推导的记录以有限并行进行——refreshOne 全部是「短锁快照 → 锁外
// 推导 → 短锁重载复核提交」，彼此无共享写，唯一顾虑只是网络往返。
func (s *Service) refreshPending(ctx context.Context) error {
	s.mu.Lock()
	records, err := s.store.List()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	now := time.Now()
	s.refreshedMu.Lock()
	ids := make([]string, 0, len(records))
	for _, rec := range records {
		if !pendingRefreshTarget(rec) {
			continue
		}
		if seen, ok := s.refreshedAt[rec.DeliveryID]; ok && now.Sub(seen) < refreshCooldown {
			continue
		}
		s.refreshedAt[rec.DeliveryID] = now // 先认领：冷却窗口内同一条只导一次
		ids = append(ids, rec.DeliveryID)
	}
	s.refreshedMu.Unlock()

	var wg sync.WaitGroup
	sem := make(chan struct{}, refreshConcurrency)
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if err := s.refreshOne(ctx, id); err != nil {
				log.Printf("delivery: refresh pending %s: %v", id, err)
			}
		}(id)
	}
	wg.Wait()
	return nil
}

// refreshOne 重新推导一条待批准的交付：推导失败只记日志（下一轮再来），
// 读盘/落盘失败如实返回。
func (s *Service) refreshOne(ctx context.Context, id string) error {
	s.mu.Lock()
	rec, err := s.load(id)
	if err != nil {
		s.mu.Unlock()
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	if !pendingRefreshTarget(rec) {
		s.mu.Unlock()
		return nil
	}
	baseline, err := s.store.Baseline()
	s.mu.Unlock()
	if err != nil {
		return err
	}

	plan, err := s.derivePlan(ctx, rec, baseline)
	if err != nil {
		log.Printf("delivery: re-plan %s: %v", id, err)
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err = s.load(id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	// 推导期间别处已批准、应用或改判：不覆盖它的结论。
	if !pendingRefreshTarget(rec) {
		return nil
	}
	if rec.Plan != nil && rec.Plan.PlanDigest == plan.PlanDigest {
		return nil
	}
	rec.Plan = plan
	s.disposition(rec, plan)
	return s.store.Save(rec)
}

// pendingRefreshTarget 报告这条记录是否仍需要重新推导计划。
func pendingRefreshTarget(rec *Record) bool {
	return rec.State == StatePendingApproval &&
		rec.Policy.Decision != DecisionRegisterOnly && rec.Policy.Decision != DecisionReject
}

// serviceGroups 返回交付服务对应的本地清单分组（按 service_id 解析；
// 解析不到的服务分组为空，命中 project_group 约束的规则自然不会匹配）。
func (s *Service) serviceGroups(m model.DeliveryManifest) (map[string]string, error) {
	views, err := s.engine.Projects()
	if err != nil {
		return nil, err
	}
	index := newProjectIndex(views)
	out := make(map[string]string, len(m.Services))
	for _, svc := range m.Services {
		group := ""
		if view, reason := index.resolve(svc); reason == "" {
			group = view.Group
		}
		out[svc.ServiceID] = group
	}
	return out, nil
}
