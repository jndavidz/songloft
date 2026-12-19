package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"songloft/internal/fileutil"
)

// 整理结果状态。
const (
	ResultPending     = "pending"     // 已移入待入库区并生成合规记录
	ResultDuplicate   = "duplicate"   // 目标已存在且内容一致，源文件已清理
	ResultConflict    = "conflict"    // 目标已存在但内容不同，已进冲突隔离区
	ResultQuarantined = "quarantined" // 门禁不合规，已进隔离区并写入原因
	ResultIgnored     = "ignored"     // 非音频/临时/隐藏/已不存在，无需处理
	ResultError       = "error"       // 暂态 IO 错误（可经巡检重试）
)

// FileResult 是单个文件的整理结果。
type FileResult struct {
	Source      string        `json:"source"`
	File        string        `json:"file"`
	Status      string        `json:"status"`
	Tier        string        `json:"tier,omitempty"`
	FinalPath   string        `json:"final_path,omitempty"`
	PendingPath string        `json:"pending_path,omitempty"`
	RecordID    string        `json:"record_id,omitempty"`
	Rules       []RuleFailure `json:"rules,omitempty"`
	Error       string        `json:"error,omitempty"`
}

// QuarantineReason 写入隔离区的原因 JSON（与隔离文件同目录，文件名 <file>.reason.json）。
type QuarantineReason struct {
	File        string        `json:"file"`
	Source      string        `json:"source"`
	RuleVersion string        `json:"rule_version"`
	Rules       []RuleFailure `json:"rules"`
	FinalPath   string        `json:"final_path,omitempty"`
	PendingPath string        `json:"pending_path,omitempty"`
	RecordedAt  time.Time     `json:"recorded_at"`
}

// Organizer 是统一整理器核心：对 staging 来源目录执行门禁、补标签、预排路径、
// 移入待入库区并生成合规记录；失败则隔离。所有文件操作串行化保证幂等。
type Organizer struct {
	Root  string
	Store Store
	Now   func() time.Time

	mu sync.Mutex
}

func NewOrganizer(musicRoot string) *Organizer {
	root := filepath.Clean(musicRoot)
	return &Organizer{
		Root:  root,
		Store: NewStore(root),
		Now:   func() time.Time { return time.Now().UTC() },
	}
}

// SourceDir 返回 staging/<source> 的绝对路径。
func (o *Organizer) SourceDir(source string) string {
	return filepath.Join(o.Root, DirStaging, source)
}

// ProcessFile 整理单个文件（幂等；同一文件重复调用只会首次生效）。
func (o *Organizer) ProcessFile(ctx context.Context, source, filePath string) FileResult {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.processFileLocked(ctx, source, filePath)
}

// ProcessSource 扫描并整理 staging/<source> 下的全部候选文件。
func (o *Organizer) ProcessSource(ctx context.Context, source string) ([]FileResult, error) {
	if !IsSourceName(source) {
		return nil, fmt.Errorf("unknown staging source %q", source)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	dir := o.SourceDir(source)
	var results []FileResult
	if _, err := os.Stat(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return results, nil
		}
		return nil, err
	}
	var files []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if path != dir && strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(name, ".") || IsSidecarName(name) || IsTempOrEncryptedName(name) {
			return nil
		}
		if !IsAudioCandidateExt(name) {
			return nil
		}
		files = append(files, path)
		return nil
	})
	if err != nil {
		return results, err
	}
	sort.Strings(files)
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		results = append(results, o.processFileLocked(ctx, source, file))
	}
	return results, nil
}

// ProcessAll 扫描全部 staging 来源子目录。
func (o *Organizer) ProcessAll(ctx context.Context) ([]FileResult, error) {
	var all []FileResult
	for _, source := range SourceNames {
		results, err := o.ProcessSource(ctx, source)
		all = append(all, results...)
		if err != nil {
			return all, err
		}
	}
	return all, nil
}

