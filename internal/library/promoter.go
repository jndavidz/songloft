package library

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"songloft/internal/fileutil"
)

// promote 结果状态。
const (
	PromotePromoted        = "promoted"
	PromoteDeduped         = "deduped"
	PromoteAlreadyPromoted = "already_promoted"
	PromoteRejected        = "rejected"
	PromoteConflict        = "conflict"
	PromoteError           = "error"
)

// resolveRelativeUnderRoot 解析记录中的相对路径并拒绝穿越。
func resolveRelativeUnderRoot(root, rel string) (string, error) {
	if strings.TrimSpace(rel) == "" {
		return "", errors.New("empty relative path")
	}
	fromSlash := filepath.FromSlash(rel)
	if !filepath.IsLocal(fromSlash) || filepath.Clean(fromSlash) == "." {
		return "", fmt.Errorf("path traversal not allowed: %q", rel)
	}
	abs := filepath.Join(root, fromSlash)
	check, err := filepath.Rel(root, abs)
	if err != nil || check == ".." || strings.HasPrefix(check, ".."+string(filepath.Separator)) || filepath.IsAbs(check) {
		return "", fmt.Errorf("path outside root: %q", rel)
	}
	return abs, nil
}

// PendingItem 是待入库清单条目：展示记录读数并给出实时复验结果（不移动文件）。
type PendingItem struct {
	ID              string           `json:"id"`
	FinalPath       string           `json:"final_path"`
	PendingPath     string           `json:"pending_path"`
	Tier            string           `json:"tier"`
	Source          string           `json:"source"`
	Platform        string           `json:"platform,omitempty"`
	FileHash        string           `json:"file_hash"`
	CurrentHash     string           `json:"current_hash,omitempty"`
	FileSize        int64            `json:"file_size"`
	Format          string           `json:"format"`
	BitRateKbps     int              `json:"bit_rate_kbps,omitempty"`
	DurationSec     float64          `json:"duration_sec,omitempty"`
	Tags            Tags             `json:"tags"`
	RuleVersion     string           `json:"rule_version"`
	CreatedAt       string           `json:"created_at"`
	Valid           bool             `json:"valid"`
	ValidationError string           `json:"validation_error,omitempty"`
	FailedRules     []RuleFailure    `json:"failed_rules,omitempty"`
	Compliance      ComplianceRecord `json:"compliance"`
}

// PromoteResult 是单条 promote 的结果。
type PromoteResult struct {
	ID          string        `json:"id"`
	Status      string        `json:"status"`
	FinalPath   string        `json:"final_path,omitempty"`
	Error       string        `json:"error,omitempty"`
	FailedRules []RuleFailure `json:"failed_rules,omitempty"`
}

// PromoteHooks 允许服务端在文件进入库根后同步更新曲库索引。
type PromoteHooks struct {
	AfterMove func(ctx context.Context, rec *ComplianceRecord, oldPendingAbs, finalAbs string, deduped bool) error
}

