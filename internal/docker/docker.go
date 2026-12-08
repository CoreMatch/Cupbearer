// Package docker 是容器运行时的最小驱动层：shell 出 docker CLI，
// 不引入 SDK 依赖。CLI 天然尊重 DOCKER_HOST 与当前 context，
// rootless（用户单元 socket）与特权守护进程之间切换零成本。
// 测试注入 fake 驱动，不依赖真实 daemon。
package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"HA-Cupbearer/internal/models"
)

// UserError 是携带结构化用户可见文案的容器层错误（i18n 兼容扩展）：
// Error() 与既有输出逐字一致（Text 已代入原因），Message 供运行记录
// 伴生字段按 code 查字典，Unwrap 保留底层错误链（errors.Is 语义不变）。
type UserError struct {
	Message models.Message
	Err     error
}

func (e *UserError) Error() string { return e.Message.Text }
func (e *UserError) Unwrap() error { return e.Err }

// AsUserError 沿错误链提取结构化容器层错误；不存在返回 nil。
func AsUserError(err error) *UserError {
	var ue *UserError
	if errors.As(err, &ue) {
		return ue
	}
	return nil
}

// ErrNotFound 表示容器/镜像不存在。
var ErrNotFound = errors.New("docker: not found")

// LabelProject 是托管容器的项目标签键（孤儿识别依据）。
const LabelProject = "ha-cupbearer.project"

// LabelManagedBy 标记"归本编排器管"的容器。
const LabelManagedBy = "ha-cupbearer.managed-by"

// PortMapping 是一条端口发布：宿主口（可绑指定地址）→ 容器口。
type PortMapping struct {
	HostIP        string // 空 = 默认地址；loopback 声明传 127.0.0.1
	HostPort      int
	ContainerPort int
}

// VolumeMount 是一条卷挂载。
type VolumeMount struct {
	Host      string
	Container string
}

// CreateOptions 是容器创建参数（单项目单实例，名字即项目名）。
type CreateOptions struct {
	Name          string
	Image         string
	Publish       []PortMapping
	Volumes       []VolumeMount
	RestartPolicy string // 如 unless-stopped
	Labels        map[string]string
	WorkDir       string
}

// ContainerState 是一次 inspect 的关键字段。
type ContainerState struct {
	ID      string
	Name    string
	Image   string // 创建时使用的镜像引用（标签）
	ImageID string // 镜像内容摘要（sha256:...），回滚对照证据
	State   string // created | running | exited | ...
	Running bool
}

// Driver 是编排器需要的容器运行时操作面。
type Driver interface {
	// Info 验证 daemon 可达与当前用户权限。
	Info(ctx context.Context) error
	ImageExists(ctx context.Context, ref string) (bool, error)
	// ImageID 返回镜像内容摘要；本地构建/加载的镜像没有 RepoDigests，
	// 用 .Id 作为版本对照的证据。
	ImageID(ctx context.Context, ref string) (string, error)
	Build(ctx context.Context, tag, contextDir, dockerfile string) error
	// LoadAndTag 装载 docker-save 压缩包并打成目标标签。
	LoadAndTag(ctx context.Context, tarball, tag string) error
	// Pull 从 registry 拉取镜像（ref 支持 repo@sha256:... 与 repo:tag）。
	// 鉴权完全沿用宿主 docker 登录态，本层不持有、不注入任何凭据。
	Pull(ctx context.Context, ref string) error
	// RepoDigests 返回镜像所属的 registry 摘要列表（对照清单声明的证据）。
	RepoDigests(ctx context.Context, ref string) ([]string, error)
	// Tag 给镜像打新标签（按 digest 拉取后打编排标签用）。
	Tag(ctx context.Context, src, dst string) error
	Create(ctx context.Context, opts CreateOptions) (string, error)
	Start(ctx context.Context, name string) error
	// Remove 强制删除（含停止）；容器不存在视为成功（幂等）。
	Remove(ctx context.Context, name string) error
	// Inspect 查询容器；不存在返回 ErrNotFound。
	Inspect(ctx context.Context, name string) (*ContainerState, error)
	// ListManaged 列出带本编排器托管标签的全部容器（孤儿识别依据）。
	ListManaged(ctx context.Context) ([]ManagedContainer, error)
	// ImageTags 列出某仓库名下的全部标签（prune 依据）。
	ImageTags(ctx context.Context, repo string) ([]string, error)
	// RemoveImage 删除镜像标签；被占用时返回错误由调用方记录。
	RemoveImage(ctx context.Context, ref string) error
	// ComposeUp 以给定 compose 文件序列执行 `docker compose up -d`，
	// 返回合并输出。一键触发容器编排的执行动作：整套生命周期由
	// compose 承担，调用方只触发与回报结果。
	ComposeUp(ctx context.Context, files []string) (string, error)
	// ComposePs 返回同一文件序列下的 `docker compose ps` 输出（状态快照）。
	ComposePs(ctx context.Context, files []string) (string, error)
	// ComposeServices 返回 compose 文件序列声明的服务名列表
	//（`docker compose config --services`）。服务发现以 compose 自身为
	// 权威，不在编排器侧重新解析 compose YAML（锚点/别名/插值等边界）。
	ComposeServices(ctx context.Context, files []string) ([]string, error)
	// NetworkExists 判定具名网络是否存在（一键触发按存在性决定是否把
	// 主栈挂入共享基础设施网络 ha-infra）。
	NetworkExists(ctx context.Context, name string) (bool, error)
}

