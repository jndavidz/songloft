package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanxi/tag"

	"songloft/internal/database"
	"songloft/internal/database/testutil"
	"songloft/internal/library"
	"songloft/internal/services"
)

func newHandlerLibraryEnv(t *testing.T) (*services.LibraryService, string, *database.SQLiteDB) {
	t.Helper()
	root := t.TempDir()
	db := testutil.OpenMemoryDB(t)
	extractor := services.NewMetadataExtractor(&services.MetadataConfig{CoverStoragePath: t.TempDir()})
	scanner := services.NewScanner(&services.ScanConfig{MusicPath: root, SupportedFormats: []string{"mp3", "flac"}})
	songs := services.NewSongService(db.SongRepository(), db, extractor, scanner, nil, nil)
	svc := services.NewLibraryService(func() string { return root }, songs, nil)
	return svc, root, db
}

func writeHandlerFixture(t *testing.T, dst, title, artist, album, track string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "services", "managed", "testdata", "valid_320k.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := tag.WriteTag(dst, tag.WriteOptions{Title: title, Artist: artist, Album: album, Track: track}); err != nil {
		t.Fatal(err)
	}
}

func TestLibraryHandlerPendingPromoteAndPage(t *testing.T) {
	ctx := context.Background()
	svc, root, db := newHandlerLibraryEnv(t)
	src := filepath.Join(root, "staging", "songloft", "song.mp3")
	writeHandlerFixture(t, src, "晴天", "周杰伦", "叶惠美", "1")
	res := library.NewOrganizer(root).ProcessFile(ctx, "songloft", src)
	if res.Status != library.ResultPending {
		t.Fatalf("organize = %+v", res)
	}
	handler := NewLibraryHandler(svc)

	// GET /library/pending
	rr := httptest.NewRecorder()
	handler.ListPending(rr, httptest.NewRequest("GET", "/api/v1/library/pending", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("pending status = %d body=%s", rr.Code, rr.Body.String())
	}
	var listResp struct {
		Items []library.PendingItem `json:"items"`
		Total int                   `json:"total"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if listResp.Total != 1 || !listResp.Items[0].Valid || listResp.Items[0].FinalPath == "" || listResp.Items[0].FileHash == "" {
		t.Fatalf("pending response = %+v", listResp)
	}

	// POST /library/promote
	body := `{"ids":["` + res.RecordID + `"]}`
	rr = httptest.NewRecorder()
	handler.Promote(rr, httptest.NewRequest("POST", "/api/v1/library/promote", strings.NewReader(body)))
	if rr.Code != http.StatusOK {
		t.Fatalf("promote status = %d body=%s", rr.Code, rr.Body.String())
	}
	var promoteResp struct {
		OK      bool                    `json:"ok"`
		Results []library.PromoteResult `json:"results"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &promoteResp); err != nil {
		t.Fatal(err)
	}
	if !promoteResp.OK || len(promoteResp.Results) != 1 || promoteResp.Results[0].Status != library.PromotePromoted {
		t.Fatalf("promote response = %+v", promoteResp)
	}
	// 入库后作为本地曲目可见。
	songs, err := db.SongRepository().List(ctx, &database.SongFilter{Type: "local"})
	if err != nil || len(songs) != 1 || songs[0].Title != "晴天" || songs[0].LibraryState != library.StateOrganized {
		t.Fatalf("songs after promote = %+v err=%v", songs, err)
	}

	// GET /library/local-search
	rr = httptest.NewRecorder()
	handler.LocalSearch(rr, httptest.NewRequest("GET", "/api/v1/library/local-search?artist=%E5%91%A8%E6%9D%B0%E4%BC%A6&title=%E6%99%B4%E5%A4%A9", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("local-search status = %d body=%s", rr.Code, rr.Body.String())
	}
	var searchResp services.LocalSearchResult
	if err := json.Unmarshal(rr.Body.Bytes(), &searchResp); err != nil {
		t.Fatal(err)
	}
	if searchResp.Total != 1 || searchResp.Items[0].Tier != library.TierMP3 || searchResp.Items[0].State != library.StateOrganized ||
		searchResp.Items[0].Kind != "local" || searchResp.Items[0].Artist != "周杰伦" {
		t.Fatalf("local-search response = %+v", searchResp)
	}

	// Promote 缺 ID → 400。
	rr = httptest.NewRecorder()
	handler.Promote(rr, httptest.NewRequest("POST", "/api/v1/library/promote", strings.NewReader(`{"ids":[]}`)))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("missing ids status = %d", rr.Code)
	}

	// Web 页面可访问且包含清单渲染逻辑。
	rr = httptest.NewRecorder()
	handler.Page(rr, httptest.NewRequest("GET", "/library", nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "待入库清单") ||
		!strings.Contains(rr.Body.String(), "/api/v1/library/pending") ||
		!strings.Contains(rr.Body.String(), "/api/v1/library/promote") {
		t.Fatalf("page status=%d len=%d", rr.Code, rr.Body.Len())
	}

	// OrganizerStatus
	rr = httptest.NewRecorder()
	handler.OrganizerStatus(rr, httptest.NewRequest("GET", "/api/v1/library/organizer/status", nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "patrol_period") {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
}
