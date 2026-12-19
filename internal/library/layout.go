// Package library 实现统一音乐库的文件系统契约：库面布局与路径分类、
// 整理器门禁与规范预排路径、合规记录与待入库、promote 与隔离区。
//
// 该包只依赖文件系统与本地音频解析（零网络），可被服务端与独立 CLI 共用。
package library

import (
	"path/filepath"
	"strings"
)

// 统一音乐库布局常量（均相对 music_path）。
const (
	DirLossless   = "lossless"
	DirMP3        = "mp3"
	DirStaging    = "staging"
	DirPending    = "pending"
	DirQuarantine = "quarantine"
	DirConflict   = "conflict"
	DirRecords    = ".records"

	RulesVersion = "unified-library-v1"

	TierLossless = "lossless"
	TierMP3      = "mp3"
	TierStaging  = "staging"

	StateOrganized   = "organized"
	StateUnorganized = "unorganized"

	ClassLossless   = "lossless"
	ClassMP3        = "mp3"
	ClassStaging    = "staging"
	ClassPending    = "pending"
	ClassQuarantine = "quarantine"
	ClassOther      = "other"
)

// SourceNames 是所有下载/手动来源的 staging 子目录（按固定顺序）。
var SourceNames = []string{"musicdl", "songloft", "cloud", "manual"}

// IsSourceName 报告 name 是否为合法的 staging 来源子目录。
func IsSourceName(name string) bool {
	for _, s := range SourceNames {
		if s == name {
			return true
		}
	}
	return false
}

// PathInfo 是文件相对 music_path 的统一曲库分类结果。
type PathInfo struct {
	RelPath     string `json:"rel_path"` // 正斜杠相对路径
	Tier        string `json:"tier"`     // lossless / mp3 / staging
	State       string `json:"state"`    // organized / unorganized
	Class       string `json:"class"`    // lossless / mp3 / staging / pending / quarantine / other
	Source      string `json:"source"`   // staging 来源或 pending
	Indexable   bool   `json:"indexable"`
	PendingTier string `json:"pending_tier,omitempty"` // pending 目录内的目标档位
}

// Classify 把任意文件路径映射为统一曲库分类。
// ok=false 表示路径不在 music_root 下或不属于统一曲库范围（应排除索引）。
// 该函数只做基于路径结构的判断；staging mp3 是否“已完成下载”由
// IsCompletedStagingMP3 进一步做内容校验。
func Classify(musicRoot, filePath string) (PathInfo, bool) {
	root := filepath.Clean(musicRoot)
	clean := filepath.Clean(filePath)
	if root == "" || clean == "" {
		return PathInfo{}, false
	}
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	if abs, err := filepath.Abs(clean); err == nil {
		clean = abs
	}
	rel, err := filepath.Rel(root, clean)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return PathInfo{}, false
	}
	relSlash := filepath.ToSlash(rel)
	parts := strings.Split(relSlash, "/")
	if len(parts) == 0 || hasIgnoredSegment(parts) {
		return PathInfo{}, false
	}

	info := PathInfo{RelPath: relSlash}
	if parts[0] == DirLossless || parts[0] == DirMP3 {
		if len(parts) < 2 {
			return PathInfo{}, false
		}
		if parts[0] == DirLossless {
			info.Tier, info.Class = TierLossless, ClassLossless
		} else {
			info.Tier, info.Class = TierMP3, ClassMP3
		}
		info.State = StateOrganized
		info.Indexable = true
		return info, true
	}
	if parts[0] != DirStaging || len(parts) < 3 {
		return PathInfo{}, false
	}
	switch parts[1] {
	case DirQuarantine:
		info.Class, info.Source = ClassQuarantine, DirQuarantine
		return info, true
	case DirPending:
		// staging/pending/<tier>/<canonical path>
		tier := parts[2]
		if tier != TierLossless && tier != TierMP3 {
			info.Class, info.Source = ClassPending, DirPending
			return info, true
		}
		info.Class, info.Source, info.PendingTier = ClassPending, DirPending, tier
		if tier == TierMP3 && len(parts) >= 5 && strings.EqualFold(filepath.Ext(parts[len(parts)-1]), ".mp3") {
			info.Tier, info.State = TierStaging, StateUnorganized
			info.Indexable = true
		}
		return info, true
	}
	if !IsSourceName(parts[1]) {
		return PathInfo{}, false
	}
	info.Class, info.Source = ClassStaging, parts[1]
	if strings.EqualFold(filepath.Ext(parts[len(parts)-1]), ".mp3") {
		info.Tier, info.State = TierStaging, StateUnorganized
		info.Indexable = true
	}
	return info, true
}

