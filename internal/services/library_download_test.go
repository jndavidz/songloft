package services

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/hanxi/tag"

	"songloft/internal/database/testutil"
	"songloft/internal/library"
)

type fakeLibrarySelector struct {
	mu     sync.Mutex
	calls  int
	reqs   []LibrarySelectionRequest
	result *LibrarySelection
	err    error
	block  chan struct{}
}

func (f *fakeLibrarySelector) SelectLibrary320k(ctx context.Context, req LibrarySelectionRequest) (*LibrarySelection, error) {
	f.mu.Lock()
	f.calls++
	f.reqs = append(f.reqs, req)
	block := f.block
	f.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.err != nil {
		return nil, f.err
	}
	if f.result == nil {
		return nil, ErrLibraryNoQualified320k
	}
	cp := *f.result
	return &cp, nil
}

func (f *fakeLibrarySelector) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func TestS07TriggerAsyncDedupesAndStagesTrack(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	block := make(chan struct{})
	sel := &fakeLibrarySelector{
		block: block,
		result: &LibrarySelection{
			Platform: "kuwo", Source: "kuwo", ID: "1", Title: "歌名", Artist: "歌手", Album: "专辑",
			Track: "3/12", Disc: "1", URL: "https://example.invalid/a.mp3", Ext: "mp3", BitrateKbps: 320,
		},
	}
	notifier := &recordingNotifier{}
	svc := NewLibraryDownloadService(func() string { return root }, sel, notifier)
	svc.FetchAudio = func(ctx context.Context, selection *LibrarySelection, destDir string) (string, error) {
		dst := filepath.Join(destDir, "source.mp3")
		copyLibFixture(t, filepath.Join("managed", "testdata", "valid_320k.mp3"), dst)
		return dst, nil
	}
	req := PlayDownloadRequest{
		Title: "歌名", Artist: "歌手", Album: "专辑", Track: "3/12",
		TrackRef: &LibraryTrackRef{Source: "kuwo", ID: "1"},
	}
	start := time.Now()
	svc.TriggerPlay(req)
	if time.Since(start) > 100*time.Millisecond {
		t.Fatal("TriggerPlay blocked caller (异步旁路必须立即返回)")
	}
	// 重复点播同 TrackRef：不重复下载。
	svc.TriggerPlay(req)
	svc.TriggerPlay(req)
	close(block)
	if err := svc.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if sel.count() != 1 {
		t.Fatalf("selector calls = %d, want 1 (dedupe)", sel.count())
	}
	tasks := svc.Tasks()
	if len(tasks) != 1 || tasks[0].State != LibraryDownloadDone || tasks[0].Platform != "kuwo" {
		t.Fatalf("tasks = %+v", tasks)
	}
	wantName := "歌手 - 歌名 - 专辑 - kuwo.mp3"
	wantPath := filepath.Join(root, "staging", "songloft", wantName)
	if filepath.Clean(tasks[0].Path) != wantPath {
		t.Fatalf("staged path = %q, want %q", tasks[0].Path, wantPath)
	}
	if _, err := os.Stat(wantPath); err != nil {
		t.Fatalf("staged file missing: %v", err)
	}
	if _, err := os.Stat(library.SidecarPath(wantPath)); err != nil {
		t.Fatalf("sidecar missing: %v", err)
	}
	f, err := os.Open(wantPath)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := tag.ReadFrom(f)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if meta.Title() != "歌名" || meta.Artist() != "歌手" || meta.Album() != "专辑" {
		t.Fatalf("tags = %q/%q/%q", meta.Title(), meta.Artist(), meta.Album())
	}
	if num, _ := meta.Track(); num != 3 {
		t.Fatalf("track tag = %d, want 3", num)
	}
	if calls := notifier.calls(); len(calls) != 1 || filepath.Clean(calls[0]) != wantPath {
		t.Fatalf("notifier calls = %v, want [%s]", calls, wantPath)
	}
	// 任务完成后重复点播也不再重复下载。
	svc.TriggerPlay(req)
	_ = svc.WaitIdle(ctx)
	if sel.count() != 1 {
		t.Fatalf("selector calls after repeat = %d, want 1", sel.count())
	}
}

