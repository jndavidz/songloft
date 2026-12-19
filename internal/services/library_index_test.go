package services

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/hanxi/tag"

	"songloft/internal/database"
	"songloft/internal/database/testutil"
	"songloft/internal/library"
	"songloft/internal/models"
)

func copyLibFixture(t *testing.T, src, dst string) {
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

func writeLibMP3(t *testing.T, dst, title, artist, album, track string) {
	t.Helper()
	copyLibFixture(t, filepath.Join("managed", "testdata", "valid_320k.mp3"), dst)
	if err := tag.WriteTag(dst, tag.WriteOptions{Title: title, Artist: artist, Album: album, Track: track}); err != nil {
		t.Fatalf("write tags: %v", err)
	}
}

func newLibraryScanService(t *testing.T, root string) (*SongService, *database.SQLiteDB) {
	t.Helper()
	db := testutil.OpenMemoryDB(t)
	extractor := NewMetadataExtractor(&MetadataConfig{CoverStoragePath: t.TempDir()})
	scanner := NewScanner(&ScanConfig{
		MusicPath:        root,
		SupportedFormats: []string{"mp3", "flac", "wav", "ape", "ogg", "m4a", "dsf"},
	})
	svc := NewSongService(db.SongRepository(), db, extractor, scanner, nil, nil)
	return svc, db
}

func TestS01ScanBoundaryAndStagingState(t *testing.T) {
	root := t.TempDir()
	// 正式库
	copyLibFixture(t, filepath.Join("..", "..", "pkg", "tag", "testdata", "with_tags", "sample.flac"),
		filepath.Join(root, "lossless", "Artist", "Album", "01 - Loss.flac"))
	writeLibMP3(t, filepath.Join(root, "mp3", "Artist", "Album", "01 - Formal.mp3"), "Formal", "Artist", "Album", "1")
	// staging 已完成 mp3（含待入库区）
	writeLibMP3(t, filepath.Join(root, "staging", "musicdl", "staged.mp3"), "晴天", "周杰伦", "叶惠美", "1")
	writeLibMP3(t, filepath.Join(root, "staging", "songloft", "nested", "staged2.mp3"), "夜曲", "周杰伦", "十一月的萧邦", "1")
	writeLibMP3(t, filepath.Join(root, "staging", "pending", "mp3", "Artist", "Album", "02 - Pending.mp3"), "Pending", "Artist", "Album", "2")
	// 必须排除的文件/目录
	writeLibMP3(t, filepath.Join(root, "staging", "quarantine", "musicdl", "bad.mp3"), "Q", "A", "B", "1")
	copyLibFixture(t, filepath.Join("managed", "testdata", "truncated.mp3"), filepath.Join(root, "staging", "musicdl", "truncated.mp3"))
	os.WriteFile(filepath.Join(root, "staging", "musicdl", "partial.mp3.part"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(root, "staging", "musicdl", "temp.tmp"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(root, "staging", "musicdl", "secret.ncm"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(root, "staging", "musicdl", ".hidden.mp3"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(root, "staging", "musicdl", "empty.mp3"), nil, 0o644)
	for _, rel := range []string{"archive_mp3/old.mp3", "archive_ape/old.ape", "booklets/cover.jpg", "cache/x.mp3", "tmp/old.mp3"} {
		p := filepath.Join(root, filepath.FromSlash(rel))
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("dummy"), 0o644)
	}

	svc, db := newLibraryScanService(t, root)
	ctx := context.Background()
	svc.doScanAndImport(ctx, false, nil, 0)
	if prog := svc.GetScanProgress(); prog.Status != ScanStatusCompleted {
		t.Fatalf("scan status = %+v", prog)
	}

	all, err := db.SongRepository().ListLocalSongsForSearch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 5 {
		for _, s := range all {
			t.Logf("indexed: %s %s %s", s.FilePath, s.LibraryTier, s.LibraryState)
		}
		t.Fatalf("indexed local songs = %d, want 5 (lossless+mp3+3 staging)", len(all))
	}
	byRel := map[string]*models.Song{}
	for _, s := range all {
		rel, _ := filepath.Rel(root, s.FilePath)
		byRel[filepath.ToSlash(rel)] = s
	}
	for _, rel := range []string{"archive_mp3/old.mp3", "archive_ape/old.ape", "cache/x.mp3", "tmp/old.mp3",
		"staging/quarantine/musicdl/bad.mp3", "staging/musicdl/truncated.mp3", "staging/musicdl/empty.mp3"} {
		if _, ok := byRel[rel]; ok {
			t.Errorf("excluded path was indexed: %s", rel)
		}
	}
	assertState := func(rel, tier, state string) {
		t.Helper()
		s, ok := byRel[rel]
		if !ok {
			t.Fatalf("missing indexed path %s", rel)
		}
		if s.LibraryTier != tier || s.LibraryState != state {
			t.Errorf("%s state = %s/%s, want %s/%s", rel, s.LibraryTier, s.LibraryState, tier, state)
		}
	}
	assertState("lossless/Artist/Album/01 - Loss.flac", library.TierLossless, library.StateOrganized)
	assertState("mp3/Artist/Album/01 - Formal.mp3", library.TierMP3, library.StateOrganized)
	assertState("staging/musicdl/staged.mp3", library.TierStaging, library.StateUnorganized)
	assertState("staging/songloft/nested/staged2.mp3", library.TierStaging, library.StateUnorganized)
	assertState("staging/pending/mp3/Artist/Album/02 - Pending.mp3", library.TierStaging, library.StateUnorganized)

	// 默认 App 曲库列表/搜索/计数隐藏未整理项；显式 IncludeUnorganized 才包含。
	visible, err := db.SongRepository().List(ctx, &database.SongFilter{Type: models.TypeLocal})
	if err != nil {
		t.Fatal(err)
	}
	if len(visible) != 2 {
		t.Fatalf("visible local songs = %d, want 2", len(visible))
	}
	for _, s := range visible {
		if s.LibraryState == library.StateUnorganized {
			t.Fatalf("app view leaked unorganized track: %s", s.FilePath)
		}
	}
	if n, _ := db.SongRepository().Count(ctx, &database.SongFilter{Type: models.TypeLocal}); n != 2 {
		t.Fatalf("visible count = %d, want 2", n)
	}
	keywordVisible, _ := db.SongRepository().List(ctx, &database.SongFilter{Type: models.TypeLocal, Keyword: "晴天"})
	if len(keywordVisible) != 0 {
		t.Fatalf("app search leaked unorganized staging track: %+v", keywordVisible)
	}
	allVisible, _ := db.SongRepository().List(ctx, &database.SongFilter{Type: models.TypeLocal, IncludeUnorganized: true})
	if len(allVisible) != 5 {
		t.Fatalf("include unorganized = %d, want 5", len(allVisible))
	}
	names, _ := db.SongRepository().ListDistinctNames(ctx, "title")
	for _, n := range names {
		if n == "晴天" {
			t.Fatalf("app names leaked staging title: %v", names)
		}
	}
	stats, _ := db.SongRepository().GetLibraryStats(ctx)
	if stats.LocalSongs != 2 {
		t.Fatalf("stats local = %d, want 2", stats.LocalSongs)
	}

	// 本地检索契约：命中 staging 未整理项并返回身份/档位/状态。
	libSvc := NewLibraryService(func() string { return root }, svc, nil)
	res, err := libSvc.LocalSearch(ctx, LocalSearchParams{Artist: " 周杰伦 ", Title: "晴天"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Total != 1 || res.Items[0].Tier != library.TierStaging || res.Items[0].State != library.StateUnorganized ||
		res.Items[0].Kind != "local" || res.Items[0].Ref.SongID != res.Items[0].SongID || res.Items[0].Title != "晴天" {
		t.Fatalf("local search result = %+v", res)
	}
	resByArtist, _ := libSvc.LocalSearch(ctx, LocalSearchParams{Artist: "周杰伦"})
	if resByArtist.Total != 2 {
		t.Fatalf("artist search = %d, want 2", resByArtist.Total)
	}
	resFormal, _ := libSvc.LocalSearch(ctx, LocalSearchParams{Title: "Formal"})
	if resFormal.Total != 1 || resFormal.Items[0].Tier != library.TierMP3 || resFormal.Items[0].State != library.StateOrganized {
		t.Fatalf("formal search = %+v", resFormal)
	}

	// 重扫幂等：数量与 ID 稳定。
	idsBefore := map[string]int64{}
	for _, s := range all {
		idsBefore[s.FilePath] = s.ID
	}
	svc.doScanAndImport(ctx, false, nil, 0)
	allAgain, _ := db.SongRepository().ListLocalSongsForSearch(ctx)
	if len(allAgain) != 5 {
		t.Fatalf("rescan changed count: %d", len(allAgain))
	}
	for _, s := range allAgain {
		if idsBefore[s.FilePath] != s.ID {
			t.Fatalf("rescan changed id for %s: %d -> %d", s.FilePath, idsBefore[s.FilePath], s.ID)
		}
	}
	// 文件删除/移动后重扫：索引状态与路径保持一致。
	stagedPath := filepath.Join(root, "staging", "musicdl", "staged.mp3")
	if err := os.Remove(stagedPath); err != nil {
		t.Fatal(err)
	}
	svc.doScanAndImport(ctx, false, nil, 0)
	afterDelete, _ := db.SongRepository().ListLocalSongsForSearch(ctx)
	if len(afterDelete) != 4 {
		t.Fatalf("after delete count = %d, want 4", len(afterDelete))
	}
	for _, s := range afterDelete {
		if s.FilePath == stagedPath {
			t.Fatalf("deleted file still indexed: %s", s.FilePath)
		}
	}
}

func TestS01LoadAutoScanConfigFallsBackToScanConfig(t *testing.T) {
	db := testutil.OpenMemoryDB(t)
	cfg := NewConfigService(db.ConfigRepository())
	// 迁移默认 scan_config 含 auto_scan=true / scan_interval=3600。
	got := LoadAutoScanConfig(cfg)
	if !got.Enabled || got.IntervalSeconds != 3600 {
		t.Fatalf("default auto scan = %+v", got)
	}
	// 业务设置键（auto_scan）存在时覆盖 scan_config。
	if err := cfg.SetJSON("auto_scan", AutoScanConfig{Enabled: false, IntervalSeconds: 120}); err != nil {
		t.Fatal(err)
	}
	got = LoadAutoScanConfig(cfg)
	if got.Enabled || got.IntervalSeconds != 120 {
		t.Fatalf("override auto scan = %+v", got)
	}
	// 仅存在 scan_config（生产现状：auto_scan 键缺失）时仍能按配置启动。
	// 删除 override 行，模拟生产只有 scan_config。
	cfg.ClearCacheKey("auto_scan")
	if err := cfg.repo.Delete(context.Background(), "auto_scan"); err != nil {
		t.Fatal(err)
	}
	got = LoadAutoScanConfig(cfg)
	if !got.Enabled {
		t.Fatalf("scan_config.auto_scan=true should start auto scan, got %+v", got)
	}
}
