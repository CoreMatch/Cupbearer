// 部署事务 journal（契约 1.19.0 / 规格 §5、§11）：
// 扁平布局的 apply/rollback 每一步都先写 journal 再做实际动作，journal
// 落在 Cupbearer 存储目录（绝不进单元运行时目录）。崩溃后按 journal +
// 在位字节摘要可对账：区分已生效 / 已回退 / 半途 / 未激活，失败清理
// 保持旧路径「清理失败产物」的语义不削弱。
package orchestrator

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// JournalOp 是事务类型。
type JournalOp string

const (
	JournalApply    JournalOp = "apply"
	JournalRollback JournalOp = "rollback"
	JournalMigrate  JournalOp = "migrate"
	// JournalMerge 是一次已接受状态的合并事务（契约 1.19.0 §10）。
	JournalMerge JournalOp = "merge"
)

// JournalState 是事务/步骤的状态标记。
type JournalState string

const (
	StepStarted  JournalState = "started"
	StepDone     JournalState = "done"
	StepFailed   JournalState = "failed"
	TxOpened     JournalState = "tx_opened"
	TxDone       JournalState = "tx_done"
	TxFailed     JournalState = "tx_failed"
	TxRolledBack JournalState = "tx_rolled_back"
)

// JournalEntry 是 journal.jsonl 的一行。
type JournalEntry struct {
	TxID       string       `json:"tx_id"`
	RunID      string       `json:"run_id,omitempty"`
	Project    string       `json:"project"`
	Op         JournalOp    `json:"op"`
	Unit       string       `json:"unit,omitempty"`
	Root       string       `json:"root,omitempty"`
	Executable string       `json:"executable,omitempty"`
	Layout     string       `json:"layout,omitempty"`
	Backend    string       `json:"backend,omitempty"`
	Step       string       `json:"step,omitempty"`
	State      JournalState `json:"state"`
	Version    string       `json:"version,omitempty"`
	PrevVer    string       `json:"prev_version,omitempty"`
	SnapshotID string       `json:"snapshot_id,omitempty"`
	Detail     string       `json:"detail,omitempty"`
	At         time.Time    `json:"at"`
}

// Journal 是单单元的追加式事务日志。写入即 fsync：宁可慢，不可丢步。
type Journal struct {
	dir string
	mu  sync.Mutex
}

func (o *Orchestrator) journal() *Journal {
	if o.bmJournal == nil {
		o.bmJournal = &Journal{dir: o.bmDir("journal")}
	}
	return o.bmJournal
}

// txHandle 是一次已打开事务的写入句柄。
type txHandle struct {
	j      *Journal
	entry  JournalEntry
	closed bool
}

// BeginTx 打开一个事务并落 journal（fsync）。
func (j *Journal) BeginTx(h JournalEntry) (*txHandle, error) {
	h.State = TxOpened
	if h.At.IsZero() {
		h.At = time.Now()
	}
	if h.TxID == "" {
		return nil, fmt.Errorf("journal: tx id required")
	}
	if err := j.append(h); err != nil {
		return nil, err
	}
	return &txHandle{j: j, entry: h}, nil
}

// Step 记录事务内一步（started/done/failed）。
func (t *txHandle) Step(step string, state JournalState, detail string) error {
	e := t.entry
	e.Step, e.State, e.Detail, e.At = step, state, detail, time.Now()
	return t.j.append(e)
}

// SetSnapshot 把快照 ID 绑定到事务（后续所有行携带）。
func (t *txHandle) SetSnapshot(id string) { t.entry.SnapshotID = id }

// Close 收口事务（done/failed/rolled_back）。收口失败不掩盖业务错误。
func (t *txHandle) Close(state JournalState, detail string) error {
	if t.closed {
		return nil
	}
	t.closed = true
	e := t.entry
	e.Step, e.State, e.Detail, e.At = "", state, detail, time.Now()
	return t.j.append(e)
}

