// 面板守卫通道：aaPanel 管理的裸金属项目经 ha_service_guard 插件重启。
// 边界与 tinyvisor 通道一致——编排器不自己拉进程，只驱动一个已有的进程
// 管理器；差别在插件的强校验：重启前后都核对 exe 路径与产物 sha256，
// 面板项目记录的 project_exe 必须与本次要激活的 <root>/current/<bin> 一致，
// 否则拒绝重启（失败码见 internal/panelguard 的 Code* 常量；判定看信封
// status + data.code，退出码不作依据）。
package orchestrator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"HA-Cupbearer/internal/manifest"
	"HA-Cupbearer/internal/panelguard"
)

// guardRequestIDMax 与插件的 request_id 长度上限对齐。
const guardRequestIDMax = 128

// 插件对超时的硬约束：stop ∈ (0,60]、start ∈ (0,120]。
const (
	guardStopTimeoutMax  = 60 * time.Second
	guardStartTimeoutMax = 120 * time.Second
	guardStopTimeout     = 15 * time.Second
	guardCallOverhead    = 5 * time.Second // SIGKILL grace plus CLI startup and result serialization
)

// panelExePath 返回守卫调用的 expected_exe。面板 Go 项目的 project_exe 指向
// <root>/current/<binary>：current 是软链，版本切换后仍指向在位版本，插件
// 两侧都按 realpath 比较，因此该路径在切换前后同值。
func panelExePath(m *manifest.Manifest, eff effective) string {
	if eff.layout == LayoutFlatRuntimeDir {
		// 扁平布局：进程管理器引用的稳定可执行路径 <root>/<binary_name>。
		return filepath.Join(eff.root, filepath.Base(m.Baremetal.Install.BinaryName))
	}
	return filepath.Join(currentLink(eff.root), filepath.Base(m.Baremetal.Install.BinaryName))
}

// hashFileOnDisk 计算在位文件的 sha256。回滚路径没有 artifact.Stage 给出的
// 摘要，切链后按 current 指向的真实文件现算。
func hashFileOnDisk(path string) (string, error) {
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

// guardRequestID 为同一项目的每个重启步骤生成稳定的幂等请求号。
func guardRequestID(runID, project string) string {
	id := runID + "/" + project
	if len(id) <= guardRequestIDMax {
		return id
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(id)))
}

// guardRequest 组装一次守卫调用入参。sha256hex 为空时按磁盘上的在位产物现算。
func (o *Orchestrator) guardRequest(m *manifest.Manifest, eff effective, runID, sha256hex string) (panelguard.Request, error) {
	var req panelguard.Request
	if eff.panelProject == "" {
		return req, fmt.Errorf("project %q is not wired to the panel guard (baremetal.process.panel missing)", m.Project)
	}
	if o.guard == nil {
		return req, fmt.Errorf("panel guard client unavailable")
	}
	if m.Baremetal.Install.BinaryName == "" {
		return req, fmt.Errorf("project %q has no baremetal.install.binary_name: guard cannot locate the executable", m.Project)
	}
	exe := panelExePath(m, eff)
	if sha256hex == "" {
		sum, err := hashFileOnDisk(exe)
		if err != nil {
			return req, fmt.Errorf("hash current executable %s: %w", exe, err)
		}
		sha256hex = sum
	}

	// 健康声明可选：无 HTTP 健康面时不传 health_url，插件跳过该步骤，
	// 健康判定仍由编排器的 probeUntilHealthy 负责。
	healthURL, err := o.probeURL(m, eff.healthPort)
	if err != nil {
		healthURL = ""
	}
	hp := m.Facts.Health.HTTP
	expect := 0
	maxStartTimeout := min(guardStartTimeoutMax, o.guard.Opt().Timeout-guardStopTimeout-guardCallOverhead)
	if maxStartTimeout < time.Second {
		return req, fmt.Errorf("panel guard timeout %s leaves no time to start the service", o.guard.Opt().Timeout)
	}
	startTimeout := 20 * time.Second
	if hp != nil {
		expect = hp.ExpectStatus
		if healthURL != "" && expect == 0 {
			expect = 200
		}
		// 启动等待沿用清单的探测窗口：面板起了进程但服务尚未就绪时，
		// 插件应等到同一时限为止。
		if hp.TimeoutSeconds > 0 {
			startTimeout = max(time.Duration(hp.TimeoutSeconds)*time.Second, 5*time.Second)
		}
	}

	return panelguard.Request{
		Project:        eff.panelProject,
		ExpectedExe:    exe,
		ExpectedSha256: sha256hex,
		RequestID:      guardRequestID(runID, m.Project),
		StopTimeout:    guardStopTimeout,
		StartTimeout:   min(startTimeout, maxStartTimeout).Truncate(time.Second),
		HealthURL:      healthURL,
		HealthExpect:   expect,
		StartMode:      eff.panelStartMode,
	}, nil
}

