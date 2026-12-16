package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"HA-Cupbearer/internal/bootstrap"
	"HA-Cupbearer/internal/config"
	"HA-Cupbearer/internal/delivery"
	"HA-Cupbearer/internal/distribution"
	distributionconfig "HA-Cupbearer/internal/distribution/config"
	distributionserver "HA-Cupbearer/internal/distribution/server"
	"HA-Cupbearer/internal/docker"
	"HA-Cupbearer/internal/models"
	"HA-Cupbearer/internal/orchestrator"
	"HA-Cupbearer/internal/server"
	"HA-Cupbearer/internal/webuimanager"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if len(os.Args) > 1 && os.Args[1] == "distribution" {
		if err := distribution.Run(ctx, os.Args[2:]); err != nil {
			log.Fatal(err)
		}
		return
	}
	distributionConfig := flag.String("distribution-config", "", "artifact distribution node configuration")
	distributionCredentials := flag.String("distribution-credentials", "", "artifact distribution credentials")
	flag.Parse()

	cfg, err := config.Load("config.yaml")
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	var distributionDone chan error
	var distributionNode *distributionserver.Server
	distributionStatus := server.DistributionStatus{}
	enabled := *distributionConfig != ""
	if cfg.Distribution.Enabled != nil {
		enabled = *cfg.Distribution.Enabled
	}
	if enabled {
		configPath := cmp.Or(*distributionConfig, cfg.Distribution.ConfigPath, "grail.yaml")
		credsPath := cmp.Or(*distributionCredentials, cfg.Distribution.CredentialsPath, "credentials.json")
		node, err := distributionconfig.Load(configPath)
		if err != nil {
			log.Fatalf("load distribution config: %v", err)
		}
		credentials, err := distributionconfig.LoadCredentials(credsPath)
		if err != nil {
			log.Fatalf("load distribution credentials: %v", err)
		}
		distributionNode, err = distribution.NewNode(node, credentials, credsPath, configPath)
		if err != nil {
			log.Fatalf("open distribution node: %v", err)
		}
		distributionStatus = server.DistributionStatus{
			Enabled: true,
			Role:    node.Node.Role,
			Listen:  node.Node.Listen,
		}
		if node.Node.Role == "mirror" {
			upstream, _ := url.Parse(node.Mirror.UpstreamBaseURL) // Checked by Load.
			distributionStatus.UpstreamHost = upstream.Host
		}
		distributionDone = make(chan error, 1)
		go func() {
			distributionDone <- distribution.Serve(ctx, node, distributionNode)
		}()
	}

	// 凭据常载（不再以 orchestration.enabled 为前提）：初始化层的变更面
	// 同样 fail-closed 依赖 deploy_token。路径缺省回落本地数据目录。
	credsPath := cfg.Orchestration.CredentialsPath
	if credsPath == "" {
		credsPath = "./data/deploy/credentials.json"
	}
	creds, err := config.LoadCredentials(credsPath)
	if err != nil {
		log.Fatalf("load orchestration credentials: %v", err)
	}

	// 首跑闭环：凭据文件没有 deploy_token 时自动生成并落盘（0600）。
	// 令牌只经本地文件与面板服务端流转，绝不下发浏览器；日志只记指纹。
	if creds.DeployToken == "" {
		token := config.GenerateToken()
		if token == "" {
			log.Fatalf("generate deploy token: crypto/rand unavailable")
		}
		creds.DeployToken = token
		if err := config.SaveCredentials(credsPath, creds); err != nil {
			log.Fatalf("save generated deploy token: %v", err)
		}
		log.Printf("deploy token auto-generated and saved to %s (fingerprint %s)",
			credsPath, bootstrap.Fingerprint(token))
	}

	// 编排能力按配置开启；关闭时（默认）不构造编排器，
	// 服务行为与纯下发模式完全一致（零回归）。
	var orch *orchestrator.Orchestrator
	if cfg.Orchestration.Enabled {
		orch = orchestrator.New(cfg, creds)
		log.Printf("orchestration enabled: scan_roots=%v tinyvisor=%s",
			cfg.Orchestration.ScanRoots, cfg.Orchestration.Tinyvisor.URL)
	}

	// 交付版本面：编排开启时装配（未配置 delivery.upstream_base_url 时不轮询、
	// 不发现，端点返回空列表；行为与今天一致）。凭据只走凭据文件。
	var deliveries *delivery.Service
	if orch != nil {
		deliveries, err = delivery.New(delivery.Options{
			Config:      cfg.Orchestration.Delivery,
			Credentials: creds,
			Engine:      orch,
			PanelGuard:  cfg.Orchestration.PanelGuard,
		})
		if err != nil {
			log.Fatalf("load delivery config: %v", err)
		}
		deliveries.Start(ctx)
	}

	// 首次运行初始化层：独立于编排开关，全新机器开箱即用。
	// 基础设施（MySQL/Redis 容器）经 docker CLI 驱动（端点探测与编排器同规则）。
	dockerHost := cfg.Orchestration.Container.DockerHost
	if dockerHost == "" {
		dockerHost = docker.DetectHost()
	}
	boot := bootstrap.NewEngine(bootstrap.NewStore("./data/bootstrap"), bootstrap.DefaultTemplateDir, docker.NewCLI(dockerHost))

	// 运维面板自动拉起：用户不需要单独部署面板（已有一份健康的则复用）。
	webui := webuimanager.New(webuimanager.Config{
		Enabled:    cfg.WebUIEnabled(),
		BinaryPath: cfg.WebUI.BinaryPath,
		Listen:     cfg.WebUI.Listen,
		WorkDir:    cfg.WebUI.WorkDir,
	}, cupbearerSelfURL(cfg.Server.Listen), creds.DeployToken)
	webui.Start(context.Background())
	defer webui.Stop()

	router := server.NewRouter(cfg, orch, creds.DeployToken, boot, webUIAdapter{webui}, distributionStatus, distributionNode, deliveries, creds.OperatorToken)
	log.Printf("Armorial Cupbearer listening on %s", cfg.Server.Listen)

	// 优雅退出：信号到达时先停 HTTP 面，再经 defer 停受管的面板。
	srv := &http.Server{Addr: cfg.Server.Listen, Handler: router}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("run server: %v", err)
		}
	}()
	var distributionErr error
	select {
	case distributionErr = <-distributionDone:
		stop()
	case <-ctx.Done():
		if distributionDone != nil {
			distributionErr = <-distributionDone
		}
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	if distributionErr != nil {
		webui.Stop()
		log.Fatalf("distribution server: %v", distributionErr)
	}
	log.Printf("Armorial Cupbearer stopped")
}

