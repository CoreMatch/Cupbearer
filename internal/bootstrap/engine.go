package bootstrap

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"HA-Cupbearer/internal/models"
)

// 步骤名（运行记录与计划共用，顺序即执行序）。
// infra 在最前：它产出的管理口凭据/连接事实是建库与配置渲染的前提。
const (
	StepInfra     = "infra"
	StepSecrets   = "secrets"
	StepDatabases = "databases"
	StepKeys      = "signing-keys"
	StepEnvFile   = "env-file"
	StepRender    = "render-configs"
)

var stepOrder = []string{StepInfra, StepSecrets, StepDatabases, StepKeys, StepEnvFile, StepRender}

// PlanItem 是计划里的一行（向导预览用）。机密值只以指纹出现。
// Detail/Target 保留中文原文（兼容）；DetailCode/DetailParams 与
// TargetCode/TargetParams 是 i18n 伴生字段（Target 多数是地址/键名等
// 非译文，只有占位标签才有码）。
type PlanItem struct {
	Step         string         `json:"step"`
	Action       string         `json:"action"` // generate | reuse | write | merge | skip-exists | warn-drift | execute | blocker
	Target       string         `json:"target"`
	TargetCode   string         `json:"target_code,omitempty"`
	TargetParams map[string]any `json:"target_params,omitempty"`
	Detail       string         `json:"detail"`
	DetailCode   string         `json:"detail_code,omitempty"`
	DetailParams map[string]any `json:"detail_params,omitempty"`
}

// piErr / piMsg 构造带 i18n 结构化结论的计划行。
func piMsg(step, action, target string, msg models.Message) PlanItem {
	return PlanItem{Step: step, Action: action, Target: target,
		Detail: msg.Text, DetailCode: msg.Code, DetailParams: msg.Params}
}

func piErr(step, action, target string, err error) PlanItem {
	return piMsg(step, action, target, ErrorMsg(err))
}

// PlanReport 是一次 dry-run 的完整计划。
type PlanReport struct {
	Items   []PlanItem        `json:"items"`
	Secrets map[string]string `json:"secrets"` // 键名 -> 指纹（已存在的）或 "(will-generate)"
}

// Engine 是初始化层执行器。
type Engine struct {
	store       *Store
	templateDir string
	dk          InfraDocker // 基础设施容器操作面（nil = 不允许拉起容器）
	infraFile   string      // 基础设施 compose 文件（默认 deploy/infra.yml）

	mu      sync.Mutex
	current *Run
}

// NewEngine 以 store 为状态根、templateDir 为模板目录（默认 deploy/config）。
// dk 为 nil 时基础设施只接管不拉起。
func NewEngine(store *Store, templateDir string, dk InfraDocker) *Engine {
	if templateDir == "" {
		templateDir = DefaultTemplateDir
	}
	return &Engine{store: store, templateDir: templateDir, dk: dk, infraFile: DefaultInfraCompose}
}

// Store 暴露状态存取（状态端点用）。
func (e *Engine) Store() *Store { return e.store }

// EnsureMySQLOnly 一键确保 MySQL 可用（探测→接管→必要时拉起容器，等健康）。
// 供"一键拉起 MySQL"端点单独调用；派生的管理口事实写回 in。
func (e *Engine) EnsureMySQLOnly(ctx context.Context, in *Inputs) (*InfraInstance, error) {
	if e.dk == nil {
		return nil, codedf("bootstrap_infra_no_runtime_mysql",
			"未装配容器运行时，无法一键拉起 MySQL（可自行提供既有实例连接）", nil)
	}
	in.Prepare()
	return ensureMySQL(ctx, in, e.store, e.dk, e.infraFile)
}

// EnsureRedisOnly 一键确保 Redis 可用（探测→接管→必要时拉起容器，等健康）。
func (e *Engine) EnsureRedisOnly(ctx context.Context, in *Inputs) (*InfraInstance, error) {
	if e.dk == nil {
		return nil, codedf("bootstrap_infra_no_runtime_redis",
			"未装配容器运行时，无法一键拉起 Redis（可自行提供既有实例连接）", nil)
	}
	in.Prepare()
	return ensureRedis(ctx, in, e.store, e.dk, e.infraFile)
}

// ProbeInfra 只读探测 MySQL/Redis 现状（不拉起、不落盘），供状态端点展示
// "这实例被哪条链路用、两种连接地址各是什么"。
func (e *Engine) ProbeInfra(ctx context.Context, in *Inputs) *InfraFacts {
	facts := &InfraFacts{}
	facts.MySQL = probeInfraOne(ctx, "mysql", in.Infra.MySQLHostPort, e.dk)
	facts.Redis = probeInfraOne(ctx, "redis", in.Infra.RedisHostPort, e.dk)
	return facts
}

// CredentialHints 计算凭据预填提示（契约 1.7.0；只读，唯一写面是审计日志）：
// 对 MySQL 管理口 / 应用账号 / Redis 三个目标，按三类可追溯来源收集候选，
// 逐个对目标验证，仅第一个验证通过者回显明文并记审计。外部口令绝不回显。
// remoteAddr 是调用方地址（审计"谁取用"）。
func (e *Engine) CredentialHints(ctx context.Context, in *Inputs, remoteAddr string) (*CredentialHintsReport, error) {
	in.fillDefaults()
	var hd HintDocker
	if e.dk != nil {
		hd, _ = e.dk.(HintDocker)
	}
	collector := NewHintCollector(e.store, hd, in.Paths.EnvFile)
	// 基础设施现状（只读探测）只用于无预填值时的情境化文案。
	mysqlMode := probeInfraOne(ctx, "mysql", in.Infra.MySQLHostPort, e.dk).Mode
	redisMode := probeInfraOne(ctx, "redis", in.Infra.RedisHostPort, e.dk).Mode
	return collector.Collect(ctx, in, mysqlMode, redisMode, remoteAddr), nil
}

func probeInfraOne(ctx context.Context, kind string, hostPort int, dk InfraDocker) InfraInstance {
	container := MySQLContainerName
	composeAddr := MySQLComposeAddress
	volume := "ha-infra-mysql-data"
	containerPort := mysqlContainerPort
	probe := func() bool { return probeMySQL(ctx, "127.0.0.1", hostPort) }
	if kind == "redis" {
		container = RedisContainerName
		composeAddr = RedisComposeAddress
		volume = "ha-infra-redis-data"
		containerPort = redisContainerPort
		probe = func() bool { return probeRedis(ctx, "127.0.0.1", hostPort) }
	}
	inst := InfraInstance{
		Kind:             kind,
		ComposeService:   kind,
		ContainerName:    container,
		HostPort:         hostPort,
		ContainerPort:    containerPort,
		BaremetalAddress: net.JoinHostPort("127.0.0.1", strconv.Itoa(hostPort)),
		ComposeAddress:   composeAddr,
		DataVolume:       volume,
	}
	if dk != nil {
		if st, err := dk.Inspect(ctx, container); err == nil && st != nil {
			inst.Mode = "container"
			inst.Image = st.Image
			inst.Healthy = st.Running
			setInstDetail(&inst, models.Msg("bootstrap_infra_probe_managed",
				"受管容器（状态 "+st.State+"）",
				map[string]any{"state": st.State, "service": strings.ToUpper(kind)}))
			return inst
		}
	}
	if probe() {
		inst.Mode = "external"
		inst.Healthy = true
		inst.ContainerName = ""
		setInstDetail(&inst, models.Msg("bootstrap_infra_probe_external",
			"既有实例（宿主安装或外部容器），接管复用",
			map[string]any{"service": strings.ToUpper(kind)}))
		return inst
	}
	inst.Mode = "absent"
	setInstDetail(&inst, models.Msg("bootstrap_infra_probe_absent",
		"未检测到可用实例", map[string]any{"service": strings.ToUpper(kind)}))
	return inst
}