// CLI 经 docker 命令行实现的 Driver。
type CLI struct {
	// host 为 docker 端点（如 unix:///run/user/1000/docker.sock）；
	// 空串表示沿用环境（DOCKER_HOST / CLI context）。
	host string
}

// NewCLI 构造 CLI 驱动。
func NewCLI(host string) *CLI { return &CLI{host: host} }

// DetectHost 按序探测 docker 端点，供配置缺省时使用：
// 环境变量 DOCKER_HOST → $XDG_RUNTIME_DIR/docker.sock（rootless 用户单元）
// → /var/run/docker.sock。不写死任何具体路径。
func DetectHost() string {
	if v := os.Getenv("DOCKER_HOST"); v != "" {
		return v
	}
	if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" {
		p := filepath.Join(xdg, "docker.sock")
		if _, err := os.Stat(p); err == nil {
			return "unix://" + p
		}
	}
	return "unix:///var/run/docker.sock"
}

func (c *CLI) cmd(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "docker", args...)
	env := os.Environ()
	if c.host != "" {
		env = append(env, "DOCKER_HOST="+c.host)
	}
	cmd.Env = env
	return cmd
}

func (c *CLI) run(ctx context.Context, args ...string) (string, error) {
	return c.runEnv(ctx, nil, args...)
}

