package delivery

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	diststore "HA-Cupbearer/internal/distribution/store"
)

// Store 持久化交付记录、发现游标与基线证据。
//
// 布局：
//
//	<dir>/records/<delivery-id>.json   交付记录（含计划、批准、执行记录）
//	<dir>/cursor.json                  发现游标（已落盘的最高 seq）
//	<baselineDir>/baseline.json        最近一次成功应用的交付
//
// 一切落盘走临时文件 + 原子改名；记录按 delivery_id 唯一，重复发现即
// 同一份本地记录。
type Store struct {
	dir         string
	baselineDir string
}

// NewStore 构造存储；baselineDir 留空时与 dir 同目录。
func NewStore(dir, baselineDir string) *Store {
	if baselineDir == "" {
		baselineDir = dir
	}
	return &Store{dir: dir, baselineDir: baselineDir}
}

// Dir 返回记录目录（游标与记录落盘根）。
func (s *Store) Dir() string { return s.dir }

func (s *Store) recordPath(id string) string {
	return filepath.Join(s.dir, "records", id+".json")
}

func (s *Store) cursorPath() string { return filepath.Join(s.dir, "cursor.json") }

func (s *Store) baselinePath() string { return filepath.Join(s.baselineDir, "baseline.json") }

// Load 读取一条交付记录；不存在返回 (nil, nil)。
func (s *Store) Load(id string) (*Record, error) {
	if !diststore.DeliveryIDRe.MatchString(id) {
		return nil, fmt.Errorf("malformed delivery id %q", id)
	}
	var rec Record
	if err := readJSON(s.recordPath(id), &rec); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return &rec, nil
}

// Save 原子写入一条交付记录。
func (s *Store) Save(rec *Record) error {
	if rec == nil || !diststore.DeliveryIDRe.MatchString(rec.DeliveryID) {
		return fmt.Errorf("malformed delivery record")
	}
	return writeJSON(s.recordPath(rec.DeliveryID), rec)
}

// List 返回全部交付记录，按 seq 倒序（最新在前）。
func (s *Store) List() ([]*Record, error) {
	entries, err := os.ReadDir(filepath.Join(s.dir, "records"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []*Record
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		rec, err := s.Load(e.Name()[:len(e.Name())-len(".json")])
		if err != nil {
			// 单条损坏不得掩盖其余记录：跳过并继续（调用方无从知晓，
			// 故损坏必须显式失败——这里直接返回错误，不静默丢记录）。
			return nil, fmt.Errorf("load delivery record %s: %w", e.Name(), err)
		}
		if rec != nil {
			out = append(out, rec)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Seq != out[j].Seq {
			return out[i].Seq > out[j].Seq
		}
		return out[i].DeliveryID < out[j].DeliveryID
	})
	return out, nil
}

// Cursor 读取发现游标；不存在返回 0。
func (s *Store) Cursor() (int64, error) {
	var c struct {
		Seq int64 `json:"seq"`
	}
	if err := readJSON(s.cursorPath(), &c); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	return c.Seq, nil
}

// SaveCursor 原子写入发现游标。
func (s *Store) SaveCursor(seq int64) error {
	return writeJSON(s.cursorPath(), struct {
		Seq       int64     `json:"seq"`
		UpdatedAt time.Time `json:"updated_at"`
	}{Seq: seq, UpdatedAt: time.Now()})
}

// Baseline 读取基线证据；不存在返回零值。
func (s *Store) Baseline() (Baseline, error) {
	var b Baseline
	if err := readJSON(s.baselinePath(), &b); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Baseline{}, nil
		}
		return Baseline{}, err
	}
	return b, nil
}

// SaveBaseline 原子写入基线证据。
func (s *Store) SaveBaseline(b Baseline) error { return writeJSON(s.baselinePath(), b) }

func readJSON(path string, out any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	return nil
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}
