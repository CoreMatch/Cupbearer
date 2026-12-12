// Package panelguard 是 Cupbearer 调用面板侧 ha_service_guard 插件的客户端。
//
// 语义要点：
//   - 编排器绝不自己停进程：manager=aapanel 的项目一律经插件的强校验
//     restart/ensure（PID 归属 + /proc/<pid>/exe realpath + sha256 + 端口）；
//   - 调用形态是本机 exec（插件装在面板 root 进程目录里，编排器同机运行）；
//     插件的 HTTP 模式默认关闭，本包不走 HTTP；
//   - 插件把终态失败也写成 JSON 信封并以退出码 2 结束：退出码不是判据，
//     信封里的 status/code 才是。stdout 解不出信封才算调用层面失败。
package panelguard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// 插件安装位的默认值（面板机上的实际落点）。
const (
	DefaultPythonBin = "/www/server/panel/pyenv/bin/python"
	DefaultPluginDir = "/www/server/panel/plugin/ha_service_guard"
	cliName          = "cli.py"
)

// 插件失败码（core/errors.py）：编排器按语义分支，不靠文案匹配。
const (
	CodeOK             = "ok"
	CodeAlreadyCurrent = "already_current"
	CodeNotFound       = "not_found"
	CodePidAmbiguous   = "pid_ambiguous"
	CodePidMismatch    = "pid_mismatch"
	CodeStopTimeout    = "stop_timeout"
	CodeStartFailed    = "start_failed"
	CodeExeMismatch    = "exe_mismatch"
	CodeHashMismatch   = "hash_mismatch"
	CodePortNotOwned   = "port_not_owned"
	CodeHealthFailed   = "health_failed"
	CodeLocked         = "locked"
	CodeIncompatible   = "incompatible"
	CodeInvalidRequest = "invalid_request"
)

// ErrUnavailable 表示插件文件不在位（未安装或路径配错）。
var ErrUnavailable = errors.New("panelguard: ha_service_guard plugin not available")

// Failure 是插件给出的终态失败。Data 仍可用：失败信封里带着
// old_pids/old_exe_path/old_sha256，回滚要靠这些事实而不是猜。
type Failure struct {
	Code string
	Msg  string
	Data map[string]interface{}
}

func (f *Failure) Error() string {
	if f.Msg == "" {
		return "panelguard: " + f.Code
	}
	return fmt.Sprintf("panelguard: %s (%s)", f.Code, f.Msg)
}

// IsCode 报告 err 是否为指定插件失败码。
func IsCode(err error, code string) bool {
	var f *Failure
	return errors.As(err, &f) && f.Code == code
}

// Options 描述如何调到插件。
type Options struct {
	PythonBin  string
	PluginDir  string
	ConfigPath string
	StartMode  string // panel（默认，复用面板启动器）| native
	Timeout    time.Duration
}

func (o *Options) applyDefaults() {
	if o.PythonBin == "" {
		o.PythonBin = DefaultPythonBin
	}
	if o.PluginDir == "" {
		o.PluginDir = DefaultPluginDir
	}
	if o.ConfigPath == "" {
		o.ConfigPath = filepath.Join(o.PluginDir, "config.json")
	}
	if o.StartMode == "" {
		o.StartMode = "panel"
	}
	if o.Timeout <= 0 {
		o.Timeout = 120 * time.Second
	}
}

// Envelope 是插件的输出信封 {status, msg, data}。
type Envelope struct {
	Status bool                   `json:"status"`
	Msg    string                 `json:"msg"`
	Data   map[string]interface{} `json:"data"`
}

// Code 取插件的失败/结论码；成功且未带 code 时按 ok 处理。
func (e *Envelope) Code() string {
	if v, ok := e.Data["code"].(string); ok && v != "" {
		return v
	}
	if e.Status {
		return CodeOK
	}
	return ""
}

