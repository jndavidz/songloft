package services

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanxi/tag"

	"songloft/internal/database"
	"songloft/internal/database/testutil"
	"songloft/internal/library"
	"songloft/internal/models"
)

// 自动下载回归测试：从缓存完成（元数据回填）一路走到音乐库文件与数据库落地。
// 真实 ffmpeg/ffprobe + SQLite（:memory:），缺少可执行文件时跳过。

type autoDownloadTestEnv struct {
	db       *database.SQLiteDB
	cfg      *ConfigService
	cache    *CacheService
	songs    *SongService
	dl       *SongDownloader
	musicDir string
	cacheDir string
	ffmpeg   string
	ffprobe  string
}

func newAutoDownloadTestEnv(t *testing.T) *autoDownloadTestEnv {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg 不可用，跳过真实转码回归测试")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe 不可用，跳过真实转码回归测试")
	}

	db := testutil.OpenMemoryDB(t)
	cfg := NewConfigService(db.ConfigRepository())
	// 关闭源文件校验：测试样本时长很短，且这里只关心格式/转码/落库。
	if err := cfg.Set("source_validation", `{"enabled":false}`); err != nil {
		t.Fatalf("disable source validation: %v", err)
	}

	musicDir := t.TempDir()
	cacheDir := t.TempDir()
	cache := NewCacheService(cacheDir, cfg)
	repo := db.SongRepository()
	cache.SetCachePathCallbacks(repo.UpdateCachePathForRevision, repo.ClearCachePathIfCurrent, repo.ClearAllCachePaths, repo.ListSongsWithCache)
	cache.SetFFmpegPath(ffmpeg)
	t.Cleanup(cache.Shutdown)

	songs := NewSongService(repo, db, nil, nil, cfg, nil)
	dl := NewSongDownloader(songs, cache, cfg, func() string { return musicDir }, nil, &DownloadActivity{})

	return &autoDownloadTestEnv{
		db:       db,
		cfg:      cfg,
		cache:    cache,
		songs:    songs,
		dl:       dl,
		musicDir: musicDir,
		cacheDir: cacheDir,
		ffmpeg:   ffmpeg,
		ffprobe:  ffprobe,
	}
}

// createRemoteSong 插入一首只保存音源 ID 的 remote 歌曲，并绑定缓存文件。
// URL 与 SourceData 都不带扩展名，模拟首次回填前无法从快照推断格式的场景。
func (e *autoDownloadTestEnv) createRemoteSong(t *testing.T, dedupKey, cachePath string) *models.Song {
	t.Helper()
	ctx := context.Background()
	song := &models.Song{
		Type:            models.TypeRemote,
		Title:           "测试歌曲",
		URL:             "https://example.invalid/video/" + dedupKey,
		PluginEntryPath: "open.downloader",
		SourceData:      `{"id":"` + dedupKey + `"}`,
		DedupKey:        "test:" + dedupKey,
		Duration:        2,
	}
	if err := e.db.SongRepository().Create(ctx, song); err != nil {
		t.Fatalf("create song: %v", err)
	}
	if cachePath != "" {
		if err := e.db.SongRepository().UpdateCachePath(ctx, song.ID, cachePath); err != nil {
			t.Fatalf("set cache path: %v", err)
		}
		song.CachePath = cachePath
	}
	return song
}

// backfillFormat 模拟缓存完成后 RefreshSongFromFile 把探测到的格式写回数据库。
func (e *autoDownloadTestEnv) backfillFormat(t *testing.T, song *models.Song, format string) {
	t.Helper()
	song.Format = format
	if err := e.db.SongRepository().Update(context.Background(), song); err != nil {
		t.Fatalf("backfill format: %v", err)
	}
}

func (e *autoDownloadTestEnv) reloadSong(t *testing.T, id int64) *models.Song {
	t.Helper()
	song, err := e.db.SongRepository().GetByID(context.Background(), id)
	if err != nil {
		t.Fatalf("reload song: %v", err)
	}
	return song
}

func makeAudioFile(t *testing.T, ffmpeg, dest, ext string) string {
	t.Helper()
	out, err := exec.Command(ffmpeg,
		"-v", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-c:a", "aac",
		"-y", dest,
	).CombinedOutput()
	if err != nil {
		t.Fatalf("generate %s sample: %v\n%s", ext, err, out)
	}
	return dest
}