// IsIndexablePath 报告路径是否属于曲库索引范围（路径结构层，不含 staging 内容校验）。
func IsIndexablePath(musicRoot, filePath string) bool {
	info, ok := Classify(musicRoot, filePath)
	return ok && info.Indexable
}

// IsStagingSourcePath 报告路径是否位于某个 staging 来源目录内（含嵌套）。
func IsStagingSourcePath(musicRoot, filePath string) (string, bool) {
	info, ok := Classify(musicRoot, filePath)
	if !ok || info.Class != ClassStaging || !IsSourceName(info.Source) {
		return "", false
	}
	return info.Source, true
}

// HasIgnoredSegment 报告相对路径是否包含隐藏/临时/加密件片段。
func HasIgnoredSegment(rel string) bool {
	return hasIgnoredSegment(strings.Split(filepath.ToSlash(rel), "/"))
}

func hasIgnoredSegment(parts []string) bool {
	for i, part := range parts {
		if part == "" || part == "." || part == ".." {
			return true
		}
		if strings.HasPrefix(part, ".") {
			return true
		}
		if i == len(parts)-1 && IsTempOrEncryptedName(part) {
			return true
		}
		if i < len(parts)-1 && isTempDirName(part) {
			return true
		}
	}
	return false
}

func isTempDirName(name string) bool {
	switch strings.ToLower(name) {
	case "tmp", "temp", ".tmp", ".temp", "quarantine":
		return true
	}
	return false
}

var tempSuffixes = []string{
	".tmp", ".temp", ".part", ".partial", ".crdownload", ".download", ".aria2", ".lock", ".tmp.mp3",
}

var encryptedExts = map[string]bool{
	".ncm": true, ".kgm": true, ".kge": true, ".kgtemp": true,
	".mflac": true, ".mflac0": true, ".mflac1": true,
	".mgg": true, ".mgg0": true, ".mgg1": true,
	".qmc0": true, ".qmc2": true, ".qmc3": true, ".qmcflac": true, ".qmcogg": true,
	".mogg": true,
}

// IsTempOrEncryptedName 报告文件名是否为临时/半成品/加密件。
func IsTempOrEncryptedName(name string) bool {
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, "~") {
		return true
	}
	for _, suffix := range tempSuffixes {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	if encryptedExts[filepath.Ext(lower)] {
		return true
	}
	return false
}

// IsAudioCandidateExt 报告扩展名是否为整理器需要处理的音频候选（不支持的格式会被隔离）。
func IsAudioCandidateExt(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp3", ".flac", ".ape", ".wav", ".dff", ".dsf", ".m4a", ".aac", ".ogg", ".wma", ".aiff", ".aif", ".opus":
		return true
	}
	return false
}

// IsSidecarName 报告文件名是否为整理器应忽略的旁挂文件（元数据/歌词/图片）。
func IsSidecarName(name string) bool {
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, ".meta.json") || strings.HasSuffix(lower, ".reason.json") {
		return true
	}
	switch filepath.Ext(lower) {
	case ".json", ".lrc", ".jpg", ".jpeg", ".png", ".webp", ".txt", ".nfo", ".cue", ".m3u", ".m3u8", ".outbox":
		return true
	}
	return false
}

