package distribution

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/goccy/go-yaml"

	"HA-Cupbearer/internal/distribution/client"
	"HA-Cupbearer/internal/distribution/config"
	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/distribution/server"
	"HA-Cupbearer/internal/distribution/signing"
	"HA-Cupbearer/internal/distribution/store"
	"HA-Cupbearer/internal/distribution/syncer"
)

func Run(ctx context.Context, args []string) error {
	if len(args) < 1 {
		return errors.New("distribution command required (init, server, admin, publish, resolve, sync, yank, unyank, deprecate, undeprecate)")
	}
	cmd, args := args[0], args[1:]
	var err error
	switch cmd {
	case "init":
		err = cmdInit(args)
	case "server":
		err = cmdServer(ctx, args)
	case "admin":
		err = cmdAdmin(args)
	case "publish":
		err = cmdPublishManifest(ctx, args)
	case "resolve":
		err = cmdResolve(ctx, args)
	case "sync":
		err = cmdSync(args)
	case "yank", "unyank", "deprecate", "undeprecate":
		err = cmdMaintenance(cmd, args)
	default:
		return fmt.Errorf("unknown distribution command %q", cmd)
	}
	return err
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// --- init ---

func cmdInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	configPath := fs.String("config", "grail.yaml", "写入的节点配置文件")
	credsPath := fs.String("credentials", "credentials.json", "写入的凭据文件（0600）")
	dataDir := fs.String("data-dir", "./data", "数据目录")
	listen := fs.String("listen", config.DefaultListen, "监听地址")
	name := fs.String("name", "root", "节点名")
	public := fs.Bool("public", true, "公开节点：release 匿名可读")
	fs.Parse(args)

	st, err := store.Open(*dataDir)
	if err != nil {
		return err
	}
	if meta, _ := st.NodeMeta(); meta.Role == "root" {
		return fmt.Errorf("data dir %s already initialized as root; refusing to overwrite", *dataDir)
	}

	pub, priv, err := signing.GenerateKey()
	if err != nil {
		return err
	}
	rootEntry := model.KeyEntry{
		KeyID:     "root-1",
		Alg:       signing.Alg,
		PublicKey: signing.EncodeKey(pub),
		Created:   time.Now().UTC().Format(time.RFC3339),
	}
	keyring := model.KeyringPayload{
		Seq:       1,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
		Root:      rootEntry,
		Projects:  map[string]model.KeyEntry{},
	}
	keyringEnv, err := signing.SignEnvelope(keyring, rootEntry.KeyID, priv)
	if err != nil {
		return err
	}
	states := model.StatesPayload{
		Seq:       1,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
		Yanked:    []model.StateEntry{},
		Grace:     []model.GraceEntry{},
	}
	statesEnv, err := signing.SignEnvelope(states, rootEntry.KeyID, priv)
	if err != nil {
		return err
	}
	if err := st.SetKeyring(keyringEnv); err != nil {
		return err
	}
	if err := st.SetStates(statesEnv); err != nil {
		return err
	}
	if err := st.SetNodeMeta(&store.NodeMeta{Role: "root", Name: *name, Created: time.Now().UTC().Format(time.RFC3339)}); err != nil {
		return err
	}

	adminToken, err := randomHex(32)
	if err != nil {
		return err
	}
	creds := &config.Credentials{
		AdminToken:     adminToken,
		RootPrivateKey: signing.EncodeKey(priv),
	}
	if err := config.SaveCredentials(*credsPath, creds); err != nil {
		return err
	}

	cfg := config.Config{Node: config.NodeConfig{
		Role: "root", Listen: *listen, Public: *public, DataDir: *dataDir,
	}}
	cfgData, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}
	if err := os.WriteFile(*configPath, cfgData, 0o644); err != nil {
		return err
	}

	fmt.Printf("root 初始化完成。\n")
	fmt.Printf("  配置:       %s\n", *configPath)
	fmt.Printf("  凭据:       %s（0600，含根私钥与管理令牌，绝不进仓库）\n", *credsPath)
	fmt.Printf("  根公钥:     %s\n", signing.EncodeKey(pub))
	fmt.Printf("  管理令牌:   %s（只出现这一次）\n", adminToken)
	fmt.Printf("下一步：登记项目密钥（admin project add）与下游节点（admin node add），然后 cupbearer distribution server。\n")
	return nil
}

// --- server ---

func cmdServer(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("server", flag.ExitOnError)
	configPath := fs.String("config", "grail.yaml", "节点配置")
	credsPath := fs.String("credentials", "credentials.json", "凭据文件")
	fs.Parse(args)

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	creds, err := config.LoadCredentials(*credsPath)
	if err != nil {
		return err
	}
	node, err := NewNode(cfg, creds, *credsPath, *configPath)
	if err != nil {
		return err
	}
	return Serve(ctx, cfg, node)
}