// IntField 读信封里的整型字段（缺失/类型不符返回 false）。
func (e *Envelope) IntField(name string) (int, bool) {
	switch v := e.Data[name].(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	case string:
		n, err := strconv.Atoi(v)
		return n, err == nil
	}
	return 0, false
}

// StrField 读信封里的字符串字段。
func (e *Envelope) StrField(name string) (string, bool) {
	v, ok := e.Data[name].(string)
	return v, ok && v != ""
}

// Request 是一次 restart/ensure/dry-run 的入参。
type Request struct {
	Project        string // 面板里的 Go 项目名（不必然等于清单 project）
	ExpectedExe    string
	ExpectedSha256 string
	RequestID      string
	StopTimeout    time.Duration
	StartTimeout   time.Duration
	HealthURL      string
	HealthExpect   int
	StartMode      string
}

func (r *Request) args(defaultStartMode string) []string {
	args := []string{
		"--project", r.Project,
		"--expected-exe", r.ExpectedExe,
		"--expected-sha256", r.ExpectedSha256,
	}
	if r.RequestID != "" {
		args = append(args, "--request-id", r.RequestID)
	}
	if r.StopTimeout > 0 {
		args = append(args, "--stop-timeout", strconv.Itoa(int(r.StopTimeout.Seconds())))
	}
	if r.StartTimeout > 0 {
		args = append(args, "--start-timeout", strconv.Itoa(int(r.StartTimeout.Seconds())))
	}
	if r.HealthURL != "" {
		args = append(args, "--health-url", r.HealthURL)
		if r.HealthExpect > 0 {
			args = append(args, "--health-status", strconv.Itoa(r.HealthExpect))
		}
	}
	mode := r.StartMode
	if mode == "" {
		mode = defaultStartMode
	}
	if mode != "" {
		args = append(args, "--start-mode", mode)
	}
	return args
}

// PanelProject 是 list-projects 返回的面板 Go 项目视图。
type PanelProject struct {
	Name         string `json:"name"`
	Allowlisted  bool   `json:"allowlisted"`
	Exe          string `json:"exe"`
	Port         int    `json:"port"`
	PidFile      string `json:"pid_file"`
	Status       string `json:"status"`
	PidFileState string `json:"pid_file_state"`
	Code         string `json:"code"`
	Message      string `json:"message"`
}

// Runner 抽象一次进程执行，供测试注入桩（不依赖真实面板 Python 环境）。
type Runner func(ctx context.Context, name string, args ...string) (stdout []byte, stderr []byte, err error)

// Client 通过本机 exec 调插件 CLI。
type Client struct {
	opt Options
	// run 是执行注入点，测试用桩替换（不依赖真实面板 Python 环境）。
	run Runner
}

func New(opt Options) *Client {
	opt.applyDefaults()
	return &Client{opt: opt, run: defaultRun}
}

// NewWithRunner 用注入的执行函数建客户端（测试与特殊调用通道使用）。
// run 为 nil 时退回默认的本机 exec。
func NewWithRunner(opt Options, run Runner) *Client {
	c := New(opt)
	if run != nil {
		c.run = run
	}
	return c
}

// Opt 暴露生效配置（默认值已补齐），供预检报告具体路径。
func (c *Client) Opt() Options { return c.opt }

