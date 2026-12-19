package services

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"songloft/internal/database"
	"songloft/internal/database/testutil"
	"songloft/internal/library"
	"songloft/internal/models"
)

func TestS04PromoteUpdatesIndexAndLocalSearch(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db := testutil.OpenMemoryDB(t)
	extractor := NewMetadataExtractor(&MetadataConfig{CoverStoragePath: t.TempDir()})
	scanner := NewScanner(&ScanConfig{MusicPath: root, SupportedFormats: []string{"mp3", "flac"}})
	songs := NewSongService(db.SongRepository(), db, extractor, scanner, nil, nil)
	svc := NewLibraryService(func() string { return root }, songs, nil)

	src := filepath.Join(root, "staging", "songloft", "song.mp3")
	writeLibMP3(t, src, "Song", "Artist", "Album", "2")
	res := library.NewOrganizer(root).ProcessFile(ctx, "songloft", src)
	if res.Status != library.ResultPending {
		t.Fatalf("organize = %+v", res)
	}
	pendingAbs := filepath.Join(root, filepath.FromSlash(res.PendingPath))
	// 模拟 staging 待入库 mp3 已被扫描为 unorganized 曲目。
	stagedSong := &models.Song{
		Type: models.TypeLocal, Title: "Song", Artist: "Artist", Album: "Album",
		FilePath: pendingAbs, LibraryTier: library.TierStaging, LibraryState: library.StateUnorganized,
	}
	if err := db.SongRepository().Create(ctx, stagedSong); err != nil {
		t.Fatal(err)
	}
	// 默认 App 视图不展示未整理项。
	if visible, _ := db.SongRepository().List(ctx, &database.SongFilter{Type: models.TypeLocal}); len(visible) != 0 {
		t.Fatalf("unorganized staging song visible in app view: %+v", visible)
	}

	items, err := svc.ListPending(ctx)
	if err != nil || len(items) != 1 || !items[0].Valid || items[0].FinalPath != res.FinalPath {
		t.Fatalf("pending items = %+v, err=%v", items, err)
	}
	results := svc.Promote(ctx, []string{res.RecordID})
	if len(results) != 1 || results[0].Status != library.PromotePromoted {
		t.Fatalf("promote = %+v", results)
	}
	finalAbs := filepath.Join(root, filepath.FromSlash(res.FinalPath))
	if _, err := os.Stat(finalAbs); err != nil {
		t.Fatalf("final file missing: %v", err)
	}
	if _, err := os.Stat(pendingAbs); !os.IsNotExist(err) {
		t.Fatalf("pending source should be moved: %v", err)
	}

	// 同一曲目行原地更新为正式 local 曲目（无重复），App 视图可见。
	all, err := db.SongRepository().ListLocalSongsForSearch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 || all[0].ID != stagedSong.ID || all[0].FilePath != finalAbs ||
		all[0].LibraryTier != library.TierMP3 || all[0].LibraryState != library.StateOrganized {
		t.Fatalf("indexed after promote = %+v", all)
	}
	visible, _ := db.SongRepository().List(ctx, &database.SongFilter{Type: models.TypeLocal})
	if len(visible) != 1 || visible[0].FilePath != finalAbs {
		t.Fatalf("visible after promote = %+v", visible)
	}
	got, err := svc.LocalSearch(ctx, LocalSearchParams{Artist: "Artist", Title: "Song"})
	if err != nil || got.Total != 1 || got.Items[0].Tier != library.TierMP3 || got.Items[0].State != library.StateOrganized {
		t.Fatalf("local search after promote = %+v err=%v", got, err)
	}
	// 重复 promote 幂等。
	again := svc.Promote(ctx, []string{res.RecordID})
	if len(again) != 1 || again[0].Status != library.PromoteAlreadyPromoted {
		t.Fatalf("repeat promote = %+v", again)
	}
	if items, _ := svc.ListPending(ctx); len(items) != 0 {
		t.Fatalf("pending list should be empty: %+v", items)
	}
}