// NewNode opens the store shared by the listener and the operator API.
// configPath 是本节点配置文件的来路；镜像策略应用只写回这一份文件。
func NewNode(cfg *config.Config, creds *config.Credentials, credsPath, configPath string) (*server.Server, error) {
	st, err := store.Open(cfg.Node.DataDir)
	if err != nil {
		return nil, err
	}
	srv, err := server.New(cfg, creds, credsPath, st)
	if err != nil {
		return nil, err
	}
	srv.SetConfigPath(configPath)

	if cfg.Node.Role == "mirror" {
		nodeKey, err := signing.DecodePrivateKey(creds.NodePrivateKey)
		if err != nil || creds.NodeID == "" {
			return nil, fmt.Errorf("mirror requires node_id + node_private_key in credentials (register via `cupbearer distribution admin node add` on the upper tier)")
		}
		cl := client.New(cfg.Mirror.UpstreamBaseURL).WithNodeIdentity(creds.NodeID, nodeKey)
		// 只要角色是 mirror 就装配同步器；是否启用由同步循环与
		// POST /sync/runs 各自判定，策略可在运行期启用镜像而不重启。
		srv.OnSyncOnce = func(syncCtx context.Context, opts model.SyncOptions) (*model.SyncOutcome, error) {
			sum, err := syncer.RunWithOpts(syncCtx, cfg, creds, st, cl, &syncer.RunOnceOpts{
				Scope:     opts.Scope,
				ForceFull: opts.ForceFull,
			})
			if sum == nil {
				return nil, err
			}
			fmt.Printf("cupbearer distribution: sync done: applied=%d unchanged=%d removed=%d blobs_fetched=%d blobs_present=%d failures=%d cursor=%s\n",
				sum.Applied, sum.Unchanged, sum.Removed, sum.BlobsFetched, sum.BlobsPresent, len(sum.BlobFailures), sum.Cursor)
			for _, f := range sum.BlobFailures {
				fmt.Printf("cupbearer distribution: blob not fetched (pointer-only fallback): %s\n", f)
			}
			return &model.SyncOutcome{
				Applied:      sum.Applied,
				Unchanged:    sum.Unchanged,
				Removed:      sum.Removed,
				BlobsFetched: sum.BlobsFetched,
				BlobsPresent: sum.BlobsPresent,
				BytesPulled:  sum.BytesPulled,
				ItemsTotal:   sum.ItemsTotal,
				Failures:     sum.Failures,
			}, err
		}
	}
	return srv, nil
}

// Serve runs the distribution listener until its context is canceled.
func Serve(ctx context.Context, cfg *config.Config, srv *server.Server) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	go srv.RunBackgroundLoops(ctx)

	httpSrv := &http.Server{
		Addr:              cfg.Node.Listen,
		Handler:           server.NewRouter(srv),
		ReadHeaderTimeout: 10 * time.Second,
	}
	fmt.Printf("cupbearer distribution: role=%s public=%v listening on %s\n", cfg.Node.Role, cfg.Node.Public, cfg.Node.Listen)
	result := make(chan error, 1)
	go func() { result <- httpSrv.ListenAndServe() }()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := httpSrv.Shutdown(shutdownCtx)
		serveErr := <-result
		if !errors.Is(serveErr, http.ErrServerClosed) {
			return serveErr
		}
		return err
	}
}

// --- admin ---

func cmdAdmin(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: cupbearer distribution admin <project add|node add|nodes|node rm> ...")
	}
	fs := flag.NewFlagSet("admin", flag.ExitOnError)
	baseURL := fs.String("base-url", "", "Grail 节点地址")
	adminToken := fs.String("admin-token", "", "管理令牌")
	name := fs.String("name", "", "项目/节点名")
	channels := fs.String("channels", "", "节点可同步渠道（逗号分隔，空=全部）")
	id := fs.String("id", "", "节点 id（node rm）")
	// 位置参数（如 "project add"）在前，旗标在后：先切分再解析。
	split := 0
	for split < len(args) && !strings.HasPrefix(args[split], "-") {
		split++
	}
	sub := strings.Join(args[:split], " ")
	fs.Parse(args[split:])

	if *baseURL == "" || *adminToken == "" {
		return fmt.Errorf("--base-url 与 --admin-token 必填")
	}
	cl := client.New(*baseURL).WithBearer(*adminToken)
	ctx := context.Background()

	switch sub {
	case "project add":
		if *name == "" {
			return fmt.Errorf("--name 必填")
		}
		var out map[string]any
		if err := cl.PostJSON(ctx, "/v1/admin/projects", map[string]string{"name": *name}, &out); err != nil {
			return err
		}
		return printJSON(out)
	case "node add":
		if *name == "" {
			return fmt.Errorf("--name 必填")
		}
		req := model.RegisterNodeRequest{Name: *name}
		if *channels != "" {
			req.Channels = strings.Split(*channels, ",")
		}
		var out model.RegisterNodeResponse
		if err := cl.PostJSON(ctx, "/v1/admin/nodes", req, &out); err != nil {
			return err
		}
		fmt.Printf("节点 %s 已登记。私钥只出现这一次：\n%s\n", out.NodeID, out.PrivateKey)
		return nil
	case "nodes":
		var out map[string]any
		if err := cl.GetJSON(ctx, "/v1/admin/nodes", nil, &out); err != nil {
			return err
		}
		return printJSON(out)
	case "node rm":
		if *id == "" {
			return fmt.Errorf("--id 必填")
		}
		if err := cl.Delete(ctx, "/v1/admin/nodes/"+*id); err != nil {
			return err
		}
		fmt.Printf("节点 %s 已吊销。\n", *id)
		return nil
	default:
		return fmt.Errorf("未知 admin 子命令 %q（支持：project add / node add / nodes / node rm）", sub)
	}
}