// Plan 计算完整计划（只读：查状态、查盘上文件、查数据库存在性），不落盘。
func (e *Engine) Plan(ctx context.Context, in *Inputs) (*PlanReport, error) {
	rep := &PlanReport{Secrets: map[string]string{}}

	// 1. 机密：既有目标值优先收编（预览不写状态，只报将发生的收编/复用/生成）。
	st, err := e.store.LoadState()
	if err != nil {
		return nil, err
	}
	envVals := map[string]string{}
	if in.Targets.Container {
		envAbs, _ := filepath.Abs(in.Paths.EnvFile)
		envVals = ReadEnvFileValues(envAbs)
	}
	projected := map[string]string{} // 预览用的推定值（占位符代表将生成）
	for _, key := range secretKeys {
		stateVal := st.Secrets[key]
		envVal := envVals[key]
		switch {
		case envVal != "" && stateVal == "":
			projected[key] = envVal
			rep.Secrets[key] = Mask(envVal)
			rep.Items = append(rep.Items, piMsg(StepSecrets, "reuse", key, models.Msg("bootstrap_plan_secret_reuse_env",
				"收编 .env 中已有的值（不生成新值；"+Mask(envVal)+"）",
				map[string]any{"key": key, "mask": Mask(envVal)})))
		case envVal != "" && stateVal != envVal:
			projected[key] = envVal
			rep.Secrets[key] = Mask(envVal)
			rep.Items = append(rep.Items, piMsg(StepSecrets, "warn-drift", key, models.Msg("bootstrap_plan_secret_drift",
				".env 已有值与状态不同：已有值胜出（状态将改写为已有值，.env 本身绝不改动）",
				map[string]any{"key": key})))
		case stateVal != "":
			projected[key] = stateVal
			rep.Secrets[key] = Mask(stateVal)
			rep.Items = append(rep.Items, piMsg(StepSecrets, "reuse", key, models.Msg("bootstrap_plan_secret_reuse_state",
				"状态中已存在，原样复用（"+Mask(stateVal)+"）",
				map[string]any{"key": key, "mask": Mask(stateVal)})))
		default:
			projected[key] = ""
			rep.Secrets[key] = "(will-generate)"
			rep.Items = append(rep.Items, piMsg(StepSecrets, "generate", key, models.Msg("bootstrap_plan_secret_generate",
				"将生成 64 位十六进制随机值并写入本地状态（0600，不进仓库）",
				map[string]any{"key": key})))
		}
	}

	// 1.5 基础设施：探测现状，报"接管复用 / 将拉起 / 端口冲突 / 需补口令"。
	rep.Items = append(rep.Items, e.planInfra(ctx, in)...)

	// 2. 数据库：先探测后报——应用账号已存在且口令不一致时，把冲突与所选
	// 处置的结局报出来；整步将被 skip 或冲突未决时不再报逐库细节（避免
	// "写着将创建、实际不会跑"的误导）。管理口令留空且允许拉起基础设施时，
	// 库检查推迟到 infra 之后（口令为生成值）。
	var dbRes dbResolution
	if in.Database.AdminPassword == "" && e.dk != nil && in.Infra.InfraLaunch() {
		item := piMsg(StepDatabases, "execute", "(基础设施拉起后)", models.Msg("bootstrap_plan_db_deferred",
			"管理口令将为生成值；建库检查在 MySQL 就绪后执行", nil))
		item.TargetCode = "bootstrap_plan_target_after_infra"
		rep.Items = append(rep.Items, item)
	} else if db, derr := openAdmin(ctx, in); derr != nil {
		rep.Items = append(rep.Items, piMsg(StepDatabases, "blocker",
			fmt.Sprintf("%s:%d", in.Database.AdminHost, in.Database.AdminPort),
			models.Msg("bootstrap_plan_db_admin_unreachable",
				"MySQL 管理口不可达："+derr.Error(),
				map[string]any{"error": derr.Error()})))
	} else {
		suppress := false
		if in.Database.ManageUser != nil && *in.Database.ManageUser {
			suppress, dbRes = e.planAppUser(rep, ctx, in, db, st)
		}
		if !suppress {
			for _, name := range []string{in.Database.Names.HRPAuth, in.Database.Names.YGG,
				in.Database.Names.HASkinLib, in.Database.Names.MCA} {
				exists, err := databaseExists(ctx, db, name)
				if err != nil {
					rep.Items = append(rep.Items, piErr(StepDatabases, "blocker", name, err))
					continue
				}
				if exists {
					rep.Items = append(rep.Items, piMsg(StepDatabases, "skip-exists", name, models.Msg("bootstrap_plan_db_exists",
						"库已存在，原样保留（不改动任何数据）", map[string]any{"database": name})))
				} else {
					rep.Items = append(rep.Items, piMsg(StepDatabases, "execute", name, models.Msg("bootstrap_plan_db_will_create",
						"将执行 CREATE DATABASE IF NOT EXISTS（utf8mb4）", map[string]any{"database": name})))
				}
			}
		}
		db.Close()
	}

	// 3. 签名密钥：按盘上现状报。
	secAbs, _ := filepath.Abs(in.Paths.SecretsDir)
	keyPlan, kerr := planKeys(secAbs)
	if kerr != nil {
		rep.Items = append(rep.Items, piErr(StepKeys, "blocker", secAbs, kerr))
	} else {
		rep.Items = append(rep.Items, keyPlan...)
	}

	// 4. 容器 .env：报将合并/保留/漂移的键（机密键只报键名）。
	// DB_PASSWORD 随 databases 结论预览：skip 不写入；接管/沿用将就地更新
	// 陈旧值（"已有值绝不覆盖"铁律的唯一例外，见 MergeEnvFile）。
	if in.Targets.Container {
		envAbs, _ := filepath.Abs(in.Paths.EnvFile)
		existingVals := ReadEnvFileValues(envAbs)
		desired := EnvForContainer(in, projected, nil)
		if dbRes == dbResSkip {
			delete(desired, KeyAppDBPassword)
			if _, ok := existingVals[KeyAppDBPassword]; !ok {
				rep.Items = append(rep.Items, piMsg(StepEnvFile, "skip-exists", KeyAppDBPassword,
					models.Msg("bootstrap_plan_env_dbpw_skipped",
						"skip 处置：凭据未验证，DB_PASSWORD 不写入 .env（容器栈请自行提供）",
						map[string]any{"key": KeyAppDBPassword})))
			}
		}
		resolvedCred := ""
		switch dbRes {
		case dbResTakeover:
			resolvedCred = projected[KeyAppDBPassword]
		case dbResReuse:
			resolvedCred = in.Database.ExistingPassword
		}
		var add, keep, drift []string
		for k, v := range desired {
			if cur, ok := existingVals[k]; ok {
				if k == KeyAppDBPassword && (dbRes == dbResTakeover || dbRes == dbResReuse) {
					continue // 将按验证凭据就地更新，不计保留/漂移
				}
				keep = append(keep, k)
				if cur != v && cur != "" {
					drift = append(drift, k)
				}
			} else {
				add = append(add, k)
			}
		}
		rep.Items = append(rep.Items, piMsg(StepEnvFile, "merge", envAbs, models.Msg("bootstrap_plan_env_merge",
			fmt.Sprintf("将补齐 %d 个缺失变量，保留 %d 个已有值（已有值绝不覆盖）", len(add), len(keep)),
			map[string]any{"path": envAbs, "added": len(add), "kept": len(keep)})))
		if dbRes == dbResTakeover || dbRes == dbResReuse {
			if cur, ok := existingVals[KeyAppDBPassword]; ok {
				if resolvedCred != "" && cur == resolvedCred {
					rep.Items = append(rep.Items, piMsg(StepEnvFile, "skip-exists", KeyAppDBPassword,
						models.Msg("bootstrap_plan_env_dbpw_match",
							"已有值与将验证的凭据一致，原样保留",
							map[string]any{"key": KeyAppDBPassword})))
				} else if resolvedCred == "" {
					rep.Items = append(rep.Items, piMsg(StepEnvFile, "execute", KeyAppDBPassword,
						models.Msg("bootstrap_plan_env_dbpw_update_generated",
							"已有值与将验证的凭据不一致（陈旧值）：将就地更新 （凭据将生成）",
							map[string]any{"key": KeyAppDBPassword})))
				} else {
					rep.Items = append(rep.Items, piMsg(StepEnvFile, "execute", KeyAppDBPassword,
						models.Msg("bootstrap_plan_env_dbpw_update_masked",
							"已有值与将验证的凭据不一致（陈旧值）：将就地更新 （"+Mask(resolvedCred)+"）",
							map[string]any{"key": KeyAppDBPassword, "mask": Mask(resolvedCred)})))
				}
			}
		}
		if len(drift) > 0 {
			rep.Items = append(rep.Items, piMsg(StepEnvFile, "warn-drift", envAbs, models.Msg("bootstrap_plan_env_drift",
				"以下变量已有值且与推导值不同：保留现有值，仅告警——"+strings.Join(uniqueStrings(drift), ", "),
				map[string]any{"path": envAbs, "keys": strings.Join(uniqueStrings(drift), ", ")})))
		}
	}

	// 5. 裸金属渲染：逐服务报"将渲染/已存在跳过"。
	if in.Targets.Baremetal {
		for _, svc := range sortedOutputServices(in) {
			out := in.Paths.BaremetalOutputs[svc]
			tmpl := templateFileFor(svc)
			if tmpl == "" {
				rep.Items = append(rep.Items, piMsg(StepRender, "blocker", svc,
					models.Msg("bootstrap_plan_render_no_template", "没有对应的配置模板，无法渲染",
						map[string]any{"service": svc})))
				continue
			}
			if fileExists(out) {
				rep.Items = append(rep.Items, piMsg(StepRender, "skip-exists", out,
					models.Msg("bootstrap_plan_render_exists",
						"目标配置已存在，绝不覆盖（如需重渲染请先人工移走该文件）",
						map[string]any{"service": svc, "path": out})))
			} else {
				rep.Items = append(rep.Items, piMsg(StepRender, "write", out,
					models.Msg("bootstrap_plan_render_will",
						"将由 "+tmpl+" 渲染（值来自统一输入与生成机密）",
						map[string]any{"service": svc, "path": out, "template": tmpl})))
			}
		}
		if len(in.Paths.BaremetalOutputs) == 0 {
			item := piMsg(StepRender, "skip-exists", "(未指定输出)",
				models.Msg("bootstrap_render_no_outputs", "未给出任何裸金属渲染输出路径，本步骤跳过", nil))
			item.TargetCode = "bootstrap_plan_target_unset_output"
			rep.Items = append(rep.Items, item)
		}
	}

	return rep, nil
}

