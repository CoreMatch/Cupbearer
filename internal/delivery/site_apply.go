package delivery

// 站点步骤真执行器（cupbearer-static-sites.md §5/§7）：
//   - 面板状态只经插件 typed 操作变更（签名 stdin，execution_id+step_id 幂等）；
//   - grail 内容走 releases/<digest> 不可变目录 + current 指针原子改名；
//     归档解包有硬限额，只收普通文件与目录，拒绝一切可执行/控制文件；
//   - 创建意图与指针切换意图先持久化再动手：崩溃/超时后只读回查或据
//     意图恢复，绝不盲目重建、绝不凭空猜测旧状态；
//   - 终验失败即 commit-or-recover：恢复指针与配置备份并复核，恢复不了
//     就如实报 site_recovery_failed，绝不把失败记成成功。
//
// 锁纪律：执行在 s.mu 之外进行；站点状态的读改写经 mutateSite/siteState
// 短锁完成，插件调用与文件操作一律在锁外。

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"HA-Cupbearer/internal/panelguard"
)

// 安全解包硬限额（§5 stage：声明字节数之外再设上限，防解压炸弹）。
const (
	siteMaxExpandedBytes = 2 << 30 // 2 GiB
	siteMaxEntries       = 20000
	siteMaxPathLen       = 512
	siteMaxDepth         = 32
)

// siteStepError 是带契约错误码的执行失败（runSiteStep 据此填 detail_code）。
type siteStepError struct {
	code string
	msg  string
}

func (e *siteStepError) Error() string { return e.msg }

func siteErr(code, format string, args ...any) error {
	return &siteStepError{code: code, msg: fmt.Sprintf(format, args...)}
}

// sitePluginErr 把插件失败映射成执行错误：终态失败沿用插件错误码，
// 传输层失败（没跑起来/超时/无信封）按能力不可用如实报告。
func sitePluginErr(op string, err error) error {
	if f, ok := err.(*panelguard.Failure); ok {
		return &siteStepError{code: f.Code, msg: fmt.Sprintf("%s: %s", op, f.Msg)}
	}
	return &siteStepError{code: "site_capability_unsupported", msg: fmt.Sprintf("%s call failed: %v", op, err)}
}

// siteState 短锁读一份站点状态（不存在返回 nil）。
func (s *Service) siteState(siteID string) (*SiteState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sites.Load(siteID)
}

// mutateSite 短锁读改写一份站点状态（执行器在锁外运行，落盘必须经此）。
func (s *Service) mutateSite(siteID string, fn func(*SiteState) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.sites.Load(siteID)
	if err != nil {
		return err
	}
	if st == nil {
		st = &SiteState{SiteID: siteID, Ownership: "pending", State: "pending"}
	}
	if err := fn(st); err != nil {
		return err
	}
	st.UpdatedAt = time.Now().UTC()
	return s.sites.Save(st)
}

// runSiteStep 是站点步骤的执行入口：按 check 分派到插件操作或本地发布
// 目录操作。失败如实返回错误码，绝不降级成成功。
func (s *Service) runSiteStep(ctx context.Context, step Step, stepID, planDigest string) ExecutionStep {
	res := ExecutionStep{ID: stepID, Name: step.Name}
	spec := step.Site
	if s.siteClient == nil {
		res.Detail = "panelguard site client is not configured on this instance"
		res.DetailCode = "site_capability_unsupported"
		return res
	}
	var detail string
	var params map[string]any
	var err error
	switch step.Check {
	case "site:inspect":
		detail, err = s.execSiteInspect(ctx, spec)
	case "site:create":
		detail, err = s.execSiteCreate(ctx, spec, stepID, step.Name)
	case "site:stage":
		detail, params, err = s.execSiteStage(ctx, spec)
	case "site:activate":
		detail, err = s.execSiteActivate(spec, stepID, step.Name)
	case "site:bind":
		detail, err = s.execSiteBind(ctx, spec, stepID, step.Name)
	case "site:configure":
		detail, err = s.execSiteConfigure(ctx, spec, stepID, step.Name)
	case "site:verify":
		detail, err = s.execSiteVerify(ctx, spec, stepID, step.Name)
	case "site:remove":
		detail, err = s.execSiteRemove(ctx, spec, stepID, step.Name, planDigest)
	case "site:restore":
		detail, params, err = s.execSiteRestore(ctx, spec, stepID, step.Name)
	case "site:retire-verify":
		detail, err = s.execSiteRetireVerify(ctx, spec)
	default:
		err = siteErr("site_capability_unsupported", "unknown site step check %q", step.Check)
	}
	if err != nil {
		res.Detail = err.Error()
		res.DetailCode = "delivery_apply_failed"
		if se, ok := err.(*siteStepError); ok {
			res.DetailCode = se.code
		}
		return res
	}
	res.OK = true
	res.Detail = detail
	res.DetailParams = params
	return res
}

