// 开荒交接（一次性、幂等）：CB 首次以临时进程启动完成初始化后，经
// `hasd self-host` 把自己登记到 Tinyvisor 守护（auto_start/restart_policy
// 随脚本声明），进程生命周期从此归守护；日常自更新即普通裸金属流水线
// 跑自己（见 self.go 的就地收尾）。交接之外不引入任何额外状态机。
package orchestrator

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"HA-Cupbearer/internal/manifest"
)

// SelfHandoff 把本服务登记到 Tinyvisor 并完成接管：登记脚本 → 若端口仍被
// 未纳管的临时实例占用则让其先退出 → 经 Tinyvisor 重启拉起托管实例。
// 重复执行安全：已在守护下运行（status=running 且有 pid）时只刷新脚本。
func (o *Orchestrator) SelfHandoff(ctx context.Context, m *manifest.Manifest) (string, error) {
	eff := o.effective(m)
	if eff.manager != "tinyvisor" {
		return "", fmt.Errorf("baremetal.process.manager = %q：交接要求清单声明 tinyvisor 通道", eff.manager)
	}
	if _, err := o.upsertScript(ctx, m, eff); err != nil {
		return "", fmt.Errorf("登记脚本 %s: %w", m.Project, err)
	}
	script, err := o.tv.GetByName(ctx, m.Project)
	if err != nil {
		return "", fmt.Errorf("查询脚本 %s: %w", m.Project, err)
	}
	if script.Status == "running" && script.PID > 0 {
		return fmt.Sprintf("已在 Tinyvisor 托管运行（pid %d, status %s），无需再接管", script.PID, script.Status), nil
	}
	// 端口被未纳管的临时实例占着：直接 restart 会让托管实例反复绑不上端口，
	// 先让旧实例退出（发 SIGTERM，等端口释放），超时则显式报错交给人工。
	if port := eff.healthPort; port > 0 && portBound(port) {
		if err := stopStrayInstances(m.Baremetal.Install.BinaryName, port); err != nil {
			return "", err
		}
	}
	out, err := o.tv.RestartByName(ctx, m.Project)
	if err != nil {
		return "", fmt.Errorf("重启接管: %w", err)
	}
	return fmt.Sprintf("已交接给 Tinyvisor：status=%s pid=%d", out.Status, out.PID), nil
}

// portBound 探测本机服务端口是否已有监听（127.0.0.1 即可，服务只绑环回）。
func portBound(port int) bool {
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 500*time.Millisecond)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// stopStrayInstances 结束占用端口的同名旧实例（二进制名精确匹配，排除本
// 进程；本命令是短命 CLI，正常只会命中服务端进程）。等端口释放最多 10s，
// 超时如实报错——宁可停下让人工参与，不做强杀。
func stopStrayInstances(binaryName string, port int) error {
	if binaryName == "" {
		return fmt.Errorf("端口 %d 被占用且清单未声明 binary_name，无法定位旧实例：请先手工停止临时进程再重跑", port)
	}
	out, err := exec.Command("pgrep", "-x", binaryName).Output()
	if err != nil && len(strings.Fields(string(out))) == 0 {
		return fmt.Errorf("端口 %d 被占用且 pgrep 探不到名为 %s 的进程：请人工确认占用者并停止后重跑", port, binaryName)
	}
	self := os.Getpid()
	for _, field := range strings.Fields(string(out)) {
		pid, perr := strconv.Atoi(field)
		if perr != nil || pid == self || pid == os.Getppid() {
			continue
		}
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if !portBound(port) {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("端口 %d 在 SIGTERM 后仍被占用：请人工停止临时实例后重跑 hasd self-host", port)
}