// StartRun 异步执行一次初始化（单飞）。返回运行快照，进度经
// CurrentRun/GetRun 查询；每一步落盘，重跑即续跑。
func (e *Engine) StartRun(ctx context.Context, in *Inputs) (*Run, error) {
	e.mu.Lock()
	if e.current != nil && e.current.State == "running" {
		e.mu.Unlock()
		return nil, ErrRunInProgress
	}
	run := &Run{
		ID:        e.store.NextRunID(),
		State:     "running",
		Steps:     map[string]StepRecord{},
		StepOrder: append([]string(nil), stepOrder...),
		Secrets:   map[string]string{},
		StartedAt: time.Now(),
	}
	e.current = run
	e.mu.Unlock()
	_ = e.store.SaveRun(run)

	snap := snapshotRun(run)
	go e.execute(context.Background(), run, in)
	return snap, nil
}

// execute 逐步执行；每步完成即落盘（中断后续跑的依据）。
// run 的全部字段写入都在 e.mu 下进行（与 CurrentRun 的快照读互斥）。
func (e *Engine) execute(ctx context.Context, run *Run, in *Inputs) {
	mutate := func(fn func()) {
		e.mu.Lock()
		fn()
		_ = e.store.SaveRun(run)
		e.mu.Unlock()
	}
	setStep := func(name string, status StepStatus, msg models.Message) {
		mutate(func() {
			run.Steps[name] = StepRecord{Name: name, Status: status, Detail: msg.Text,
				DetailCode: msg.Code, DetailParams: msg.Params, UpdatedAt: time.Now()}
		})
	}
	setStepErr := func(name string, status StepStatus, err error) {
		setStep(name, status, ErrorMsg(err))
	}
	addNote := func(msg models.Message) {
		mutate(func() {
			run.Notes = append(run.Notes, msg.Text)
			run.NoteMessages = append(run.NoteMessages, msg)
		})
	}

	// 0. 基础设施：探测/接管/一键拉起 MySQL 与 Redis（按所选路径各自成立）。
	// 派生的管理口凭据与连接事实写回 in，供后续建库与配置渲染消费。
	var facts *InfraFacts
	if e.dk != nil {
		f, ierr := EnsureInfra(ctx, in, e.store, e.dk, e.infraFile)
		if ierr != nil {
			setStepErr(StepInfra, StepFailed, ierr)
			e.finish(run)
			return
		}
		facts = f
		setStep(StepInfra, StepOK, infraStepDetail(f, in.Targets))
	} else {
		setStep(StepInfra, StepSkipped, models.Msg("bootstrap_step_infra_no_runtime",
			"未装配容器运行时，跳过基础设施拉起（使用输入给定的既有 MySQL/Redis）", nil))
	}

	// 1. 机密：先收编既有 .env 中的活值（已存在的凭据一律保留），
	// 再幂等取或生成缺失值。
	if in.Targets.Container {
		envAbs, _ := filepath.Abs(in.Paths.EnvFile)
		adopted, drifted, aerr := e.store.AdoptSecrets(ReadEnvFileValues(envAbs))
		if aerr != nil {
			setStepErr(StepSecrets, StepFailed, aerr)
			e.finish(run)
			return
		}
		if len(adopted) > 0 {
			addNote(models.Msg("bootstrap_step_note_secrets_adopted",
				"收编 .env 已有机密值："+strings.Join(adopted, ", "),
				map[string]any{"keys": strings.Join(adopted, ", ")}))
		}
		if len(drifted) > 0 {
			addNote(models.Msg("bootstrap_step_note_secrets_drifted",
				"机密漂移（.env 已有值胜出，状态已对齐；.env 未改动）："+strings.Join(drifted, ", "),
				map[string]any{"keys": strings.Join(drifted, ", ")}))
		}
	}
	secrets, created, err := e.store.EnsureSecrets()
	if err != nil {
		setStepErr(StepSecrets, StepFailed, err)
		e.finish(run)
		return
	}
	mutate(func() {
		for k, v := range secrets {
			run.Secrets[k] = Mask(v)
		}
	})
	if len(created) == 0 {
		setStep(StepSecrets, StepSkipped, models.Msg("bootstrap_step_secrets_all_reused",
			"全部机密已在状态中，原样复用（不重新生成）", nil))
	} else {
		setStep(StepSecrets, StepOK, models.Msg("bootstrap_step_secrets_generated",
			fmt.Sprintf("新生成 %d 项：%s（其余复用；值仅以指纹记录）",
				len(created), strings.Join(created, ", ")),
			map[string]any{"count": len(created), "keys": strings.Join(created, ", ")}))
	}

	// 2. 数据库：先探测后动手。应用账号已存在且口令与本次凭据不一致时，
	// 按所选处置显式处理（takeover/reuse/skip）；冲突而未给处置 = 显式失败。
	// 任何处置都不允许半途改一半：改口令/验证既有口令都在建库之前完成，
	// 失败即整体退出（重跑探测到的仍是同一冲突，收敛不悬挂）。
	manageUser := in.Database.ManageUser == nil || *in.Database.ManageUser
	appPassword := secrets[KeyAppDBPassword]
	action := DBActionProceed
	prefix := models.Message{}
	dbCredsVerified := false // 应用账号逐库验证通过（.env 覆写陈旧口令的依据）
	if manageUser {
		var probeNote models.Message
		action, probeNote, err = probeDBStep(ctx, in, appPassword)
		if err != nil {
			setStepErr(StepDatabases, StepFailed, err)
			e.finish(run)
			return
		}
		addNote(probeNote)
	}
	switch action {
	case DBActionSkip:
		setStep(StepDatabases, StepSkipped, models.Msg("bootstrap_step_db_skip",
			fmt.Sprintf("应用账号 %s 已存在且口令与本次凭据不一致：按 skip 处置保留现状——不建库、不改账号、不验证连通，只补其余步骤。如是误选，请改选 takeover 或 reuse 重跑",
				in.Database.AppUser),
			map[string]any{"user": in.Database.AppUser}))
	case DBActionConflict:
		setStep(StepDatabases, StepFailed, models.Msg("bootstrap_step_db_conflict",
			fmt.Sprintf("应用账号 %s 已存在且口令与本次凭据不一致（本次候选凭据指纹 %s）：必须选择处置后重跑——takeover（改口令到本次凭据）/ reuse（沿用既有口令，需提供当前口令）/ skip（保留现状只补其余步骤）。本次运行未改动任何数据库对象",
				in.Database.AppUser, Mask(appPassword)),
			map[string]any{"user": in.Database.AppUser, "fingerprint": Mask(appPassword)}))
		e.finish(run)
		return
	case DBActionTakeover:
		if aerr := AlterAppPassword(ctx, in, appPassword); aerr != nil {
			setStep(StepDatabases, StepFailed, models.Msg("bootstrap_step_db_takeover_failed",
				"takeover 改口令失败："+aerr.Error(), map[string]any{"error": aerr.Error()}))
			e.finish(run)
			return
		}
		addNote(models.Msg("bootstrap_step_note_db_takeover",
			fmt.Sprintf("takeover：既有账号 %s 的口令已改为本次凭据（指纹 %s）",
				in.Database.AppUser, Mask(appPassword)),
			map[string]any{"user": in.Database.AppUser, "fingerprint": Mask(appPassword)}))
		prefix = models.Msg("bootstrap_step_prefix_db_takeover",
			"takeover：既有账号口令已改为本次凭据。", nil)
	case DBActionReuse:
		ok, cerr := CheckAppPassword(ctx, in, in.Database.ExistingPassword)
		if cerr != nil {
			setStep(StepDatabases, StepFailed, models.Msg("bootstrap_step_db_existing_verify_failed",
				"验证 existing_password 失败："+cerr.Error(), map[string]any{"error": cerr.Error()}))
			e.finish(run)
			return
		}
		if !ok {
			setStep(StepDatabases, StepFailed, models.Msg("bootstrap_step_db_existing_mismatch",
				"policy=reuse 但提供的 existing_password 与既有账号不匹配：本次运行未改动任何数据库对象，请核对口令后重跑", nil))
			e.finish(run)
			return
		}
		adopted, drifted, aerr := e.store.AdoptSecrets(map[string]string{KeyAppDBPassword: in.Database.ExistingPassword})
		if aerr != nil {
			setStep(StepDatabases, StepFailed, models.Msg("bootstrap_step_db_adopt_failed",
				"收编既有口令进状态失败："+aerr.Error(), map[string]any{"error": aerr.Error()}))
			e.finish(run)
			return
		}
		appPassword = in.Database.ExistingPassword
		secrets[KeyAppDBPassword] = appPassword // 后续 .env/渲染步沿用活值
		mutate(func() { run.Secrets[KeyAppDBPassword] = Mask(appPassword) })
		if len(adopted) > 0 {
			addNote(models.Msg("bootstrap_step_note_db_reuse_adopted",
				"reuse：既有账号口令已收编进状态（DB_PASSWORD）", nil))
		}
		if len(drifted) > 0 {
			addNote(models.Msg("bootstrap_step_note_db_reuse_drift",
				"reuse：既有账号口令与状态原值不同，活值胜出、状态已改写（指纹 "+Mask(appPassword)+"）",
				map[string]any{"fingerprint": Mask(appPassword)}))
		}
		prefix = models.Msg("bootstrap_step_prefix_db_reuse",
			"reuse：沿用既有账号口令（已收编进状态）。", nil)
	case DBActionProceed:
		// 无冲突：照常创建或幂等无操作。
	}

	if action != DBActionSkip {
		dbResults, err := EnsureDatabases(ctx, in)
		if err != nil {
			setStepErr(StepDatabases, StepFailed, err)
			e.finish(run)
			return
		}
		var createdDBs, keptDBs []string
		for _, r := range dbResults {
			if r.Created {
				createdDBs = append(createdDBs, r.Name)
			} else {
				keptDBs = append(keptDBs, r.Name)
			}
		}
		userDetail := models.Message{}
		if manageUser {
			userCreated, uerr := EnsureAppUser(ctx, in, appPassword)
			if uerr != nil {
				setStepErr(StepDatabases, StepFailed, uerr)
				e.finish(run)
				return
			}
			if userCreated {
				userDetail = models.Msg("bootstrap_step_db_user_created",
					fmt.Sprintf("；创建应用账号 %s 并授权", in.Database.AppUser),
					map[string]any{"user": in.Database.AppUser})
			} else {
				userDetail = models.Msg("bootstrap_step_db_user_granted",
					fmt.Sprintf("；应用账号 %s 已存在，仅补齐授权", in.Database.AppUser),
					map[string]any{"user": in.Database.AppUser})
			}
			if verr := VerifyAppAccess(ctx, in, appPassword); verr != nil {
				setStep(StepDatabases, StepFailed, models.Msg("bootstrap_step_db_verify_failed",
					"建库完成但应用账号连通性验证失败："+verr.Error(),
					map[string]any{"user": in.Database.AppUser, "error": verr.Error()}))
				e.finish(run)
				return
			}
			dbCredsVerified = true
			verifiedCode := "bootstrap_step_db_user_created_verified"
			if !userCreated {
				verifiedCode = "bootstrap_step_db_user_granted_verified"
			}
			userDetail = models.Msg(verifiedCode,
				userDetail.Text+"；应用账号逐库连通性验证通过",
				map[string]any{"user": in.Database.AppUser})
		} else {
			userDetail = models.Msg("bootstrap_step_db_user_skipped",
				"；manage_user=false：跳过账号创建（既有账号由运维保证口令一致）", nil)
		}
		status := StepOK
		sumParams := map[string]any{
			"created_count":    len(createdDBs),
			"created":          strings.Join(createdDBs, ", "),
			"kept_count":       len(keptDBs),
			"kept":             strings.Join(keptDBs, ", "),
			"user_detail":      userDetail.Text,
			"user_detail_code": userDetail.Code,
			"prefix":           prefix.Text,
			"prefix_code":      prefix.Code,
		}
		sumMsg := models.Msg("bootstrap_step_db_summary",
			fmt.Sprintf("建库 %d 个（%s），已存在保留 %d 个（%s）%s",
				len(createdDBs), strings.Join(createdDBs, ", "),
				len(keptDBs), strings.Join(keptDBs, ", "), userDetail.Text),
			sumParams)
		if len(createdDBs) == 0 {
			status = StepSkipped
			sumMsg = models.Msg("bootstrap_step_db_all_kept",
				fmt.Sprintf("四个库均已存在，原样保留（%s）%s", strings.Join(keptDBs, ", "), userDetail.Text),
				sumParams)
		}
		setStep(StepDatabases, status, models.Msg(sumMsg.Code, prefix.Text+sumMsg.Text, sumMsg.Params))
	}

	// 3. 签名密钥。
	secAbs, _ := filepath.Abs(in.Paths.SecretsDir)
	keyRes, kerr := EnsureSigningKeys(secAbs)
	if kerr != nil {
		setStepErr(StepKeys, StepFailed, kerr)
		e.finish(run)
		return
	}
	if err := e.store.SetSigningKeyFingerprint(keyRes.Fingerprint); err != nil {
		addNote(models.Msg("bootstrap_step_note_key_fp_failed",
			"密钥指纹写入状态失败："+err.Error(), map[string]any{"error": err.Error()}))
	}
	switch {
	case keyRes.Generated:
		setStep(StepKeys, StepOK, models.Msg("bootstrap_step_keys_generated",
			fmt.Sprintf("生成 RSA-4096 密钥对：%s（私钥 0600，指纹 %s）", secAbs, keyRes.Fingerprint),
			map[string]any{"dir": secAbs, "fingerprint": keyRes.Fingerprint}))
	case keyRes.PublicDerived:
		setStep(StepKeys, StepWarn, models.Msg("bootstrap_step_keys_derived",
			fmt.Sprintf("私钥已在、公钥缺失：由私钥推导补齐 %s（指纹 %s）",
				filepath.Join(secAbs, "public_key.pem"), keyRes.Fingerprint),
			map[string]any{"path": filepath.Join(secAbs, "public_key.pem"), "fingerprint": keyRes.Fingerprint}))
	default:
		setStep(StepKeys, StepSkipped, models.Msg("bootstrap_keys_reused",
			fmt.Sprintf("密钥对已存在，原样保留（指纹 %s）", keyRes.Fingerprint),
			map[string]any{"fingerprint": keyRes.Fingerprint}))
	}

	// 4. 容器 .env。DB_PASSWORD 随 databases 步的结局收敛：
	//   - skip：凭据未验证，绝不写入（写未验证凭据会污染后续运行）；
	//   - 验证通过（照常/接管/沿用）：既有值若不同则可证明是陈旧值
	//    （服务用它连不上真实账号），就地更新为验证过的凭据并如实报告。
	if in.Targets.Container {
		envAbs, _ := filepath.Abs(in.Paths.EnvFile)
		desired := EnvForContainer(in, secrets, facts)
		overwrite := map[string]bool{}
		if manageUser && action == DBActionSkip {
			delete(desired, KeyAppDBPassword)
			addNote(models.Msg("bootstrap_step_note_env_dbpw_skipped",
				"skip：DB_PASSWORD 未写入 .env（凭据未验证；容器栈请自行提供）", nil))
		} else if dbCredsVerified {
			overwrite[KeyAppDBPassword] = true
		}
		added, kept, drifted, overwritten, merr := MergeEnvFile(envAbs, desired, overwrite)
		if merr != nil {
			setStepErr(StepEnvFile, StepFailed, merr)
			e.finish(run)
			return
		}
		status := StepOK
		envMsg := models.Msg("bootstrap_step_env_merged",
			fmt.Sprintf("%s：补齐 %d 个变量，保留 %d 个已有值", envAbs, len(added), len(kept)),
			map[string]any{"path": envAbs, "added": len(added), "kept": len(kept)})
		if len(added) == 0 && len(overwritten) == 0 {
			status = StepSkipped
			envMsg = models.Msg("bootstrap_step_env_complete",
				fmt.Sprintf("%s：变量已齐，无需改动", envAbs), map[string]any{"path": envAbs})
		}
		// 陈旧值/漂移后缀是基句之上的追加段：伴生键给出键名清单，
		// 前端字典可按 overwritten_keys / drifted_keys 是否非空拼接后缀。
		if len(overwritten) > 0 {
			status = StepWarn
			envMsg.Text += "；更新陈旧值：" + strings.Join(overwritten, ", ") +
				"（.env 原值与真实账号口令不一致，已更新为本次验证通过的凭据）"
			if envMsg.Params == nil {
				envMsg.Params = map[string]any{}
			}
			envMsg.Params["overwritten_keys"] = strings.Join(overwritten, ", ")
		}
		if len(drifted) > 0 {
			status = StepWarn
			envMsg.Text += "；漂移（保留现有值，仅告警）：" + strings.Join(uniqueStrings(drifted), ", ")
			if envMsg.Params == nil {
				envMsg.Params = map[string]any{}
			}
			envMsg.Params["drifted_keys"] = strings.Join(uniqueStrings(drifted), ", ")
		}
		setStep(StepEnvFile, status, envMsg)
	} else {
		setStep(StepEnvFile, StepSkipped, models.Msg("bootstrap_step_env_no_container",
			"未选择容器路径，跳过 .env 合并", nil))
	}

	// 5. 裸金属渲染。
	if in.Targets.Baremetal {
		var written, skipped []string
		var failErr error
		for _, svc := range sortedOutputServices(in) {
			out := in.Paths.BaremetalOutputs[svc]
			tmpl := templateFileFor(svc)
			if tmpl == "" {
				failErr = codedf("bootstrap_step_render_no_template",
					"服务 "+svc+" 没有对应配置模板", map[string]any{"service": svc})
				break
			}
			vars := EnvForBaremetal(in, secrets, svc, secAbs, facts)
			content, rerr := RenderTemplate(filepath.Join(e.templateDir, tmpl), vars)
			if rerr != nil {
				failErr = rerr
				break
			}
			didWrite, werr := WriteIfAbsent(out, content)
			if werr != nil {
				failErr = werr
				break
			}
			if didWrite {
				written = append(written, svc+" -> "+out)
			} else {
				skipped = append(skipped, svc+" -> "+out)
			}
		}
		if failErr != nil {
			setStepErr(StepRender, StepFailed, failErr)
			e.finish(run)
			return
		}
		status := StepOK
		detail := models.Message{}
		if len(written) > 0 {
			detail = models.Msg("bootstrap_step_render_written",
				"渲染 "+strings.Join(written, "；"),
				map[string]any{"written": strings.Join(written, "；")})
		}
		if len(skipped) > 0 {
			if detail.Text != "" {
				detail = models.Msg("bootstrap_step_render_mixed",
					detail.Text+"。已存在跳过（绝不覆盖）："+strings.Join(skipped, "；"),
					map[string]any{"written": strings.Join(written, "；"),
						"skipped": strings.Join(skipped, "；")})
			} else {
				detail = models.Msg("bootstrap_step_render_skipped",
					"已存在跳过（绝不覆盖）："+strings.Join(skipped, "；"),
					map[string]any{"skipped": strings.Join(skipped, "；")})
			}
			status = StepSkipped
			if len(written) > 0 {
				status = StepWarn
			}
		}
		if len(written) == 0 && len(skipped) == 0 {
			status = StepSkipped
			detail = models.Msg("bootstrap_render_no_outputs",
				"未给出任何裸金属渲染输出路径，本步骤跳过", nil)
		}
		setStep(StepRender, status, detail)
		if (action == DBActionTakeover || action == DBActionReuse) && len(skipped) > 0 {
			addNote(models.Msg("bootstrap_step_note_render_cred_check",
				"注意：takeover/reuse 改变了生效的 DB 凭据，以下已存在的配置文件保留原值（绝不覆盖），请人工核对其中 DB 口令："+
					strings.Join(skipped, "；"),
				map[string]any{"files": strings.Join(skipped, "；")}))
		}
	} else {
		setStep(StepRender, StepSkipped, models.Msg("bootstrap_step_render_no_baremetal",
			"未选择裸金属路径，跳过配置渲染", nil))
	}

	e.finish(run)
}