// observedFromInspect 把插件事实投影成契约观察视图（只填核实过的字段）。
func observedFromInspect(ins *siteInspectData) *SiteObserved {
	obs := &SiteObserved{}
	if ins.Panel != nil {
		obs.PanelID = ins.Panel.PanelID
		obs.Domains = append([]string{}, ins.Panel.Domains...)
		obs.Root = ins.Panel.Docroot
	}
	if ins.Record != nil && obs.Root == "" {
		obs.Root = ins.Record.Root
	}
	for _, v := range ins.Vhosts {
		if len(v.Handlers) > 0 {
			obs.Handlers = append([]string{}, v.Handlers...)
		}
		for _, a := range v.AllowOverride {
			if a != "" && !strings.EqualFold(a, "none") {
				obs.OverridesAllowed = true
			}
		}
	}
	return obs
}

// execSiteInspect 只读复核并刷新观察投影（所有权事实以插件为准）。
func (s *Service) execSiteInspect(ctx context.Context, spec *SiteStepSpec) (string, error) {
	env, err := s.siteClient.Inspect(ctx, spec.SiteID)
	if err != nil {
		return "", sitePluginErr("site-inspect", err)
	}
	var ins siteInspectData
	if err := panelguard.DecodeSiteData(env, &ins); err != nil {
		return "", siteErr("site_capability_unsupported", "site-inspect returned an unreadable envelope: %v", err)
	}
	if err := s.mutateSite(spec.SiteID, func(st *SiteState) error {
		st.Observed = observedFromInspect(&ins)
		if ins.Registered && st.Ownership == "owned" && ins.Panel != nil {
			st.PanelID = ins.Panel.PanelID
			st.PanelName = ins.Panel.PanelName
		}
		return nil
	}); err != nil {
		return "", siteErr("site_ownership_conflict", "persist site observation failed: %v", err)
	}
	panelID := int64(0)
	if ins.Panel != nil {
		panelID = ins.Panel.PanelID
	} else if ins.Record != nil {
		panelID = ins.Record.PanelID
	}
	return fmt.Sprintf("registered=%v panel_id=%d root=%s", ins.Registered, panelID, orNone(ins.Record.rootOrEmpty())), nil
}

func (r *sitePluginRecord) rootOrEmpty() string {
	if r == nil {
		return ""
	}
	return r.Root
}