func (j *Journal) path(project string) string {
	return filepath.Join(j.dir, sanitizeUnit(project)+".jsonl")
}

func (j *Journal) append(e JournalEntry) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := os.MkdirAll(j.dir, 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(j.path(e.Project), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		return err
	}
	return f.Sync()
}

// readAll 读取某单元的全部 journal 行（容忍最后一行截断——崩溃证据）。
func (j *Journal) readAll(project string) ([]JournalEntry, error) {
	f, err := os.Open(j.path(project))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	var out []JournalEntry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e JournalEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			// 截断行：保留为中断证据，停止解析（后续不可能有效）。
			break
		}
		out = append(out, e)
	}
	return out, nil
}

// PendingTx 是未收口事务的判读结果。
type PendingTx struct {
	Project    string
	TxID       string
	Op         JournalOp
	Version    string
	PrevVer    string
	SnapshotID string
	Root       string
	Executable string
	LastStep   string // 最后处于 started/failed 而无 done 的步骤
	OpenedAt   time.Time
}

// Pending 返回该单元所有未收口事务（打开后没有终态行）。
func (j *Journal) Pending(project string) ([]PendingTx, error) {
	entries, err := j.readAll(project)
	if err != nil {
		return nil, err
	}
	type acc struct {
		tx     PendingTx
		steps  map[string]string // step -> started|done|failed
		closed bool
	}
	var order []*acc
	byID := map[string]*acc{}
	for _, e := range entries {
		switch e.State {
		case TxOpened:
			a := &acc{tx: PendingTx{Project: e.Project, TxID: e.TxID, Op: e.Op,
				Version: e.Version, PrevVer: e.PrevVer, SnapshotID: e.SnapshotID,
				Root: e.Root, Executable: e.Executable, OpenedAt: e.At}, steps: map[string]string{}}
			order = append(order, a)
			byID[e.TxID] = a
		case TxDone, TxFailed, TxRolledBack:
			if a, ok := byID[e.TxID]; ok {
				a.closed = true
			}
		case StepStarted, StepDone, StepFailed:
			if a, ok := byID[e.TxID]; ok {
				switch e.State {
				case StepStarted:
					a.steps[e.Step] = string(StepStarted)
				case StepDone:
					delete(a.steps, e.Step)
				case StepFailed:
					a.steps[e.Step] = string(StepFailed)
				}
			}
		}
	}
	var out []PendingTx
	for _, a := range order {
		if a.closed {
			continue
		}
		if len(a.steps) > 0 {
			var names []string
			for k := range a.steps {
				names = append(names, k)
			}
			for i := 1; i < len(names); i++ {
				for k := i; k > 0 && names[k] < names[k-1]; k-- {
					names[k], names[k-1] = names[k-1], names[k]
				}
			}
			a.tx.LastStep = names[0]
		}
		out = append(out, a.tx)
	}
	return out, nil
}

// PendingVersions 返回未完成事务引用的版本（prune 必须保留它们）。
func (j *Journal) PendingVersions(project string) (map[string]bool, error) {
	pending, err := j.Pending(project)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, p := range pending {
		if p.Version != "" {
			out[p.Version] = true
		}
	}
	return out, nil
}

// RecoveryClassification 是崩溃对账的分类结论。
type RecoveryClassification string

const (
	RecoveryApplied       RecoveryClassification = "applied"       // 新版本字节已在位
	RecoveryReverted      RecoveryClassification = "reverted"      // 仍是旧版本，事务未生效
	RecoveryHalfApplied   RecoveryClassification = "half_applied"  // 与两端都对不上
	RecoveryIndeterminate RecoveryClassification = "indeterminate" // 无在位证据可依
	RecoveryNotActivated  RecoveryClassification = "not_activated" // activate 从未开始
)

