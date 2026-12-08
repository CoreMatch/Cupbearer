// 自更新通道：本服务的进程归面板守卫托管（清单声明 baremetal.process.panel，
// 见 deploy-manifest.yaml），于是"部署 ha-cupbearer"= 编排器部署自己。
// 极简语义：本进程就在被重启的
// 服务里，健康/冒烟不可能在旧进程内完成——运行记录就地收尾到"已发出重启"
// 并先落盘，再经面板守卫发出重启，旧进程随停止退出。不做重启后续跑校验、
// 不自动回滚：失败显式报红，旧产物留在 releases/，回滚 = 人工把 current
// 软链切回旧版本（或走本接口回滚，同样就地收尾）。
package orchestrator

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"HA-Cupbearer/internal/manifest"
	"HA-Cupbearer/internal/models"
)

// isSelfProject 判定被部署项目是否就是本进程：在位可执行文件与
// <root>/current/<binary> 解析软链后同一路径才算自身。同根不同二进制
// （比如把编排器的产物目录复用到别的项目）不误判。
func (o *Orchestrator) isSelfProject(m *manifest.Manifest, eff effective) bool {
	if eff.runtime != "baremetal" || m.Baremetal.Install.BinaryName == "" {
		return false
	}
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	bin := filepath.Join(currentLink(eff.root), m.Baremetal.Install.BinaryName)
	return sameRealPath(exe, bin)
}

// sameRealPath 两侧都解析软链后比较（任一侧不存在则不相等）。
func sameRealPath(a, b string) bool {
	ra, aerr := filepath.EvalSymlinks(a)
	rb, berr := filepath.EvalSymlinks(b)
	if aerr != nil || berr != nil {
		return false
	}
	return ra == rb
}

// finishSelfRestart 是部署/回滚两条流水线共用的就地收尾：把本项目结果
// 记到"已发出重启"（或失败），先落盘再经守卫通道发出重启。重启成功后
// 本进程将被守卫停止；若重启返回了而进程还在（未被追踪的旧实例），
// 主动给自己发 SIGTERM 让出端口，由守护进程按策略拉起新版本。
func (o *Orchestrator) finishSelfRestart(ctx context.Context, run *Run, m *manifest.Manifest, eff effective, res *ProjectResult, rolledBackTo string, sha string) {
	target := rolledBackTo
	if target == "" {
		target = res.ActiveVersion
	}
	res.Outcome = OutcomeRestarting
	res.Detail = fmt.Sprintf("self-update: version %s activated, restart issued — this process ends with it; "+
		"new-instance health is shown by panel/guard status after restart, rollback = switch current symlink back under releases/", target)
	res.Steps = append(res.Steps, StepRecord{Name: "restart", OK: true, Detail: "issued (self): restart via " + restartChannel(eff)})
	res.FinishedAt = time.Now()
	run.Results[m.Project] = res
	run.addNote(models.Plain(
		fmt.Sprintf("self-update run closed in place at restart (version %s): no post-restart verification from the old process", target)))
	if len(run.Order) > len(run.Results) {
		run.addNote(models.Plain("projects after self in this run were not deployed; re-run them once the new version is up"))
	}
	now := time.Now()
	run.State = "done"
	run.FinishedAt = &now
	_ = o.store.SaveRun(run)
	o.saveSelfState(run, m.Project, res)

	if _, err := o.restartBaremetal(ctx, run.ID, m, eff, sha); err != nil {
		// 重启没有发出（守卫拒绝或不可达）：旧进程仍在位，如实失败。
		res.Outcome = OutcomeFailed
		res.Detail = "self-update restart failed: " + err.Error()
		res.FinishedAt = time.Now()
		failed := time.Now()
		run.State = "failed"
		run.FinishedAt = &failed
		_ = o.store.SaveRun(run)
		o.saveSelfState(run, m.Project, res)
		return
	}

	// 走到这里通常进程已被守卫停止。兜底：若旧实例不在守卫
	// 追踪内（未经纳管直接跑起来的老进程），主动让位，避免占着端口让
	// 新版本反复起不来。SIGTERM 走 main 的优雅退出路径。
	_ = signalSelfTerm()
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
	}
	os.Exit(0)
}

// signalSelfTerm 给自己发 SIGTERM，触发 main 的优雅退出（停 HTTP 面、
// 收 MV 子进程）。仅作为守卫未追踪到旧实例时的兜底让位手段。
func signalSelfTerm() error { return syscall.Kill(os.Getpid(), syscall.SIGTERM) }

// saveSelfState 把就地收尾的项目结果同步进 state.json（dry-run 不写）。
// 尽力而为：运行记录 run 是主证据链，state 只是缓存。
func (o *Orchestrator) saveSelfState(run *Run, project string, res *ProjectResult) {
	if run.Options.DryRun {
		return
	}
	state, err := o.store.LoadState()
	if err != nil {
		return
	}
	if state.Projects == nil {
		state.Projects = map[string]*ProjectState{}
	}
	state.Projects[project] = &ProjectState{
		Outcome:       string(res.Outcome),
		ActiveVersion: res.ActiveVersion,
		Detail:        res.Detail,
		UpdatedAt:     time.Now(),
	}
	_ = o.store.SaveState(state)
}