// execSiteCreate 创建面板站点：意图先落盘，再调插件；传输层失败只读
// 回查（归属可证才认），终态失败清意图并如实报错。
func (s *Service) execSiteCreate(ctx context.Context, spec *SiteStepSpec, stepID, stepName string) (string, error) {
	root := spec.Root
	if spec.ResolveProducer != "" {
		view, err := s.engine.Project(spec.ResolveProducer)
		if err != nil {
			return "", siteErr("site_binding_missing", "producer %s has no local project: %v", spec.ResolveProducer, err)
		}
		pinned, err := s.engine.PinnedManifest(view.Project, view.ActiveVersion)
		if err != nil || pinned == nil || pinned.Facts.StaticSite == nil ||
			pinned.Facts.StaticSite.ServiceID != spec.SiteID || pinned.Facts.StaticSite.ContentSource != "producer" {
			return "", siteErr("site_binding_missing", "producer %s has no deployed static_site binding for %s", spec.ResolveProducer, spec.SiteID)
		}
		root = filepath.Join(view.Root, pinned.Facts.StaticAssets)
	}
	if root == "" {
		return "", siteErr("site_binding_missing", "site %s has no resolved root", spec.SiteID)
	}
	// grail：install_root 先就位（插件要求 root 本身不存在，父目录要在）。
	if spec.Base != "" && !spec.ProducerBound {
		if err := os.MkdirAll(spec.Base, 0o755); err != nil {
			return "", siteErr("site_archive_unsafe", "create install root %s: %v", spec.Base, err)
		}
	}
	// 创建意图先持久化：崩溃/超时后据此只读回查，绝不盲目重建。
	if err := s.mutateSite(spec.SiteID, func(st *SiteState) error {
		st.CreationIntent = &SiteCreationIntent{
			Domain: spec.Domain, Root: root, ProducerBound: spec.ProducerBound,
			ExecutionID: stepID, StepID: stepName, StartedAt: time.Now().UTC(),
		}
		st.ServedRoot = root
		return nil
	}); err != nil {
		return "", siteErr("site_ownership_conflict", "persist creation intent failed: %v", err)
	}

	env, err := s.siteClient.Create(ctx, spec.SiteID, spec.Domain, root, spec.ProducerBound, stepID, stepName)
	if err != nil {
		if _, definitive := err.(*panelguard.Failure); definitive {
			// 终态失败：插件已给出确定结论（无创建间隙），清掉本地意图。
			_ = s.mutateSite(spec.SiteID, func(st *SiteState) error { st.CreationIntent = nil; return nil })
			return "", sitePluginErr("site-create", err)
		}
		// 传输层失败/超时：只读回查。插件登记 + 意图里的 root/domain 完全
		// 一致才认归属（绝不凭名字/目录认领），否则保留意图交人工核对。
		if insEnv, insErr := s.siteClient.Inspect(ctx, spec.SiteID); insErr == nil {
			var ins siteInspectData
			if panelguard.DecodeSiteData(insEnv, &ins) == nil && ins.Registered && ins.Record != nil &&
				ins.Record.Root == root && ins.Record.PanelName == spec.Domain {
				return s.commitSiteCreate(spec, ins.Record.PanelID, ins.Record.PanelName, root, "recovered")
			}
		}
		return "", siteErr("site_recovery_failed",
			"site-create outcome is unknown after a transport failure (%v); creation intent kept for read-back inspection", err)
	}
	var data struct {
		Action    string `json:"action"`
		PanelID   int64  `json:"panel_id"`
		PanelName string `json:"panel_name"`
		Root      string `json:"root"`
	}
	if err := panelguard.DecodeSiteData(env, &data); err != nil {
		return "", siteErr("site_capability_unsupported", "site-create returned an unreadable envelope: %v", err)
	}
	if data.Root != "" {
		root = data.Root
	}
	return s.commitSiteCreate(spec, data.PanelID, data.PanelName, root, data.Action)
}

// commitSiteCreate 把创建成功的事实落盘（所有权此刻才成立）。
func (s *Service) commitSiteCreate(spec *SiteStepSpec, panelID int64, panelName, root, action string) (string, error) {
	if err := s.mutateSite(spec.SiteID, func(st *SiteState) error {
		st.Ownership = "owned"
		st.PanelID = panelID
		st.PanelName = panelName
		st.PrimaryDomain = spec.Domain
		st.ServedRoot = root
		st.State = "pending"
		st.CreationIntent = nil
		st.Generation++
		return nil
	}); err != nil {
		return "", siteErr("site_ownership_conflict", "persist created site facts failed: %v", err)
	}
	return fmt.Sprintf("panel site %s %s (panel_id=%d root=%s producer_bound=%v)", panelName, action, panelID, root, spec.ProducerBound), nil
}