func (e *Engine) finish(run *Run) {
	now := time.Now()
	e.mu.Lock()
	run.FinishedAt = &now
	run.State = "done"
	for _, step := range run.Steps {
		if step.Status == StepFailed {
			run.State = "failed"
			break
		}
	}
	_ = e.store.SaveRun(run)
	if e.current == run {
		e.current = run
	}
	e.mu.Unlock()
}

// CurrentRun / GetRun / ListRuns 暴露运行记录。
func (e *Engine) CurrentRun() *Run {
	e.mu.Lock()
	defer e.mu.Unlock()
	return snapshotRun(e.current)
}

func (e *Engine) GetRun(id string) (*Run, error) {
	if cur := e.CurrentRun(); cur != nil && cur.ID == id {
		return cur, nil
	}
	return e.store.LoadRun(id)
}

func (e *Engine) ListRuns() ([]RunSummary, error) { return e.store.ListRuns() }

func snapshotRun(run *Run) *Run {
	if run == nil {
		return nil
	}
	clone := *run
	clone.Steps = make(map[string]StepRecord, len(run.Steps))
	for k, v := range run.Steps {
		clone.Steps[k] = v
	}
	clone.StepOrder = append([]string(nil), run.StepOrder...)
	clone.Secrets = make(map[string]string, len(run.Secrets))
	for k, v := range run.Secrets {
		clone.Secrets[k] = v
	}
	clone.Notes = append([]string(nil), run.Notes...)
	clone.NoteMessages = append([]models.Message(nil), run.NoteMessages...)
	return &clone
}