// runEnv 在继承环境的基础上追加变量后执行 docker 命令。
func (c *CLI) runEnv(ctx context.Context, extraEnv []string, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := c.cmd(ctx, args...)
	cmd.Env = append(cmd.Env, extraEnv...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if strings.Contains(msg, "No such object") || strings.Contains(msg, "No such image") ||
			strings.Contains(msg, "No such container") || strings.Contains(msg, "No such network") ||
			strings.Contains(msg, "could not be found") {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("docker %s: %v: %s", strings.Join(args, " "), err, msg)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func (c *CLI) Info(ctx context.Context) error {
	out, err := c.run(ctx, "info", "--format", "{{.ServerVersion}}")
	if err != nil {
		return err
	}
	if out == "" {
		return errors.New("docker info returned no server version")
	}
	return nil
}

func (c *CLI) ImageExists(ctx context.Context, ref string) (bool, error) {
	_, err := c.run(ctx, "image", "inspect", ref)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (c *CLI) ImageID(ctx context.Context, ref string) (string, error) {
	return c.run(ctx, "image", "inspect", "--format", "{{.Id}}", ref)
}

// Build 构建镜像并打标签。
//
// 可复现构建是回滚钉死 digest 的前提：同输入必须产出同摘要。实测定位
// （docker 29 / buildx 0.37）：层内容与 Created 字段本身确定，唯一的
// 非确定性来源是 BuildKit 默认附带的 provenance/attestation 清单——
// 其中携带构建时间戳，每次构建都不同。因此：
//   - --provenance=false / --sbom=false：不附带 attestation 清单；
//   - SOURCE_DATE_EPOCH=0：钳制层内文件时间戳与镜像 Created，
//     输入文件只是 mtime 变化（如二进制重新编译）时摘要也不变。
//
// 仍不可复现的边界（如实记录）：基础镜像标签漂移（FROM 指向的标签被
// 上游重推时内容变化）与构建上下文内容本身的真实变化不在固定之列——
// 那属于"输入变了"，不是构建不确定。
// 要求 BuildKit 构建器（docker ≥ 23 默认；legacy builder 不支持这些标志）。
func (c *CLI) Build(ctx context.Context, tag, contextDir, dockerfile string) error {
	args := []string{"build", "-t", tag, "--provenance=false", "--sbom=false"}
	if dockerfile != "" {
		args = append(args, "-f", filepath.Join(contextDir, dockerfile))
	}
	args = append(args, contextDir)
	_, err := c.runEnv(ctx, []string{"SOURCE_DATE_EPOCH=0"}, args...)
	return err
}

func (c *CLI) LoadAndTag(ctx context.Context, tarball, tag string) error {
	out, err := c.run(ctx, "load", "-i", tarball)
	if err != nil {
		return err
	}
	// 输出形如 "Loaded image: repo:tag"（可能多行，取第一个）。
	var loaded string
	for _, line := range strings.Split(out, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "Loaded image: "); ok {
			loaded = rest
			break
		}
	}
	if loaded == "" {
		return fmt.Errorf("docker load: no loaded image reported in output: %s", out)
	}
	if loaded == tag {
		return nil
	}
	_, err = c.run(ctx, "tag", loaded, tag)
	return err
}

// Pull 从 registry 拉取镜像。鉴权完全沿用宿主 docker 的登录态
// （~/.docker/config.json 或其配置的 credential helper；rootless 下即
// 编排器运行用户自己的登录）——本层不持有、不注入、不写死任何凭据。
// 失败按原因分类给出可读错误：认证失败/无权限/引用不存在/限流/网络，
// 各是各的问题，绝不吞成一句 "pull failed"。
func (c *CLI) Pull(ctx context.Context, ref string) error {
	if _, err := c.run(ctx, "pull", ref); err != nil {
		return ClassifyPullError(ref, err)
	}
	return nil
}

// ClassifyPullError 把 registry 返回的原始错误映射为可读原因。
// 导出供测试与上层报告复用。
//
// i18n 兼容扩展：错误文本逐字不变；返回 *UserError 携带 docker_pull_*
// 字典键与参数（ref/cause），经运行记录步骤的伴生字段下发。
func ClassifyPullError(ref string, err error) error {
	if err == nil {
		return nil
	}
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "unauthorized") || strings.Contains(lower, "authentication required"):
		return userPullErr("docker_pull_unauthorized", "registry 认证失败（401）：拉取 %s 需要先 docker login，或登录态已过期: %v", ref, err)
	case strings.Contains(lower, "pull access denied") ||
		strings.Contains(lower, "requested access to the resource is denied") ||
		strings.Contains(lower, "forbidden"):
		return userPullErr("docker_pull_forbidden", "没有权限拉取 %s（403）：命名空间或仓库不对当前账号开放: %v", ref, err)
	case strings.Contains(lower, "manifest unknown") || strings.Contains(lower, "not found"):
		return userPullErr("docker_pull_not_found", "registry 中不存在 %s（404）：repo/tag/digest 有一个不对: %v", ref, err)
	case strings.Contains(lower, "toomanyrequests") || strings.Contains(lower, "rate limit"):
		return userPullErr("docker_pull_rate_limited", "registry 限流（429）：拉取 %s 被拒，稍后重试或改用已认证身份: %v", ref, err)
	}
	return userPullErr("docker_pull_failed", "拉取 %s 失败: %v", ref, err)
}

// userPullErr 构造保持原文文本的结构化拉取错误（%w 渲染等价 %v）。
func userPullErr(code, format, ref string, cause error) *UserError {
	text := fmt.Sprintf(format, ref, cause)
	return &UserError{
		Message: models.Msg(code, text, map[string]any{"ref": ref, "cause": cause.Error()}),
		Err:     cause,
	}
}

// RepoDigests 返回镜像所属的 registry 摘要列表（repo@sha256:... 形态）。
// 本地构建/加载的镜像没有 registry 摘要，返回空列表而非错误。
func (c *CLI) RepoDigests(ctx context.Context, ref string) ([]string, error) {
	out, err := c.run(ctx, "image", "inspect", "--format", "{{range .RepoDigests}}{{println .}}{{end}}", ref)
	if err != nil {
		return nil, err
	}
	var digests []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			digests = append(digests, line)
		}
	}
	return digests, nil
}

