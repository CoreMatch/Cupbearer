// Package syncer 是镜像节点的同步引擎：只拉不推（D11）。
//
// 每次同步的顺序是硬约定：
//  1. 拉取增量批次（节点身份签名）；
//  2. 先验密钥环（本地信任锚 = 根公钥，拒绝序号回退，钉住根公钥）；
//  3. 再验选择状态文档（yank/宽限）；
//  4. 逐个验证版本清单签名（项目密钥取自密钥环），以及交付记录签名
//     （根公钥；交付跨渠道，不看渠道策略）；
//  5. 对渠道策略覆盖的版本，优先把 URL 背后的字节抓下来落盘（D4）；
//     抓不动/超限才退回"只记地址"，并在汇总中显式报告；
//  6. 持久化游标，清理孤儿字节。
//
// 任何一步验证失败：整体显式失败，不做静默降级。
package syncer

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	"HA-Cupbearer/internal/distribution/client"
	"HA-Cupbearer/internal/distribution/config"
	"HA-Cupbearer/internal/distribution/mirror"
	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/distribution/signing"
	"HA-Cupbearer/internal/distribution/store"
)

// Summary 是一次同步的结果汇报。
type Summary struct {
	KeyringSeq   int64    `json:"keyring_seq"`
	StatesSeq    int64    `json:"states_seq"`
	Applied      int      `json:"applied"`
	Unchanged    int      `json:"unchanged"`
	Removed      int      `json:"removed"`
	BlobsFetched int      `json:"blobs_fetched"`
	BlobsPresent int      `json:"blobs_present"`
	BytesPulled  int64    `json:"bytes_pulled,omitempty"`
	BlobFailures []string `json:"blob_failures,omitempty"`
	// ItemsTotal 是本轮打算核对的版本条目数（进度分母）。
	ItemsTotal int `json:"items_total"`
	// Failures 是结构化失败明细（带分类与可重试标注，供 sync run 记录）。
	Failures []model.SyncRunFailure `json:"failures,omitempty"`
	Cursor   string                 `json:"cursor"`
}

// RunOnceOpts 是一次同步的可选运行参数（sync run 触发/重试使用）。
type RunOnceOpts struct {
	// Scope 限定本轮只处理范围内的版本；设置后本轮无状态
	// （不推进持久游标），避免跳过的条目被永久错过。
	Scope *model.SyncRunScope
	// ForceFull 忽略持久游标，从变更日志起点全量核对（验证，不重下已有字节）。
	ForceFull bool
}

type cursorFile struct {
	Cursor string `json:"cursor"`
}

func cursorPath(dataDir string) string {
	return filepath.Join(dataDir, "mirror", "cursor.json")
}

func readCursor(dataDir string) string {
	var cf cursorFile
	data, err := os.ReadFile(cursorPath(dataDir))
	if err != nil {
		return ""
	}
	if err := json.Unmarshal(data, &cf); err != nil {
		return ""
	}
	return cf.Cursor
}