// execSiteStage 取件 + 安全解包到 releases/<digest>（不可变发布目录）。
func (s *Service) execSiteStage(ctx context.Context, spec *SiteStepSpec) (string, map[string]any, error) {
	if spec.Artifact == nil || spec.Base == "" {
		return "", nil, siteErr("site_archive_unsafe", "stage step carries no artifact pin or install root")
	}
	releaseDir := siteReleaseDir(spec.Base, spec.Artifact.Digest)
	// 幂等：已 staged 且正被 current 指向 → 不重复取件。
	if link, err := os.Readlink(siteServedRoot(spec.Base)); err == nil && link == releaseDir {
		return "release already staged and active: " + releaseDir, nil, nil
	}
	if err := os.MkdirAll(siteReleasesDir(spec.Base), 0o755); err != nil {
		return "", nil, siteErr("site_archive_unsafe", "create releases dir: %v", err)
	}
	tmpDir, err := os.MkdirTemp(siteReleasesDir(spec.Base), ".stage-")
	if err != nil {
		return "", nil, siteErr("site_archive_unsafe", "create staging dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	archive := filepath.Join(tmpDir, "archive.tar.gz")
	syn := s.siteArtifactManifest(spec.SiteID, spec.Artifact)
	if err := s.fetchSite(ctx, syn, s.creds, archive); err != nil {
		return "", nil, siteErr("site_archive_unsafe", "fetch pinned archive failed: %v", err)
	}
	contentDir := filepath.Join(tmpDir, "content")
	if err := os.Mkdir(contentDir, 0o755); err != nil {
		return "", nil, siteErr("site_archive_unsafe", "create content dir: %v", err)
	}
	entries, expanded, err := extractSiteArchive(archive, contentDir)
	if err != nil {
		return "", nil, siteErr("site_archive_unsafe", "%v", err)
	}
	// 发布前核对 index 与探测文件（内容清单来自签名交付的期望快照）。
	st, err := s.siteState(spec.SiteID)
	if err != nil {
		return "", nil, siteErr("site_ownership_conflict", "read site state: %v", err)
	}
	index := "index.html"
	var files []string
	if st != nil && st.Desired != nil {
		if st.Desired.Index != "" {
			index = st.Desired.Index
		}
		for _, p := range st.Desired.Probes {
			if p.File != "" {
				files = append(files, p.File)
			}
		}
	}
	for _, rel := range append([]string{index}, files...) {
		if _, err := os.Stat(filepath.Join(contentDir, filepath.FromSlash(rel))); err != nil {
			return "", nil, siteErr("site_archive_unsafe", "required file %s is missing from the staged archive", rel)
		}
	}
	// 旧目录只可能是崩溃残留（活动发布已在上面幂等跳过）：移除重建。
	if err := os.RemoveAll(releaseDir); err != nil {
		return "", nil, siteErr("site_archive_unsafe", "clear stale release dir: %v", err)
	}
	if err := os.Rename(contentDir, releaseDir); err != nil {
		return "", nil, siteErr("site_archive_unsafe", "publish release dir: %v", err)
	}
	return fmt.Sprintf("staged %d entries (%d bytes) into releases/%s", entries, expanded, strings.TrimPrefix(spec.Artifact.Digest, "sha256:")),
		map[string]any{"digest": spec.Artifact.Digest, "entries": entries, "size_bytes": expanded}, nil
}

// extractSiteArchive 安全解包 tar.gz：只收普通文件与目录，硬限额防解压
// 炸弹，拒绝逃逸/重复/链接/特殊文件/特权位/可执行处理器/隐藏控制文件。
// 文件一律 0644、目录 0755 落盘（归档里的权限位不被信任）。
func extractSiteArchive(archivePath, dst string) (int, int64, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return 0, 0, fmt.Errorf("archive is not readable gzip: %w", err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	seen := map[string]bool{}
	entries := 0
	var expanded int64
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, 0, fmt.Errorf("read archive: %w", err)
		}
		entries++
		if entries > siteMaxEntries {
			return 0, 0, fmt.Errorf("archive exceeds %d entries", siteMaxEntries)
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		if hdr.Typeflag == tar.TypeDir {
			name = strings.TrimSuffix(name, "/")
		}
		if name == "" || name == "." {
			continue // 归档根条目
		}
		clean := path.Clean(name)
		if path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
			return 0, 0, fmt.Errorf("archive entry %q escapes the release root", hdr.Name)
		}
		if len(clean) > siteMaxPathLen {
			return 0, 0, fmt.Errorf("archive entry %q exceeds %d bytes of path", hdr.Name, siteMaxPathLen)
		}
		if strings.Count(clean, "/")+1 > siteMaxDepth {
			return 0, 0, fmt.Errorf("archive entry %q exceeds depth %d", hdr.Name, siteMaxDepth)
		}
		if seen[clean] {
			return 0, 0, fmt.Errorf("archive entry %q appears twice", hdr.Name)
		}
		seen[clean] = true
		base := path.Base(clean)
		if strings.HasPrefix(base, ".") {
			return 0, 0, fmt.Errorf("archive entry %q is a hidden control file (.htaccess/.user.ini/challenge paths are not static content)", hdr.Name)
		}
		target := filepath.Join(dst, filepath.FromSlash(clean))
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return 0, 0, err
			}
		case tar.TypeReg:
			if hdr.Mode&0o7000 != 0 {
				return 0, 0, fmt.Errorf("archive entry %q carries privileged mode bits", hdr.Name)
			}
			if siteExecutableHandler(base) {
				return 0, 0, fmt.Errorf("archive entry %q is an executable handler, not static content", hdr.Name)
			}
			if hdr.Size < 0 || expanded+hdr.Size > siteMaxExpandedBytes {
				return 0, 0, fmt.Errorf("archive exceeds %d expanded bytes", int64(siteMaxExpandedBytes))
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return 0, 0, err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
			if err != nil {
				return 0, 0, err
			}
			n, err := io.Copy(out, tr)
			out.Close()
			if err != nil {
				return 0, 0, fmt.Errorf("extract %q: %w", hdr.Name, err)
			}
			expanded += n
		default:
			return 0, 0, fmt.Errorf("archive entry %q is a link or special file (type %d); only regular files and directories are accepted", hdr.Name, hdr.Typeflag)
		}
	}
	if entries == 0 {
		return 0, 0, fmt.Errorf("archive is empty")
	}
	return entries, expanded, nil
}