// infraStepDetail 按所选部署路径报告连接形态（各路径各自成立，不做
// "跨路径共用"表述）：选裸金属报宿主地址，选容器报 compose 服务名，
// 两者都选则分别列出。返回结构化文案：整句一条模板，来源/连接段以
// *_code 伴生参数给出（前端可按码二次翻译；参数文本为中文回退）。
func infraStepDetail(f *InfraFacts, tg Targets) models.Message {
	addr := func(inst InfraInstance) models.Message {
		switch {
		case tg.Baremetal && tg.Container:
			return models.Msg("bootstrap_infra_conn_both",
				fmt.Sprintf("裸金属编排连 %s；容器编排连 %s", inst.BaremetalAddress, inst.ComposeAddress),
				map[string]any{"baremetal_address": inst.BaremetalAddress, "compose_address": inst.ComposeAddress})
		case tg.Container:
			return models.Msg("bootstrap_infra_conn_container",
				fmt.Sprintf("容器编排连 %s（宿主发布口 %s 供本机工具）", inst.ComposeAddress, inst.BaremetalAddress),
				map[string]any{"compose_address": inst.ComposeAddress, "host_address": inst.BaremetalAddress})
		default:
			return models.Msg("bootstrap_infra_conn_baremetal",
				fmt.Sprintf("裸金属编排连 %s", inst.BaremetalAddress),
				map[string]any{"baremetal_address": inst.BaremetalAddress})
		}
	}
	mysqlConn := addr(f.MySQL)
	redisConn := addr(f.Redis)
	return models.Msg("bootstrap_step_infra_detail",
		fmt.Sprintf("MySQL：%s（%s，%s）。Redis：%s（%s，%s）",
			f.MySQL.Mode, f.MySQL.Detail, mysqlConn.Text,
			f.Redis.Mode, f.Redis.Detail, redisConn.Text),
		map[string]any{
			"mysql_mode":        f.MySQL.Mode,
			"mysql_detail":      f.MySQL.Detail,
			"mysql_detail_code": f.MySQL.DetailCode,
			"mysql_conn":        mysqlConn.Text,
			"mysql_conn_code":   mysqlConn.Code,
			"redis_mode":        f.Redis.Mode,
			"redis_detail":      f.Redis.Detail,
			"redis_detail_code": f.Redis.DetailCode,
			"redis_conn":        redisConn.Text,
			"redis_conn_code":   redisConn.Code,
			"target_form":       infraTargetForm(tg),
		})
}

