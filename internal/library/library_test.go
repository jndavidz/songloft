package library

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/hanxi/tag"
)

const (
	fixtureMP3_320 = "../services/managed/testdata/valid_320k.mp3"
	fixtureMP3_128 = "../services/managed/testdata/valid_128k.mp3"
	fixtureFLAC    = "../../pkg/tag/testdata/without_tags/sample.flac"
)

func copyFixture(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read fixture %s: %v", src, err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
}

func writeMP3Fixture(t *testing.T, dst string, opts tag.WriteOptions) {
	t.Helper()
	copyFixture(t, fixtureMP3_320, dst)
	if opts.Title == "" && opts.Artist == "" && opts.Album == "" && opts.Track == "" {
		return
	}
	if err := tag.WriteTag(dst, opts); err != nil {
		t.Fatalf("write tags %s: %v", dst, err)
	}
}

func writeFLACFixture(t *testing.T, dst string, opts tag.WriteOptions) {
	t.Helper()
	copyFixture(t, fixtureFLAC, dst)
	if err := tag.WriteTag(dst, opts); err != nil {
		t.Fatalf("write flac tags %s: %v", dst, err)
	}
}

func TestClassifyBoundaries(t *testing.T) {
	root := t.TempDir()
	indexable := []string{
		"lossless/Artist/Album/01 - A.flac",
		"mp3/Artist/Album/01 - A.mp3",
		"staging/musicdl/a.mp3",
		"staging/songloft/sub/a.mp3",
		"staging/cloud/a.mp3",
		"staging/manual/a.mp3",
		"staging/pending/mp3/Artist/Album/01 - A.mp3",
	}
	excluded := []string{
		"archive_mp3/old.mp3",
		"archive_ape/old.ape",
		"booklets/cover.jpg",
		"cache/a.mp3",
		"tmp/a.mp3",
		"download/a.mp3",
		"staging/quarantine/musicdl/bad.mp3",
		"staging/quarantine/conflict/bad.mp3",
		"staging/musicdl/.hidden.mp3",
		"staging/musicdl/a.mp3.part",
		"staging/musicdl/a.ncm",
		"staging/musicdl/a.tmp",
		"staging/musicdl/a.flac",
		"staging/pending/lossless/Artist/Album/01 - A.flac",
		"mp3/Artist/.hidden.mp3",
		"root.mp3",
	}
	for _, rel := range indexable {
		info, ok := Classify(root, filepath.Join(root, filepath.FromSlash(rel)))
		if !ok || !info.Indexable {
			t.Errorf("%s should be indexable, got ok=%v info=%+v", rel, ok, info)
		}
	}
	for _, rel := range excluded {
		info, ok := Classify(root, filepath.Join(root, filepath.FromSlash(rel)))
		if ok && info.Indexable {
			t.Errorf("%s should not be indexable, got %+v", rel, info)
		}
	}
	info, ok := Classify(root, filepath.Join(root, "staging/songloft/a.mp3"))
	if !ok || info.Tier != TierStaging || info.State != StateUnorganized || info.Source != "songloft" {
		t.Fatalf("staging classification: %+v", info)
	}
	info, _ = Classify(root, filepath.Join(root, "lossless/A/1.flac"))
	if info.Tier != TierLossless || info.State != StateOrganized {
		t.Fatalf("lossless classification: %+v", info)
	}
	if IsIndexablePath(root, "/other/a.mp3") {
		t.Fatal("outside root must not be indexable")
	}
}

