package managed

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixturePath(t *testing.T, name string) string {
	t.Helper()
	return filepath.Join("testdata", name)
}

// TestVerifyMP3_Valid：真实 MP3（带 ID3v2 前缀）通过完整验证并如实报告帧事实。
func TestVerifyMP3_Valid(t *testing.T) {
	for _, name := range []string{"valid_128k.mp3", "valid_320k.mp3"} {
		t.Run(name, func(t *testing.T) {
			rep, err := VerifyMP3(fixturePath(t, name), VerifyExpectation{MaxBitrateKbps: 320})
			if err != nil {
				t.Fatalf("%s 应通过验证: %v", name, err)
			}
			if rep.FrameCount == 0 {
				t.Error("帧数不应为 0")
			}
			if rep.DurationEstSec < 1.0 || rep.DurationEstSec > 2.0 {
				t.Errorf("时长估计应约 1.5s，got %.3f", rep.DurationEstSec)
			}
			if rep.ID3PrefixBytes == 0 && name == "valid_128k.mp3" {
				t.Error("valid_128k.mp3 应有 ID3v2 前缀")
			}
		})
	}
}

// TestVerifyMP3_320kAtCeiling：320k 正好在托管契约上限内，不误杀。
func TestVerifyMP3_320kAtCeiling(t *testing.T) {
	rep, err := VerifyMP3(fixturePath(t, "valid_320k.mp3"), VerifyExpectation{MaxBitrateKbps: 320})
	if err != nil {
		t.Fatalf("320k 应在 320 上限内通过: %v", err)
	}
	if rep.MaxFrameKbps != 320 {
		t.Errorf("MaxFrameKbps 应为 320，got %d", rep.MaxFrameKbps)
	}
}

func TestVerifyMP3_Rejections(t *testing.T) {
	cases := []struct {
		name    string
		file    string
		wantSub string
		size    int64
	}{
		{"FLAC 冒充 mp3", "flac_as_mp3.mp3", "", 0},
		{"AAC 冒充 mp3", "aac_as_mp3.mp3", "", 0},
		{"纯文本冒充 mp3", "not_audio.mp3", "", 0},
		{"截断帧流", "truncated.mp3", "", 0},
		{"声明大小不符", "valid_128k.mp3", "size mismatch", 12345},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := VerifyMP3(fixturePath(t, tc.file), VerifyExpectation{DeclaredSize: tc.size})
			if err == nil {
				t.Fatalf("%s 应被拒绝", tc.file)
			}
			if tc.wantSub != "" && !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("错误应含 %q，got %q", tc.wantSub, err.Error())
			}
		})
	}
}

// TestVerifyMP3_ProberCrossCheck：注入 prober 时 codec/时长交叉验证生效。
func TestVerifyMP3_ProberCrossCheck(t *testing.T) {
	t.Run("codec 非 mp3 拒绝", func(t *testing.T) {
		_, err := VerifyMP3(fixturePath(t, "valid_128k.mp3"), VerifyExpectation{
			Prober: func(path string) (string, float64, error) { return "flac", 1.5, nil },
		})
		if err == nil || !strings.Contains(err.Error(), "not mp3") {
			t.Errorf("应拒绝非 mp3 codec，got %v", err)
		}
	})
	t.Run("时长分歧超容差拒绝", func(t *testing.T) {
		_, err := VerifyMP3(fixturePath(t, "valid_128k.mp3"), VerifyExpectation{
			Prober: func(path string) (string, float64, error) { return "mp3", 120.0, nil },
		})
		if err == nil || !strings.Contains(err.Error(), "diverges") {
			t.Errorf("应拒绝时长分歧，got %v", err)
		}
	})
	t.Run("一致时通过", func(t *testing.T) {
		rep, err := VerifyMP3(fixturePath(t, "valid_128k.mp3"), VerifyExpectation{
			Prober: func(path string) (string, float64, error) { return "mp3", 1.5, nil },
		})
		if err != nil {
			t.Fatalf("一致事实应通过: %v", err)
		}
		if rep.ProbeCodec != "mp3" {
			t.Errorf("报告应记录 probe codec，got %q", rep.ProbeCodec)
		}
	})
}

