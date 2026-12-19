package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"songloft/internal/database/testutil"
	"songloft/internal/services/managed"
)

func TestManagedHandlerLocalPrepareTicketAndRevoke(t *testing.T) {
	db := testutil.OpenMemoryDB(t)
	sqldb := db.DB()
	dataDir := t.TempDir()
	workDir := filepath.Join(dataDir, "managed")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	src := copyHandlerAudioFixture(t, filepath.Join("..", "services", "managed", "testdata", "valid_320k.mp3"),
		filepath.Join(root, "mp3", "Artist", "Album", "01 - Local.mp3"))
	before, _ := os.ReadFile(src)

	issuer := managed.NewTicketIssuer(sqldb)
	issuer.Now = time.Now
	bff := managed.NewManagedBFF(issuer)
	mgr := managed.NewManager(managed.PrepareDeps{
		Resolver: &panicResolver{t: t},
		LocalTrack: func(ctx context.Context, songID int64) (*managed.LocalTrackInfo, error) {
			if songID != 11 {
				return nil, fmt.Errorf("not found")
			}
			return &managed.LocalTrackInfo{SongID: 11, FilePath: src, MusicRoot: root, Tier: "mp3", State: "organized"}, nil
		},
		WorkDir: workDir,
	})
	media := managed.NewMediaServer(issuer, dataDir)
	h := NewManagedHandler(bff, mgr, issuer, nil, nil, media)

	body := `{"session":"sess","epoch":1,"entry":"e1","kind":"local","song_id":11}`
	rr := httptest.NewRecorder()
	h.StartPrepare(rr, httptest.NewRequest("POST", "/managed/prepare", strings.NewReader(body)))
	if rr.Code != http.StatusAccepted {
		t.Fatalf("start status=%d body=%s", rr.Code, rr.Body.String())
	}
	var startResp struct {
		State     string `json:"state"`
		RefDigest string `json:"ref_digest"`
		Kind      string `json:"kind"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &startResp); err != nil {
		t.Fatal(err)
	}
	if startResp.State != string(managed.StatePreparing) || startResp.Kind != "local" || startResp.RefDigest == "" {
		t.Fatalf("start response = %+v", startResp)
	}

	var state map[string]any
	deadline := time.Now().Add(5 * time.Second)
	for {
		rr = httptest.NewRecorder()
		h.PrepareState(rr, httptest.NewRequest("GET", "/managed/prepare?session=sess&epoch=1&entry=e1", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("prepare state status=%d body=%s", rr.Code, rr.Body.String())
		}
		state = nil
		if err := json.Unmarshal(rr.Body.Bytes(), &state); err != nil {
			t.Fatal(err)
		}
		if state["state"] != string(managed.StatePreparing) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("prepare did not finish: %+v", state)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if state["state"] != string(managed.StateReady) {
		t.Fatalf("prepare state = %+v", state)
	}
	mediaURL, _ := state["media_url"].(string)
	if mediaURL == "" {
		t.Fatalf("ready without media_url: %+v", state)
	}
	if d, _ := state["duration_s"].(float64); d <= 0 {
		t.Fatalf("duration_s = %v", state["duration_s"])
	}

	// 票据链播放本地 mp3：字节与原文件一致（不转码不修改）。
	req := httptest.NewRequest("GET", mediaURL, nil)
	rr = httptest.NewRecorder()
	h.MediaHandler(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("media status=%d body=%s", rr.Code, rr.Body.String())
	}
	if string(rr.Body.Bytes()) != string(before) {
		t.Fatal("media bytes differ from local source")
	}
	after, _ := os.ReadFile(src)
	if string(after) != string(before) {
		t.Fatal("source file modified during local playback")
	}

	// 撤票（stop 命令）后票据立即失效。
	cmdBody := `{"session":"sess","epoch":1,"entry":"e1","name":"stop"}`
	rr = httptest.NewRecorder()
	h.Execute(rr, httptest.NewRequest("POST", "/managed/command", strings.NewReader(cmdBody)))
	if rr.Code != http.StatusOK {
		t.Fatalf("stop status=%d body=%s", rr.Code, rr.Body.String())
	}
	rr = httptest.NewRecorder()
	h.MediaHandler(rr, httptest.NewRequest("GET", mediaURL, nil))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("revoked ticket status=%d want 401 body=%s", rr.Code, rr.Body.String())
	}
}

type panicResolver struct{ t *testing.T }

func (p *panicResolver) Resolve(ctx context.Context, req managed.ResolveRequest) (*managed.ResolveResult, error) {
	p.t.Error("local prepare must not call online resolver")
	return nil, fmt.Errorf("unexpected resolve")
}

func copyHandlerAudioFixture(t *testing.T, src, dst string) string {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return dst
}
