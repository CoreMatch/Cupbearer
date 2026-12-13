package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"HA-Cupbearer/internal/distribution/mirror"
	"HA-Cupbearer/internal/distribution/model"
)

// 同步运行历史落盘：<dataDir>/runs/<started_nano>-<run_id>.json。
// 文件名按开始时间排序，天然支持"新在前"的分页读取；运行中记录同样
// 落盘（state=running），重启后由 ReconcileInterruptedSyncRuns 显式标记
// 为中断失败——中断的运行与完整运行的失败保持可区分。

const runsDirName = "runs"

// MaxSyncRuns 是保留的运行历史上限（有界资源占用）。
const MaxSyncRuns = 500

func (s *Store) runsDir() string { return filepath.Join(s.dataDir, runsDirName) }

func syncRunFileName(run *model.SyncRun) (string, error) {
	started, err := time.Parse(time.RFC3339Nano, run.StartedAt)
	if err != nil {
		return "", fmt.Errorf("sync run %s has unparseable started_at %q", run.RunID, run.StartedAt)
	}
	return fmt.Sprintf("%019d-%s.json", started.UTC().UnixNano(), run.RunID), nil
}

// PutSyncRun 写入（或覆盖同 id）一条运行记录，并保持历史上界。
func (s *Store) PutSyncRun(run *model.SyncRun) error {
	if run == nil || run.RunID == "" {
		return errors.New("sync run requires an id")
	}
	name, err := syncRunFileName(run)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(s.runsDir(), 0o755); err != nil {
		return err
	}
	if err := atomicWriteJSON(filepath.Join(s.runsDir(), name), run); err != nil {
		return err
	}
	return s.pruneSyncRunsLocked(MaxSyncRuns)
}

// GetSyncRun 按 id 读取运行记录；不存在返回 nil。
func (s *Store) GetSyncRun(id string) (*model.SyncRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	paths, err := s.syncRunPathsLocked()
	if err != nil {
		return nil, err
	}
	for _, p := range paths {
		if !strings.HasSuffix(filepath.Base(p), "-"+id+".json") {
			continue
		}
		return readSyncRun(p)
	}
	return nil, nil
}

// ListSyncRuns 返回全部运行记录，按开始时间倒序（新在前）。
func (s *Store) ListSyncRuns() ([]*model.SyncRun, error) {
	s.mu.Lock()
	paths, err := s.syncRunPathsLocked()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	out := make([]*model.SyncRun, 0, len(paths))
	for _, p := range paths {
		run, err := readSyncRun(p)
		if err != nil {
			// 单条损坏不拖垮历史读取：显式跳过并告警。
			fmt.Fprintf(os.Stderr, "cupbearer distribution: skipping corrupt sync run %s: %v\n", p, err)
			continue
		}
		if run != nil {
			out = append(out, run)
		}
	}
	return out, nil
}

// ReconcileInterruptedSyncRuns 把上次进程遗留的 running 记录显式标记为
// 中断失败（outcome 归 connectivity，与完整运行的失败可区分）。
func (s *Store) ReconcileInterruptedSyncRuns(now time.Time) (int, error) {
	runs, err := s.ListSyncRuns()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, run := range runs {
		if run.State != model.SyncRunStateRunning {
			continue
		}
		run.State = model.SyncRunStateFailed
		run.Active = false
		run.OutcomeClass = model.SyncOutcomeConnectivity
		run.FinishedAt = now.UTC().Format(time.RFC3339Nano)
		run.Detail = "sync run interrupted by node restart"
		run.DetailCode = mirror.SyncRunTransferInterrupted
		if err := s.PutSyncRun(run); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// syncRunPathsLocked 返回按文件名升序（旧→新）的记录路径。调用方持锁。
func (s *Store) syncRunPathsLocked() ([]string, error) {
	entries, err := os.ReadDir(s.runsDir())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var paths []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		paths = append(paths, filepath.Join(s.runsDir(), e.Name()))
	}
	sort.Strings(paths)
	return paths, nil
}

// pruneSyncRunsLocked 保留最近 keep 条。调用方持锁。
func (s *Store) pruneSyncRunsLocked(keep int) error {
	paths, err := s.syncRunPathsLocked()
	if err != nil {
		return err
	}
	if len(paths) <= keep {
		return nil
	}
	for _, p := range paths[:len(paths)-keep] {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func readSyncRun(path string) (*model.SyncRun, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var run model.SyncRun
	if err := json.Unmarshal(data, &run); err != nil {
		return nil, fmt.Errorf("parse sync run %s: %w", filepath.Base(path), err)
	}
	return &run, nil
}
