package services

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/hanxi/tag"

	"songloft/internal/database/testutil"
	"songloft/internal/library"
	"songloft/internal/models"
)

type recordingNotifier struct {
	mu    sync.Mutex
	paths []string
}

func (r *recordingNotifier) NotifyDownloadComplete(path string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.paths = append(r.paths, path)
}

func (r *recordingNotifier) calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.paths...)
}

// S06Env 是真实环境（内存 DB + 真实 CacheService），不依赖 ffmpeg。
type S06Env struct {
	db       interface{}
	musicDir string
	cacheDir string
	songs    *SongService
	dl       *SongDownloader
	notifier *recordingNotifier
	repo     songRepoLike
}

type songRepoLike interface {
	Create(ctx context.Context, song *models.Song) error
	GetByID(ctx context.Context, id int64) (*models.Song, error)
	UpdateCachePath(ctx context.Context, id int64, path string) error
}

func newS06Env(t *testing.T) *S06Env {
	t.Helper()
	db := testutil.OpenMemoryDB(t)
	cfg := NewConfigService(db.ConfigRepository())
	if err := cfg.Set("source_validation", `{"enabled":false}`); err != nil {
		t.Fatal(err)
	}
	musicDir := t.TempDir()
	cacheDir := t.TempDir()
	cache := NewCacheService(cacheDir, cfg)
	repo := db.SongRepository()
	cache.SetCachePathCallbacks(repo.UpdateCachePathForRevision, repo.ClearCachePathIfCurrent, repo.ClearAllCachePaths, repo.ListSongsWithCache)
	t.Cleanup(cache.Shutdown)
	songs := NewSongService(repo, db, nil, nil, cfg, nil)
	dl := NewSongDownloader(songs, cache, cfg, func() string { return musicDir }, nil, &DownloadActivity{})
	notifier := &recordingNotifier{}
	dl.SetDownloadCompletionNotifier(notifier)
	return &S06Env{db: db, musicDir: musicDir, cacheDir: cacheDir, songs: songs, dl: dl, notifier: notifier, repo: repo}
}

func (e *S06Env) addRemoteSong(t *testing.T, title, artist, album, track, disc, platform string) *models.Song {
	t.Helper()
	ctx := context.Background()
	src := filepath.Join(e.cacheDir, "cached.mp3")
	copyLibFixture(t, filepath.Join("managed", "testdata", "valid_320k.mp3"), src)
	song := &models.Song{
		Type: models.TypeRemote, Title: title, Artist: artist, Album: album,
		Track: track, Disc: disc, URL: "https://example.invalid/media",
		PluginEntryPath: "kwqq", SourceData: `{"s":"` + platform + `","i":"1"}`, DedupKey: "kwqq_1",
	}
	if err := e.repo.Create(ctx, song); err != nil {
		t.Fatal(err)
	}
	if err := e.repo.UpdateCachePath(ctx, song.ID, src); err != nil {
		t.Fatal(err)
	}
	return song
}

func TestS06PathTemplatePlaceholders(t *testing.T) {
	song := &models.Song{
		Title: "晴天", Artist: "周杰伦", Album: "叶惠美", Track: "3/12", Disc: "2/2",
		SourceData: `{"s":"netease","i":"9"}`,
	}
	tpl, err := ParsePathTemplate("{platform}/{artist}/{album}/Disc {disc}/{track} - {title}")
	if err != nil {
		t.Fatal(err)
	}
	if got := tpl.Render(song); got != "netease/周杰伦/叶惠美/Disc 2/03 - 晴天" {
		t.Fatalf("render = %q", got)
	}
	tplSource, err := ParsePathTemplate("{source}/{title}")
	if err != nil {
		t.Fatal(err)
	}
	if got := tplSource.Render(song); got != "netease/晴天" {
		t.Fatalf("source render = %q", got)
	}
	// 既有模板校验保持不变。
	for _, bad := range []string{"", "{artist}/{album}", "{unknown}/{title}", "{artist}/../{title}", "/{title}", "{artist}//{title}"} {
		if _, err := ParsePathTemplate(bad); err == nil {
			t.Errorf("template %q should be rejected", bad)
		}
	}
}

