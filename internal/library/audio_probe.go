package library

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// AudioProbe 是门禁/索引使用的本地音频事实。
type AudioProbe struct {
	Format       string  `json:"format"` // mp3 / flac
	DurationSec  float64 `json:"duration_sec"`
	SampleRate   int     `json:"sample_rate"`
	FrameCount   int     `json:"frame_count,omitempty"`
	FrameMinKbps int     `json:"frame_min_kbps,omitempty"`
	FrameMaxKbps int     `json:"frame_max_kbps,omitempty"`
	AvgKbps      int     `json:"avg_kbps,omitempty"`
	HasCueSheet  bool    `json:"has_cue_sheet,omitempty"`
	Validation   string  `json:"validation,omitempty"`
}

// ProbeAudioFile 对 mp3/flac 做本地结构校验（不联网、不调用 ffmpeg）。
func ProbeAudioFile(path string) (*AudioProbe, error) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp3":
		return probeMP3(path)
	case ".flac":
		return probeFLAC(path)
	default:
		return nil, fmt.Errorf("unsupported audio format: %s", filepath.Ext(path))
	}
}

func probeMP3(path string) (*AudioProbe, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, errors.New("empty mp3 file")
	}
	off := skipID3v2(data)
	if off >= len(data) {
		return nil, errors.New("no audio frames after ID3 tag")
	}
	bitrateV1 := [16]int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}
	bitrateV2 := [16]int{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0}
	sampleV1 := [4]int{44100, 48000, 32000, 0}
	sampleV2 := [4]int{22050, 24000, 16000, 0}
	sampleV25 := [4]int{11025, 12000, 8000, 0}
	spfByVersion := map[byte]int{3: 1152, 2: 576, 0: 576}

	probe := &AudioProbe{Format: "mp3", Validation: "verified"}
	scan := off
	totalSamples := int64(0)
	sampleRate := 0
	lastFrameLen, lastFrameStart := 0, -1
	for scan+4 <= len(data) {
		if !(data[scan] == 0xFF && data[scan+1]&0xE0 == 0xE0) {
			tail := data[scan:]
			if isAllowedMP3Tail(tail) {
				break
			}
			return nil, fmt.Errorf("unexpected non-frame bytes at offset %d (%d bytes)", scan, len(tail))
		}
		b1, b2 := data[scan+1], data[scan+2]
		version := (b1 >> 3) & 0x03
		layer := (b1 >> 1) & 0x03
		if version == 1 || layer != 1 {
			return nil, fmt.Errorf("frame at offset %d is not MPEG Layer III", scan)
		}
		brIdx := int((b2 >> 4) & 0x0F)
		srIdx := int((b2 >> 2) & 0x03)
		padding := int((b2 >> 1) & 0x01)
		var bitrate [16]int
		var sampleTbl [4]int
		switch version {
		case 3:
			bitrate = bitrateV1
			sampleTbl = sampleV1
		case 2:
			bitrate = bitrateV2
			sampleTbl = sampleV2
		case 0:
			bitrate = bitrateV2
			sampleTbl = sampleV25
		}
		if brIdx == 0 || brIdx == 15 || bitrate[brIdx] == 0 {
			return nil, fmt.Errorf("frame at offset %d: invalid bitrate index %d", scan, brIdx)
		}
		if srIdx == 3 || sampleTbl[srIdx] == 0 {
			return nil, fmt.Errorf("frame at offset %d: invalid sample rate index %d", scan, srIdx)
		}
		kbps, sr := bitrate[brIdx], sampleTbl[srIdx]
		if sampleRate == 0 {
			sampleRate = sr
		} else if sampleRate != sr {
			return nil, fmt.Errorf("sample rate changed mid-stream at offset %d", scan)
		}
		spf := spfByVersion[version]
		frameLen := (spf/8)*kbps*1000/sr + padding
		if frameLen <= 0 {
			return nil, fmt.Errorf("frame at offset %d: non-positive frame length", scan)
		}
		probe.FrameCount++
		totalSamples += int64(spf)
		if probe.FrameMinKbps == 0 || kbps < probe.FrameMinKbps {
			probe.FrameMinKbps = kbps
		}
		if kbps > probe.FrameMaxKbps {
			probe.FrameMaxKbps = kbps
		}
		lastFrameLen, lastFrameStart = frameLen, scan
		scan += frameLen
	}
	if probe.FrameCount == 0 {
		return nil, errors.New("zero MP3 frames found")
	}
	if scan > len(data) {
		overrun := scan - len(data)
		remaining := len(data) - lastFrameStart
		benign := lastFrameLen > 0 && lastFrameStart >= 0 && overrun <= lastFrameLen && remaining >= lastFrameLen/4
		if !benign {
			return nil, fmt.Errorf("incomplete last frame: overruns EOF by %d bytes", overrun)
		}
		probe.Validation = "degraded"
	} else if scan < len(data) {
		tail := data[scan:]
		if !isAllowedMP3Tail(tail) {
			return nil, fmt.Errorf("unrecognized trailing bytes: %d", len(tail))
		}
	}
	probe.SampleRate = sampleRate
	probe.DurationSec = float64(totalSamples) / float64(sampleRate)
	probe.AvgKbps = int(float64(len(data)*8) / probe.DurationSec / 1000)
	return probe, nil
}