func TestOrganizerFillTagsAndIdempotent(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "staging", "songloft", "test.mp3")
	writeMP3Fixture(t, src, tag.WriteOptions{Title: "晴天", Artist: "周杰伦", Album: "叶惠美"})
	if err := WriteSourceMetadata(src, SourceMetadata{Track: "4/12", Platform: "kuwo"}); err != nil {
		t.Fatal(err)
	}

	org := NewOrganizer(root)
	results, err := org.ProcessSource(context.Background(), "songloft")
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Status != ResultPending {
		t.Fatalf("results = %+v", results)
	}
	wantFinal := "mp3/周杰伦/叶惠美/04 - 晴天.mp3"
	if results[0].FinalPath != wantFinal {
		t.Fatalf("final path = %q, want %q", results[0].FinalPath, wantFinal)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("source should be moved: %v", err)
	}
	if _, err := os.Stat(SidecarPath(src)); !os.IsNotExist(err) {
		t.Fatalf("sidecar should be cleaned: %v", err)
	}
	pending := filepath.Join(root, "staging", "pending", filepath.FromSlash(wantFinal))
	if _, err := os.Stat(pending); err != nil {
		t.Fatalf("pending file missing: %v", err)
	}
	// 标签已补齐并写回文件，可被扫描识别。
	f, err := os.Open(pending)
	if err != nil {
		t.Fatal(err)
	}
	m, err := tag.ReadFrom(f)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if num, total := m.Track(); num != 4 || total != 12 {
		t.Fatalf("track tag = %d/%d, want 4/12", num, total)
	}

	rec, err := org.Store.Load(results[0].RecordID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.RuleVersion != RulesVersion || rec.FileHash == "" || rec.FinalPath != wantFinal || rec.Platform != "kuwo" {
		t.Fatalf("record = %+v", rec)
	}
	if rec.FileSize == 0 || rec.DurationSec <= 0 || rec.BitRateKbps == 0 {
		t.Fatalf("record missing readings: %+v", rec)
	}
	// 幂等：重复运行无新结果、无重复记录。
	results2, err := org.ProcessSource(context.Background(), "songloft")
	if err != nil {
		t.Fatal(err)
	}
	if len(results2) != 0 {
		t.Fatalf("second run should be no-op, got %+v", results2)
	}
	records, err := org.Store.List()
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %v, err=%v", records, err)
	}
}

func TestOrganizerFlacAndCompilationPath(t *testing.T) {
	root := t.TempDir()
	// 普通单碟 FLAC → lossless/<album_artist or artist>/<album>/<track> - <title>.flac
	flacPath := filepath.Join(root, "staging", "cloud", "song.flac")
	writeFLACFixture(t, flacPath, tag.WriteOptions{Title: "Song", Artist: "Artist", Album: "Album", Track: "1"})
	org := NewOrganizer(root)
	res := org.ProcessFile(context.Background(), "cloud", flacPath)
	if res.Status != ResultPending || res.FinalPath != "lossless/Artist/Album/01 - Song.flac" {
		t.Fatalf("flac result = %+v", res)
	}
	// 合辑：compilation + album_artist → Various Artists；多碟 → Disc n。
	compPath := filepath.Join(root, "staging", "manual", "comp.flac")
	writeFLACFixture(t, compPath, tag.WriteOptions{Title: "Track", Artist: "Singer", Album: "OST", AlbumArtist: "群星", Track: "5/10", Disc: "2/2"})
	compTrue := true
	if err := WriteSourceMetadata(compPath, SourceMetadata{Compilation: &compTrue}); err != nil {
		t.Fatal(err)
	}
	res = org.ProcessFile(context.Background(), "manual", compPath)
	if res.Status != ResultPending || !strings.HasPrefix(res.FinalPath, "lossless/Various Artists/OST/Disc 2/05 - Track.flac") {
		t.Fatalf("compilation result = %+v", res)
	}
	// 合辑标记必须可复验：promote 重新从文件标签推导规范路径仍一致。
	promoted := org.Promote(context.Background(), []string{res.RecordID}, PromoteHooks{})
	if len(promoted) != 1 || promoted[0].Status != PromotePromoted {
		t.Fatalf("compilation promote = %+v", promoted)
	}
	// MP3 合辑：sidecar 提供的 compilation 标记写回文件后可经 promote 复验。
	mp3Comp := filepath.Join(root, "staging", "songloft", "comp.mp3")
	writeMP3Fixture(t, mp3Comp, tag.WriteOptions{Title: "Mp3Track", Artist: "Singer", Album: "Mp3OST", AlbumArtist: "群星", Track: "1"})
	if err := WriteSourceMetadata(mp3Comp, SourceMetadata{Compilation: &compTrue}); err != nil {
		t.Fatal(err)
	}
	mp3Res := org.ProcessFile(context.Background(), "songloft", mp3Comp)
	if mp3Res.Status != ResultPending || mp3Res.FinalPath != "mp3/Various Artists/Mp3OST/01 - Mp3Track.mp3" {
		t.Fatalf("mp3 compilation result = %+v", mp3Res)
	}
	if promoted := org.Promote(context.Background(), []string{mp3Res.RecordID}, PromoteHooks{}); len(promoted) != 1 || promoted[0].Status != PromotePromoted {
		t.Fatalf("mp3 compilation promote = %+v", promoted)
	}

	// 合辑缺 album artist → 隔离。
	badPath := filepath.Join(root, "staging", "manual", "comp-missing.flac")
	writeFLACFixture(t, badPath, tag.WriteOptions{Title: "Track2", Artist: "Singer", Album: "OST2", Track: "1"})
	if err := WriteSourceMetadata(badPath, SourceMetadata{Compilation: &compTrue}); err != nil {
		t.Fatal(err)
	}
	res = org.ProcessFile(context.Background(), "manual", badPath)
	if res.Status != ResultQuarantined || !hasRule(res.Rules, "missing_album_artist") {
		t.Fatalf("missing album artist should quarantine: %+v", res)
	}
}