// siteExecutableHandler 报告文件名是否属于可执行处理器（静态站点不收）。
func siteExecutableHandler(base string) bool {
	ext := strings.ToLower(path.Ext(base))
	switch ext {
	case ".php", ".php3", ".php4", ".php5", ".php7", ".phtml",
		".cgi", ".pl", ".py", ".sh", ".bash",
		".jsp", ".jspx", ".asp", ".aspx", ".exe", ".so", ".dll":
		return true
	}
	return false
}

// pointCurrent 把 current 指针原子指向 target（临时符号链接 + 改名）。
func pointCurrent(current, target string) error {
	tmp := fmt.Sprintf("%s.tmp-%x", current, time.Now().UnixNano())
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, current); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// execSiteActivate 把 current 原子指向新发布：意图先落盘（old/candidate），
// 面板创建的空真实目录先移除；非空真实目录绝不覆盖（不是本实例的内容）。
func (s *Service) execSiteActivate(spec *SiteStepSpec, stepID, stepName string) (string, error) {
	if spec.Artifact == nil || spec.Base == "" {
		return "", siteErr("site_archive_unsafe", "activate step carries no artifact pin or install root")
	}
	releaseDir := siteReleaseDir(spec.Base, spec.Artifact.Digest)
	if fi, err := os.Stat(releaseDir); err != nil || !fi.IsDir() {
		return "", siteErr("site_archive_unsafe", "release %s is not staged", releaseDir)
	}
	current := siteServedRoot(spec.Base)
	oldDigest := ""
	if link, err := os.Readlink(current); err == nil {
		oldDigest = "sha256:" + filepath.Base(link)
	} else if fi, err := os.Lstat(current); err == nil {
		if !fi.IsDir() {
			return "", siteErr("site_ownership_conflict", "current is neither a symlink nor a directory: %s", current)
		}
		entries, err := os.ReadDir(current)
		if err != nil {
			return "", siteErr("site_ownership_conflict", "read current dir: %v", err)
		}
		if len(entries) > 0 {
			return "", siteErr("site_ownership_conflict",
				"current is a non-empty real directory; refusing to replace content not staged by this instance")
		}
		if err := os.Remove(current); err != nil {
			return "", siteErr("site_ownership_conflict", "remove empty panel-created dir: %v", err)
		}
	}
	// journal：old/candidate 先落盘，崩溃后据此恢复。
	if err := s.mutateSite(spec.SiteID, func(st *SiteState) error {
		st.ActivationIntent = &SiteActivationIntent{
			OldDigest: oldDigest, NewDigest: spec.Artifact.Digest,
			ExecutionID: stepID, StepID: stepName, StartedAt: time.Now().UTC(),
		}
		st.ServedRoot = current
		return nil
	}); err != nil {
		return "", siteErr("site_ownership_conflict", "persist activation intent failed: %v", err)
	}
	if err := pointCurrent(current, releaseDir); err != nil {
		return "", siteErr("site_recovery_failed", "point current at %s: %v", releaseDir, err)
	}
	return fmt.Sprintf("current -> releases/%s (previous: %s)", strings.TrimPrefix(spec.Artifact.Digest, "sha256:"), orNone(oldDigest)), nil
}

// execSiteBind 增删域名绑定（插件幂等）。
func (s *Service) execSiteBind(ctx context.Context, spec *SiteStepSpec, stepID, stepName string) (string, error) {
	env, err := s.siteClient.Bind(ctx, spec.SiteID, spec.Add, spec.Remove, stepID, stepName)
	if err != nil {
		return "", sitePluginErr("site-bind", err)
	}
	var data struct {
		Action  string   `json:"action"`
		Domains []string `json:"domains"`
	}
	if err := panelguard.DecodeSiteData(env, &data); err != nil {
		return "", siteErr("site_capability_unsupported", "site-bind returned an unreadable envelope: %v", err)
	}
	return fmt.Sprintf("domains now %v (action=%s)", data.Domains, data.Action), nil
}