func (o *Organizer) processFileLocked(ctx context.Context, source, filePath string) FileResult {
	abs, err := filepath.Abs(filePath)
	if err != nil {
		return FileResult{Source: source, File: filePath, Status: ResultError, Error: err.Error()}
	}
	info, err := os.Stat(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return FileResult{Source: source, File: abs, Status: ResultIgnored}
		}
		return FileResult{Source: source, File: abs, Status: ResultError, Error: err.Error()}
	}
	name := filepath.Base(abs)
	if !info.Mode().IsRegular() || strings.HasPrefix(name, ".") || IsSidecarName(name) || IsTempOrEncryptedName(name) {
		return FileResult{Source: source, File: abs, Status: ResultIgnored}
	}
	if !IsAudioCandidateExt(name) {
		return FileResult{Source: source, File: abs, Status: ResultIgnored}
	}
	if err := ctx.Err(); err != nil {
		return FileResult{Source: source, File: abs, Status: ResultError, Error: err.Error()}
	}

	relSource, _ := filepath.Rel(o.Root, abs)
	relSourceSlash := filepath.ToSlash(relSource)
	gate := InspectAudioFile(abs, source, true)
	if !gate.OK {
		dest, err := o.moveToQuarantine(abs, source, false, QuarantineReason{
			File:        relSourceSlash,
			Source:      source,
			RuleVersion: RulesVersion,
			Rules:       gate.Failures,
			FinalPath:   gate.FinalPath,
			PendingPath: gate.PendingPath,
			RecordedAt:  o.Now(),
		})
		if err != nil {
			return FileResult{Source: source, File: abs, Status: ResultError, Error: err.Error(), Rules: gate.Failures}
		}
		o.cleanupSidecar(abs)
		return FileResult{Source: source, File: abs, Status: ResultQuarantined, Rules: gate.Failures, PendingPath: dest}
	}

	// 仅用确定性来源（文件已有标签 + 下载 sidecar）补齐缺失基础标签，并写回文件。
	if len(gate.FilledFields) > 0 {
		if err := WriteResolvedTags(abs, gate.Tags); err != nil {
			failure := []RuleFailure{{Rule: "tag_write_failed", Field: "tags", Detail: err.Error()}}
			if _, qerr := o.moveToQuarantine(abs, source, false, QuarantineReason{
				File: relSourceSlash, Source: source, RuleVersion: RulesVersion, Rules: failure,
				FinalPath: gate.FinalPath, PendingPath: gate.PendingPath, RecordedAt: o.Now(),
			}); qerr != nil {
				return FileResult{Source: source, File: abs, Status: ResultError, Error: qerr.Error(), Rules: failure}
			}
			o.cleanupSidecar(abs)
			return FileResult{Source: source, File: abs, Status: ResultQuarantined, Rules: failure}
		}
		// 写回后复验（哈希/大小已变化，必须重算）。
		gate = InspectAudioFile(abs, source, true)
		if !gate.OK {
			dest, qerr := o.moveToQuarantine(abs, source, false, QuarantineReason{
				File: relSourceSlash, Source: source, RuleVersion: RulesVersion, Rules: gate.Failures,
				FinalPath: gate.FinalPath, PendingPath: gate.PendingPath, RecordedAt: o.Now(),
			})
			if qerr != nil {
				return FileResult{Source: source, File: abs, Status: ResultError, Error: qerr.Error(), Rules: gate.Failures}
			}
			o.cleanupSidecar(abs)
			return FileResult{Source: source, File: abs, Status: ResultQuarantined, Rules: gate.Failures, PendingPath: dest}
		}
	}

	finalAbs := filepath.Join(o.Root, filepath.FromSlash(gate.FinalPath))
	pendingAbs := filepath.Join(o.Root, filepath.FromSlash(gate.PendingPath))

	// 冲突策略：目标已存在且内容一致 → 跳过并清理源文件；内容不同 → 进冲突隔离区。
	for _, existing := range []string{finalAbs, pendingAbs} {
		if st, err := os.Stat(existing); err == nil {
			same, cerr := sameContent(abs, st, existing)
			if cerr != nil {
				return FileResult{Source: source, File: abs, Status: ResultError, Error: cerr.Error()}
			}
			if same {
				if err := os.Remove(abs); err != nil && !errors.Is(err, os.ErrNotExist) {
					return FileResult{Source: source, File: abs, Status: ResultError, Error: err.Error()}
				}
				o.cleanupSidecar(abs)
				return FileResult{
					Source: source, File: abs, Status: ResultDuplicate,
					FinalPath: gate.FinalPath, PendingPath: gate.PendingPath,
				}
			}
			failure := []RuleFailure{{Rule: "target_conflict", Detail: "target exists with different content"}}
			dest, qerr := o.moveToQuarantine(abs, source, true, QuarantineReason{
				File: relSourceSlash, Source: source, RuleVersion: RulesVersion, Rules: failure,
				FinalPath: gate.FinalPath, PendingPath: gate.PendingPath, RecordedAt: o.Now(),
			})
			if qerr != nil {
				return FileResult{Source: source, File: abs, Status: ResultError, Error: qerr.Error(), Rules: failure}
			}
			o.cleanupSidecar(abs)
			return FileResult{
				Source: source, File: abs, Status: ResultConflict, Rules: failure,
				FinalPath: gate.FinalPath, PendingPath: dest,
			}
		}
	}

	if err := os.MkdirAll(filepath.Dir(pendingAbs), 0o755); err != nil {
		return FileResult{Source: source, File: abs, Status: ResultError, Error: err.Error()}
	}
	if err := fileutil.MoveFile(abs, pendingAbs); err != nil {
		return FileResult{Source: source, File: abs, Status: ResultError, Error: err.Error()}
	}
	o.cleanupSidecar(abs)

	rec := &ComplianceRecord{
		ID:          RecordID(gate.FinalPath),
		RuleVersion: RulesVersion,
		Source:      source,
		SourceFile:  relSourceSlash,
		PendingPath: gate.PendingPath,
		FinalPath:   gate.FinalPath,
		Tier:        gate.Tier,
		Format:      gate.Format,
		FileHash:    gate.FileHash,
		FileSize:    gate.FileSize,
		DurationSec: durationOf(gate),
		BitRateKbps: bitrateOf(gate),
		Tags:        gate.Tags,
		Platform:    gate.Platform,
		Status:      RecordPending,
		CreatedAt:   o.Now(),
	}
	if err := o.Store.Save(rec); err != nil {
		_ = fileutil.MoveFile(pendingAbs, abs)
		return FileResult{Source: source, File: abs, Status: ResultError, Error: "save compliance record: " + err.Error()}
	}
	return FileResult{
		Source: source, File: abs, Status: ResultPending,
		FinalPath: gate.FinalPath, PendingPath: gate.PendingPath, RecordID: rec.ID,
	}
}

