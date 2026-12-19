package services

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanxi/tag"

	"songloft/internal/library"
)

func TestLibraryServiceNotifyDedupeAndPatrol(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	svc := NewLibraryService(func() string { return root }, nil, nil)

	// 事件触发 + 重复通知只处理一次。
	src := filepath.Join(root, "staging", "songloft", "a.mp3")
	writeLibMP3(t, src, "EventSong", "Artist", "Album", "1")
	svc.NotifyDownloadComplete(src)
	svc.NotifyDownloadComplete(src)
	if err := svc.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("source should be moved: %v", err)
	}
	records, err := library.NewStore(root).List()
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Status != library.RecordPending {
		t.Fatalf("records = %+v", records)
	}
	st := svc.Status()
	if st.Counters[library.ResultPending] != 1 {
		t.Fatalf("pending counter = %d, want 1 (recent=%+v)", st.Counters[library.ResultPending], st.Recent)
	}

	// 巡检兜底拣起漏事件文件。
	missed := filepath.Join(root, "staging", "cloud", "b.mp3")
	writeLibMP3(t, missed, "MissedSong", "Artist", "Album", "2")
	results, err := svc.PatrolOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Status != library.ResultPending {
		t.Fatalf("patrol results = %+v", results)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(results[0].PendingPath))); err != nil {
		t.Fatalf("patrol pending file missing: %v", err)
	}
	st = svc.Status()
	if st.LastPatrolAt == nil || st.Counters["patrol_files"] < 1 {
		t.Fatalf("patrol status = %+v", st)
	}

	// 不合规文件被隔离且有可观测记录，不影响调用方。
	low := filepath.Join(root, "staging", "musicdl", "low.mp3")
	copyLibFixture(t, filepath.Join("managed", "testdata", "valid_128k.mp3"), low)
	if err := tag.WriteTag(low, tag.WriteOptions{Title: "Low", Artist: "A", Album: "B", Track: "1"}); err != nil {
		t.Fatal(err)
	}
	svc.NotifyDownloadComplete(low)
	if err := svc.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(low); !os.IsNotExist(err) {
		t.Fatalf("quarantined source should move: %v", err)
	}
	qDir := filepath.Join(root, "staging", "quarantine", "musicdl")
	entries, err := os.ReadDir(qDir)
	if err != nil {
		t.Fatal(err)
	}
	hasFile, hasReason := false, false
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".reason.json") {
			hasReason = true
		} else if strings.HasSuffix(e.Name(), ".mp3") {
			hasFile = true
		}
	}
	if !hasFile || !hasReason {
		t.Fatalf("quarantine contents files=%v reason=%v", hasFile, hasReason)
	}
	st = svc.Status()
	if st.Counters[library.ResultQuarantined] != 1 {
		t.Fatalf("quarantined counter = %d", st.Counters[library.ResultQuarantined])
	}
}

func TestLibraryServiceBoundedRetryAndObservable(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	svc := NewLibraryService(func() string { return root }, nil, nil)

	// 阻塞待入库目录创建，触发暂态错误（重试上限 3 次）。
	src := filepath.Join(root, "staging", "songloft", "retry.mp3")
	writeLibMP3(t, src, "RetrySong", "Artist", "Album", "1")
	blocker := filepath.Join(root, "staging", "pending")
	if err := os.MkdirAll(filepath.Dir(blocker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blocker, []byte("block directory creation"), 0o644); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	svc.NotifyDownloadComplete(src) // 必须立即返回，不阻塞调用方
	if time.Since(start) > 200*time.Millisecond {
		t.Fatal("NotifyDownloadComplete blocked caller")
	}
	if err := svc.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("source should remain after transient failure: %v", err)
	}
	st := svc.Status()
	if st.Counters[library.ResultError] < 1 {
		t.Fatalf("error counter = %+v", st.Counters)
	}
	var sawRetry bool
	for _, ev := range st.Recent {
		if ev.Status == library.ResultError && ev.Attempts == 3 {
			sawRetry = true
		}
	}
	if !sawRetry {
		t.Fatalf("bounded retry event (attempts=3) not observed: %+v", st.Recent)
	}

	// 解除阻塞后巡检拣起并成功入库。
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	results, err := svc.PatrolOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Status != library.ResultPending {
		t.Fatalf("patrol after recovery = %+v", results)
	}
}

func TestLibraryServiceConsumesMusicdlOutboxEvent(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	svc := NewLibraryService(func() string { return root }, nil, nil)
	src := filepath.Join(root, "staging", "musicdl", "歌手 - 歌名 - 专辑 - kuwo.mp3")
	writeLibMP3(t, src, "歌名", "歌手", "专辑", "1")
	outbox := filepath.Join(root, "staging", "musicdl", ".outbox")
	if err := os.MkdirAll(outbox, 0o755); err != nil {
		t.Fatal(err)
	}
	notice, _ := json.Marshal(map[string]any{
		"event": "download.completed", "id": "e1", "notify": "organizer", "ingest": false,
		"path": src, "filename": filepath.Base(src),
	})
	eventFile := filepath.Join(outbox, "completed-e1.json")
	if err := os.WriteFile(eventFile, notice, 0o644); err != nil {
		t.Fatal(err)
	}
	results := svc.ConsumeOutboxOnce(ctx)
	if len(results) != 1 || results[0].Status != library.ResultPending {
		t.Fatalf("outbox results = %+v", results)
	}
	if _, err := os.Stat(eventFile); !os.IsNotExist(err) {
		t.Fatalf("outbox event should be consumed/removed: %v", err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("staged file should be moved: %v", err)
	}
	records, _ := library.NewStore(root).List()
	if len(records) != 1 || records[0].Status != library.RecordPending {
		t.Fatalf("records = %+v", records)
	}
}