func hasRule(rules []RuleFailure, rule string) bool {
	for _, r := range rules {
		if r.Rule == rule {
			return true
		}
	}
	return false
}

func TestOrganizerQuarantineCases(t *testing.T) {
	root := t.TempDir()
	org := NewOrganizer(root)

	// 128k MP3
	p128 := filepath.Join(root, "staging", "musicdl", "low.mp3")
	copyFixture(t, fixtureMP3_128, p128)
	if err := tag.WriteTag(p128, tag.WriteOptions{Title: "T", Artist: "A", Album: "B", Track: "1"}); err != nil {
		t.Fatal(err)
	}
	if res := org.ProcessFile(context.Background(), "musicdl", p128); res.Status != ResultQuarantined || !hasRule(res.Rules, "not_320k_mp3") {
		t.Fatalf("128k should quarantine: %+v", res)
	}

	// 缺标签的 320k MP3（无 sidecar）
	pNoTags := filepath.Join(root, "staging", "musicdl", "notags.mp3")
	copyFixture(t, fixtureMP3_320, pNoTags)
	if res := org.ProcessFile(context.Background(), "musicdl", pNoTags); res.Status != ResultQuarantined || !hasRule(res.Rules, "missing_tag") {
		t.Fatalf("missing tags should quarantine: %+v", res)
	}

	// 非 FLAC 无损（WAV 内容）
	pWav := filepath.Join(root, "staging", "cloud", "album.wav")
	copyFixture(t, "../../pkg/tag/testdata/without_tags/sample.flac", pWav) // 内容无所谓，按扩展名拒绝
	if res := org.ProcessFile(context.Background(), "cloud", pWav); res.Status != ResultQuarantined || !hasRule(res.Rules, "non_flac_lossless") {
		t.Fatalf("wav should quarantine: %+v", res)
	}

	// 非法路径字符
	pBad := filepath.Join(root, "staging", "manual", "bad.mp3")
	writeMP3Fixture(t, pBad, tag.WriteOptions{Title: "Bad/Title", Artist: "A", Album: "B", Track: "1"})
	if res := org.ProcessFile(context.Background(), "manual", pBad); res.Status != ResultQuarantined || !hasRule(res.Rules, "invalid_path_character") {
		t.Fatalf("illegal title should quarantine: %+v", res)
	}

	// 隔离区有原因 JSON
	qdir := filepath.Join(root, "staging", "quarantine", "musicdl")
	entries, err := os.ReadDir(qdir)
	if err != nil {
		t.Fatal(err)
	}
	foundReason := false
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".reason.json") {
			data, _ := os.ReadFile(filepath.Join(qdir, e.Name()))
			var reason QuarantineReason
			if json.Unmarshal(data, &reason) == nil && len(reason.Rules) > 0 {
				foundReason = true
			}
		}
	}
	if !foundReason {
		t.Fatalf("quarantine reason JSON missing in %s", qdir)
	}

	// 整轨 FLAC（带 CUESHEET 元数据块）
	whole := filepath.Join(root, "staging", "cloud", "whole.flac")
	writeCueSheetFLAC(t, whole)
	if res := org.ProcessFile(context.Background(), "cloud", whole); res.Status != ResultQuarantined || !hasRule(res.Rules, "whole_track_flac") {
		t.Fatalf("cuesheet flac should quarantine: %+v", res)
	}
}