// ListPending 返回所有状态为 pending 的待入库项，并实时复验（只读，不移动/不修改文件）。
func (o *Organizer) ListPending(ctx context.Context) ([]PendingItem, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	records, err := o.Store.List()
	if err != nil {
		return nil, err
	}
	items := make([]PendingItem, 0, len(records))
	for _, rec := range records {
		if rec.Status != RecordPending {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		items = append(items, o.pendingItemLocked(rec))
	}
	return items, nil
}

func (o *Organizer) pendingItemLocked(rec *ComplianceRecord) PendingItem {
	item := PendingItem{
		ID:          rec.ID,
		FinalPath:   rec.FinalPath,
		PendingPath: rec.PendingPath,
		Tier:        rec.Tier,
		Source:      rec.Source,
		Platform:    rec.Platform,
		FileHash:    rec.FileHash,
		FileSize:    rec.FileSize,
		Format:      rec.Format,
		BitRateKbps: rec.BitRateKbps,
		DurationSec: rec.DurationSec,
		Tags:        rec.Tags,
		RuleVersion: rec.RuleVersion,
		CreatedAt:   rec.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
		Compliance:  *rec,
	}
	pendingAbs, pathErr := resolveRelativeUnderRoot(o.Root, rec.PendingPath)
	var failures []RuleFailure
	if pathErr != nil {
		failures = append(failures, RuleFailure{Rule: "invalid_pending_path", Detail: pathErr.Error()})
	} else {
		if rec.RuleVersion != RulesVersion {
			failures = append(failures, RuleFailure{Rule: "rule_version_mismatch", Detail: rec.RuleVersion})
		}
		hash, size, gate, err := VerifyPromotedContent(pendingAbs, rec.Source)
		if err != nil {
			failures = append(failures, RuleFailure{Rule: "pending_unreadable", Detail: err.Error()})
		} else {
			item.CurrentHash = hash
			if hash != rec.FileHash || size != rec.FileSize {
				failures = append(failures, RuleFailure{Rule: "hash_mismatch", Detail: "pending file changed since compliance record"})
			}
			if !gate.OK {
				failures = append(failures, gate.Failures...)
			} else if gate.FinalPath != rec.FinalPath {
				failures = append(failures, RuleFailure{Rule: "final_path_mismatch", Detail: fmt.Sprintf("recorded %s, recomputed %s", rec.FinalPath, gate.FinalPath)})
			}
		}
	}
	item.FailedRules = failures
	item.Valid = len(failures) == 0
	if len(failures) > 0 {
		item.ValidationError = failures[0].Rule
		if failures[0].Detail != "" {
			item.ValidationError += ": " + failures[0].Detail
		}
	}
	return item
}

// Promote 人工确认入库：重算哈希并复验全部规则，通过后移动至库根并回调更新索引。
// 幂等：重复 promote 已入库记录返回 already_promoted；并发调用由锁串行化。
func (o *Organizer) Promote(ctx context.Context, ids []string, hooks PromoteHooks) []PromoteResult {
	o.mu.Lock()
	defer o.mu.Unlock()
	results := make([]PromoteResult, 0, len(ids))
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			results = append(results, PromoteResult{ID: id, Status: PromoteError, Error: err.Error()})
			continue
		}
		results = append(results, o.promoteOneLocked(ctx, id, hooks))
	}
	return results
}

