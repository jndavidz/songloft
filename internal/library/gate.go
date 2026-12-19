package library

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/hanxi/tag"
)

// RuleFailure 是一条门禁失败规则（写入隔离原因 JSON 与 promote 拒绝响应）。
type RuleFailure struct {
	Rule   string `json:"rule"`
	Field  string `json:"field,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// GateResult 是单个音频文件过门禁后的完整事实与结论。
type GateResult struct {
	OK           bool            `json:"ok"`
	Tier         string          `json:"tier,omitempty"`
	Format       string          `json:"format,omitempty"`
	Ext          string          `json:"ext,omitempty"`
	Probe        *AudioProbe     `json:"probe,omitempty"`
	Tags         Tags            `json:"tags"`
	Sidecar      *SourceMetadata `json:"sidecar,omitempty"`
	FilledFields []string        `json:"filled_fields,omitempty"`
	Failures     []RuleFailure   `json:"failures,omitempty"`
	FinalPath    string          `json:"final_path,omitempty"`
	PendingPath  string          `json:"pending_path,omitempty"`
	FileHash     string          `json:"file_hash,omitempty"`
	FileSize     int64           `json:"file_size,omitempty"`
	Platform     string          `json:"platform,omitempty"`
	Source       string          `json:"source,omitempty"`
}

// InspectAudioFile 读取文件内标签（以及可选的 sidecar 元数据），执行格式与标签门禁并预排最终路径。
// 不修改文件；若需要补写标签，由调用方在 OK 且 FilledFields 非空时调用 WriteResolvedTags 后复验。
func InspectAudioFile(filePath, source string, allowSidecar bool) *GateResult {
	res := &GateResult{Source: source, Ext: strings.ToLower(filepath.Ext(filePath))}

	var meta tag.Metadata
	if f, err := os.Open(filePath); err == nil {
		m, tagErr := tag.ReadFrom(f)
		if tagErr == nil {
			meta = m
		}
		_ = f.Close()
	}

	if meta != nil {
		res.Tags = Tags{
			Title:       strings.TrimSpace(meta.Title()),
			Artist:      firstNonEmpty(joinArtists(meta.Artists()), strings.TrimSpace(meta.Artist())),
			Album:       strings.TrimSpace(meta.Album()),
			AlbumArtist: firstNonEmpty(joinArtists(meta.AlbumArtists()), strings.TrimSpace(meta.AlbumArtist())),
			Compilation: detectCompilation(meta.Raw()),
		}
		if num, total := meta.Track(); num > 0 {
			res.Tags.Track = FormatIndex(num, total)
		}
		if num, total := meta.Disc(); num > 0 {
			res.Tags.Disc = FormatIndex(num, total)
		}
	}

	if allowSidecar {
		if side, err := ReadSourceMetadata(filePath); err == nil && side != nil {
			res.Sidecar = side
			mergeSidecar(&res.Tags, side, &res.FilledFields)
		}
	}
	if res.Sidecar != nil && res.Sidecar.Platform != "" {
		res.Platform = strings.TrimSpace(res.Sidecar.Platform)
	}

	// 格式门禁：lossless 只收 FLAC 分轨，mp3 只收真实 320k MP3。
	switch res.Ext {
	case ".flac":
		res.Tier, res.Format = TierLossless, "flac"
		p, err := ProbeAudioFile(filePath)
		if err != nil {
			res.Failures = append(res.Failures, RuleFailure{Rule: "invalid_flac", Field: "format", Detail: err.Error()})
		} else {
			res.Probe = p
			if p.HasCueSheet {
				res.Failures = append(res.Failures, RuleFailure{Rule: "whole_track_flac", Field: "format", Detail: "embedded CUESHEET requires manual track splitting"})
			} else if cueSidecarExists(filePath) {
				res.Failures = append(res.Failures, RuleFailure{Rule: "whole_track_flac", Field: "format", Detail: "cue sidecar indicates a whole-track image"})
			}
		}
	case ".mp3":
		res.Tier, res.Format = TierMP3, "mp3"
		p, err := ProbeAudioFile(filePath)
		if err != nil {
			res.Failures = append(res.Failures, RuleFailure{Rule: "invalid_or_incomplete_mp3", Field: "format", Detail: err.Error()})
		} else {
			res.Probe = p
			if !p.IsTrue320K() {
				res.Failures = append(res.Failures, RuleFailure{
					Rule:   "not_320k_mp3",
					Field:  "format",
					Detail: fmt.Sprintf("frames %d-%dkbps avg %dkbps", p.FrameMinKbps, p.FrameMaxKbps, p.AvgKbps),
				})
			}
		}
	case ".ape", ".wav", ".dff", ".dsf", ".aiff", ".aif", ".wv":
		res.Failures = append(res.Failures, RuleFailure{
			Rule: "non_flac_lossless", Field: "format",
			Detail: "lossless accepts single-track FLAC only; split/convert before staging",
		})
	default:
		res.Failures = append(res.Failures, RuleFailure{
			Rule: "unsupported_format", Field: "format", Detail: res.Ext,
		})
	}

	if len(res.Failures) > 0 {
		// 格式不合规时仍补上标签/路径诊断（tier 已知时），便于人工修复。
		if res.Tier != "" {
			if finalPath, tagFailures := CanonicalFinalPath(res.Tier, res.Tags, res.Ext); len(tagFailures) > 0 {
				res.Failures = append(res.Failures, tagFailures...)
			} else {
				res.FinalPath = finalPath
				res.PendingPath = path.Join(DirStaging, DirPending, finalPath)
			}
		}
		return res
	}

	finalPath, failures := CanonicalFinalPath(res.Tier, res.Tags, res.Ext)
	if len(failures) > 0 {
		res.Failures = failures
		return res
	}
	res.FinalPath = finalPath
	res.PendingPath = path.Join(DirStaging, DirPending, finalPath)

	hash, size, err := HashFile(filePath)
	if err != nil {
		res.Failures = append(res.Failures, RuleFailure{Rule: "hash_failed", Detail: err.Error()})
		return res
	}
	res.FileHash, res.FileSize = hash, size
	res.OK = true
	return res
}

// ReadTrackIdentity 读取文件标签与 sidecar 元数据中的 artist/title（不执行格式门禁），
// 供“本地/staging 已有同曲”去重判断使用。
func cueSidecarExists(flacPath string) bool {
	stem := strings.TrimSuffix(flacPath, filepath.Ext(flacPath))
	matches, err := filepath.Glob(stem + ".[cC][uU][eE]")
	return err == nil && len(matches) > 0
}

func ReadTrackIdentity(filePath string) (artist, title string) {
	if f, err := os.Open(filePath); err == nil {
		if meta, err := tag.ReadFrom(f); err == nil && meta != nil {
			artist = firstNonEmpty(joinArtists(meta.Artists()), strings.TrimSpace(meta.Artist()))
			title = strings.TrimSpace(meta.Title())
		}
		_ = f.Close()
	}
	if side, err := ReadSourceMetadata(filePath); err == nil && side != nil {
		if strings.TrimSpace(artist) == "" {
			artist = strings.TrimSpace(side.Artist)
		}
		if strings.TrimSpace(title) == "" {
			title = strings.TrimSpace(side.Title)
		}
	}
	return artist, title
}

// WriteResolvedTags 把门禁解析后的基础标签写回文件（仅修改必要标签，增量写入保留其他字段）。
func WriteResolvedTags(filePath string, tags Tags) error {
	opts := tag.WriteOptions{
		Incremental: true,
		Title:       tags.Title,
		Artist:      tags.Artist,
		Album:       tags.Album,
		AlbumArtist: tags.AlbumArtist,
		Track:       tags.Track,
		Disc:        tags.Disc,
	}
	if tags.Compilation {
		opts.CustomTags = map[string]string{"COMPILATION": "1"}
	}
	if err := tag.WriteTag(filePath, opts); err != nil {
		if errors.Is(err, tag.ErrUnsupportedWrite) {
			return fmt.Errorf("tag write unsupported: %w", err)
		}
		return err
	}
	return nil
}

// HashFile 返回文件内容的 SHA-256 十六进制摘要与字节数。
func HashFile(filePath string) (string, int64, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// VerifyPromotedContent 复验待入库文件：返回当前哈希/大小与完整门禁结论。
func VerifyPromotedContent(filePath, source string) (hash string, size int64, gate *GateResult, err error) {
	hash, size, err = HashFile(filePath)
	if err != nil {
		return "", 0, nil, err
	}
	gate = InspectAudioFile(filePath, source, false)
	return hash, size, gate, nil
}

func joinArtists(list []string) string {
	clean := make([]string, 0, len(list))
	for _, a := range list {
		if t := strings.TrimSpace(a); t != "" {
			clean = append(clean, t)
		}
	}
	return strings.Join(clean, " & ")
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func mergeSidecar(tags *Tags, side *SourceMetadata, filled *[]string) {
	fill := func(field, current, candidate string) string {
		if strings.TrimSpace(current) != "" || strings.TrimSpace(candidate) == "" {
			return current
		}
		*filled = append(*filled, field)
		return strings.TrimSpace(candidate)
	}
	tags.Title = fill("title", tags.Title, side.Title)
	tags.Artist = fill("artist", tags.Artist, side.Artist)
	tags.Album = fill("album", tags.Album, side.Album)
	tags.AlbumArtist = fill("album_artist", tags.AlbumArtist, side.AlbumArtist)
	if tags.Track == "" && side.Track != "" {
		tags.Track = strings.TrimSpace(side.Track)
		*filled = append(*filled, "track")
	}
	if tags.Disc == "" && side.Disc != "" {
		tags.Disc = strings.TrimSpace(side.Disc)
		*filled = append(*filled, "disc")
	}
	if !tags.Compilation && side.Compilation != nil && *side.Compilation {
		tags.Compilation = true
		*filled = append(*filled, "compilation")
	}
}

func detectCompilation(raw map[string]interface{}) bool {
	if raw == nil {
		return false
	}
	for key, value := range raw {
		k := strings.ToLower(strings.TrimSpace(key))
		if comm, ok := value.(*tag.Comm); ok {
			desc := strings.ToLower(strings.TrimSpace(comm.Description))
			if strings.Contains(desc, "compilation") || desc == "tcmp" {
				return truthy(comm.Text)
			}
			continue
		}
		if !strings.Contains(k, "compilation") && k != "tcmp" && !strings.HasSuffix(k, ":tcmp") {
			continue
		}
		switch v := value.(type) {
		case bool:
			return v
		case string:
			return truthy(v)
		case []string:
			for _, s := range v {
				if truthy(s) {
					return true
				}
			}
		case []interface{}:
			for _, item := range v {
				if s, ok := item.(string); ok && truthy(s) {
					return true
				}
			}
		default:
			return truthy(fmt.Sprint(v))
		}
	}
	return false
}

func truthy(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "y", "on":
		return true
	}
	return false
}