// execSiteConfigure 应用 typed 配置；备份目录与 spec digest 成功后落盘。
func (s *Service) execSiteConfigure(ctx context.Context, spec *SiteStepSpec, stepID, stepName string) (string, error) {
	env, err := s.siteClient.Configure(ctx, spec.SiteID, spec.Spec, stepID, stepName)
	if err != nil {
		return "", sitePluginErr("site-configure", err)
	}
	var data struct {
		Action    string `json:"action"`
		BackupDir string `json:"backup_dir"`
		Reload    string `json:"reload"`
	}
	if err := panelguard.DecodeSiteData(env, &data); err != nil {
		return "", siteErr("site_capability_unsupported", "site-configure returned an unreadable envelope: %v", err)
	}
	if err := s.mutateSite(spec.SiteID, func(st *SiteState) error {
		st.SpecDigest = spec.SpecDigest
		if data.BackupDir != "" {
			st.LastBackupDir = data.BackupDir
			st.PendingBackupDir = data.BackupDir
		}
		return nil
	}); err != nil {
		return "", siteErr("site_ownership_conflict", "persist configure facts failed: %v", err)
	}
	return fmt.Sprintf("configure action=%s reload=%s backup=%s", data.Action, orNone(data.Reload), orNone(data.BackupDir)), nil
}

// siteChecksFor 把内部探测清单解析成插件探针（file → 服务根下的字节摘要）。
func (s *Service) siteChecksFor(spec *SiteStepSpec, st *SiteState) ([]panelguard.SiteVerifyCheck, error) {
	root := spec.Root
	if root == "" && st != nil {
		root = st.ServedRoot
	}
	checks := make([]panelguard.SiteVerifyCheck, 0, len(spec.Checks))
	for _, p := range spec.Checks {
		c := panelguard.SiteVerifyCheck{
			Domain: p.Domain, Path: p.Path,
			ExpectStatus: p.Status, ExpectLocation: p.Location, TLS: p.TLS,
		}
		if c.Domain == "" && st != nil {
			c.Domain = st.PrimaryDomain
		}
		if p.TLS {
			c.Port = 443
		} else {
			c.Port = 80
		}
		if p.File != "" {
			if root == "" {
				return nil, siteErr("site_binding_missing", "probe file %s needs a resolved served root", p.File)
			}
			sum, err := siteFileSHA256(filepath.Join(root, filepath.FromSlash(p.File)))
			if err != nil {
				return nil, siteErr("site_verify_failed", "probe file %s unreadable under %s: %v", p.File, root, err)
			}
			c.ExpectSHA256 = sum
		}
		checks = append(checks, c)
	}
	return checks, nil
}

func siteFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// execSiteVerify 终验：插件固定地址探活。通过即提交事实（healthy +
// 发布清单 + 保留两份）；失败即 commit-or-recover，绝不把失败记成成功。
func (s *Service) execSiteVerify(ctx context.Context, spec *SiteStepSpec, stepID, stepName string) (string, error) {
	st, err := s.siteState(spec.SiteID)
	if err != nil {
		return "", siteErr("site_ownership_conflict", "read site state: %v", err)
	}
	checks, err := s.siteChecksFor(spec, st)
	if err != nil {
		return "", err
	}
	env, err := s.siteClient.Verify(ctx, spec.SiteID, checks)
	if err != nil {
		return "", sitePluginErr("site-verify", err)
	}
	var data struct {
		OK      bool             `json:"ok"`
		Results []map[string]any `json:"results"`
	}
	if err := panelguard.DecodeSiteData(env, &data); err != nil {
		return "", siteErr("site_capability_unsupported", "site-verify returned an unreadable envelope: %v", err)
	}
	if data.OK {
		if err := s.commitSiteVerify(spec, stepID); err != nil {
			return "", err
		}
		return fmt.Sprintf("%d probes passed against %s", len(checks), spec.SiteID), nil
	}
	// 失败 → 恢复（指针回旧发布 + 本次配置备份），再复核。
	failures := 0
	for _, r := range data.Results {
		if ok, _ := r["ok"].(bool); !ok {
			failures++
		}
	}
	recoverErr := s.recoverSite(ctx, spec, stepID, stepName, checks)
	code := "site_verify_failed"
	recovery := "recovered to the previous verified state"
	if recoverErr != nil {
		code = "site_recovery_failed"
		recovery = "recovery failed: " + recoverErr.Error()
	}
	_ = s.mutateSite(spec.SiteID, func(st *SiteState) error {
		st.State = "degraded"
		st.PendingReason = fmt.Sprintf("site verification failed (%d probe failure(s)); %s", failures, recovery)
		st.PendingReasonCode = code
		st.PendingReasonParams = map[string]any{"site": spec.SiteID, "step": stepName}
		return nil
	})
	return "", siteErr(code, "site verification failed (%d probe failure(s)); %s", failures, recovery)
}