func writeCueSheetFLAC(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	var b []byte
	b = append(b, []byte("fLaC")...)
	// STREAMINFO (type 0, not last, len 34): 44100Hz encoded + totalSamples=44100
	si := make([]byte, 34)
	si[10] = byte(44100 >> 12)
	si[11] = byte((44100 >> 4) & 0xff)
	si[12] = byte((44100&0x0f)<<4) | 0x01 // channel/bps bits low
	// total samples 44100 (36 bits) spread bytes 13..17:
	si[13] = 0
	si[14] = 0
	si[15] = 0
	si[16] = byte(44100 >> 8)
	si[17] = byte(44100 & 0xff)
	b = append(b, 0x00, 0x00, 0x00, 34)
	b = append(b, si...)
	// CUESHEET (type 5, last, len 4)
	b = append(b, 0x85, 0x00, 0x00, 0x04, 1, 2, 3, 4)
	// fake audio frames
	b = append(b, 0xff, 0xf8, 0, 0, 0, 0, 0, 0)
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestOrganizerConflictAndDuplicate(t *testing.T) {
	root := t.TempDir()
	org := NewOrganizer(root)
	first := filepath.Join(root, "staging", "songloft", "one.mp3")
	writeMP3Fixture(t, first, tag.WriteOptions{Title: "Same", Artist: "Artist", Album: "Album", Track: "1"})
	if res := org.ProcessFile(context.Background(), "songloft", first); res.Status != ResultPending {
		t.Fatalf("first = %+v", res)
	}
	// 同内容不同源文件名 → duplicate，源清理，不新增记录。
	second := filepath.Join(root, "staging", "musicdl", "copy.mp3")
	writeMP3Fixture(t, second, tag.WriteOptions{Title: "Same", Artist: "Artist", Album: "Album", Track: "1"})
	if res := org.ProcessFile(context.Background(), "musicdl", second); res.Status != ResultDuplicate {
		t.Fatalf("duplicate = %+v", res)
	}
	if _, err := os.Stat(second); !os.IsNotExist(err) {
		t.Fatalf("duplicate source should be removed: %v", err)
	}
	// 同标签不同内容 → conflict。
	different := filepath.Join(root, "staging", "songloft", "different.mp3")
	copyFixture(t, fixtureMP3_320, different)
	if err := tag.WriteTag(different, tag.WriteOptions{Title: "Same", Artist: "Artist", Album: "Album", Track: "1"}); err != nil {
		t.Fatal(err)
	}
	// 改变音频负载字节（保持合法帧结构），使内容哈希不同。
	data, err := os.ReadFile(different)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)-1] ^= 0x55
	if err := os.WriteFile(different, data, 0o644); err != nil {
		t.Fatal(err)
	}
	res := org.ProcessFile(context.Background(), "songloft", different)
	if res.Status != ResultConflict {
		t.Fatalf("conflict = %+v", res)
	}
	conflictDir := filepath.Join(root, "staging", "quarantine", "conflict")
	if _, err := os.Stat(conflictDir); err != nil {
		t.Fatalf("conflict dir missing: %v", err)
	}
	records, _ := org.Store.List()
	if len(records) != 1 {
		t.Fatalf("records = %d, want 1", len(records))
	}
}