// CanonicalFinalPath 根据解析后的标签与档位生成规范最终路径（相对 music_path，正斜杠）。
func CanonicalFinalPath(tier string, tags Tags, ext string) (string, []RuleFailure) {
	var failures []RuleFailure
	if tier != TierLossless && tier != TierMP3 {
		return "", []RuleFailure{{Rule: "invalid_tier", Detail: tier}}
	}
	ext = strings.ToLower(ext)
	if tier == TierLossless && ext != ".flac" {
		failures = append(failures, RuleFailure{Rule: "lossless_requires_flac", Field: "format", Detail: ext})
	}
	if tier == TierMP3 && ext != ".mp3" {
		failures = append(failures, RuleFailure{Rule: "mp3_requires_mp3", Field: "format", Detail: ext})
	}
	checkRequired := func(field, value string) {
		if strings.TrimSpace(value) == "" {
			failures = append(failures, RuleFailure{Rule: "missing_tag", Field: field, Detail: field + " is required"})
			return
		}
		if err := ValidateComponent(value); err != nil {
			failures = append(failures, RuleFailure{Rule: "invalid_path_character", Field: field, Detail: err.Error()})
		}
	}
	checkRequired("title", tags.Title)
	checkRequired("artist", tags.Artist)
	checkRequired("album", tags.Album)
	if tags.Compilation {
		if strings.TrimSpace(tags.AlbumArtist) == "" {
			failures = append(failures, RuleFailure{Rule: "missing_album_artist", Field: "album_artist", Detail: "compilation requires album artist"})
		}
	} else if strings.TrimSpace(tags.AlbumArtist) != "" {
		if err := ValidateComponent(tags.AlbumArtist); err != nil {
			failures = append(failures, RuleFailure{Rule: "invalid_path_character", Field: "album_artist", Detail: err.Error()})
		}
	}
	if strings.TrimSpace(tags.Track) == "" {
		failures = append(failures, RuleFailure{Rule: "missing_tag", Field: "track", Detail: "track is required"})
	} else if num, _, ok := ParseIndex(tags.Track); !ok || num <= 0 {
		failures = append(failures, RuleFailure{Rule: "invalid_track", Field: "track", Detail: tags.Track})
	}
	discNum, discTotal, discOK := 0, 0, true
	if strings.TrimSpace(tags.Disc) != "" {
		discNum, discTotal, discOK = ParseIndex(tags.Disc)
		if !discOK || discNum <= 0 {
			failures = append(failures, RuleFailure{Rule: "invalid_disc", Field: "disc", Detail: tags.Disc})
		}
	}
	if len(failures) > 0 {
		return "", failures
	}

	trackNum, _, _ := ParseIndex(tags.Track)
	dirArtist := strings.TrimSpace(tags.Artist)
	if tags.Compilation {
		dirArtist = "Various Artists"
	} else if strings.TrimSpace(tags.AlbumArtist) != "" {
		dirArtist = strings.TrimSpace(tags.AlbumArtist)
	}
	album := strings.TrimSpace(tags.Album)
	title := strings.TrimSpace(tags.Title)
	filename := formatTrackFileName(trackNum, title, ext)
	parts := []string{tier, dirArtist, album}
	if discNum > 1 || discTotal > 1 {
		parts = append(parts, discDir(discNum))
	}
	parts = append(parts, filename)
	return strings.Join(parts, "/"), nil
}

// ValidateComponent 校验单个路径组件：禁止路径分隔符、非法字符、控制字符与首尾空白/点。
func ValidateComponent(s string) error {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return &pathComponentError{msg: "empty path component"}
	}
	if trimmed != s {
		return &pathComponentError{msg: "leading or trailing whitespace"}
	}
	if s == "." || s == ".." {
		return &pathComponentError{msg: "dot path component"}
	}
	if strings.HasPrefix(s, ".") || strings.HasSuffix(s, ".") {
		return &pathComponentError{msg: "component must not start or end with '.'"}
	}
	if len(s) > 200 {
		return &pathComponentError{msg: "component exceeds 200 bytes"}
	}
	for _, r := range s {
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|':
			return &pathComponentError{msg: "illegal character"}
		}
		if r < 0x20 || r == 0x7f {
			return &pathComponentError{msg: "control character"}
		}
	}
	return nil
}

type pathComponentError struct{ msg string }

func (e *pathComponentError) Error() string { return e.msg }

func pad2(n int) string {
	if n < 10 {
		return "0" + itoa(n)
	}
	return itoa(n)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func formatTrackFileName(track int, title, ext string) string {
	return pad2(track) + " - " + title + ext
}

func discDir(n int) string {
	return "Disc " + itoa(n)
}