// cmdPublishManifest registers a release from digests already at the origin
// or from external artifact URLs. New Grail handles developer-side uploads.
func cmdPublishManifest(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("publish", flag.ContinueOnError)
	baseURL := fs.String("base-url", "", "Cupbearer distribution origin")
	token := fs.String("token", os.Getenv("GRAIL_PUBLISH_TOKEN"), "publish token")
	project := fs.String("project", "", "project name")
	channel := fs.String("channel", "", "release channel")
	file := fs.String("manifest", "", "JSON publish request with version, resources and optional provenance")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *baseURL == "" || *token == "" || *project == "" || *channel == "" || *file == "" || fs.NArg() != 0 {
		return errors.New("--base-url, publish token, --project, --channel and --manifest are required")
	}
	data, err := os.ReadFile(*file)
	if err != nil {
		return err
	}
	var req model.PublishRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return fmt.Errorf("parse publish manifest: %w", err)
	}
	cl := client.New(*baseURL).WithBearer(*token)
	path := fmt.Sprintf("/v1/projects/%s/channels/%s/versions", url.PathEscape(*project), url.PathEscape(*channel))
	var response json.RawMessage
	if err := cl.PostJSON(ctx, path, req, &response); err != nil {
		return err
	}
	return printJSON(response)
}

func cmdResolve(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("resolve", flag.ExitOnError)
	baseURL := fs.String("base-url", "", "Grail 节点地址")
	token := fs.String("token", "", "读凭据（公开节点的 release 可省）")
	project := fs.String("project", "", "项目名")
	channel := fs.String("channel", "release", "渠道")
	version := fs.String("version", "latest", "版本（latest 或钉住）")
	platform := fs.String("platform", "", "平台过滤")
	rootKey := fs.String("root-key", "", "信任锚：根公钥 base64（或 @文件）")
	fs.Parse(args)

	if *baseURL == "" || *project == "" || *rootKey == "" {
		return fmt.Errorf("--base-url --project --root-key 必填")
	}
	anchorB64 := *rootKey
	if strings.HasPrefix(anchorB64, "@") {
		data, err := os.ReadFile(strings.TrimPrefix(anchorB64, "@"))
		if err != nil {
			return err
		}
		anchorB64 = strings.TrimSpace(string(data))
	}
	anchor, err := signing.DecodePublicKey(anchorB64)
	if err != nil {
		return fmt.Errorf("信任锚: %w", err)
	}

	cl := client.New(*baseURL)
	if *token != "" {
		cl.WithBearer(*token)
	}

	// 1. 密钥环：锚点验签。
	var keyringEnv model.Envelope
	if err := cl.GetJSON(ctx, "/v1/keyring", nil, &keyringEnv); err != nil {
		return fmt.Errorf("fetch keyring: %w", err)
	}
	var kr model.KeyringPayload
	if err := signing.VerifyEnvelope(&keyringEnv, anchor, &kr); err != nil {
		return fmt.Errorf("keyring 验签失败: %w", err)
	}
	entry, ok := kr.Projects[*project]
	if !ok {
		return fmt.Errorf("密钥环中没有项目 %s", *project)
	}
	projectPub, err := signing.DecodePublicKey(entry.PublicKey)
	if err != nil {
		return err
	}

	// 2. 解析。
	q := map[string][]string{"version": {*version}}
	if *platform != "" {
		q["platform"] = []string{*platform}
	}
	var resp model.ResolveResponse
	if err := cl.GetJSON(ctx, fmt.Sprintf("/v1/projects/%s/channels/%s/resolve", url.PathEscape(*project), url.PathEscape(*channel)), q, &resp); err != nil {
		return fmt.Errorf("resolve: %w", err)
	}

	// 3. 版本清单验签：取签名信封原文验证，再与解析结果对账。
	var env model.Envelope
	if err := cl.GetJSON(ctx, fmt.Sprintf("/v1/projects/%s/channels/%s/versions/%s", url.PathEscape(*project), url.PathEscape(*channel), url.PathEscape(resp.Version)), nil, &env); err != nil {
		return fmt.Errorf("fetch manifest envelope: %w", err)
	}
	var manifest model.VersionManifest
	if err := signing.VerifyEnvelope(&env, projectPub, &manifest); err != nil {
		return fmt.Errorf("版本清单验签失败: %w", err)
	}
	if manifest.Project != *project || manifest.Channel != *channel || manifest.Version != resp.Version || manifest.Seq != resp.Seq ||
		(*version != "latest" && manifest.Version != *version) {
		return fmt.Errorf("解析结果与签名清单不一致（中间节点可疑）")
	}

	fmt.Printf("验签通过：项目密钥 %s（密钥环 seq=%d，根锚点匹配）\n", entry.KeyID, kr.Seq)
	if resp.Yanked {
		fmt.Printf("警告：该版本已被 yank\n")
	}
	if resp.Grace != nil {
		fmt.Printf("警告：该版本处于宽限期，%s 移除\n", resp.Grace.RemoveAt)
	}
	out := map[string]any{
		"version": resp.Version, "seq": resp.Seq, "resolved_from": resp.ResolvedFrom,
		"provenance": manifest.Provenance,
	}
	urls := make([]map[string]string, 0, len(resp.Resources))
	for _, res := range manifest.Resources {
		if *platform != "" && res.Platform != *platform && res.Platform != "any" {
			continue
		}
		urls = append(urls, map[string]string{
			"name": res.Name, "platform": res.Platform, "digest": res.Digest,
			"url": strings.TrimRight(*baseURL, "/") + res.URL,
		})
	}
	out["resources"] = urls
	if len(urls) == 0 {
		return fmt.Errorf("no signed resource matches platform %q", *platform)
	}
	return printJSON(out)
}