func TestPromoteFlowConflictAndReject(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	org := NewOrganizer(root)
	src := filepath.Join(root, "staging", "songloft", "song.mp3")
	writeMP3Fixture(t, src, tag.WriteOptions{Title: "Song", Artist: "Artist", Album: "Album", Track: "2"})
	res := org.ProcessFile(ctx, "songloft", src)
	if res.Status != ResultPending {
		t.Fatalf("organize = %+v", res)
	}
	id := res.RecordID
	wantFinal := filepath.Join(root, filepath.FromSlash(res.FinalPath))

	items, err := org.ListPending(ctx)
	if err != nil || len(items) != 1 || !items[0].Valid || items[0].FinalPath != res.FinalPath {
		t.Fatalf("pending list = %+v, err=%v", items, err)
	}

	// 篡改 pending 文件：列表变为无效，promote 拒绝并保留现场。
	pendingAbs := filepath.Join(root, filepath.FromSlash(res.PendingPath))
	original, _ := os.ReadFile(pendingAbs)
	tampered := append([]byte(nil), original...)
	tampered[len(tampered)-1] ^= 0x01
	if err := os.WriteFile(pendingAbs, tampered, 0o644); err != nil {
		t.Fatal(err)
	}
	items, _ = org.ListPending(ctx)
	if len(items) != 1 || items[0].Valid || !hasRule(items[0].FailedRules, "hash_mismatch") {
		t.Fatalf("tampered pending item = %+v", items)
	}
	rej := org.Promote(ctx, []string{id}, PromoteHooks{})
	if len(rej) != 1 || rej[0].Status != PromoteRejected || !hasRule(rej[0].FailedRules, "hash_mismatch") {
		t.Fatalf("promote tampered = %+v", rej)
	}
	if _, err := os.Stat(pendingAbs); err != nil {
		t.Fatalf("pending file should remain: %v", err)
	}
	if _, err := os.Stat(wantFinal); !os.IsNotExist(err) {
		t.Fatalf("target must not be created: %v", err)
	}
	// 还原内容后成功 promote，且 hook 被调用一次。
	if err := os.WriteFile(pendingAbs, original, 0o644); err != nil {
		t.Fatal(err)
	}
	var hookCalls int
	var mu sync.Mutex
	hooks := PromoteHooks{AfterMove: func(ctx context.Context, rec *ComplianceRecord, oldPendingAbs, finalAbs string, deduped bool) error {
		mu.Lock()
		hookCalls++
		mu.Unlock()
		if oldPendingAbs != pendingAbs || finalAbs != wantFinal || deduped {
			t.Errorf("hook args = %q %q %v", oldPendingAbs, finalAbs, deduped)
		}
		return nil
	}}
	out := org.Promote(ctx, []string{id}, hooks)
	if len(out) != 1 || out[0].Status != PromotePromoted {
		t.Fatalf("promote = %+v", out)
	}
	if hookCalls != 1 {
		t.Fatalf("hook calls = %d", hookCalls)
	}
	if _, err := os.Stat(wantFinal); err != nil {
		t.Fatalf("final file missing: %v", err)
	}
	// 幂等：重复 promote → already_promoted，不再调用 hook。
	out = org.Promote(ctx, []string{id}, hooks)
	if len(out) != 1 || out[0].Status != PromoteAlreadyPromoted {
		t.Fatalf("repeat promote = %+v", out)
	}
	if hookCalls != 1 {
		t.Fatalf("hook called again: %d", hookCalls)
	}

	// 目标冲突：同曲不同内容已在库根 → conflict quarantine。
	src2 := filepath.Join(root, "staging", "songloft", "song2.mp3")
	writeMP3Fixture(t, src2, tag.WriteOptions{Title: "Conflict", Artist: "Artist", Album: "Album", Track: "3"})
	res2 := org.ProcessFile(ctx, "songloft", src2)
	if res2.Status != ResultPending {
		t.Fatalf("organize2 = %+v", res2)
	}
	target2 := filepath.Join(root, filepath.FromSlash(res2.FinalPath))
	if err := os.MkdirAll(filepath.Dir(target2), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target2, []byte("different-existing"), 0o644); err != nil {
		t.Fatal(err)
	}
	out = org.Promote(ctx, []string{res2.RecordID}, PromoteHooks{})
	if len(out) != 1 || out[0].Status != PromoteConflict {
		t.Fatalf("conflict promote = %+v", out)
	}
	if data, _ := os.ReadFile(target2); string(data) != "different-existing" {
		t.Fatalf("target overwritten: %q", data)
	}

	// 目标已存在且内容相同 → deduped。
	src3 := filepath.Join(root, "staging", "songloft", "song3.mp3")
	writeMP3Fixture(t, src3, tag.WriteOptions{Title: "Dup", Artist: "Artist", Album: "Album", Track: "4"})
	res3 := org.ProcessFile(ctx, "songloft", src3)
	if res3.Status != ResultPending {
		t.Fatalf("organize3 = %+v", res3)
	}
	pending3 := filepath.Join(root, filepath.FromSlash(res3.PendingPath))
	target3 := filepath.Join(root, filepath.FromSlash(res3.FinalPath))
	if err := os.MkdirAll(filepath.Dir(target3), 0o755); err != nil {
		t.Fatal(err)
	}
	data3, _ := os.ReadFile(pending3)
	if err := os.WriteFile(target3, data3, 0o644); err != nil {
		t.Fatal(err)
	}
	dedupHook := false
	out = org.Promote(ctx, []string{res3.RecordID}, PromoteHooks{AfterMove: func(ctx context.Context, rec *ComplianceRecord, _, _ string, deduped bool) error {
		dedupHook = deduped
		return nil
	}})
	if len(out) != 1 || out[0].Status != PromoteDeduped || !dedupHook {
		t.Fatalf("dedup promote = %+v hook=%v", out, dedupHook)
	}
	if _, err := os.Stat(pending3); !os.IsNotExist(err) {
		t.Fatalf("pending should be cleaned: %v", err)
	}
}