func infraTargetForm(tg Targets) string {
	switch {
	case tg.Baremetal && tg.Container:
		return "both"
	case tg.Container:
		return "container"
	default:
		return "baremetal"
	}
}

// --- 辅助 ---

// planInfra 探测 MySQL/Redis 现状并给出预览结论（不落盘、不起容器）。
func (e *Engine) planInfra(ctx context.Context, in *Inputs) []PlanItem {
	var items []PlanItem
	if e.dk == nil {
		items = append(items, piMsg(StepInfra, "skip-exists", "mysql/redis",
			models.Msg("bootstrap_plan_infra_no_runtime", "未装配容器运行时：仅使用输入给定的既有实例", nil)))
		return items
	}
	items = append(items, planInfraOne(ctx, "mysql", in.Infra.MySQLHostPort, e.dk, in.Database.AdminPassword != "", in.Infra.InfraLaunch()))
	items = append(items, planInfraOne(ctx, "redis", in.Infra.RedisHostPort, e.dk, true, in.Infra.InfraLaunch()))
	return items
}

func planInfraOne(ctx context.Context, kind string, hostPort int, dk InfraDocker, haveCreds, allowLaunch bool) PlanItem {
	container := MySQLContainerName
	probe := func() bool { return probeMySQL(ctx, "127.0.0.1", hostPort) }
	if kind == "redis" {
		container = RedisContainerName
		probe = func() bool { return probeRedis(ctx, "127.0.0.1", hostPort) }
	}
	service := strings.ToUpper(kind)
	address := fmt.Sprintf("127.0.0.1:%d", hostPort)
	// 受管容器已在 → 复用。
	if st, err := dk.Inspect(ctx, container); err == nil && st != nil {
		return piMsg(StepInfra, "reuse", kind, models.Msg("bootstrap_plan_infra_container_running",
			fmt.Sprintf("受管容器 %s 已在（%s），将确保其在跑并等待健康，不新建", container, st.State),
			map[string]any{"container": container, "state": st.State, "service": service}))
	}
	if probe() {
		if haveCreds || kind == "redis" {
			return piMsg(StepInfra, "reuse", kind, models.Msg("bootstrap_plan_infra_takeover",
				fmt.Sprintf("127.0.0.1:%d 已有可用 %s，将接管复用（不新建容器）", hostPort, service),
				map[string]any{"address": address, "service": service}))
		}
		return piMsg(StepInfra, "blocker", kind, models.Msg("bootstrap_plan_infra_missing_password",
			fmt.Sprintf("127.0.0.1:%d 已有可用 %s，但缺管理口令：请在向导填写后接管，或换空闲端口改为一键拉起", hostPort, service),
			map[string]any{"address": address, "service": service}))
	}
	if !portFree(hostPort) {
		return piMsg(StepInfra, "blocker", kind, models.Msg("bootstrap_plan_infra_port_taken",
			fmt.Sprintf("端口 %d 被非 %s 进程占用：请换端口或先停掉占用者", hostPort, service),
			map[string]any{"port": hostPort, "service": service}))
	}
	if !allowLaunch {
		return piMsg(StepInfra, "blocker", kind, models.Msg("bootstrap_plan_infra_launch_disabled",
			fmt.Sprintf("无可用 %s 且 launch=false：不允许拉起容器", service),
			map[string]any{"service": service}))
	}
	return piMsg(StepInfra, "generate", kind, models.Msg("bootstrap_plan_infra_will_launch",
		fmt.Sprintf("将一键拉起受管 %s 容器（命名卷持久化，口令生成，仅以指纹记录），并等待其真正可用", service),
		map[string]any{"service": service}))
}