func TestS06DownloadLandsInStagingWithNameTagsAndTriggersOrganizer(t *testing.T) {
	env := newS06Env(t)
	ctx := context.Background()
	song := env.addRemoteSong(t, "晴天", "周杰伦", "叶惠美", "3/12", "1/2", "kuwo")

	res, err := env.dl.Download(ctx, song.ID, SongDownloadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wantName := "周杰伦 - 晴天 - 叶惠美 - kuwo.mp3"
	wantPath := filepath.Join(env.musicDir, "staging", "songloft", wantName)
	if filepath.Clean(res.Path) != wantPath {
		t.Fatalf("download path = %q, want %q", res.Path, wantPath)
	}
	if _, err := os.Stat(wantPath); err != nil {
		t.Fatalf("staged file missing: %v", err)
	}
	if _, err := os.Stat(library.SidecarPath(wantPath)); err != nil {
		t.Fatalf("source metadata sidecar missing: %v", err)
	}
	// 不直接写入库根。
	for _, rootSub := range []string{"lossless", "mp3"} {
		if _, err := os.Stat(filepath.Join(env.musicDir, rootSub)); !os.IsNotExist(err) {
			t.Fatalf("download wrote library root %s", rootSub)
		}
	}
	// 写入基础标签 title/artist/album/track/disc。
	f, err := os.Open(wantPath)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := tag.ReadFrom(f)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if meta.Title() != "晴天" || meta.Artist() != "周杰伦" || meta.Album() != "叶惠美" {
		t.Fatalf("basic tags = %q/%q/%q", meta.Title(), meta.Artist(), meta.Album())
	}
	if num, _ := meta.Track(); num != 3 {
		t.Fatalf("track tag = %d, want 3", num)
	}
	if num, _ := meta.Disc(); num != 1 {
		t.Fatalf("disc tag = %d, want 1", num)
	}
	// 完成即触发整理入口。
	calls := env.notifier.calls()
	if len(calls) != 1 || filepath.Clean(calls[0]) != wantPath {
		t.Fatalf("notifier calls = %v, want [%s]", calls, wantPath)
	}
	// 原曲目保持 remote，不被改判 local。
	got, err := env.repo.GetByID(ctx, song.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Type != models.TypeRemote || got.FilePath != "" {
		t.Fatalf("song after download = type=%s file_path=%q", got.Type, got.FilePath)
	}
}

func TestS06AutoDownloadDefaultsToStagingTemplate(t *testing.T) {
	env := newS06Env(t)
	ctx := context.Background()
	song := env.addRemoteSong(t, "夜曲", "周杰伦", "十一月的萧邦", "1", "", "qq")
	env.dl.SetAutoDownloadConfig(&AutoDownloadConfig{Enabled: true})

	env.dl.TryAutoDownload(ctx, song)
	got, err := env.repo.GetByID(ctx, song.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Type != models.TypeRemote {
		t.Fatalf("auto-download changed type to %s", got.Type)
	}
	staged := filepath.Join(env.musicDir, "staging", "songloft", "周杰伦 - 夜曲 - 十一月的萧邦 - qq.mp3")
	if _, err := os.Stat(staged); err != nil {
		t.Fatalf("auto-download staging file missing: %v", err)
	}
	if calls := env.notifier.calls(); len(calls) != 1 || filepath.Clean(calls[0]) != staged {
		t.Fatalf("notifier calls = %v", calls)
	}
	if entries, _ := os.ReadDir(env.musicDir); len(entries) != 1 || entries[0].Name() != "staging" {
		t.Fatalf("music root entries = %v, want only staging", entries)
	}
}

func TestS06LegacyTargetDirOutsideStagingRejected(t *testing.T) {
	env := newS06Env(t)
	ctx := context.Background()
	song := env.addRemoteSong(t, "T", "A", "B", "1", "", "kuwo")
	if _, err := env.dl.Download(ctx, song.ID, SongDownloadOptions{TargetDir: filepath.Join(env.musicDir, "lossless")}); err == nil {
		t.Fatal("target_dir outside staging/songloft must be rejected")
	}
	if _, err := os.Stat(filepath.Join(env.musicDir, "lossless")); !os.IsNotExist(err) {
		t.Fatal("rejected download wrote into library root")
	}
}