// restartChannel 返回项目重启通道的可读名字（用于步骤与预检文案）。
func restartChannel(eff effective) string {
	if eff.panelProject != "" {
		return "panel guard " + eff.panelProject
	}
	return "tinyvisor"
}

// dryRunScriptStep 描述 dry-run 下的脚本登记步骤：面板通道由面板自身的
// 启动器负责，编排器不登记 Tinyvisor 脚本。
func dryRunScriptStep(eff effective, project string) string {
	if eff.panelProject != "" {
		return "dry-run: skipped (panel guard owns the launcher)"
	}
	return "dry-run: upsert " + project
}

// checkPanelGuard 对每种实际使用的启动模式运行守卫自检。
func (o *Orchestrator) checkPanelGuard(ctx context.Context, report *PreflightReport, startMode string) {
	if err := o.guard.Available(); err != nil {
		opt := o.guard.Opt()
		report.add(CheckResult{Name: "panel-guard", Level: LevelBlocker,
			Detail: fmt.Sprintf("guard plugin unreachable (%s / %s): %v", opt.PythonBin, opt.PluginDir, err)})
		return
	}
	if env, err := o.guard.SelfTest(ctx, startMode); err != nil {
		report.add(CheckResult{Name: "panel-guard", Level: LevelBlocker,
			Detail: fmt.Sprintf("guard self-test (%s) failed: %s", startMode, guardSelfTestDetail(env, err))})
		return
	}
	report.add(CheckResult{Name: "panel-guard", OK: true,
		Detail: fmt.Sprintf("guard self-test (%s) passed: %s", startMode, o.guard.Opt().PluginDir)})
}

func guardSelfTestDetail(env *panelguard.Envelope, err error) string {
	detail := guardFailureText(err)
	if env != nil {
		checks, _ := env.Data["checks"].([]interface{})
		for _, item := range checks {
			check, _ := item.(map[string]interface{})
			if ok, valid := check["ok"].(bool); valid && !ok {
				detail += fmt.Sprintf(", %v: %v", check["name"], check["detail"])
			}
		}
	}
	return detail
}