// --- sync ---

func cmdSync(args []string) error {
	fs := flag.NewFlagSet("sync", flag.ExitOnError)
	configPath := fs.String("config", "grail.yaml", "节点配置")
	credsPath := fs.String("credentials", "credentials.json", "凭据文件")
	fs.Parse(args)

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	if cfg.Node.Role != "mirror" {
		return fmt.Errorf("sync 只用于 mirror 节点")
	}
	creds, err := config.LoadCredentials(*credsPath)
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.Node.DataDir)
	if err != nil {
		return err
	}
	nodeKey, err := signing.DecodePrivateKey(creds.NodePrivateKey)
	if err != nil {
		return fmt.Errorf("node_private_key: %w", err)
	}
	cl := client.New(cfg.Mirror.UpstreamBaseURL).WithNodeIdentity(creds.NodeID, nodeKey)
	sum, err := syncer.RunOnce(context.Background(), cfg, creds, st, cl)
	if err != nil {
		return err
	}
	return printJSON(sum)
}

// --- yank / unyank / deprecate / undeprecate ---

func cmdMaintenance(cmd string, args []string) error {
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	baseURL := fs.String("base-url", "", "Grail 原站地址")
	adminToken := fs.String("admin-token", "", "管理令牌")
	project := fs.String("project", "", "项目名")
	channel := fs.String("channel", "", "渠道")
	version := fs.String("version", "", "版本")
	reason := fs.String("reason", "", "yank 原因")
	graceSeconds := fs.Int64("grace-seconds", 0, "宽限期秒数（默认 7 天）")
	fs.Parse(args)

	if *baseURL == "" || *adminToken == "" || *project == "" || *channel == "" || *version == "" {
		return fmt.Errorf("--base-url --admin-token --project --channel --version 必填")
	}
	cl := client.New(*baseURL).WithBearer(*adminToken)
	ctx := context.Background()
	base := fmt.Sprintf("/v1/projects/%s/channels/%s/versions/%s/", *project, *channel, *version)

	switch cmd {
	case "yank":
		return cl.PostJSON(ctx, base+"yank", map[string]string{"reason": *reason}, nil)
	case "unyank":
		return cl.Delete(ctx, base+"yank")
	case "deprecate":
		return cl.PostJSON(ctx, base+"deprecate", map[string]int64{"grace_seconds": *graceSeconds}, nil)
	case "undeprecate":
		return cl.Delete(ctx, base+"deprecate")
	}
	return fmt.Errorf("unknown maintenance command %q", cmd)
}

func printJSON(v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(data))
	return nil
}
