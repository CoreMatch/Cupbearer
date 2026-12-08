// Package webuimanager 负责"Cupbearer 运行时自动拉起 Cupbearer-WebUI"：
// 用户不需要单独部署面板。语义边界：
//
//   - 已有一份健康的面板在配置地址上 → 识别并复用，绝不起第二份；
//   - 否则找面板二进制，生成面板配置（Cupbearer 地址/端口/凭据全部自动推导），
//     作为受管子进程拉起并监督（有界重启、退出留痕、Cupbearer 退出时优雅停止）；
//   - 二进制找不到 → 如实报 unavailable（不致命：Cupbearer 本体照常运行，
//     容器形态里面板本来就是独立 compose 服务）。
//
// 面板配置里写入 loopback_session: true（仅 Cupbearer 自启形态）：面板绑定
// 回环且请求来自回环时免登录；部署凭据仍由面板服务端持有并转发，浏览器
// 永远接触不到（与 knowledge/0007 的凭据边界一致）。
package webuimanager

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"HA-Cupbearer/internal/models"
)

// Config 是面板监督的配置（Cupbearer config webui 段，旧名 maintenance_view
// 由 config.Load 别名映射）。
type Config struct {
	Enabled    bool   `yaml:"enabled"`
	BinaryPath string `yaml:"binary_path"` // 空 = 自动探测候选位置
	Listen     string `yaml:"listen"`      // 默认 127.0.0.1:2771
	WorkDir    string `yaml:"work_dir"`    // 默认 ./data/webui
}

const (
	DefaultListen     = "127.0.0.1:2771"
	DefaultWorkDir    = "./data/webui"
	maxPortProbe      = 10
	healthTimeout     = 3 * time.Second
	maxFastRestarts   = 5
	fastRestartWindow = 2 * time.Minute
)

// Manager 监督至多一个面板实例。
type Manager struct {
	cfg          Config
	cupbearerURL string
	deployToken  string

	mu        sync.Mutex
	mode      string // managed | reused | disabled | unavailable
	address   string
	pid       int
	detail    string
	detailMsg models.Message // detail 的稳定消息键伴生（i18n，锁内写）
	cmd       *exec.Cmd
	logFile   *os.File
	stopping  bool
	stopCh    chan struct{}
}

// New 构造监督器。cupbearerURL 是面板要回连的 Cupbearer 地址，
// deployToken 注入面板配置（服务端持有，绝不下发浏览器）。
func New(cfg Config, cupbearerURL, deployToken string) *Manager {
	if cfg.Listen == "" {
		cfg.Listen = DefaultListen
	}
	if cfg.WorkDir == "" {
		cfg.WorkDir = DefaultWorkDir
	}
	return &Manager{cfg: cfg, cupbearerURL: cupbearerURL, deployToken: deployToken, mode: "disabled"}
}

// StatusView 是只读状态视图（契约：GET /api/v1/deploy/webui）。
// Detail 保留中文原文不动（兼容扩展原则）；DetailMsg 是伴生的结构化
// 消息键（code/params/text），面板端按 code 查字典渲染，未登记回退 text。
type StatusView struct {
	Mode       string          `json:"mode"`
	Address    string          `json:"address,omitempty"`
	PID        int             `json:"pid,omitempty"`
	Healthy    *bool           `json:"healthy,omitempty"`
	BinaryPath string          `json:"binary_path,omitempty"`
	Detail     string          `json:"detail,omitempty"`
	DetailMsg  *models.Message `json:"detail_message,omitempty"`
}

// Start 执行识别/拉起流程（Cupbearer 启动时调用一次）。
func (m *Manager) Start(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.cfg.Enabled {
		m.mode = "disabled"
		m.setDetail(models.Msg("panel_disabled", "webui.enabled=false", nil))
		return
	}

	// 1. 复用探测：配置地址已有健康的面板 → 绝不起第二份。
	if probeWebUI(ctx, "http://"+m.cfg.Listen) {
		m.mode = "reused"
		m.address = m.cfg.Listen
		m.setDetail(models.Msg("panel_reused_existing", "已有健康的 Cupbearer WebUI 在运行，直接复用（不起第二份）", nil))
		log.Printf("webuimanager: reusing existing Cupbearer WebUI at %s", m.cfg.Listen)
		return
	}

	// 2. 找二进制。
	binary := m.findBinary()
	if binary == "" {
		m.mode = "unavailable"
		m.setDetail(models.Msg("panel_binary_missing", "未找到 Cupbearer WebUI 二进制：请把二进制放到 Cupbearer 同目录，"+
			"或在配置 webui.binary_path 指定路径（容器形态可忽略：面板是独立 compose 服务）", nil))
		log.Printf("webuimanager: %s", m.detail)
		return
	}

	// 3. 选端口：配置口被非面板进程占用时顺延找空闲口；顺延口上已有
	// 健康的面板同样复用（不起第二份）。
	listen, reused := m.pickListen()
	if reused {
		return
	}
	if listen == "" {
		m.mode = "unavailable"
		m.setDetail(models.Msg("panel_ports_occupied",
			fmt.Sprintf("从 %s 起 %d 个端口均被占用且都不是面板，放弃自动拉起", m.cfg.Listen, maxPortProbe),
			map[string]any{"listen": m.cfg.Listen, "probe_count": maxPortProbe}))
		log.Printf("webuimanager: %s", m.detail)
		return
	}

	// 4. 生成面板配置并拉起受管子进程。
	if err := m.writeWebUIConfig(listen); err != nil {
		m.mode = "unavailable"
		m.setDetail(models.Msg("panel_config_write_failed", "生成 Cupbearer WebUI 配置失败："+err.Error(),
			map[string]any{"error": err.Error()}))
		log.Printf("webuimanager: %s", m.detail)
		return
	}
	if err := m.spawn(binary, listen); err != nil {
		m.mode = "unavailable"
		m.setDetail(models.Msg("panel_spawn_failed", "拉起 Cupbearer WebUI 失败："+err.Error(),
			map[string]any{"error": err.Error()}))
		log.Printf("webuimanager: %s", m.detail)
		return
	}
	m.mode = "managed"
	m.address = listen
	m.setDetail(models.Msg("panel_managed", "受管子进程（配置自动生成，凭据服务端持有）", nil))
	log.Printf("webuimanager: started Cupbearer WebUI (pid %d) at %s", m.pid, listen)
	go m.supervise(binary)
}