// checkPanelProject 逐项目核对面板侧接线：项目在位、已被守卫允许、
// project_exe 指向本次要激活的 <root>/current/<bin>。
// exe 不符是部署前可修复的配置漂移，按阻断项报。
func (o *Orchestrator) checkPanelProject(ctx context.Context, m *manifest.Manifest, eff effective, report *PreflightReport) {
	if spec, ok := o.cfg.Orchestration.PanelGuard.Provision[m.Project]; ok && report.Mode == "deploy" {
		_, err := o.guard.EnsureProject(ctx, eff.panelProject, panelExePath(m, eff), spec.Port, spec.Domains, true)
		result := CheckResult{Project: m.Project, Name: "panel-provision", OK: err == nil, Detail: "panel project desired configuration validated"}
		if err != nil {
			result.Level = LevelBlocker
			result.Detail = guardFailureText(err)
		}
		report.add(result)
		if err != nil {
			return
		}
	}
	p, err := o.guard.Lookup(ctx, eff.panelProject)
	if err != nil {
		report.add(CheckResult{Project: m.Project, Name: "panel-project", Level: LevelBlocker,
			Detail: fmt.Sprintf("guard lookup %s failed: %s", eff.panelProject, guardFailureText(err))})
		return
	}
	if p == nil {
		if _, ok := o.cfg.Orchestration.PanelGuard.Provision[m.Project]; ok && report.Mode == "deploy" {
			return
		}
		report.add(CheckResult{Project: m.Project, Name: "panel-project", Level: LevelBlocker,
			Detail: fmt.Sprintf("panel Go project %q not found (create it in the panel first)", eff.panelProject)})
		return
	}
	if !p.Allowlisted {
		report.add(CheckResult{Project: m.Project, Name: "panel-project", Level: LevelBlocker,
			Detail: fmt.Sprintf("panel project %q is not allowlisted in the guard plugin config", eff.panelProject)})
		return
	}
	if p.Status == "error" {
		report.add(CheckResult{Project: m.Project, Name: "panel-project", Level: LevelBlocker,
			Detail: fmt.Sprintf("guard cannot identify processes for panel project %q: %s (%s)", eff.panelProject, p.Message, p.Code)})
		return
	}
	want := panelExePath(m, eff)
	if filepath.Clean(p.Exe) != filepath.Clean(want) {
		report.add(CheckResult{Project: m.Project, Name: "panel-exe", Level: LevelBlocker,
			Detail: fmt.Sprintf("panel project_exe %q != %s (point the panel at the current symlink)", p.Exe, want)})
		return
	}
	report.add(CheckResult{Project: m.Project, Name: "panel-project", OK: true,
		Detail: fmt.Sprintf("%s: exe=%s status=%s", eff.panelProject, p.Exe, p.Status)})
}

// restartBaremetal 按项目的重启通道重启裸金属项目：panel 纳管的项目经守卫
// 插件强校验重启，其余经 Tinyvisor。返回供步骤记录使用的通道描述。
// sha256hex 为本次要激活的产物摘要，留空则按在位文件现算。
func (o *Orchestrator) restartBaremetal(ctx context.Context, runID string, m *manifest.Manifest, eff effective, sha256hex string) (string, error) {
	if eff.panelProject == "" {
		_, err := o.tv.RestartByName(ctx, m.Project)
		return "restart via tinyvisor", err
	}
	env, err := o.restartViaGuard(ctx, m, eff, runID, sha256hex)
	if err != nil {
		return "restart via panel guard " + eff.panelProject, err
	}
	detail := fmt.Sprintf("restart via panel guard %s", eff.panelProject)
	if pid, ok := env.IntField("new_pid"); ok && pid > 0 {
		detail += fmt.Sprintf(" (pid %d)", pid)
	}
	return detail, nil
}

// restartViaGuard 调插件做强校验重启。
func (o *Orchestrator) restartViaGuard(ctx context.Context, m *manifest.Manifest, eff effective, runID, sha256hex string) (*panelguard.Envelope, error) {
	req, err := o.guardRequest(m, eff, runID, sha256hex)
	if err != nil {
		return nil, err
	}
	return o.guard.Restart(ctx, req)
}

// guardFailureText 把插件失败翻译成一行可读文本（含失败码）。
func guardFailureText(err error) string {
	if err == nil {
		return ""
	}
	var f *panelguard.Failure
	if errors.As(err, &f) {
		return fmt.Sprintf("panel guard refused: %s (%s)", f.Code, f.Msg)
	}
	return "panel guard: " + err.Error()
}

func (o *Orchestrator) ensurePanelRunning(ctx context.Context, runID string, m *manifest.Manifest, eff effective, digest string) (string, error) {
	detail := "verify startup via panel guard " + eff.panelProject
	req, err := o.guardRequest(m, eff, runID, digest)
	if err != nil {
		return detail, err
	}
	_, err = o.guard.Ensure(ctx, req)
	return detail, err
}