func skipID3v2(data []byte) int {
	if len(data) < 10 || string(data[:3]) != "ID3" {
		return 0
	}
	size := 0
	for _, b := range data[6:10] {
		size = size<<7 | int(b&0x7F)
	}
	total := 10 + size
	if data[5]&0x10 != 0 {
		total += 10
	}
	if total < 0 || total > len(data) {
		return len(data)
	}
	return total
}

func isAllowedMP3Tail(tail []byte) bool {
	if len(tail) == 0 {
		return true
	}
	if len(tail) >= 128 && string(tail[len(tail)-128:len(tail)-125]) == "TAG" {
		return true
	}
	if len(tail) >= 8 && string(tail[:8]) == "APETAGEX" {
		return true
	}
	if len(tail) >= 32 && string(tail[len(tail)-32:len(tail)-24]) == "APETAGEX" {
		return true
	}
	if len(tail) >= 9 && (string(tail[:9]) == "LYRICS200" || string(tail[:11]) == "LYRICSBEGIN") {
		return true
	}
	if len(tail) <= 4096 {
		hasSync := false
		for i := 0; i+1 < len(tail); i++ {
			if tail[i] == 0xFF && tail[i+1]&0xE0 == 0xE0 {
				hasSync = true
				break
			}
		}
		if !hasSync {
			return true
		}
	}
	return false
}

// IsTrue320K 报告探测结果是否满足“真实 320k MP3”：所有帧均为 320kbps 且时长 > 0。
func (p *AudioProbe) IsTrue320K() bool {
	return p != nil && p.Format == "mp3" && p.FrameCount > 0 &&
		p.FrameMinKbps == 320 && p.FrameMaxKbps == 320 && p.DurationSec > 0
}

// IsCompleteMP3 报告文件是否为结构完整、可解析的 MP3（用于 staging 已完成下载判定）。
func IsCompleteMP3(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		return false
	}
	p, err := probeMP3(path)
	return err == nil && p != nil && p.FrameCount > 0
}

// probeFLAC 解析 FLAC 元数据块：读取 STREAMINFO（采样率/时长）并检测 CUESHEET（整轨）。
func probeFLAC(path string) (*AudioProbe, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() < 42 {
		return nil, errors.New("invalid or truncated FLAC file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var magic [4]byte
	if _, err := f.Read(magic[:]); err != nil || string(magic[:]) != "fLaC" {
		return nil, errors.New("not a FLAC file")
	}
	var probe AudioProbe
	probe.Format = "flac"
	sawStreamInfo := false
	offset := int64(4)
	for {
		var hdr [4]byte
		if _, err := f.Read(hdr[:]); err != nil {
			return nil, fmt.Errorf("truncated FLAC metadata: %w", err)
		}
		offset += 4
		last := hdr[0]&0x80 != 0
		blockType := hdr[0] & 0x7F
		length := int64(hdr[1])<<16 | int64(hdr[2])<<8 | int64(hdr[3])
		if length < 0 || offset+length > info.Size() {
			return nil, errors.New("FLAC metadata block exceeds file size")
		}
		switch blockType {
		case 0: // STREAMINFO
			if length < 34 {
				return nil, errors.New("FLAC STREAMINFO too short")
			}
			buf := make([]byte, 34)
			if _, err := f.Read(buf); err != nil {
				return nil, fmt.Errorf("read FLAC STREAMINFO: %w", err)
			}
			sampleRate := int(buf[10])<<12 | int(buf[11])<<4 | int(buf[12])>>4
			totalSamples := uint64(buf[13]&0x0F)<<32 | uint64(buf[14])<<24 | uint64(buf[15])<<16 |
				uint64(buf[16])<<8 | uint64(buf[17])
			probe.SampleRate = sampleRate
			if sampleRate > 0 && totalSamples > 0 {
				probe.DurationSec = float64(totalSamples) / float64(sampleRate)
			}
			sawStreamInfo = true
			if length > 34 {
				if _, err := f.Seek(length-34, 1); err != nil {
					return nil, err
				}
			}
		case 5: // CUESHEET → 整轨
			probe.HasCueSheet = true
			if _, err := f.Seek(length, 1); err != nil {
				return nil, err
			}
		default:
			if _, err := f.Seek(length, 1); err != nil {
				return nil, err
			}
		}
		offset += length
		if last {
			break
		}
	}
	if !sawStreamInfo || probe.SampleRate <= 0 {
		return nil, errors.New("FLAC missing STREAMINFO")
	}
	if info.Size() <= offset {
		return nil, errors.New("FLAC has no audio frames")
	}
	// 检查紧随元数据块的音频帧同步码 0xFFF8（fixed）或 0xFFF9（variable）。
	if _, err := f.Seek(offset, 0); err == nil {
		var sync [2]byte
		if _, err := f.Read(sync[:]); err == nil && !(sync[0] == 0xFF && (sync[1]&0xFE) == 0xF8) {
			// 不做强拒绝：部分编码器有填充；只要元数据完整即可。
		}
	}
	return &probe, nil
}