func (o *Organizer) promoteOneLocked(ctx context.Context, id string, hooks PromoteHooks) PromoteResult {
	rec, err := o.Store.Load(id)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return PromoteResult{ID: id, Status: PromoteRejected, Error: "record not found", FailedRules: []RuleFailure{{Rule: "record_not_found"}}}
		}
		return PromoteResult{ID: id, Status: PromoteError, Error: err.Error()}
	}
	if rec.Status == RecordPromoted {
		return PromoteResult{ID: id, Status: PromoteAlreadyPromoted, FinalPath: rec.FinalPath}
	}
	if rec.Status == RecordConflict {
		return PromoteResult{ID: id, Status: PromoteConflict, FinalPath: rec.FinalPath, Error: "record is quarantined for conflict", FailedRules: rec.FailedRules}
	}
	pendingAbs, pendingErr := resolveRelativeUnderRoot(o.Root, rec.PendingPath)
	finalAbs, finalErr := resolveRelativeUnderRoot(o.Root, rec.FinalPath)
	if pendingErr != nil || finalErr != nil {
		err := pendingErr
		if err == nil {
			err = finalErr
		}
		return PromoteResult{ID: id, Status: PromoteRejected, Error: err.Error(), FailedRules: []RuleFailure{{Rule: "invalid_record_path", Detail: err.Error()}}}
	}
	reject := func(failures []RuleFailure) PromoteResult {
		rec.LastError = failures[0].Rule
		rec.FailedRules = failures
		_ = o.Store.Save(rec)
		return PromoteResult{ID: id, Status: PromoteRejected, FinalPath: rec.FinalPath, Error: rec.LastError, FailedRules: failures}
	}

	info, err := os.Stat(pendingAbs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return reject([]RuleFailure{{Rule: "pending_missing", Detail: "pending file no longer exists"}})
		}
		return PromoteResult{ID: id, Status: PromoteError, Error: err.Error()}
	}
	if !info.Mode().IsRegular() {
		return reject([]RuleFailure{{Rule: "pending_not_regular"}})
	}
	if rec.RuleVersion != RulesVersion {
		return reject([]RuleFailure{{Rule: "rule_version_mismatch", Detail: rec.RuleVersion}})
	}
	hash, size, gate, err := VerifyPromotedContent(pendingAbs, rec.Source)
	if err != nil {
		return reject([]RuleFailure{{Rule: "pending_unreadable", Detail: err.Error()}})
	}
	if hash != rec.FileHash || size != rec.FileSize {
		return reject([]RuleFailure{{Rule: "hash_mismatch", Detail: "pending file changed since compliance record"}})
	}
	if !gate.OK {
		return reject(gate.Failures)
	}
	if gate.FinalPath != rec.FinalPath {
		return reject([]RuleFailure{{Rule: "final_path_mismatch", Detail: fmt.Sprintf("recorded %s, recomputed %s", rec.FinalPath, gate.FinalPath)}})
	}

	// 目标已存在：内容一致 → 清理 pending 源文件（dedup）；内容不同 → 冲突隔离。
	if targetInfo, statErr := os.Stat(finalAbs); statErr == nil {
		if !targetInfo.IsDir() && targetInfo.Mode().IsRegular() && targetInfo.Size() == size {
			targetHash, _, herr := HashFile(finalAbs)
			if herr == nil && targetHash == hash {
				if err := os.Remove(pendingAbs); err != nil && !errors.Is(err, os.ErrNotExist) {
					return PromoteResult{ID: id, Status: PromoteError, Error: err.Error()}
				}
				now := o.Now()
				rec.Status, rec.PromotedAt, rec.PromotedDeduped = RecordPromoted, &now, true
				rec.LastError, rec.FailedRules = "", nil
				if hooks.AfterMove != nil {
					if herr := hooks.AfterMove(ctx, rec, pendingAbs, finalAbs, true); herr != nil {
						rec.LastError = herr.Error()
						_ = o.Store.Save(rec)
						return PromoteResult{ID: id, Status: PromoteError, FinalPath: rec.FinalPath, Error: herr.Error()}
					}
				}
				if err := o.Store.Save(rec); err != nil {
					return PromoteResult{ID: id, Status: PromoteError, Error: err.Error()}
				}
				return PromoteResult{ID: id, Status: PromoteDeduped, FinalPath: rec.FinalPath}
			}
		}
		// 目标存在但不同 → 冲突隔离。
		failures := []RuleFailure{{Rule: "target_conflict", Detail: "target exists with different content"}}
		reason := QuarantineReason{
			File:        rec.PendingPath,
			Source:      rec.Source,
			RuleVersion: RulesVersion,
			Rules:       failures,
			FinalPath:   rec.FinalPath,
			PendingPath: rec.PendingPath,
			RecordedAt:  o.Now(),
		}
		if _, qerr := o.moveToQuarantine(pendingAbs, rec.Source, true, reason); qerr != nil {
			return PromoteResult{ID: id, Status: PromoteError, Error: qerr.Error()}
		}
		rec.Status, rec.LastError, rec.FailedRules = RecordConflict, "target_conflict", failures
		_ = o.Store.Save(rec)
		return PromoteResult{ID: id, Status: PromoteConflict, FinalPath: rec.FinalPath, Error: "target_conflict", FailedRules: failures}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return PromoteResult{ID: id, Status: PromoteError, Error: statErr.Error()}
	}

	if err := os.MkdirAll(filepath.Dir(finalAbs), 0o755); err != nil {
		return PromoteResult{ID: id, Status: PromoteError, Error: err.Error()}
	}
	if err := fileutil.MoveFile(pendingAbs, finalAbs); err != nil {
		return PromoteResult{ID: id, Status: PromoteError, Error: err.Error()}
	}
	if hooks.AfterMove != nil {
		if herr := hooks.AfterMove(ctx, rec, pendingAbs, finalAbs, false); herr != nil {
			_ = fileutil.MoveFile(finalAbs, pendingAbs)
			rec.LastError = herr.Error()
			rec.FailedRules = []RuleFailure{{Rule: "index_update_failed", Detail: herr.Error()}}
			_ = o.Store.Save(rec)
			return PromoteResult{ID: id, Status: PromoteError, FinalPath: rec.FinalPath, Error: herr.Error(), FailedRules: rec.FailedRules}
		}
	}
	now := o.Now()
	rec.Status, rec.PromotedAt, rec.PromotedDeduped = RecordPromoted, &now, false
	rec.LastError, rec.FailedRules = "", nil
	if err := o.Store.Save(rec); err != nil {
		// 回滚文件移动保持现场一致。
		_ = fileutil.MoveFile(finalAbs, pendingAbs)
		rec.Status, rec.PromotedAt = RecordPending, nil
		return PromoteResult{ID: id, Status: PromoteError, Error: err.Error()}
	}
	return PromoteResult{ID: id, Status: PromotePromoted, FinalPath: rec.FinalPath}
}

// TargetAbs 把记录的最终相对路径解析为绝对路径。
func (o *Organizer) TargetAbs(rel string) string {
	abs, err := resolveRelativeUnderRoot(o.Root, rel)
	if err != nil {
		return filepath.Join(o.Root, filepath.FromSlash(path.Clean("/"+strings.TrimPrefix(rel, "/"))))
	}
	return abs
}