// Tag 给镜像打新标签。
func (c *CLI) Tag(ctx context.Context, src, dst string) error {
	_, err := c.run(ctx, "tag", src, dst)
	return err
}

func (c *CLI) Create(ctx context.Context, opts CreateOptions) (string, error) {
	args := []string{"create", "--name", opts.Name}
	for _, p := range opts.Publish {
		spec := fmt.Sprintf("%d:%d", p.HostPort, p.ContainerPort)
		if p.HostIP != "" {
			spec = fmt.Sprintf("%s:%s", p.HostIP, spec)
		}
		args = append(args, "--publish", spec)
	}
	for _, v := range opts.Volumes {
		args = append(args, "--volume", fmt.Sprintf("%s:%s", v.Host, v.Container))
	}
	if opts.RestartPolicy != "" {
		args = append(args, "--restart", opts.RestartPolicy)
	}
	for k, v := range opts.Labels {
		args = append(args, "--label", fmt.Sprintf("%s=%s", k, v))
	}
	if opts.WorkDir != "" {
		args = append(args, "--workdir", opts.WorkDir)
	}
	args = append(args, opts.Image)
	return c.run(ctx, args...)
}

func (c *CLI) Start(ctx context.Context, name string) error {
	_, err := c.run(ctx, "start", name)
	return err
}

func (c *CLI) Remove(ctx context.Context, name string) error {
	_, err := c.run(ctx, "rm", "-f", name)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

func (c *CLI) Inspect(ctx context.Context, name string) (*ContainerState, error) {
	// 必须用 container inspect 消歧：项目名同时是镜像仓库名，
	// 裸 `docker inspect` 在同名镜像存在时会返回镜像 JSON（无 .State）。
	// 注意 inspect JSON 里运行状态字段是 .State.Status（不是 .State.State）。
	const tmpl = "{{.Id}}\n{{.Name}}\n{{.Config.Image}}\n{{.Image}}\n{{.State.Status}}\n{{.State.Running}}"
	out, err := c.run(ctx, "container", "inspect", "--format", tmpl, name)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(out, "\n")
	if len(lines) < 6 {
		return nil, fmt.Errorf("docker inspect: unexpected output for %s", name)
	}
	return &ContainerState{
		ID:      lines[0],
		Name:    strings.TrimPrefix(lines[1], "/"),
		Image:   lines[2],
		ImageID: lines[3],
		State:   lines[4],
		Running: lines[5] == "true",
	}, nil
}

// ManagedContainer 是一个托管容器的最小标识。
type ManagedContainer struct {
	Name    string
	Project string
}

// ComposeContainerRef 是一个在跑的 compose 容器的最小标识（凭据预填的
// 历史发现用：compose working_dir 标签指向本工具历史实例的落点）。
type ComposeContainerRef struct {
	Name       string
	Project    string
	WorkingDir string
}

// ListComposeContainers 列出带 compose 项目标签的在跑容器
// （名字、项目名、compose 工作目录）。
func (c *CLI) ListComposeContainers(ctx context.Context) ([]ComposeContainerRef, error) {
	out, err := c.run(ctx, "ps", "--filter", "label=com.docker.compose.project",
		"--format", "{{.Names}}\t{{.Label \"com.docker.compose.project\"}}\t{{.Label \"com.docker.compose.project.working_dir\"}}")
	if err != nil {
		return nil, err
	}
	var list []ComposeContainerRef
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		ref := ComposeContainerRef{Name: parts[0]}
		if len(parts) > 1 {
			ref.Project = parts[1]
		}
		if len(parts) > 2 {
			ref.WorkingDir = parts[2]
		}
		list = append(list, ref)
	}
	return list, nil
}