func TestPromoteRevalidatesGateNotOnlyHash(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	org := NewOrganizer(root)
	src := filepath.Join(root, "staging", "songloft", "song.mp3")
	writeMP3Fixture(t, src, tag.WriteOptions{Title: "Song", Artist: "Artist", Album: "Album", Track: "1"})
	res := org.ProcessFile(ctx, "songloft", src)
	if res.Status != ResultPending {
		t.Fatalf("organize = %+v", res)
	}
	pendingAbs := filepath.Join(root, filepath.FromSlash(res.PendingPath))
	// 把 pending 文件替换为 128k 文件，并同步篡改记录哈希，验证 promote 仍执行全规则复验。
	low := filepath.Join(root, "staging", "manual", "low.mp3")
	copyFixture(t, fixtureMP3_128, low)
	if err := tag.WriteTag(low, tag.WriteOptions{Title: "Song", Artist: "Artist", Album: "Album", Track: "1"}); err != nil {
		t.Fatal(err)
	}
	lowData, _ := os.ReadFile(low)
	if err := os.WriteFile(pendingAbs, lowData, 0o644); err != nil {
		t.Fatal(err)
	}
	rec, _ := org.Store.Load(res.RecordID)
	rec.FileHash = hashBytes(lowData)
	rec.FileSize = int64(len(lowData))
	if err := org.Store.Save(rec); err != nil {
		t.Fatal(err)
	}
	out := org.Promote(ctx, []string{res.RecordID}, PromoteHooks{})
	if len(out) != 1 || out[0].Status != PromoteRejected || !hasRule(out[0].FailedRules, "not_320k_mp3") {
		t.Fatalf("gate revalidation = %+v", out)
	}
	if _, err := os.Stat(pendingAbs); err != nil {
		t.Fatalf("rejected pending must remain: %v", err)
	}
}

func hashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestPromoteConcurrentIdempotent(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	org := NewOrganizer(root)
	src := filepath.Join(root, "staging", "songloft", "song.mp3")
	writeMP3Fixture(t, src, tag.WriteOptions{Title: "Concurrent", Artist: "Artist", Album: "Album", Track: "1"})
	res := org.ProcessFile(ctx, "songloft", src)
	if res.Status != ResultPending {
		t.Fatalf("organize = %+v", res)
	}
	var hookCalls int
	var mu sync.Mutex
	hooks := PromoteHooks{AfterMove: func(ctx context.Context, rec *ComplianceRecord, _, _ string, _ bool) error {
		mu.Lock()
		hookCalls++
		mu.Unlock()
		return nil
	}}
	var wg sync.WaitGroup
	results := make([][]PromoteResult, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = org.Promote(ctx, []string{res.RecordID}, hooks)
		}(i)
	}
	wg.Wait()
	promoted, already := 0, 0
	for _, out := range results {
		if len(out) != 1 {
			t.Fatalf("result = %+v", out)
		}
		switch out[0].Status {
		case PromotePromoted:
			promoted++
		case PromoteAlreadyPromoted:
			already++
		default:
			t.Fatalf("unexpected status %+v", out[0])
		}
	}
	if promoted != 1 || already != 3 || hookCalls != 1 {
		t.Fatalf("promoted=%d already=%d hookCalls=%d", promoted, already, hookCalls)
	}
}