func makeVideoFile(t *testing.T, ffmpeg, dest string) string {
	t.Helper()
	out, err := exec.Command(ffmpeg,
		"-v", "error",
		"-f", "lavfi", "-i", "color=c=black:s=64x64:d=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-c:v", "mpeg4", "-c:a", "aac", "-shortest",
		"-y", dest,
	).CombinedOutput()
	if err != nil {
		t.Fatalf("generate mp4 sample: %v\n%s", err, out)
	}
	return dest
}

// probeStreamCounts 统计真实流数量（忽略内嵌封面图）。
func probeStreamCounts(t *testing.T, ffprobe, file string) map[string]int {
	t.Helper()
	out, err := exec.Command(ffprobe,
		"-v", "quiet", "-print_format", "json", "-show_streams", file,
	).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", file, err)
	}
	var parsed struct {
		Streams []struct {
			CodecType   string         `json:"codec_type"`
			Disposition map[string]int `json:"disposition"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("parse ffprobe output: %v", err)
	}
	counts := make(map[string]int)
	for _, s := range parsed.Streams {
		if s.CodecType == "video" && s.Disposition["attached_pic"] == 1 {
			continue
		}
		counts[s.CodecType]++
	}
	return counts
}

// stagedDownloadFile 返回 staging/songloft 下指定扩展名的唯一文件路径。
func stagedDownloadFile(t *testing.T, env *autoDownloadTestEnv, wantExt string) string {
	t.Helper()
	dir := filepath.Join(env.musicDir, "staging", "songloft")
	var found []string
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.HasSuffix(d.Name(), ".meta.json") {
			return nil
		}
		if filepath.Ext(path) == wantExt {
			found = append(found, path)
		}
		return nil
	})
	if len(found) != 1 {
		t.Fatalf("staging download files with ext %s = %v, want 1", wantExt, found)
	}
	if _, err := os.Stat(found[0]); err != nil {
		t.Fatalf("staged file missing: %v", err)
	}
	return found[0]
}

// assertStagedDownload 断言 S-06 新语义：下载落 staging/songloft，原曲目保持 remote 不被改判 local。
func assertStagedDownload(t *testing.T, env *autoDownloadTestEnv, songID int64, wantExt string) string {
	t.Helper()
	song := env.reloadSong(t, songID)
	if song.Type != models.TypeRemote {
		t.Fatalf("song type = %q, want remote (下载不直接改判 local)", song.Type)
	}
	if song.FilePath != "" {
		t.Fatalf("remote song file_path should remain empty, got %q", song.FilePath)
	}
	return stagedDownloadFile(t, env, wantExt)
}

// TestAutoDownloadUsesBackfilledFormat 覆盖首次回填：
// TryAutoDownload 拿到的快照没有 Format，但 Download 必须读取落库后的最新记录匹配规则。
func TestAutoDownloadUsesBackfilledFormat(t *testing.T) {
	env := newAutoDownloadTestEnv(t)
	movPath := makeAudioFile(t, env.ffmpeg, filepath.Join(env.cacheDir, "song.mov"), "mov")
	song := env.createRemoteSong(t, "BV1", movPath)

	// 回填前快照：Format 为空，URL/SourceData 也不带扩展名。
	stale := *song
	// 缓存完成回调把格式写回数据库，之后才触发自动下载。
	env.backfillFormat(t, song, "mov")

	env.dl.SetAutoDownloadConfig(&AutoDownloadConfig{
		Enabled:      true,
		PathTemplate: "{title}",
		ConvertRules: []AutoDownloadRule{{Sources: []string{"mov"}, Target: "m4a"}},
	})
	env.dl.TryAutoDownload(context.Background(), &stale)

	assertStagedDownload(t, env, song.ID, ".m4a")
}

// TestAutoDownloadKeepsOriginalFormatWithoutConvertRules 覆盖旧插件省略 convert_rules：
// 没有规则时保留源格式（.mov），不能被默认转码。
func TestAutoDownloadKeepsOriginalFormatWithoutConvertRules(t *testing.T) {
	env := newAutoDownloadTestEnv(t)
	movPath := makeAudioFile(t, env.ffmpeg, filepath.Join(env.cacheDir, "song.mov"), "mov")
	song := env.createRemoteSong(t, "BV2", movPath)
	stale := *song
	env.backfillFormat(t, song, "mov")

	// 旧插件下发的配置没有 convert_rules 字段（反序列化为 nil）。
	env.dl.SetAutoDownloadConfig(&AutoDownloadConfig{
		Enabled:      true,
		PathTemplate: "{title}",
	})
	env.dl.TryAutoDownload(context.Background(), &stale)

	assertStagedDownload(t, env, song.ID, ".mov")
}

// TestAutoDownloadTranscodeTimeoutFallsBackAndPersists 覆盖转码超时：
// 转码耗尽自己的预算后回退原格式，写库仍要成功，且音乐库里只留下数据库指向的文件。
func TestAutoDownloadTranscodeTimeoutFallsBackAndPersists(t *testing.T) {
	env := newAutoDownloadTestEnv(t)
	movPath := makeAudioFile(t, env.ffmpeg, filepath.Join(env.cacheDir, "song.mov"), "mov")
	song := env.createRemoteSong(t, "BV3", movPath)
	stale := *song
	env.backfillFormat(t, song, "mov")

	// 用一个只会阻塞的假 ffmpeg，把转码预算压到极短，模拟排队/转码耗尽预算。
	oldTimeout := autoDownloadTranscodeTimeout
	autoDownloadTranscodeTimeout = 80 * time.Millisecond
	t.Cleanup(func() { autoDownloadTranscodeTimeout = oldTimeout })

	marker := filepath.Join(t.TempDir(), "ffmpeg-called")
	script := "#!/bin/sh\ntouch '" + marker + "'\nexec sleep 30\n"
	fakeFFmpeg := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}
	env.cache.SetFFmpegPath(fakeFFmpeg)

	env.dl.SetAutoDownloadConfig(&AutoDownloadConfig{
		Enabled:      true,
		PathTemplate: "{title}",
		ConvertRules: []AutoDownloadRule{{Sources: []string{"mov"}, Target: "mp3"}},
	})

	// 回调期限很短：旧实现会在转码超时后连带写库一起超时。
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	env.dl.TryAutoDownload(ctx, &stale)

	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("transcode was not attempted: %v", err)
	}
	staged := assertStagedDownload(t, env, song.ID, ".mov")
	if !strings.HasPrefix(staged, filepath.Join(env.musicDir, "staging", "songloft")) {
		t.Fatalf("staged file not under staging/songloft: %s", staged)
	}
}

// TestAutoDownloadVideoMp4ToM4aStripsVideo 覆盖 mp4→m4a：
// 同一容器名会被同格式短路，必须探测真实视频轨并输出纯音频 .m4a。
func TestAutoDownloadVideoMp4ToM4aStripsVideo(t *testing.T) {
	env := newAutoDownloadTestEnv(t)
	mp4Path := makeVideoFile(t, env.ffmpeg, filepath.Join(env.cacheDir, "song.mp4"))
	song := env.createRemoteSong(t, "BV4", mp4Path)
	song.IsVideo = true
	stale := *song
	env.backfillFormat(t, song, "mp4")

	env.dl.SetAutoDownloadConfig(&AutoDownloadConfig{
		Enabled:      true,
		PathTemplate: "{title}",
		ConvertRules: []AutoDownloadRule{{Sources: []string{"mp4"}, Target: "m4a"}},
	})
	env.dl.TryAutoDownload(context.Background(), &stale)

	staged := assertStagedDownload(t, env, song.ID, ".m4a")
	// S-06：下载只写 staging + sidecar，不再把曲目改判 local 或回填 format/is_video。
	// 原曲目的 format/is_video 保持下载前探测值，是否纯音频由落盘文件本身判定。
	got := env.reloadSong(t, song.ID)
	if got.Type != models.TypeRemote || got.Format != "mp4" || !got.IsVideo {
		t.Fatalf("download mutated song metadata: type=%s format=%q is_video=%v",
			got.Type, got.Format, got.IsVideo)
	}
	counts := probeStreamCounts(t, env.ffprobe, staged)
	if counts["video"] != 0 {
		t.Fatalf("output still has %d video stream(s): %v", counts["video"], counts)
	}
	if counts["audio"] == 0 {
		t.Fatalf("output has no audio stream: %v", counts)
	}
}

func TestDownloadAudioOnlyMP4AsM4A(t *testing.T) {
	env := newAutoDownloadTestEnv(t)
	raw, err := os.ReadFile("../../pkg/tag/testdata/without_tags/sample.m4a")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "source.mp4", time.Time{}, bytes.NewReader(raw))
	}))
	defer server.Close()
	ctx := context.Background()
	song := &models.Song{Type: models.TypeRemote, Title: "audio", URL: server.URL}
	if err := env.db.SongRepository().Create(ctx, song); err != nil {
		t.Fatal(err)
	}
	res, err := env.dl.Download(ctx, song.ID, SongDownloadOptions{Format: "m4a"})
	if err != nil {
		t.Fatal(err)
	}
	staged := assertStagedDownload(t, env, song.ID, ".m4a")
	if filepath.Clean(staged) != filepath.Clean(res.Path) {
		t.Fatalf("staged file %q != download result %q", staged, res.Path)
	}
	// S-06：下载写入基础标签并生成 source metadata sidecar，文件内容不再与源逐字节相同；
	// 原曲目保持 remote 不被改判 local，format/is_video 保持下载前值。
	got := env.reloadSong(t, song.ID)
	if got.Type != models.TypeRemote || got.FilePath != "" {
		t.Fatalf("download mutated song: type=%s file_path=%q", got.Type, got.FilePath)
	}
	if _, err := os.Stat(library.SidecarPath(res.Path)); err != nil {
		t.Fatalf("source metadata sidecar missing: %v", err)
	}
	// 输出仍是纯音频 m4a（无视频轨），且基础标签已写入。
	counts := probeStreamCounts(t, env.ffprobe, staged)
	if counts["video"] != 0 || counts["audio"] == 0 {
		t.Fatalf("audio-only M4A stream counts: %v", counts)
	}
	f, err := os.Open(staged)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := tag.ReadFrom(f)
	_ = f.Close()
	if err != nil {
		t.Fatalf("read staged tags: %v", err)
	}
	if meta.Title() != song.Title {
		t.Fatalf("staged title tag = %q, want %q", meta.Title(), song.Title)
	}
}

func TestAutoDownloadMatchesCacheBeforeFormatBackfill(t *testing.T) {
	env := newAutoDownloadTestEnv(t)
	path := makeAudioFile(t, env.ffmpeg, filepath.Join(env.cacheDir, "source.mov"), "mov")
	song := env.createRemoteSong(t, "id", path)
	env.dl.SetAutoDownloadConfig(&AutoDownloadConfig{Enabled: true, ConvertRules: []AutoDownloadRule{{Sources: []string{"mov"}, Target: "mp3"}}})
	env.dl.TryAutoDownload(context.Background(), song)
	assertStagedDownload(t, env, song.ID, ".mp3")
}

func TestConcurrentDownloadFileRollback(t *testing.T) {
	env := newAutoDownloadTestEnv(t)
	dst := filepath.Join(env.musicDir, "song.mp3")
	type result struct {
		path string
		err  error
	}
	const count = 8
	results := make(chan result, count)
	start := make(chan struct{})
	for i := range count {
		src := filepath.Join(env.cacheDir, fmt.Sprint(i))
		if err := os.WriteFile(src, []byte{byte(i)}, 0600); err != nil {
			t.Fatal(err)
		}
		go func() {
			<-start
			path, err := copyDownloadFile(src, dst)
			results <- result{path, err}
		}()
	}
	close(start)
	var paths []string
	for range count {
		r := <-results
		if r.err != nil {
			t.Fatal(r.err)
		}
		paths = append(paths, r.path)
	}
	seen := make(map[byte]bool)
	for _, path := range paths[1:] {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(data) != 1 || seen[data[0]] {
			t.Fatalf("overwritten download at %q", path)
		}
		seen[data[0]] = true
	}
}
