package library

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// 合规记录状态。
const (
	RecordPending  = "pending"
	RecordPromoted = "promoted"
	RecordConflict = "conflict"
)

// ComplianceRecord 是整理器生成的合规记录（哈希、预排路径、规则版本）。
// 以 JSON 文件保存于 staging/pending/.records/<id>.json，CLI 与 Songloft 服务共用。
type ComplianceRecord struct {
	ID              string        `json:"id"`
	RuleVersion     string        `json:"rule_version"`
	Source          string        `json:"source"`
	SourceFile      string        `json:"source_file"`
	PendingPath     string        `json:"pending_path"` // 相对 music_path
	FinalPath       string        `json:"final_path"`   // 相对 music_path
	Tier            string        `json:"tier"`
	Format          string        `json:"format"`
	FileHash        string        `json:"file_hash"`
	FileSize        int64         `json:"file_size"`
	BitRateKbps     int           `json:"bit_rate_kbps,omitempty"`
	DurationSec     float64       `json:"duration_sec,omitempty"`
	Tags            Tags          `json:"tags"`
	Platform        string        `json:"platform,omitempty"`
	Status          string        `json:"status"`
	CreatedAt       time.Time     `json:"created_at"`
	UpdatedAt       time.Time     `json:"updated_at"`
	PromotedAt      *time.Time    `json:"promoted_at,omitempty"`
	PromotedDeduped bool          `json:"promoted_deduped,omitempty"`
	LastError       string        `json:"last_error,omitempty"`
	FailedRules     []RuleFailure `json:"failed_rules,omitempty"`
}

// RecordID 由预排最终路径稳定派生的记录标识（幂等）。
func RecordID(finalPath string) string {
	sum := sha256.Sum256([]byte("/" + strings.TrimPrefix(filepath.ToSlash(finalPath), "/")))
	return hex.EncodeToString(sum[:16])
}

// Store 管理 staging/pending 下的合规记录。
type Store struct {
	MusicRoot string
}

func NewStore(musicRoot string) Store { return Store{MusicRoot: filepath.Clean(musicRoot)} }

func (s Store) PendingDir() string {
	return filepath.Join(s.MusicRoot, DirStaging, DirPending)
}

func (s Store) RecordsDir() string {
	return filepath.Join(s.PendingDir(), DirRecords)
}

func (s Store) QuarantineDir() string {
	return filepath.Join(s.MusicRoot, DirStaging, DirQuarantine)
}

func (s Store) ConflictDir() string {
	return filepath.Join(s.QuarantineDir(), DirConflict)
}

func (s Store) recordPath(id string) string {
	return filepath.Join(s.RecordsDir(), id+".json")
}

func validRecordID(id string) bool {
	if len(id) < 8 || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// Save 原子写入合规记录。
func (s Store) Save(rec *ComplianceRecord) error {
	if rec == nil || !validRecordID(rec.ID) {
		return errors.New("invalid compliance record id")
	}
	if rec.Status == "" {
		rec.Status = RecordPending
	}
	now := time.Now().UTC()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	rec.UpdatedAt = now
	if err := os.MkdirAll(s.RecordsDir(), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	target := s.recordPath(rec.ID)
	tmp, err := os.CreateTemp(s.RecordsDir(), ".record-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, target)
}

// Load 读取单条合规记录；不存在返回 os.ErrNotExist 包装错误。
func (s Store) Load(id string) (*ComplianceRecord, error) {
	if !validRecordID(id) {
		return nil, fmt.Errorf("invalid record id %q", id)
	}
	data, err := os.ReadFile(s.recordPath(id))
	if err != nil {
		return nil, err
	}
	var rec ComplianceRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("decode record %s: %w", id, err)
	}
	return &rec, nil
}

// List 返回全部合规记录（按 CreatedAt、ID 排序）。
func (s Store) List() ([]*ComplianceRecord, error) {
	entries, err := os.ReadDir(s.RecordsDir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []*ComplianceRecord
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".json")
		if !validRecordID(id) {
			continue
		}
		rec, err := s.Load(id)
		if err != nil {
			continue
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// Remove 删除合规记录（用于已清理的记录；promote 幂等保留 promoted 记录）。
func (s Store) Remove(id string) error {
	if !validRecordID(id) {
		return fmt.Errorf("invalid record id %q", id)
	}
	err := os.Remove(s.recordPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