// Stop 优雅停止受管子进程（Cupbearer 退出时调用）。
func (m *Manager) Stop() {
	m.mu.Lock()
	m.stopping = true
	cmd := m.cmd
	m.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(os.Interrupt)
	done := make(chan struct{})
	go func() { _, _ = cmd.Process.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
	}
	m.mu.Lock()
	m.closeLog()
	m.mu.Unlock()
	log.Printf("webuimanager: stopped supervised Cupbearer WebUI")
}

// Status 返回当前监督状态（含一次主动健康探测）。
func (m *Manager) Status(ctx context.Context) StatusView {
	m.mu.Lock()
	view := StatusView{Mode: m.mode, Address: m.address, PID: m.pid, Detail: m.detail, DetailMsg: m.detailMsg.Ref(), BinaryPath: m.cfg.BinaryPath}
	m.mu.Unlock()
	if view.Address != "" && (view.Mode == "managed" || view.Mode == "reused") {
		healthy := probeWebUI(ctx, "http://"+view.Address)
		view.Healthy = &healthy
	}
	return view
}

// --- 内部 ---

// setDetail 同步写入 detail 原文与结构化消息伴生（调用方需持锁）。
func (m *Manager) setDetail(msg models.Message) {
	m.detail = msg.Text
	m.detailMsg = msg
}

func (m *Manager) findBinary() string {
	if m.cfg.BinaryPath != "" {
		if isExecutable(m.cfg.BinaryPath) {
			return m.cfg.BinaryPath
		}
		return ""
	}
	exeDir, _ := os.Getwd()
	if exe, err := os.Executable(); err == nil {
		exeDir = filepath.Dir(exe)
	}
	// 新名优先；旧名候选保留（改名窗口内旧二进制仍可被拉起）。
	candidates := []string{
		filepath.Join(exeDir, "cupbearer-webui"),
		"./cupbearer-webui",
		filepath.Join(exeDir, "MaintenanceView"),
		filepath.Join(exeDir, "HA-Services-MaintenanceView"),
		filepath.Join(exeDir, "ha-services-maintenance-view"),
		"./MaintenanceView",
		"./HA-Services-MaintenanceView",
	}
	for _, c := range candidates {
		if isExecutable(c) {
			abs, _ := filepath.Abs(c)
			return abs
		}
	}
	return ""
}

func (m *Manager) pickListen() (string, bool) {
	host, portStr, err := net.SplitHostPort(m.cfg.Listen)
	if err != nil {
		host, portStr = "127.0.0.1", "2771"
	}
	base, err := strconv.Atoi(portStr)
	if err != nil {
		base = 2771
	}
	for i := 0; i < maxPortProbe; i++ {
		addr := net.JoinHostPort(host, strconv.Itoa(base+i))
		if probeWebUI(context.Background(), "http://"+addr) {
			// 顺延口上已有健康的面板：同样复用，不起第二份。
			m.mode = "reused"
			m.address = addr
			m.setDetail(models.Msg("panel_reused_port",
				fmt.Sprintf("端口 %d 已有健康的 Cupbearer WebUI，直接复用", base+i),
				map[string]any{"port": base + i}))
			return "", true
		}
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			ln.Close()
			return addr, false
		}
	}
	return "", false
}