// DBAction 是 databases 步经探测决定的动作。
type DBAction string

const (
	DBActionProceed  DBAction = "proceed"  // 无冲突：照常创建或幂等无操作
	DBActionConflict DBAction = "conflict" // 账号已存在且口令不一致、未给处置：显式失败
	DBActionTakeover DBAction = "takeover" // 冲突 + takeover：改口令到本次凭据
	DBActionReuse    DBAction = "reuse"    // 冲突 + reuse：验证并沿用既有口令
	DBActionSkip     DBAction = "skip"     // 冲突 + skip：整步保留现状
)

// decideDBAction 由纯事实推导动作（可单测，不依赖 MySQL）：处置只在
// "账号已存在且候选口令验证不过"时生效；否则照常（创建或幂等无操作）。
func decideDBAction(userExists, candidateMatches bool, policy string) DBAction {
	if !userExists || candidateMatches {
		return DBActionProceed
	}
	switch policy {
	case PolicyTakeover:
		return DBActionTakeover
	case PolicyReuse:
		return DBActionReuse
	case PolicySkip:
		return DBActionSkip
	default:
		return DBActionConflict
	}
}

// probeDBStep 探测 databases 步现状（管理口可达性、应用账号存在性、候选
// 口令匹配性），返回动作与结构化的人话探测结论。探测本身只读，不改任何对象。
func probeDBStep(ctx context.Context, in *Inputs, candidatePassword string) (DBAction, models.Message, error) {
	db, err := openAdmin(ctx, in)
	if err != nil {
		return "", models.Message{}, codedWrap("bootstrap_db_admin_unreachable",
			fmt.Sprintf("MySQL 管理口不可达（%s:%d，账号 %s）：%v",
				in.Database.AdminHost, in.Database.AdminPort, in.Database.AdminUser, err),
			map[string]any{"host": in.Database.AdminHost, "port": in.Database.AdminPort,
				"user": in.Database.AdminUser, "error": err.Error()}, err)
	}
	defer db.Close()
	exists, err := userExists(ctx, db, in.Database.AppUser)
	if err != nil {
		return "", models.Message{}, codedWrap("bootstrap_step_db_user_probe_failed",
			fmt.Sprintf("探测应用账号 %s 是否存在失败：%v", in.Database.AppUser, err),
			map[string]any{"user": in.Database.AppUser, "error": err.Error()}, err)
	}
	if !exists {
		note := models.Msg("bootstrap_step_note_db_probe_absent",
			fmt.Sprintf("探测：应用账号 %s 不存在，将创建并授权", in.Database.AppUser),
			map[string]any{"user": in.Database.AppUser})
		if in.Database.Policy != "" {
			note = models.Msg("bootstrap_step_note_db_probe_absent_policy",
				note.Text+fmt.Sprintf("（处置 %s 在无冲突时不生效）", in.Database.Policy),
				map[string]any{"user": in.Database.AppUser, "policy": in.Database.Policy})
		}
		return DBActionProceed, note, nil
	}
	ok, err := CheckAppPassword(ctx, in, candidatePassword)
	if err != nil {
		return "", models.Message{}, codedWrap("bootstrap_step_db_password_probe_failed",
			fmt.Sprintf("探测应用账号 %s 口令匹配性失败：%v", in.Database.AppUser, err),
			map[string]any{"user": in.Database.AppUser, "error": err.Error()}, err)
	}
	if ok {
		note := models.Msg("bootstrap_step_note_db_probe_match",
			fmt.Sprintf("探测：应用账号 %s 已存在且本次凭据验证通过（幂等无操作）", in.Database.AppUser),
			map[string]any{"user": in.Database.AppUser})
		if in.Database.Policy != "" {
			note = models.Msg("bootstrap_step_note_db_probe_match_policy",
				note.Text+fmt.Sprintf("（处置 %s 在无冲突时不生效）", in.Database.Policy),
				map[string]any{"user": in.Database.AppUser, "policy": in.Database.Policy})
		}
		return DBActionProceed, note, nil
	}
	action := decideDBAction(true, false, in.Database.Policy)
	label := policyLabelMsg(in.Database.Policy)
	return action, models.Msg("bootstrap_step_note_db_probe_conflict",
		fmt.Sprintf("探测：应用账号 %s 已存在且口令与本次凭据不一致（冲突；处置：%s）",
			in.Database.AppUser, label.Text),
		map[string]any{"user": in.Database.AppUser, "policy": in.Database.Policy,
			"policy_label": label.Text, "policy_label_code": label.Code}), nil
}

// policyLabelMsg 是处置政策的展示标签（空政策 = 未选择，将显式失败）。
func policyLabelMsg(policy string) models.Message {
	if policy == "" {
		return models.Msg("bootstrap_policy_label_unselected", "未选择——将显式失败", nil)
	}
	return models.Plain(policy)
}

// dbResolution 是计划对 databases 步的结论（驱动 .env 预览：skip 时
// DB_PASSWORD 不落盘，接管/沿用时预告陈旧值更新）。
type dbResolution string

const (
	dbResUnknown  dbResolution = ""         // 管理口不可达/推迟/不管账号：无法断言
	dbResProceed  dbResolution = "proceed"  // 无冲突：凭据将被验证
	dbResTakeover dbResolution = "takeover" // 冲突已决：口令将改为本次凭据
	dbResReuse    dbResolution = "reuse"    // 冲突已决：将沿用既有口令
	dbResSkip     dbResolution = "skip"     // 冲突 + skip：整步保留现状
	dbResBlocked  dbResolution = "blocked"  // 冲突未决：运行会被拒绝
)

