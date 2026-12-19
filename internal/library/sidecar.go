package library

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// SourceMetadata 是下载源随文件返回的确定性元数据（sidecar：<audio>.meta.json）。
// 整理器只使用文件内标签与此侧车，不发起任何网络请求。
type SourceMetadata struct {
	Title       string `json:"title,omitempty"`
	Artist      string `json:"artist,omitempty"`
	Album       string `json:"album,omitempty"`
	AlbumArtist string `json:"album_artist,omitempty"`
	Track       string `json:"track,omitempty"`
	Disc        string `json:"disc,omitempty"`
	Compilation *bool  `json:"compilation,omitempty"`
	Platform    string `json:"platform,omitempty"`
	Source      string `json:"source,omitempty"`
}

// SidecarPath 返回音频文件对应的 sidecar 元数据文件路径。
func SidecarPath(audioPath string) string { return audioPath + ".meta.json" }

// WriteSourceMetadata 原子写入 sidecar 元数据。
func WriteSourceMetadata(audioPath string, meta SourceMetadata) error {
	if meta == (SourceMetadata{}) {
		return nil
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	path := SidecarPath(audioPath)
	tmp, err := os.CreateTemp(filepath.Dir(path), ".meta-*.tmp")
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
	return os.Rename(tmpName, path)
}

// ReadSourceMetadata 读取 sidecar；不存在返回 nil, nil；损坏返回 error。
func ReadSourceMetadata(audioPath string) (*SourceMetadata, error) {
	data, err := os.ReadFile(SidecarPath(audioPath))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var meta SourceMetadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, err
	}
	return &meta, nil
}

// Tags 是门禁使用的规范化基础标签集合。
type Tags struct {
	Title       string `json:"title"`
	Artist      string `json:"artist"`
	Album       string `json:"album"`
	AlbumArtist string `json:"album_artist,omitempty"`
	Track       string `json:"track"`
	Disc        string `json:"disc,omitempty"`
	Compilation bool   `json:"compilation,omitempty"`
}

// ParseIndex 解析 "3" / "3/12" 形态的轨号/碟号，返回 (number, total, ok)。
func ParseIndex(raw string) (int, int, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, 0, false
	}
	left, right, hasTotal := strings.Cut(raw, "/")
	num, err := strconv.Atoi(strings.TrimSpace(left))
	if err != nil || num <= 0 {
		return 0, 0, false
	}
	total := 0
	if hasTotal {
		right = strings.TrimSpace(right)
		if right != "" {
			total, err = strconv.Atoi(right)
			if err != nil || total <= 0 {
				return 0, 0, false
			}
		}
	}
	return num, total, true
}

// FormatIndex 规范化轨号/碟号字符串（保留 number/total 形态）。
func FormatIndex(num, total int) string {
	if num <= 0 {
		return ""
	}
	if total > 0 {
		return strconv.Itoa(num) + "/" + strconv.Itoa(total)
	}
	return strconv.Itoa(num)
}

// SanitizeComponent 把任意文本清理成可用作暂存文件名的组件（下载侧使用）。
func SanitizeComponent(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	prevUnderscore := false
	for _, r := range s {
		bad := r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|' || r < 0x20 || r == 0x7f
		if bad {
			if !prevUnderscore {
				b.WriteByte('_')
				prevUnderscore = true
			}
			continue
		}
		prevUnderscore = false
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	out = strings.TrimRight(out, ".-_ ")
	if len(out) > 200 {
		out = out[:200]
	}
	return out
}