// Classify 按 journal 步骤与在位字节摘要对账一个未收口事务。
func Classify(tx PendingTx, installedSHA, versionSHA, prevSHA string, activateStarted bool) RecoveryClassification {
	if !activateStarted {
		return RecoveryNotActivated
	}
	switch installedSHA {
	case "":
		return RecoveryIndeterminate
	case versionSHA:
		return RecoveryApplied
	case prevSHA:
		if prevSHA != versionSHA {
			return RecoveryReverted
		}
		return RecoveryApplied
	default:
		return RecoveryHalfApplied
	}
}

// activatePhase 报告某未收口事务是否已进入/完成激活步骤。
func activatePhase(entries []JournalEntry, txID string) (reached, completed bool) {
	for _, e := range entries {
		if e.TxID != txID || e.Step != "activate" {
			continue
		}
		switch e.State {
		case StepStarted, StepFailed:
			reached = true
		case StepDone:
			reached, completed = true, true
		}
	}
	return reached, completed
}

// RecoveryFinding 是一次崩溃对账的结论（进运行记录 notes，不静默）。
type RecoveryFinding struct {
	Project          string                 `json:"project"`
	TxID             string                 `json:"tx_id"`
	Op               JournalOp              `json:"op"`
	Version          string                 `json:"version,omitempty"`
	PrevVersion      string                 `json:"prev_version,omitempty"`
	Classification   RecoveryClassification `json:"classification"`
	StaleTempRemoved bool                   `json:"stale_temp_removed,omitempty"`
	Detail           string                 `json:"detail,omitempty"`
}

// Reconcile 在启动/运行开局对账全部未收口事务：清理运行时目录里带事务号
// 的遗留临时文件（失败产物清理语义与旧路径一致），并按在位字节摘要分类。
// 对账本身绝不改写任何已收口的账本。
func (o *Orchestrator) Reconcile() ([]RecoveryFinding, error) {
	j := o.journal()
	files, err := os.ReadDir(j.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var findings []RecoveryFinding
	for _, f := range files {
		if f.IsDir() || filepath.Ext(f.Name()) != ".jsonl" {
			continue
		}
		project := strings.TrimSuffix(f.Name(), ".jsonl")
		entries, err := j.readAll(project)
		if err != nil {
			findings = append(findings, RecoveryFinding{Project: project,
				Classification: RecoveryIndeterminate, Detail: "read journal: " + err.Error()})
			continue
		}
		pending, err := j.Pending(project)
		if err != nil {
			return nil, err
		}
		for _, tx := range pending {
			root := tx.Root
			finding := RecoveryFinding{Project: project, TxID: tx.TxID, Op: tx.Op,
				Version: tx.Version, PrevVersion: tx.PrevVer}
			if root != "" {
				tmp := stagedTempName(root, tx.TxID)
				if _, err := os.Stat(tmp); err == nil {
					if rmErr := os.Remove(tmp); rmErr == nil {
						finding.StaleTempRemoved = true
					} else {
						finding.Detail = "remove stale temp: " + rmErr.Error()
					}
				}
			}
			reached, completed := activatePhase(entries, tx.TxID)
			switch {
			case !reached:
				finding.Classification = RecoveryNotActivated
			case completed:
				finding.Classification = RecoveryApplied
			default:
				// activate 开始了但未收口：按在位字节与各版本记录摘要对账。
				installed := ""
				if tx.Executable != "" {
					installed, _ = hashFileOnDisk(filepath.Join(root, tx.Executable))
				}
				want, _ := o.loadReleaseRecord(project, tx.Version)
				prev, _ := o.loadReleaseRecord(project, tx.PrevVer)
				finding.Classification = Classify(tx, installed, want.SHA256, prev.SHA256, true)
			}
			findings = append(findings, finding)
		}
	}
	return findings, nil
}

func sanitizeUnit(s string) string {
	return strings.NewReplacer("/", "_", "\\", "_", " ", "_", ":", "_").Replace(s)
}