func durationOf(g *GateResult) float64 {
	if g == nil || g.Probe == nil {
		return 0
	}
	return g.Probe.DurationSec
}

func bitrateOf(g *GateResult) int {
	if g == nil || g.Probe == nil || g.Probe.Format != "mp3" {
		return 0
	}
	return g.Probe.AvgKbps
}

func sameContent(sourcePath string, targetInfo os.FileInfo, targetPath string) (bool, error) {
	sourceInfo, err := os.Stat(sourcePath)
	if err != nil {
		return false, err
	}
	if targetInfo.IsDir() || !targetInfo.Mode().IsRegular() {
		return false, nil
	}
	if sourceInfo.Size() != targetInfo.Size() {
		return false, nil
	}
	srcHash, _, err := HashFile(sourcePath)
	if err != nil {
		return false, err
	}
	tgtHash, _, err := HashFile(targetPath)
	if err != nil {
		return false, err
	}
	return srcHash == tgtHash, nil
}

func (o *Organizer) cleanupSidecar(audioPath string) {
	_ = os.Remove(SidecarPath(audioPath))
}

// moveToQuarantine 把文件移入 staging/quarantine/<source> 或 conflict 并写原因 JSON。
func (o *Organizer) moveToQuarantine(absPath, source string, conflict bool, reason QuarantineReason) (string, error) {
	dir := filepath.Join(o.Store.QuarantineDir(), source)
	if conflict {
		dir = o.Store.ConflictDir()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	dest := uniqueDestination(dir, filepath.Base(absPath))
	if err := fileutil.MoveFile(absPath, dest); err != nil {
		return "", err
	}
	data, err := json.MarshalIndent(reason, "", "  ")
	if err != nil {
		return dest, nil
	}
	_ = os.WriteFile(dest+".reason.json", data, 0o644)
	return dest, nil
}

func uniqueDestination(dir, name string) string {
	candidate := filepath.Join(dir, name)
	if _, err := os.Lstat(candidate); errors.Is(err, os.ErrNotExist) {
		return candidate
	}
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for n := 2; n < 100000; n++ {
		candidate = filepath.Join(dir, fmt.Sprintf("%s (%d)%s", base, n, ext))
		if _, err := os.Lstat(candidate); errors.Is(err, os.ErrNotExist) {
			return candidate
		}
	}
	return filepath.Join(dir, fmt.Sprintf("%s-%d%s", base, time.Now().UnixNano(), ext))
}