func TestS07SkipsWhenLocalOrStagingExists(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	// 准备本地 mp3 曲目并接入真实 FindExistingTrack 检查。
	dbRoot := t.TempDir()
	db := testutil.OpenMemoryDB(t)
	extractor := NewMetadataExtractor(&MetadataConfig{CoverStoragePath: t.TempDir()})
	scanner := NewScanner(&ScanConfig{MusicPath: dbRoot, SupportedFormats: []string{"mp3"}})
	songs := NewSongService(db.SongRepository(), db, extractor, scanner, nil, nil)
	libSvc := NewLibraryService(func() string { return dbRoot }, songs, nil)
	localPath := filepath.Join(dbRoot, "mp3", "Artist", "Album", "01 - title.mp3")
	writeLibMP3(t, localPath, "title", "Artist", "Album", "1")
	songs.doScanAndImport(ctx, false, nil, 0)

	sel := &fakeLibrarySelector{result: &LibrarySelection{Platform: "kuwo", URL: "https://x/a.mp3"}}
	notifier := &recordingNotifier{}
	svc := NewLibraryDownloadService(func() string { return root }, sel, notifier)
	svc.SetExistingChecker(libSvc.FindExistingTrack)
	svc.FetchAudio = func(ctx context.Context, selection *LibrarySelection, destDir string) (string, error) {
		t.Error("existing track must not download")
		return "", errors.New("should not download")
	}
	svc.TriggerPlay(PlayDownloadRequest{Title: "TITLE", Artist: " artist ", TrackRef: &LibraryTrackRef{Source: "qq", ID: "9"}})
	if err := svc.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if sel.count() != 0 {
		t.Fatalf("selector called %d times for existing track", sel.count())
	}
	tasks := svc.Tasks()
	if len(tasks) != 1 || tasks[0].State != LibraryDownloadSkippedExisting {
		t.Fatalf("tasks = %+v", tasks)
	}
	if calls := notifier.calls(); len(calls) != 0 {
		t.Fatalf("notifier called for skipped track: %v", calls)
	}
}

func TestS07FailureIsolationAndNoQualified(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	// 四平台无合格 320k：失败记录，不影响调用方。
	sel := &fakeLibrarySelector{err: ErrLibraryNoQualified320k}
	notifier := &recordingNotifier{}
	svc := NewLibraryDownloadService(func() string { return root }, sel, notifier)
	svc.TriggerPlay(PlayDownloadRequest{Title: "T", Artist: "A", TrackRef: &LibraryTrackRef{Source: "kuwo", ID: "bad"}})
	if err := svc.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	tasks := svc.Tasks()
	if len(tasks) != 1 || tasks[0].State != LibraryDownloadFailed || tasks[0].Error == "" {
		t.Fatalf("tasks = %+v", tasks)
	}
	if len(notifier.calls()) != 0 {
		t.Fatal("failed download must not trigger organizer")
	}

	// 下载后复验失败（128k 冒充 320k）：失败可见、不落 staging。
	sel2 := &fakeLibrarySelector{result: &LibrarySelection{
		Platform: "qq", Title: "T", Artist: "A", Album: "B", URL: "https://x/a.mp3", Ext: "mp3", BitrateKbps: 320,
	}}
	svc2 := NewLibraryDownloadService(func() string { return root }, sel2, notifier)
	svc2.FetchAudio = func(ctx context.Context, selection *LibrarySelection, destDir string) (string, error) {
		dst := filepath.Join(destDir, "source.mp3")
		copyLibFixture(t, filepath.Join("managed", "testdata", "valid_128k.mp3"), dst)
		return dst, nil
	}
	svc2.TriggerPlay(PlayDownloadRequest{Title: "T", Artist: "A", TrackRef: &LibraryTrackRef{Source: "qq", ID: "low"}})
	if err := svc2.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	tasks = svc2.Tasks()
	if len(tasks) != 1 || tasks[0].State != LibraryDownloadFailed {
		t.Fatalf("low-bitrate task = %+v", tasks)
	}
	entries, _ := os.ReadDir(filepath.Join(root, "staging", "songloft"))
	if len(entries) != 0 {
		t.Fatalf("failed download left staging entries: %v", entries)
	}
}

func TestS07DefaultHTTPDownloadAndOrganizerTrigger(t *testing.T) {
	ctx := context.Background()
	raw, err := os.ReadFile(filepath.Join("managed", "testdata", "valid_320k.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Write(raw)
	}))
	defer server.Close()

	root := t.TempDir()
	sel := &fakeLibrarySelector{result: &LibrarySelection{
		Platform: "netease", Source: "netease", ID: "77", Title: "歌", Artist: "歌手", Album: "专辑",
		Track: "2/10", Disc: "1", URL: server.URL + "/song.mp3", Ext: "mp3", BitrateKbps: 320,
	}}
	libSvc := NewLibraryService(func() string { return root }, nil, nil)
	svc := NewLibraryDownloadService(func() string { return root }, sel, libSvc)
	svc.HostChecker = func(string) error { return nil } // httptest 回环地址
	svc.SetExistingChecker(func(ctx context.Context, artist, title string) (bool, error) { return false, nil })
	svc.TriggerPlay(PlayDownloadRequest{
		Title: "歌", Artist: "歌手", Album: "专辑", Track: "2/10",
		TrackRef: &LibraryTrackRef{Source: "qq", ID: "77"},
	})
	if err := svc.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if err := libSvc.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	tasks := svc.Tasks()
	if len(tasks) != 1 || tasks[0].State != LibraryDownloadDone {
		t.Fatalf("tasks = %+v", tasks)
	}
	// 下载完成触发整理器：staging/songloft → 待入库区 + 合规记录。
	records, err := library.NewStore(root).List()
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %+v err=%v", records, err)
	}
	if records[0].FinalPath != "mp3/歌手/专辑/02 - 歌.mp3" || records[0].Platform != "netease" {
		t.Fatalf("record = %+v", records[0])
	}
}