// cupbearerSelfURL 推导面板回连本服务的地址（listen 的端口 + 回环主机）。
func cupbearerSelfURL(listen string) string {
	port := "2700"
	if _, p, err := net.SplitHostPort(listen); err == nil {
		port = p
	} else if _, err := strconv.Atoi(listen); err == nil {
		port = listen
	}
	return "http://127.0.0.1:" + port
}

// webUIAdapter 把 webuimanager.StatusView 适配成 server.WebUIStatus。
type webUIAdapter struct{ m *webuimanager.Manager }

func (a webUIAdapter) Status(ctx context.Context) server.WebUIStatus {
	v, _ := a.StatusDetail(ctx)
	return v
}

// StatusDetail 在只读视图之外一并透传结构化的面板细节消息
// （StatusView.DetailMsg，panel_* 稳定码），供 /api/v1/deploy/webui
// 的 message_code/message_params 伴生字段消费。既有字段逐字不变。
func (a webUIAdapter) StatusDetail(ctx context.Context) (server.WebUIStatus, *models.Message) {
	v := a.m.Status(ctx)
	return server.WebUIStatus{
		Mode: v.Mode, Address: v.Address, PID: v.PID,
		Healthy: v.Healthy, BinaryPath: v.BinaryPath, Detail: v.Detail,
	}, v.DetailMsg
}