// planAppUser 在计划中报应用账号的探测结论与处置结局。返回 (suppress,
// resolution)：suppress=true 表示 databases 步整体将被跳过或冲突未决
// （此时不再报逐库细节）。
func (e *Engine) planAppUser(rep *PlanReport, ctx context.Context, in *Inputs, db *sql.DB, st *State) (bool, dbResolution) {
	user := in.Database.AppUser
	uexists, err := userExists(ctx, db, user)
	if err != nil {
		rep.Items = append(rep.Items, piErr(StepDatabases, "blocker", user, err))
		return false, dbResUnknown
	}
	if !uexists {
		detail := models.Msg("bootstrap_plan_appuser_create",
			"将创建应用账号并授权四个库（口令为生成值）", map[string]any{"user": user})
		if in.Database.Policy != "" {
			detail = models.Msg("bootstrap_plan_appuser_create_policy_inactive",
				fmt.Sprintf("应用账号不存在：将创建并授权（处置 %s 在无冲突时不生效）", in.Database.Policy),
				map[string]any{"user": user, "policy": in.Database.Policy})
		}
		rep.Items = append(rep.Items, piMsg(StepDatabases, "execute", user, detail))
		return false, dbResProceed
	}
	// 账号已在：以状态中的凭据为候选探测匹配性（无状态值 = 将生成，必冲突）。
	candidate := st.Secrets[KeyAppDBPassword]
	if candidate != "" {
		ok, cerr := CheckAppPassword(ctx, in, candidate)
		if cerr != nil {
			rep.Items = append(rep.Items, piMsg(StepDatabases, "blocker", user,
				models.Msg("bootstrap_plan_appuser_probe_error",
					"探测既有账号口令匹配性失败："+cerr.Error(),
					map[string]any{"user": user, "error": cerr.Error()})))
			return true, dbResUnknown
		}
		if ok {
			rep.Items = append(rep.Items, piMsg(StepDatabases, "skip-exists", user,
				models.Msg("bootstrap_plan_appuser_match",
					"应用账号已存在且本状态凭据验证通过：幂等无操作（仅补齐 GRANT）",
					map[string]any{"user": user})))
			return false, dbResProceed
		}
	}
	// 冲突基底：口令不一致 / 必与将生成的新凭据不一致。
	base := models.Msg("bootstrap_plan_appuser_mismatch", "应用账号已存在且口令与本次凭据不一致",
		map[string]any{"user": user})
	if candidate == "" {
		base = models.Msg("bootstrap_plan_appuser_new_cred", "应用账号已存在；本次将生成新凭据，必与既有口令不一致",
			map[string]any{"user": user})
	}
	conflictParams := map[string]any{"user": user,
		"conflict_detail": base.Text, "conflict_detail_code": base.Code}
	switch in.Database.Policy {
	case PolicyTakeover:
		rep.Items = append(rep.Items, piMsg(StepDatabases, "execute", user,
			models.Msg("bootstrap_plan_appuser_takeover",
				base.Text+"；处置 takeover：将把账号口令改为本次凭据，补齐授权并逐库验证连通", conflictParams)))
		return false, dbResTakeover
	case PolicyReuse:
		if strings.TrimSpace(in.Database.ExistingPassword) == "" {
			rep.Items = append(rep.Items, piMsg(StepDatabases, "blocker", user,
				models.Msg("bootstrap_plan_appuser_reuse_missing_pw",
					base.Text+"；处置 reuse 需提供 existing_password（既有账号当前口令）", conflictParams)))
			return true, dbResBlocked
		}
		ok, cerr := CheckAppPassword(ctx, in, in.Database.ExistingPassword)
		if cerr != nil {
			rep.Items = append(rep.Items, piMsg(StepDatabases, "blocker", user,
				models.Msg("bootstrap_plan_appuser_existing_error",
					"验证提供的 existing_password 失败："+cerr.Error(),
					map[string]any{"user": user, "error": cerr.Error()})))
			return true, dbResBlocked
		}
		if !ok {
			rep.Items = append(rep.Items, piMsg(StepDatabases, "blocker", user,
				models.Msg("bootstrap_plan_appuser_reuse_mismatch_pw",
					base.Text+"；提供的 existing_password 与既有账号不匹配，请核对口令", conflictParams)))
			return true, dbResBlocked
		}
		rep.Items = append(rep.Items, piMsg(StepDatabases, "reuse", user,
			models.Msg("bootstrap_plan_appuser_reuse_ok",
				base.Text+"；处置 reuse：existing_password 验证通过，将沿用并收编进状态（不改口令）", conflictParams)))
		return false, dbResReuse
	case PolicySkip:
		item := piMsg(StepDatabases, "skip-exists", "(整步)",
			models.Msg("bootstrap_plan_appuser_skip",
				base.Text+"；处置 skip：databases 步整体保留现状（不建库、不改账号），只补其余步骤", conflictParams))
		item.TargetCode = "bootstrap_plan_target_whole_step"
		rep.Items = append(rep.Items, item)
		return true, dbResSkip
	default:
		rep.Items = append(rep.Items, piMsg(StepDatabases, "blocker", user,
			models.Msg("bootstrap_plan_appuser_unresolved",
				base.Text+"；须选择处置后继续：takeover（改口令到本次凭据）/ reuse（沿用既有口令）/ skip（保留本步现状）", conflictParams)))
		return true, dbResBlocked
	}
}

// ErrRunInProgress 表示已有运行中的初始化任务（单飞）。
var ErrRunInProgress = fmt.Errorf("a bootstrap run is already in progress")

func openAdmin(ctx context.Context, in *Inputs) (*sql.DB, error) {
	db, err := sql.Open("mysql", adminDSN(in))
	if err != nil {
		return nil, err
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func sortedOutputServices(in *Inputs) []string {
	names := make([]string, 0, len(in.Paths.BaremetalOutputs))
	for svc := range in.Paths.BaremetalOutputs {
		names = append(names, svc)
	}
	sortStrings(names)
	return names
}

func templateFileFor(service string) string {
	for file, svc := range TemplateServices {
		if svc == service {
			return file
		}
	}
	return ""
}

func fileExists(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func planKeys(dir string) ([]PlanItem, error) {
	privErr := fileAccessible(filepath.Join(dir, "private_key.pem"))
	pubErr := fileAccessible(filepath.Join(dir, "public_key.pem"))
	switch {
	case privErr == nil && pubErr == nil:
		fp, err := privateKeyFingerprint(filepath.Join(dir, "private_key.pem"))
		if err != nil {
			return nil, err
		}
		return []PlanItem{piMsg(StepKeys, "skip-exists", dir, models.Msg("bootstrap_keys_reused",
			"密钥对已存在，原样保留（指纹 "+fp+"）", map[string]any{"fingerprint": fp, "dir": dir}))}, nil
	case privErr != nil && pubErr == nil:
		return []PlanItem{piMsg(StepKeys, "blocker", dir, models.Msg("bootstrap_plan_keys_pub_only",
			"只有公钥没有私钥：无法安全恢复，需人工核对后再继续", map[string]any{"dir": dir}))}, nil
	case privErr == nil:
		return []PlanItem{piMsg(StepKeys, "write", filepath.Join(dir, "public_key.pem"),
			models.Msg("bootstrap_plan_keys_derive_pub",
				"私钥已在、公钥缺失：将由私钥推导补齐", map[string]any{"dir": dir}))}, nil
	default:
		return []PlanItem{piMsg(StepKeys, "generate", dir, models.Msg("bootstrap_plan_keys_generate",
			"将生成 RSA-4096 密钥对（私钥 0600 / 公钥 0644，与 YGG generateKeyPair 同形态）",
			map[string]any{"dir": dir}))}, nil
	}
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