// commitSiteVerify 把终验通过的事实落盘：healthy、发布清单（保留活动 +
// 回滚候选两份）、代数递增、悬置意图清空。
func (s *Service) commitSiteVerify(spec *SiteStepSpec, stepID string) error {
	return s.mutateSite(spec.SiteID, func(st *SiteState) error {
		now := time.Now().UTC()
		st.State = "healthy"
		st.Ownership = "owned"
		st.LastVerifiedAt = &now
		st.LastExecutionID = stepID
		st.Generation++
		st.PendingReason = ""
		st.PendingReasonCode = ""
		st.PendingReasonParams = nil
		st.PendingBackupDir = ""
		if raw, err := json.Marshal(spec.Checks); err == nil {
			sum := sha256.Sum256(raw)
			st.ProbesDigest = "sha256:" + hex.EncodeToString(sum[:])
		}
		if intent := st.ActivationIntent; intent != nil && intent.NewDigest != "" {
			prev := intent.OldDigest
			for i := range st.Releases {
				st.Releases[i].Active = false
			}
			st.ArtifactDigest = intent.NewDigest
			st.RollbackCandidate = prev
			found := false
			for i := range st.Releases {
				if st.Releases[i].Digest == intent.NewDigest {
					st.Releases[i].Active = true
					st.Releases[i].VerifiedAt = now
					found = true
				}
			}
			if !found {
				st.Releases = append(st.Releases, SiteRelease{Digest: intent.NewDigest, VerifiedAt: now, Active: true})
			}
			st.ActivationIntent = nil
			// keep-2：活动 + 回滚候选之外的发布目录删除（不可变目录整删）。
			keep := map[string]bool{intent.NewDigest: true, prev: true}
			kept := st.Releases[:0]
			for _, r := range st.Releases {
				if keep[r.Digest] {
					kept = append(kept, r)
					continue
				}
				if spec.Base != "" {
					_ = os.RemoveAll(siteReleaseDir(spec.Base, r.Digest))
				}
			}
			st.Releases = kept
		}
		return nil
	})
}