// ContainerEnv 读取容器配置的环境变量（KEY=VALUE）。只读，绝不改动容器；
// 供凭据预填层从受管容器环境找回本工具生成的凭据（仅验证通过者回显）。
func (c *CLI) ContainerEnv(ctx context.Context, name string) (map[string]string, error) {
	out, err := c.run(ctx, "container", "inspect", "--format",
		"{{range .Config.Env}}{{println .}}{{end}}", name)
	if err != nil {
		return nil, err
	}
	env := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		key, val, ok := strings.Cut(line, "=")
		if !ok || key == "" {
			continue
		}
		env[key] = val
	}
	return env, nil
}

func (c *CLI) ListManaged(ctx context.Context) ([]ManagedContainer, error) {
	out, err := c.run(ctx, "ps", "-a", "--filter", "label="+LabelManagedBy,
		"--format", "{{.Names}}|{{.Label \""+LabelProject+"\"}}")
	if err != nil {
		return nil, err
	}
	var list []ManagedContainer
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		name, project, _ := strings.Cut(line, "|")
		list = append(list, ManagedContainer{Name: name, Project: project})
	}
	return list, nil
}

func (c *CLI) ImageTags(ctx context.Context, repo string) ([]string, error) {
	out, err := c.run(ctx, "images", repo, "--format", "{{.Tag}}")
	if err != nil {
		return nil, err
	}
	if out == "" {
		return nil, nil
	}
	var tags []string
	for _, t := range strings.Split(out, "\n") {
		if t != "" && t != "<none>" {
			tags = append(tags, t)
		}
	}
	return tags, nil
}

func (c *CLI) RemoveImage(ctx context.Context, ref string) error {
	_, err := c.run(ctx, "rmi", ref)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// composeArgs 组装 compose 子命令的公共参数（-f 序列保持调用方顺序，
// 后面的文件覆盖前面的，override 必须排在模板之后）。
func (c *CLI) composeArgs(files []string, sub ...string) []string {
	args := []string{"compose"}
	for _, f := range files {
		args = append(args, "-f", f)
	}
	return append(args, sub...)
}

// ComposeUp 执行 `docker compose -f ... up -d` 并返回合并输出
// （stderr 常含进度信息，出错时一并给出以便如实回报）。
func (c *CLI) ComposeUp(ctx context.Context, files []string) (string, error) {
	return c.ComposeUpEnv(ctx, files, nil)
}

// ComposeUpEnv 同 ComposeUp，另附加环境变量（compose 插值可见，
// 用于注入不入库的凭据，如基础设施容器的 root 口令）。
func (c *CLI) ComposeUpEnv(ctx context.Context, files []string, extraEnv []string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := c.cmd(ctx, c.composeArgs(files, "up", "-d")...)
	cmd.Env = append(cmd.Env, extraEnv...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	out := strings.TrimSpace(stdout.String())
	if errOut := strings.TrimSpace(stderr.String()); errOut != "" {
		if out != "" {
			out += "\n"
		}
		out += errOut
	}
	if err != nil {
		return out, fmt.Errorf("docker compose up: %v", err)
	}
	return out, nil
}

// NetworkExists 判定具名网络是否存在（触发器按存在性决定是否挂网）。
func (c *CLI) NetworkExists(ctx context.Context, name string) (bool, error) {
	_, err := c.run(ctx, "network", "inspect", name)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// ComposePs 返回 `docker compose -f ... ps` 的状态快照文本。
func (c *CLI) ComposePs(ctx context.Context, files []string) (string, error) {
	return c.run(ctx, c.composeArgs(files, "ps")...)
}

// ComposeServices 返回 compose 声明的服务名（每行一个）。以 compose
// 自身为权威：锚点/别名、变量插值、include 等边界全部由它处理。
func (c *CLI) ComposeServices(ctx context.Context, files []string) ([]string, error) {
	out, err := c.run(ctx, c.composeArgs(files, "config", "--services")...)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			names = append(names, line)
		}
	}
	return names, nil
}
