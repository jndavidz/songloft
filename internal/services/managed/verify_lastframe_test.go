package managed

import (
	"strings"
	"testing"
)

// 末帧声明长度越过 EOF 的三态裁决：良性越界（平台分片/VBR 末帧残体，音频主体完整）
// 必须 degraded 放行；真截断（末帧只剩头、帧体全缺）仍 rejected。二者纯按越界字节数
// 无法区分（都 <4KiB），故按「越界量 / 末帧声明帧长」比例裁决。
//
// public seam = VerifyMP3(path, exp)：不触内部，读 ValidationLevel/Reason。

// lastFrameInfo 从尾部找最后一个 0xFFE 帧同步点，解析其声明帧长。
func lastFrameInfo(t *testing.T, data []byte) (start, frameLen int) {
	t.Helper()
	for i := len(data) - 4; i >= 0; i-- {
		if data[i] == 0xFF && data[i+1]&0xE0 == 0xE0 {
			fl, _, ok := parseFrameHeader(data, i, 320)
			if ok {
				return i, fl
			}
		}
	}
	t.Fatal("fixture 未找到合法末帧头")
	return 0, 0
}

// TestVerifyLevel_LastFrameMildOverrunDegraded：末帧头完整、声明帧长仅少量越过 EOF
// （模拟酷狗 320k 全曲 141B/1444B≈10% 的良性伪影）——必须 degraded、不 panic、不留空帧。
func TestVerifyLevel_LastFrameMildOverrunDegraded(t *testing.T) {
	base := validMP3Bytes(t)
	start, fl := lastFrameInfo(t, base)
	// 保留帧头 + 帧体的 90%，使末帧声明长度越过新 EOF 约 10% 帧长。
	keep := start + fl*9/10
	p := writeVerifyFixture(t, "mild-overrun.mp3", base[:keep])
	rep, err := VerifyMP3(p, VerifyExpectation{MaxBitrateKbps: 320})
	if err != nil {
		t.Fatalf("良性末帧轻微越界不得被拒: %v", err)
	}
	if rep.ValidationLevel != ValidationDegraded {
		t.Errorf("轻微越界应为 degraded，got %q", rep.ValidationLevel)
	}
	if rep.TrailingJunkBytes <= 0 {
		t.Errorf("degraded 应记越界字节数，got %d", rep.TrailingJunkBytes)
	}
	if !strings.Contains(rep.ValidationReason, verifierVersion) {
		t.Errorf("原因应含验证器版本，got %q", rep.ValidationReason)
	}
}

// TestVerifyLevel_LastFrameSevereTruncationRejected：末帧只剩 4 字节头、帧体几乎全缺
// （越界接近整帧）——真截断，仍必须 rejected（保持既有契约，不得被良性放宽误放行）。
func TestVerifyLevel_LastFrameSevereTruncationRejected(t *testing.T) {
	base := validMP3Bytes(t)
	start, _ := lastFrameInfo(t, base)
	p := writeVerifyFixture(t, "severe-trunc.mp3", base[:start+4])
	_, err := VerifyMP3(p, VerifyExpectation{MaxBitrateKbps: 320})
	if err == nil {
		t.Fatal("末帧只剩帧头的真截断必须被拒")
	}
	if !strings.Contains(err.Error(), "incomplete last frame") {
		t.Errorf("应给出末帧不完整规范拒绝，got %v", err)
	}
}