func writeCursor(dataDir, cursor string) error {
	path := cursorPath(dataDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(cursorFile{Cursor: cursor})
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// RunOnce 执行一次完整同步。
func RunOnce(ctx context.Context, cfg *config.Config, creds *config.Credentials, st *store.Store, cl *client.Client) (*Summary, error) {
	return RunWithOpts(ctx, cfg, creds, st, cl, nil)
}

// RunWithOpts 按运行参数执行一次同步（scope 限定 / 全量核对）。
func RunWithOpts(ctx context.Context, cfg *config.Config, creds *config.Credentials, st *store.Store, cl *client.Client, opts *RunOnceOpts) (*Summary, error) {
	if opts == nil {
		opts = &RunOnceOpts{}
	}
	if creds.RootPublicKey == "" {
		return nil, fmt.Errorf("mirror has no trust anchor: root_public_key missing in credentials")
	}
	anchor, err := signing.DecodePublicKey(creds.RootPublicKey)
	if err != nil {
		return nil, fmt.Errorf("trust anchor: %w", err)
	}

	startCursor := ""
	if !opts.ForceFull {
		startCursor = readCursor(cfg.Node.DataDir)
	}
	changes, err := cl.SyncChanges(ctx, startCursor)
	if err != nil {
		return nil, fmt.Errorf("fetch sync changes: %w", err)
	}
	if changes.Tier < 0 || changes.Tier == math.MaxInt {
		return nil, fmt.Errorf("upstream mirror tier is unavailable: %d", changes.Tier)
	}

	sum := &Summary{ItemsTotal: len(changes.Manifests) + len(changes.Removed)}

	// --- 1. 密钥环：锚点验签 + 钉住根公钥 + 拒绝序号回退 ---
	localKeyring := parseKeyring(st)
	if changes.Keyring != nil {
		var kr model.KeyringPayload
		if err := signing.VerifyEnvelope(changes.Keyring, anchor, &kr); err != nil {
			return nil, fmt.Errorf("keyring signature: %w", err)
		}
		if kr.Root.PublicKey != creds.RootPublicKey {
			return nil, fmt.Errorf("keyring root key does not match local trust anchor (possible rotation without re-pinning)")
		}
		if localKeyring != nil && kr.Seq <= localKeyring.Seq {
			// 序号不回退；等序/回退视为无更新（防回滚攻击）
		} else {
			if err := st.SetKeyring(changes.Keyring); err != nil {
				return nil, err
			}
			localKeyring = &kr
		}
	}
	if localKeyring == nil {
		return nil, fmt.Errorf("upstream served no keyring; cannot verify anything")
	}
	sum.KeyringSeq = localKeyring.Seq

	// --- 2. 选择状态：根公钥验签 + 序号前进 ---
	localStates := parseStates(st)
	if changes.States != nil {
		var sp model.StatesPayload
		if err := signing.VerifyEnvelope(changes.States, anchor, &sp); err != nil {
			return nil, fmt.Errorf("states signature: %w", err)
		}
		if localStates == nil || sp.Seq > localStates.Seq {
			if err := st.SetStates(changes.States); err != nil {
				return nil, err
			}
			localStates = &sp
		}
	}
	if localStates != nil {
		sum.StatesSeq = localStates.Seq
	}

	// --- 3. 版本清单：项目密钥验签后入库 ---
	for i := range changes.Manifests {
		env := &changes.Manifests[i]
		var probe model.VersionManifest
		if err := json.Unmarshal(env.Payload, &probe); err != nil {
			return nil, fmt.Errorf("manifest payload: %w", err)
		}
		entry, ok := localKeyring.Projects[probe.Project]
		if !ok {
			return nil, fmt.Errorf("manifest for unregistered project %q", probe.Project)
		}
		pub, err := signing.DecodePublicKey(entry.PublicKey)
		if err != nil {
			return nil, fmt.Errorf("project key %s: %w", probe.Project, err)
		}
		var m model.VersionManifest
		if err := signing.VerifyEnvelope(env, pub, &m); err != nil {
			return nil, fmt.Errorf("manifest signature %s/%s/%s: %w", m.Project, m.Channel, m.Version, err)
		}
		if !store.ValidChannel(m.Channel) || !store.VersionRe.MatchString(m.Version) {
			return nil, fmt.Errorf("invalid manifest reference: %s/%s/%s", m.Project, m.Channel, m.Version)
		}

		policy := cfg.ChannelPolicyOf(m.Channel)
		switch policy.Policy {
		case "none":
			continue
		case "subscribe":
			if !contains(policy.Projects, m.Project) {
				continue
			}
		}
		if !opts.Scope.Matches(m.Project, m.Channel) {
			continue
		}

		existing, err := st.GetVersion(m.Project, m.Channel, m.Version)
		if err != nil {
			return nil, err
		}
		if existing == nil || existing.Manifest.Seq != m.Seq {
			rec := &store.VersionRecord{Envelope: env, Manifest: &m}
			if err := st.PutVersion(m.Project, m.Channel, m.Version, rec); err != nil {
				return nil, err
			}
			sum.Applied++
		} else {
			sum.Unchanged++
		}
		// Append is idempotent and repairs a retry after PutVersion succeeded alone.
		if _, err := st.AppendJournal("publish", model.VersionRef{Project: m.Project, Channel: m.Channel, Version: m.Version}); err != nil {
			return nil, err
		}
	}

	// --- 3b. 交付记录：根公钥验签后入库（交付跨渠道，不受渠道策略限制） ---
	for i := range changes.Deliveries {
		env := &changes.Deliveries[i]
		var m model.DeliveryManifest
		if err := signing.VerifyEnvelope(env, anchor, &m); err != nil {
			return nil, fmt.Errorf("delivery signature: %w", err)
		}
		if !store.DeliveryIDRe.MatchString(m.DeliveryID) || m.Environment == "" {
			return nil, fmt.Errorf("invalid delivery record: %q", m.DeliveryID)
		}
		// schema 2 起允许 sites-only；旧形状（缺省/1）仍要求至少一个服务，
		// 且不得携带 sites。信封字节原样入库，绝不重序列化。
		sv := m.EffectiveSchemaVersion()
		if sv != 1 && sv != 2 {
			return nil, fmt.Errorf("delivery %q: unsupported schema_version %d", m.DeliveryID, m.SchemaVersion)
		}
		if sv == 1 && (len(m.Sites) > 0 || len(m.EnvManifest.Sites) > 0) {
			return nil, fmt.Errorf("delivery %q: sites require schema_version 2", m.DeliveryID)
		}
		if len(m.Services) == 0 && !(sv == 2 && len(m.Sites) > 0) {
			return nil, fmt.Errorf("invalid delivery record: %q", m.DeliveryID)
		}
		if sv == 2 && len(m.Sites) > 0 {
			if siteID, reason, ok := model.ValidateSiteTargets(m.Services, m.Sites, m.EnvManifest); !ok {
				return nil, fmt.Errorf("delivery %q: site %s: %s", m.DeliveryID, siteID, reason)
			}
		}
		digest, err := m.ContentDigest()
		if err != nil {
			return nil, err
		}
		if _, err := st.PutDelivery(&store.DeliveryRecord{Envelope: env, Manifest: &m, Digest: digest}); err != nil {
			return nil, err
		}
		// Append is idempotent and repairs a retry after PutDelivery succeeded alone.
		if _, err := st.AppendDeliveryJournal(m.DeliveryID); err != nil {
			return nil, err
		}
	}

	// --- 4. 移除通知 ---
	for _, ref := range changes.Removed {
		if _, ok := localKeyring.Projects[ref.Project]; !ok || !store.ValidChannel(ref.Channel) || !store.VersionRe.MatchString(ref.Version) {
			return nil, fmt.Errorf("invalid removal reference: %s/%s/%s", ref.Project, ref.Channel, ref.Version)
		}
		if !opts.Scope.Matches(ref.Project, ref.Channel) {
			continue
		}
		if cfg.Mirror.Storage.RetainUnlisted {
			// 保留策略：上游不再列出的内容留在本地，指针依旧可解析。
			continue
		}
		if err := st.DeleteVersion(ref.Project, ref.Channel, ref.Version); err != nil {
			return nil, err
		}
		if _, err := st.AppendJournal("remove", ref); err != nil {
			return nil, err
		}
		sum.Removed++
	}

	// --- 5. 状态收敛：按状态文档对齐本地版本的 yank/宽限标记 ---
	records, err := st.AllVersions()
	if err != nil {
		return nil, err
	}
	if localStates != nil {
		if err := applyStates(st, localStates, records); err != nil {
			return nil, err
		}
	}

	// A parent may advertise a verified manifest before it finishes downloading
	// its bytes. Recheck missing blobs even after the metadata cursor has advanced.
	maxBytes := cfg.EffectiveMaxArtifactBytes()
	seen := make(map[string]bool)
	addFailure := func(ref model.VersionRef, platform, class, code, detail string, retryable bool) {
		sum.BlobFailures = append(sum.BlobFailures,
			fmt.Sprintf("%s/%s/%s %s: %s", ref.Project, ref.Channel, ref.Version, platform, detail))
		sum.Failures = append(sum.Failures, model.SyncRunFailure{
			Project: ref.Project, Channel: ref.Channel, Version: ref.Version, Platform: platform,
			OutcomeClass: class, Detail: detail, DetailCode: code, Retryable: retryable,
		})
	}
	for _, rec := range records {
		m := rec.Manifest
		ref := model.VersionRef{Project: m.Project, Channel: m.Channel, Version: m.Version}
		if !opts.Scope.Matches(m.Project, m.Channel) {
			continue
		}
		for _, res := range m.Resources {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if seen[res.Digest] {
				continue
			}
			seen[res.Digest] = true
			if st.HasBlob(res.Digest) {
				sum.BlobsPresent++
				continue
			}
			if res.Size > maxBytes {
				addFailure(ref, res.Platform, model.SyncOutcomeStorage, mirror.SyncRunStageCapacityOverrun,
					fmt.Sprintf("%s: %v (declared size %d > cap %d)", res.Digest, store.ErrSizeCap, res.Size, maxBytes), false)
				continue
			}
			body, _, err := cl.FetchBlob(ctx, ref, res.Digest)
			if err != nil {
				if cfg.Mirror.Storage.AllowMissingDeclared && IsMissing(err) {
					// 上游声明过却已缺失：按配置容忍，本轮不计失败。
					continue
				}
				class, code, retry := Classify(err)
				addFailure(ref, res.Platform, class, code, fmt.Sprintf("%s: fetch: %v", res.Digest, err), retry)
				continue
			}
			if _, err := st.PutBlob(body, res.Digest, maxBytes); err != nil {
				body.Close()
				class, code, retry := Classify(err)
				addFailure(ref, res.Platform, class, code, fmt.Sprintf("%s: store: %v", res.Digest, err), retry)
				continue
			}
			body.Close()
			sum.BlobsFetched++
			sum.BytesPulled += res.Size
		}
	}

	// --- 7. 游标与孤儿字节 ---
	if sum.Removed > 0 {
		if err := gcOrphanBlobs(st, records); err != nil {
			return nil, err
		}
	}
	meta, err := st.NodeMeta()
	if err != nil {
		return nil, err
	}
	if meta.Tier != changes.Tier+1 {
		meta.Tier = changes.Tier + 1
		meta.Role = "mirror"
		if meta.Name == "" {
			meta.Name = creds.NodeID
		}
		if meta.Created == "" {
			meta.Created = time.Now().UTC().Format(time.RFC3339)
		}
		if err := st.SetNodeMeta(meta); err != nil {
			return nil, err
		}
	}
	// 带范围的运行是无状态核对：不推进持久游标，
	// 否则范围外条目会被游标永久跳过。
	if opts.Scope == nil {
		if err := writeCursor(cfg.Node.DataDir, changes.Cursor); err != nil {
			return nil, err
		}
	}
	sum.Cursor = changes.Cursor
	return sum, nil
}

// RunEvery 按周期运行同步直到 ctx 取消；失败显式记录（由调用方提供日志）。
func RunEvery(ctx context.Context, interval time.Duration, once func(context.Context) error, logf func(string, ...any)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := once(ctx); err != nil && ctx.Err() == nil {
			logf("sync failed: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func parseKeyring(st *store.Store) *model.KeyringPayload {
	env := st.Keyring()
	if env == nil {
		return nil
	}
	var kr model.KeyringPayload
	if err := json.Unmarshal(env.Payload, &kr); err != nil {
		return nil
	}
	return &kr
}

func parseStates(st *store.Store) *model.StatesPayload {
	env := st.States()
	if env == nil {
		return nil
	}
	var sp model.StatesPayload
	if err := json.Unmarshal(env.Payload, &sp); err != nil {
		return nil
	}
	return &sp
}

// applyStates 把状态文档收敛到本地版本记录（未列入即清除标记）。
func applyStates(s *store.Store, sp *model.StatesPayload, records []*store.VersionRecord) error {
	yanked := make(map[model.VersionRef]model.StateEntry)
	for _, e := range sp.Yanked {
		yanked[model.VersionRef{Project: e.Project, Channel: e.Channel, Version: e.Version}] = e
	}
	grace := make(map[model.VersionRef]model.GraceEntry)
	for _, e := range sp.Grace {
		grace[model.VersionRef{Project: e.Project, Channel: e.Channel, Version: e.Version}] = e
	}

	for _, rec := range records {
		ref := model.VersionRef{Project: rec.Manifest.Project, Channel: rec.Manifest.Channel, Version: rec.Manifest.Version}
		next := rec.State
		if e, ok := yanked[ref]; ok {
			next.Yanked = true
			next.YankAt = e.At
			next.Reason = e.Reason
		} else {
			next.Yanked = false
			next.YankAt = ""
			next.Reason = ""
		}
		if e, ok := grace[ref]; ok {
			next.Grace = true
			next.GraceAt = e.At
			next.RemoveAt = e.RemoveAt
		} else {
			next.Grace = false
			next.GraceAt = ""
			next.RemoveAt = ""
		}
		if next != rec.State {
			if err := s.SetVersionState(ref.Project, ref.Channel, ref.Version, next); err != nil {
				return err
			}
		}
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func gcOrphanBlobs(st *store.Store, records []*store.VersionRecord) error {
	referenced := make(map[string]bool)
	for _, rec := range records {
		for _, res := range rec.Manifest.Resources {
			referenced[res.Digest] = true
		}
	}
	blobs, err := st.AllBlobDigests()
	if err != nil {
		return err
	}
	for _, d := range blobs {
		if !referenced[d] {
			if err := st.DeleteBlob(d); err != nil {
				return err
			}
		}
	}
	return nil
}