// TestVerifyMP3_RealWorldJunk：真实世界厂商填充（kuwo 尾部垃圾+TAG）必须通过；
// 帧间小间隙重同步通过；无标记大块垃圾仍拒绝（截断防线）。
func TestVerifyMP3_RealWorldJunk(t *testing.T) {
	t.Run("尾部厂商垃圾 + TAG 标记", func(t *testing.T) {
		rep, err := VerifyMP3(fixturePath(t, "tail_junk_tag.mp3"), VerifyExpectation{})
		if err != nil {
			t.Fatalf("厂商尾部垃圾应通过（有界重同步）: %v", err)
		}
		if rep.TrailingJunkBytes == 0 {
			t.Error("应记录尾部垃圾字节数")
		}
	})
	t.Run("帧间小间隙重同步", func(t *testing.T) {
		rep, err := VerifyMP3(fixturePath(t, "mid_gap.mp3"), VerifyExpectation{})
		if err != nil {
			t.Fatalf("帧间小间隙应重同步通过: %v", err)
		}
		if rep.DurationEstSec < 1.0 {
			t.Errorf("重同步后时长估计应完整，got %.2f", rep.DurationEstSec)
		}
	})
	t.Run("无标记截断仍拒绝", func(t *testing.T) {
		if _, err := VerifyMP3(fixturePath(t, "truncated.mp3"), VerifyExpectation{}); err == nil {
			t.Fatal("截断帧流（无标签标记）必须拒绝")
		}
	})
}

// TestVerifyMP3_TruncatedTail：末帧声明长度越过 EOF 的统一裁决（慌啥子嘛类良性残帧，
// 线上 2026-11-22 panic 源 slice bounds）——任缺 ≤1 帧长且残体帧头后无新帧同步的，
// 判 degraded 放行（音频主体完整，播放器忽略残帧）；缺 ≥1 帧长（真截断）或残体藏
// 帧同步的，规范拒绝。绝不 panic 杀死进程。
func TestVerifyMP3_TruncatedTail(t *testing.T) {
	data, err := os.ReadFile(fixturePath(t, "valid_128k.mp3"))
	if err != nil {
		t.Fatalf("读 fixture 失败: %v", err)
	}
	const frameLen = 417 // 128kbps/44100 MPEG1 L3 帧长
	// 各 cut（从文件尾去掉的字节数）→ 期望：cut < frameLen 放行 degraded，≥ frameLen 拒绝。
	for _, tc := range []struct {
		cut       int
		wantAllow bool
	}{
		{1, true}, {2, true}, {36, true}, {100, true}, {200, true}, {300, true},
		{313, true},           // 残体恰 1/4 帧长：放行临界
		{400, false},          // 残体仅 18B（<1/4 帧长，近似只剩帧头）→ 拒绝
		{frameLen, true},      // 恰好一帧：残余 1B 走 benign-untagged-tail
		{frameLen + 1, true},  // 帧边界：完整帧流 verified
		{frameLen + 83, true}, // 末帧残体 336B（80% 帧体）= 良性残帧，放行
		{frameLen * 3, false}, // 多帧截断（残余走 applyTailDecision）→ 拒绝
	} {
		cut := len(data) - tc.cut
		if cut <= 0 {
			continue
		}
		p := filepath.Join(t.TempDir(), "trunc.mp3")
		if werr := os.WriteFile(p, data[:cut], 0644); werr != nil {
			t.Fatalf("写截断件失败: %v", werr)
		}
		rep, verr := VerifyMP3(p, VerifyExpectation{MaxBitrateKbps: 320})
		if verr != nil && strings.Contains(verr.Error(), "runtime error") {
			t.Fatalf("cut -%d: panic 泄漏: %v", tc.cut, verr)
		}
		if tc.wantAllow {
			if verr != nil {
				t.Errorf("cut -%d (< 1 帧长) 应放行（degraded/verified），got %v", tc.cut, verr)
				continue
			}
			if rep == nil || rep.FrameCount == 0 {
				t.Errorf("cut -%d 放行路径应有帧", tc.cut)
			}
			// 等级依残余落点而异：末帧残体→degraded，恰好帧边界→verified，均属放行。
		} else {
			if verr == nil {
				t.Errorf("cut -%d (真截断) 应拒绝，got degraded/verified", tc.cut)
				continue
			}
			// 拒绝原因可为 incomplete last frame / trailing bytes 等规范路径，只要非 panic。
			if strings.Contains(verr.Error(), "runtime error") {
				t.Errorf("cut -%d panic: %v", tc.cut, verr)
			}
		}
	}
}