func defaultRun(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

// Available 检查解释器与 cli.py 在位；不在位即 ErrUnavailable。
func (c *Client) Available() error {
	if _, err := os.Stat(c.opt.PythonBin); err != nil {
		return fmt.Errorf("%w: panel python %s: %v", ErrUnavailable, c.opt.PythonBin, err)
	}
	cli := filepath.Join(c.opt.PluginDir, cliName)
	if _, err := os.Stat(cli); err != nil {
		return fmt.Errorf("%w: %s: %v", ErrUnavailable, cli, err)
	}
	return nil
}

// call 执行一次插件调用并解出信封。退出码只用于区分"根本没跑起来"：
// 插件的终态失败也是非零退出，但 stdout 有可信信封，按信封判。
func (c *Client) call(ctx context.Context, sub string, args ...string) (*Envelope, error) {
	if err := c.Available(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, c.opt.Timeout)
	defer cancel()

	full := append([]string{filepath.Join(c.opt.PluginDir, cliName), "--config", c.opt.ConfigPath, sub}, args...)
	stdout, stderr, runErr := c.run(ctx, c.opt.PythonBin, full...)

	var env Envelope
	if err := json.Unmarshal(bytes.TrimSpace(stdout), &env); err != nil {
		detail := strings.TrimSpace(string(stderr))
		if detail == "" {
			detail = strings.TrimSpace(string(stdout))
		}
		if detail == "" && runErr != nil {
			detail = runErr.Error()
		}
		return nil, fmt.Errorf("panelguard: %s produced no JSON envelope: %s", sub, detail)
	}
	if !env.Status {
		return &env, &Failure{Code: env.Code(), Msg: env.Msg, Data: env.Data}
	}
	return &env, nil
}

// Ping 只读探活：插件与面板环境是否可用。
func (c *Client) Ping(ctx context.Context) (*Envelope, error) { return c.call(ctx, "ping") }

// SelfTest 跑插件自检（配置、目录、/proc、面板项目读取、启动器）。
func (c *Client) SelfTest(ctx context.Context, startMode string) (*Envelope, error) {
	if startMode == "" {
		startMode = c.opt.StartMode
	}
	return c.call(ctx, "self-test", "--start-mode", startMode)
}

// ListProjects 列出面板 Go 项目及其进程状态（含 allowlist 归属）。
func (c *Client) ListProjects(ctx context.Context) ([]PanelProject, error) {
	env, err := c.call(ctx, "list-projects", "--start-mode", c.opt.StartMode)
	if err != nil {
		return nil, err
	}
	raw, _ := json.Marshal(env.Data["projects"])
	var out []PanelProject
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("panelguard: decode list-projects: %w", err)
	}
	return out, nil
}

// Lookup 按名取面板项目（不在面板里返回 nil, nil）。
func (c *Client) Lookup(ctx context.Context, name string) (*PanelProject, error) {
	list, err := c.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].Name == name {
			return &list[i], nil
		}
	}
	return nil, nil
}

// DryRun 只读预检：不停止、不启动，返回真实 PID/exe/hash/端口。
func (c *Client) DryRun(ctx context.Context, req Request) (*Envelope, error) {
	return c.call(ctx, "dry-run", req.args(c.opt.StartMode)...)
}

// Ensure 幂等确保目标在运行：已在位即 already_current，不产生重启。
func (c *Client) Ensure(ctx context.Context, req Request) (*Envelope, error) {
	return c.call(ctx, "ensure", req.args(c.opt.StartMode)...)
}

// Restart 强校验重启（必停必起）。
func (c *Client) Restart(ctx context.Context, req Request) (*Envelope, error) {
	return c.call(ctx, "restart", req.args(c.opt.StartMode)...)
}

// EnsureProject registers a native Go project or checks its existing configuration.
func (c *Client) EnsureProject(ctx context.Context, name, executable string, port int, domains []string, dryRun bool) (*Envelope, error) {
	args := []string{"--project", name, "--expected-exe", executable, "--port", strconv.Itoa(port)}
	for _, domain := range domains {
		args = append(args, "--domain", domain)
	}
	if dryRun {
		args = append(args, "--dry-run")
	}
	return c.call(ctx, "ensure-project", args...)
}

// RemoveProject stops and removes a Cupbearer-owned panel project.
func (c *Client) RemoveProject(ctx context.Context, name, executable string, panelID int) (*Envelope, error) {
	return c.call(ctx, "remove-project", "--project", name, "--expected-exe", executable, "--panel-id", strconv.Itoa(panelID))
}