// recoverSite 终验失败后的恢复：current 指针回旧发布（首次激活则撤掉
// 指针）、恢复本次执行的配置备份，再只读复核。恢复不了如实报错。
func (s *Service) recoverSite(ctx context.Context, spec *SiteStepSpec, stepID, stepName string, checks []panelguard.SiteVerifyCheck) error {
	st, err := s.siteState(spec.SiteID)
	if err != nil {
		return err
	}
	var problems []string
	intent := (*SiteActivationIntent)(nil)
	if st != nil {
		intent = st.ActivationIntent
	}
	if intent != nil && spec.Base != "" {
		current := siteServedRoot(spec.Base)
		if intent.OldDigest != "" {
			oldDir := siteReleaseDir(spec.Base, intent.OldDigest)
			if _, err := os.Stat(oldDir); err != nil {
				problems = append(problems, "previous release dir is gone: "+oldDir)
			} else if err := pointCurrent(current, oldDir); err != nil {
				problems = append(problems, "restore current pointer: "+err.Error())
			}
		} else if link, err := os.Readlink(current); err == nil && link == siteReleaseDir(spec.Base, intent.NewDigest) {
			// 首次激活失败：撤掉指针（面板登记的隔离由插件负责，不在此删）。
			if err := os.Remove(current); err != nil {
				problems = append(problems, "remove first-activation pointer: "+err.Error())
			}
		}
	}
	if st != nil && st.PendingBackupDir != "" {
		if _, err := s.siteClient.Restore(ctx, spec.SiteID, st.PendingBackupDir, nil, stepID+"-recover", stepName); err != nil {
			problems = append(problems, "restore config backup: "+err.Error())
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	// 恢复后复核（只在有旧发布可回时探活；首次激活撤指针后无可探内容）。
	if intent != nil && intent.OldDigest != "" && len(checks) > 0 {
		env, err := s.siteClient.Verify(ctx, spec.SiteID, checks)
		if err != nil {
			return fmt.Errorf("re-verify after recovery: %v", err)
		}
		var data struct {
			OK bool `json:"ok"`
		}
		if err := panelguard.DecodeSiteData(env, &data); err != nil || !data.OK {
			return fmt.Errorf("re-verify after recovery did not pass")
		}
	}
	// 恢复成功：清悬置意图（状态仍 degraded，执行如实记失败）。
	_ = s.mutateSite(spec.SiteID, func(st *SiteState) error {
		st.ActivationIntent = nil
		st.PendingBackupDir = ""
		return nil
	})
	return nil
}

// execSiteRemove 退役删除：retirement 携带审批证据（execution_id +
// plan_digest），插件只删登记与自产清理项，内容与 producer 输出保留。
func (s *Service) execSiteRemove(ctx context.Context, spec *SiteStepSpec, stepID, stepName, planDigest string) (string, error) {
	if planDigest == "" {
		return "", siteErr("site_approval_required", "retirement requires the approved plan digest as evidence")
	}
	retirement := map[string]any{"execution_id": stepID, "plan_digest": planDigest}
	env, err := s.siteClient.Remove(ctx, spec.SiteID, retirement, stepID, stepName)
	if err != nil {
		return "", sitePluginErr("site-remove", err)
	}
	var data struct {
		Action           string `json:"action"`
		PanelID          int64  `json:"panel_id"`
		ContentPreserved bool   `json:"content_preserved"`
	}
	if err := panelguard.DecodeSiteData(env, &data); err != nil {
		return "", siteErr("site_capability_unsupported", "site-remove returned an unreadable envelope: %v", err)
	}
	if err := s.mutateSite(spec.SiteID, func(st *SiteState) error {
		st.Retired = true
		st.State = "retired"
		st.PendingReason = ""
		st.PendingReasonCode = ""
		st.PendingReasonParams = nil
		st.Generation++
		return nil
	}); err != nil {
		return "", siteErr("site_ownership_conflict", "persist retirement facts failed: %v", err)
	}
	return fmt.Sprintf("site retired (action=%s panel_id=%d content_preserved=%v)", data.Action, data.PanelID, data.ContentPreserved), nil
}

// execSiteRetireVerify 只读复核：登记缺席且退役标记在位（受控退役的证明）。
func (s *Service) execSiteRetireVerify(ctx context.Context, spec *SiteStepSpec) (string, error) {
	env, err := s.siteClient.Inspect(ctx, spec.SiteID)
	if err != nil {
		return "", sitePluginErr("site-inspect", err)
	}
	var ins siteInspectData
	if err := panelguard.DecodeSiteData(env, &ins); err != nil {
		return "", siteErr("site_capability_unsupported", "site-inspect returned an unreadable envelope: %v", err)
	}
	if ins.Registered {
		return "", siteErr("site_removal_unsafe", "site %s is still registered after retirement", spec.SiteID)
	}
	if !rawPresent(ins.Retired) {
		return "", siteErr("site_removal_unsafe", "site %s is absent but the retirement marker is missing; cannot prove a controlled retirement", spec.SiteID)
	}
	return "panel registration absent and retirement marker present", nil
}

// execSiteRestore 恢复一次配置备份（回滚路径）：成功后清悬置备份目录。
func (s *Service) execSiteRestore(ctx context.Context, spec *SiteStepSpec, stepID, stepName string) (string, map[string]any, error) {
	if spec.BackupDir == "" {
		return "", nil, siteErr("site_recovery_failed", "restore step carries no backup dir")
	}
	st, err := s.siteState(spec.SiteID)
	if err != nil {
		return "", nil, siteErr("site_ownership_conflict", "read site state: %v", err)
	}
	var checks []panelguard.SiteVerifyCheck
	if st != nil && len(spec.Checks) > 0 {
		checks, err = s.siteChecksFor(spec, st)
		if err != nil {
			return "", nil, err
		}
	}
	env, err := s.siteClient.Restore(ctx, spec.SiteID, spec.BackupDir, checks, stepID, stepName)
	if err != nil {
		return "", nil, sitePluginErr("site-restore", err)
	}
	var data struct {
		Action string `json:"action"`
	}
	if err := panelguard.DecodeSiteData(env, &data); err != nil {
		return "", nil, siteErr("site_capability_unsupported", "site-restore returned an unreadable envelope: %v", err)
	}
	if err := s.mutateSite(spec.SiteID, func(cur *SiteState) error {
		cur.PendingBackupDir = ""
		return nil
	}); err != nil {
		return "", nil, err
	}
	return fmt.Sprintf("configuration backup restored (%s)", spec.BackupDir),
		map[string]any{"backup_dir": spec.BackupDir}, nil
}