func TestS07UsesVerifiedContentAndDefaultsTrack(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	raw, err := os.ReadFile(filepath.Join("managed", "testdata", "valid_320k.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	sel := &fakeLibrarySelector{result: &LibrarySelection{
		Platform: "kuwo", Source: "kuwo", ID: "5", Title: "歌", Artist: "歌手", Album: "专辑",
		Ext: "mp3", BitrateKbps: 320, Content: raw,
	}}
	notifier := &recordingNotifier{}
	svc := NewLibraryDownloadService(func() string { return root }, sel, notifier)
	svc.TriggerPlay(PlayDownloadRequest{Title: "歌", Artist: "歌手", TrackRef: &LibraryTrackRef{Source: "kwqq", ID: "5"}})
	if err := svc.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	tasks := svc.Tasks()
	if len(tasks) != 1 || tasks[0].State != LibraryDownloadDone {
		t.Fatalf("tasks = %+v", tasks)
	}
	f, err := os.Open(tasks[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := tag.ReadFrom(f)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if num, _ := meta.Track(); num != 1 {
		t.Fatalf("default track tag = %d, want 1", num)
	}
	if calls := notifier.calls(); len(calls) != 1 {
		t.Fatalf("notifier calls = %v", calls)
	}
}

func TestS07KwqqSelectorContract(t *testing.T) {
	var gotPath, gotAPIKey string
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAPIKey = r.Header.Get("X-API-Key")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		switch gotBody["title"] {
		case "miss":
			_, _ = w.Write([]byte(`{"code":404,"msg":"no qualifying 320k MP3 on any platform","data":{"status":"miss","attempts":[]}}`))
		case "boom":
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"code":502,"msg":"upstream failure during selection","data":{"status":"fault","attempts":[],"faults":[]}}`))
		default:
			_, _ = w.Write([]byte(`{"code":200,"msg":"ok","data":{
				"status":"selected","artist":"歌手","title":"歌","platform":"netease",
				"track_ref":{"source":"netease","id":"s1","extra":{}},
				"download":{"url":"https://cdn.example/a.mp3","headers":{"Referer":"https://example.test/"}},
				"quality":{"ext":"mp3","bitrate_kbps":320,"sample_rate_hz":44100,"duration_s":180.5,"size_bytes":12345},
				"name":"歌","singer":"歌手","album":"专辑","verified":true,"attempts":[],
				"content_base64":"` + base64.StdEncoding.EncodeToString([]byte("fake-mp3-bytes")) + `"
			}}`))
		}
	}))
	defer server.Close()
	client := &KwqqLibrarySelector{BaseURL: server.URL, APIKey: "api-key"}
	sel, err := client.SelectLibrary320k(context.Background(), LibrarySelectionRequest{
		Title: "歌", Artist: "歌手", Album: "专辑", TrackRef: &LibraryTrackRef{Source: "kuwo", ID: "9"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/select320" || gotAPIKey != "api-key" || gotBody["title"] != "歌" ||
		gotBody["artist"] != "歌手" || gotBody["return_content"] != true {
		t.Fatalf("request path=%s key=%s body=%+v", gotPath, gotAPIKey, gotBody)
	}
	if sel.Platform != "netease" || sel.Source != "netease" || sel.ID != "s1" ||
		sel.URL != "https://cdn.example/a.mp3" || sel.BitrateKbps != 320 || sel.SizeBytes != 12345 ||
		sel.DurationS != 180.5 || sel.Title != "歌" || sel.Artist != "歌手" || sel.Album != "专辑" ||
		string(sel.Content) != "fake-mp3-bytes" {
		t.Fatalf("selection = %+v", sel)
	}
	if _, err := client.SelectLibrary320k(context.Background(), LibrarySelectionRequest{Title: "miss", Artist: "A"}); !errors.Is(err, ErrLibraryNoQualified320k) {
		t.Fatalf("miss err = %v, want ErrLibraryNoQualified320k", err)
	}
	if _, err := client.SelectLibrary320k(context.Background(), LibrarySelectionRequest{Title: "boom", Artist: "A"}); err == nil || errors.Is(err, ErrLibraryNoQualified320k) {
		t.Fatalf("upstream failure err = %v, want non-sentinel error", err)
	}
}