func (m *Manager) writeWebUIConfig(listen string) error {
	if err := os.MkdirAll(m.cfg.WorkDir, 0o755); err != nil {
		return err
	}
	dist := m.findFrontendDist()
	var sb strings.Builder
	sb.WriteString("# 由 Armorial Cupbearer 自动生成——勿手工编辑。\n")
	sb.WriteString("# Cupbearer 自启面板形态：配置自动推导，凭据由面板服务端持有并转发。\n")
	sb.WriteString("version: \"1\"\n")
	sb.WriteString("server:\n")
	sb.WriteString("  listen: \"" + listen + "\"\n")
	sb.WriteString("  public_base_url: \"http://" + listen + "\"\n")
	if dist != "" {
		sb.WriteString("  frontend_dist: \"" + dist + "\"\n")
	} else {
		sb.WriteString("  frontend_dist: \"./frontend/dist\"\n")
	}
	sb.WriteString("  loopback_session: true\n")
	sb.WriteString("cupbearer:\n")
	sb.WriteString("  base_url: \"" + m.cupbearerURL + "\"\n")
	if m.deployToken != "" {
		sb.WriteString("  token: \"" + m.deployToken + "\"\n")
	}
	sb.WriteString("state:\n")
	sb.WriteString("  projects_path: \"./data/projects.json\"\n")

	path := filepath.Join(m.cfg.WorkDir, "config.yaml")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(sb.String()), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (m *Manager) findFrontendDist() string {
	binaryDir := filepath.Dir(m.cfg.BinaryPath)
	candidates := []string{
		filepath.Join(binaryDir, "frontend", "dist"),
		filepath.Join(binaryDir, "dist"),
		filepath.Join(m.cfg.WorkDir, "frontend", "dist"),
	}
	for _, c := range candidates {
		if info, err := os.Stat(filepath.Join(c, "index.html")); err == nil && !info.IsDir() {
			abs, _ := filepath.Abs(c)
			return abs
		}
	}
	return ""
}

func (m *Manager) spawn(binary, listen string) error {
	cmd := exec.Command(binary)
	cmd.Dir = m.cfg.WorkDir
	logPath := filepath.Join(m.cfg.WorkDir, "webui.log")
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	cmd.Stdout = lf
	cmd.Stderr = lf
	if err := cmd.Start(); err != nil {
		lf.Close()
		return err
	}
	m.cmd = cmd
	m.logFile = lf
	m.pid = cmd.Process.Pid

	// 等待健康（启动窗口 30s）；不健康则杀掉交给监督循环重试。
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if probeWebUI(context.Background(), "http://"+listen) {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("30 秒内未通过健康探测（日志：%s）", logPath)
}

// closeLog 关闭当前子进程日志文件（Wait 之后调用）。
func (m *Manager) closeLog() {
	if m.logFile != nil {
		m.logFile.Close()
		m.logFile = nil
	}
}

// supervise 有界重启：快速失败超过上限即放弃（响亮失败，不静默）。
func (m *Manager) supervise(binary string) {
	var fastFails []time.Time
	backoff := time.Second
	for {
		m.mu.Lock()
		if m.stopping {
			m.mu.Unlock()
			return
		}
		cmd := m.cmd
		listen := m.address
		m.mu.Unlock()

		if cmd != nil {
			_ = cmd.Wait()
			m.closeLog()
		}
		m.mu.Lock()
		if m.stopping {
			m.mu.Unlock()
			return
		}
		now := time.Now()
		fastFails = append(fastFails, now)
		cutoff := now.Add(-fastRestartWindow)
		kept := fastFails[:0]
		for _, t := range fastFails {
			if t.After(cutoff) {
				kept = append(kept, t)
			}
		}
		fastFails = kept
		if len(fastFails) > maxFastRestarts {
			m.mode = "unavailable"
			m.pid = 0
			m.setDetail(models.Msg("panel_restart_abandoned",
				fmt.Sprintf("Cupbearer WebUI 在 %s 内连续退出超过 %d 次，停止自动重启（见工作目录日志）",
					fastRestartWindow, maxFastRestarts),
				map[string]any{"window": fastRestartWindow.String(), "max_restarts": maxFastRestarts}))
			m.mu.Unlock()
			log.Printf("webuimanager: giving up on supervised Cupbearer WebUI: %s", m.detail)
			return
		}
		m.mu.Unlock()

		log.Printf("webuimanager: Cupbearer WebUI exited; restarting in %s", backoff)
		time.Sleep(backoff)
		if backoff < 30*time.Second {
			backoff *= 2
		}

		m.mu.Lock()
		if m.stopping {
			m.mu.Unlock()
			return
		}
		if err := m.spawn(binary, listen); err != nil {
			m.setDetail(models.Msg("panel_restart_failed", "重启 Cupbearer WebUI 失败："+err.Error(),
				map[string]any{"error": err.Error()}))
			log.Printf("webuimanager: restart failed: %v", err)
		} else {
			m.mode = "managed"
			m.setDetail(models.Msg("panel_managed_restarted", "受管子进程（发生过自动重启）", nil))
			backoff = time.Second
		}
		m.mu.Unlock()
	}
}

// probeWebUI 判定地址上是否有健康的面板（200 且信封 success=true）。
func probeWebUI(ctx context.Context, base string) bool {
	ctx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/healthz", nil)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return false
	}
	return strings.Contains(string(body), `"success":true`) ||
		strings.Contains(string(body), `"success": true`)
}

func isExecutable(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode()&0o111 != 0
}
