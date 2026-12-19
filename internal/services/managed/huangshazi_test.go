package managed

import (
	"os"
	"path/filepath"
	"testing"
)

// TestVerifyMP3_HuangShaZiTail：慌啥子嘛真实场景——320kbps MPEG1 L3 末帧声明
// 长度越界 304B（残体 740B/1044B≈71%），无内部帧同步，应 degraded 放行。
// 构造：取 valid_320k.mp3，把一个末帧声明帧长改成"越界 304B"的非法值不可行（帧长由
// 头推导），改为在末尾追加/裁剪模拟——用真实 prepare 失败数据路径已在 NAS 复现，
// 此处以"末帧残体比例"等价 fixture 验证判据：从 valid_320k 尾部裁掉使末帧残体≈71%。
func TestVerifyMP3_HuangShaZiTail(t *testing.T) {
	data, err := os.ReadFile("testdata/valid_320k.mp3")
	if err != nil {
		t.Fatal(err)
	}
	const frameLen = 1044 // 320kbps/44100
	// 裁掉 304B：最后一帧声明 1044B，实际剩 740B，overrun=304B，残体 71% → 应放行 degraded
	cut := 304
	p := filepath.Join(t.TempDir(), "hsz.mp3")
	os.WriteFile(p, data[:len(data)-cut], 0644)
	rep, verr := VerifyMP3(p, VerifyExpectation{MaxBitrateKbps: 320})
	if verr != nil {
		t.Fatalf("慌啥子嘛型末帧残片应放行，got %v", verr)
	}
	if rep.ValidationLevel != ValidationDegraded {
		t.Errorf("应 degraded，got %s", rep.ValidationLevel)
	}
	if rep.TrailingJunkBytes != cut {
		t.Errorf("尾部字节应 %d，got %d", cut, rep.TrailingJunkBytes)
	}
	t.Logf("PASS frameLen=%d cut=%d remaining=%d level=%s", frameLen, cut, frameLen-cut, rep.ValidationLevel)
}
