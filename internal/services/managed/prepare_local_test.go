package managed

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func copyLocalFixture(t *testing.T, src, dst string) string {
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

func localPrepareDeps(t *testing.T, res *countingResolver, info *LocalTrackInfo) PrepareDeps {
	t.Helper()
	return PrepareDeps{
		Resolver: res,
		Downloader: func(ctx context.Context, result *ResolveResult, destDir string) (string, int64, error) {
			t.Error("local prepare must not call downloader")
			return "", 0, errors.New("unexpected download")
		},
		Transcoder: func(ctx context.Context, input, destDir string) (string, error) {
			t.Error("local prepare must not transcode")
			return "", errors.New("unexpected transcode")
		},
		WorkDir: t.TempDir(),
		LocalTrack: func(ctx context.Context, songID int64) (*LocalTrackInfo, error) {
			if info == nil || info.SongID != songID {
				return nil, errors.New("not found")
			}
			return info, nil
		},
	}
}

func runLocalPrepare(t *testing.T, m *Manager, songID int64) (*PrepareOp, *Ref) {
	t.Helper()
	ref, err := MakeLocalRef(songID)
	if err != nil {
		t.Fatal(err)
	}
	op, err := m.StartPrepare("issuer", OpKey{Session: "s", Epoch: 1, Entry: "e1"}, ref)
	if err != nil {
		t.Fatalf("StartPrepare: %v", err)
	}
	select {
	case <-op.Done:
	case <-time.After(5 * time.Second):
		t.Fatal("local prepare did not finish")
	}
	snap, ok := m.Query("issuer", OpKey{Session: "s", Epoch: 1, Entry: "e1"})
	if !ok {
		t.Fatal("op missing")
	}
	return snap, ref
}

func TestPrepareLocalTrackReadyNoResolveOrDownload(t *testing.T) {
	root := t.TempDir()
	src := copyLocalFixture(t, filepath.Join("testdata", "valid_320k.mp3"),
		filepath.Join(root, "mp3", "Artist", "Album", "01 - Song.mp3"))
	before, _ := os.ReadFile(src)
	beforeInfo, _ := os.Stat(src)
	info := &LocalTrackInfo{SongID: 42, FilePath: src, MusicRoot: root, Tier: "mp3", State: "organized"}
	res := &countingResolver{next: func(req ResolveRequest) (*ResolveResult, error) {
		t.Error("local prepare must not call resolver")
		return nil, errors.New("unexpected resolve")
	}}
	m := NewManager(localPrepareDeps(t, res, info))
	snap, ref := runLocalPrepare(t, m, 42)
	if snap.State != StateReady {
		t.Fatalf("state = %s error=%q", snap.State, snap.Error)
	}
	if snap.DurationSec <= 0 {
		t.Fatalf("duration = %v, want > 0", snap.DurationSec)
	}
	if snap.ValidationLevel != ValidationVerified && snap.ValidationLevel != ValidationDegraded {
		t.Fatalf("validation = %s", snap.ValidationLevel)
	}
	if res.count() != 0 {
		t.Fatalf("resolver calls = %d, want 0", res.count())
	}
	digest, _ := ref.Digest()
	finalPath := filepath.Join(m.deps.WorkDir, digest, "final.mp3")
	got, err := os.ReadFile(finalPath)
	if err != nil {
		t.Fatalf("final representation missing: %v", err)
	}
	if string(got) != string(before) {
		t.Fatal("final representation bytes differ from local source")
	}
	after, _ := os.ReadFile(src)
	afterInfo, _ := os.Stat(src)
	if string(after) != string(before) || !afterInfo.ModTime().Equal(beforeInfo.ModTime()) || afterInfo.Size() != beforeInfo.Size() {
		t.Fatal("original local file was modified")
	}
}

func TestPrepareLocalStagingTrackAccepted(t *testing.T) {
	root := t.TempDir()
	src := copyLocalFixture(t, filepath.Join("testdata", "valid_320k.mp3"),
		filepath.Join(root, "staging", "songloft", "staged.mp3"))
	info := &LocalTrackInfo{SongID: 7, FilePath: src, MusicRoot: root, Tier: "staging", State: "unorganized"}
	m := NewManager(localPrepareDeps(t, &countingResolver{next: func(ResolveRequest) (*ResolveResult, error) {
		t.Error("unexpected resolve")
		return nil, errors.New("no")
	}}, info))
	snap, _ := runLocalPrepare(t, m, 7)
	if snap.State != StateReady {
		t.Fatalf("staging local prepare state=%s err=%q", snap.State, snap.Error)
	}
}

func TestPrepareLocalRejections(t *testing.T) {
	root := t.TempDir()
	valid := copyLocalFixture(t, filepath.Join("testdata", "valid_320k.mp3"), filepath.Join(root, "mp3", "ok.mp3"))
	quarantine := copyLocalFixture(t, filepath.Join("testdata", "valid_320k.mp3"), filepath.Join(root, "staging", "quarantine", "musicdl", "q.mp3"))
	part := copyLocalFixture(t, filepath.Join("testdata", "valid_320k.mp3"), filepath.Join(root, "mp3", "partial.mp3.part"))
	truncated := copyLocalFixture(t, filepath.Join("testdata", "truncated.mp3"), filepath.Join(root, "mp3", "truncated.mp3"))
	lossless := copyLocalFixture(t, filepath.Join("../managed", "testdata", "audio.flac"), filepath.Join(root, "lossless", "song.flac"))

	cases := []struct {
		name    string
		info    *LocalTrackInfo
		wantSub string
	}{
		{"missing file", &LocalTrackInfo{SongID: 1, FilePath: filepath.Join(root, "mp3", "missing.mp3"), MusicRoot: root, Tier: "mp3"}, "missing"},
		{"quarantine path", &LocalTrackInfo{SongID: 2, FilePath: quarantine, MusicRoot: root, Tier: "mp3"}, "quarantine"},
		{"temp file", &LocalTrackInfo{SongID: 3, FilePath: part, MusicRoot: root, Tier: "mp3"}, "temp"},
		{"truncated mp3", &LocalTrackInfo{SongID: 4, FilePath: truncated, MusicRoot: root, Tier: "mp3"}, ""},
		{"lossless tier", &LocalTrackInfo{SongID: 5, FilePath: lossless, MusicRoot: root, Tier: "lossless"}, "lossless"},
		{"lookup error", nil, "not found"},
	}
	_ = valid
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var deps PrepareDeps
			if tc.info == nil {
				deps = localPrepareDeps(t, &countingResolver{next: func(ResolveRequest) (*ResolveResult, error) {
					t.Error("unexpected resolve")
					return nil, errors.New("no")
				}}, nil)
			} else {
				info := *tc.info
				if info.SongID == 0 {
					info.SongID = int64(i + 10)
				}
				deps = localPrepareDeps(t, &countingResolver{next: func(ResolveRequest) (*ResolveResult, error) {
					t.Error("unexpected resolve")
					return nil, errors.New("no")
				}}, &info)
			}
			m := NewManager(deps)
			songID := int64(i + 10)
			if tc.info == nil {
				songID = 99
			} else if tc.info.SongID != 0 {
				songID = tc.info.SongID
			}
			ref, _ := MakeLocalRef(songID)
			op, err := m.StartPrepare("issuer", OpKey{Session: "s", Epoch: 1, Entry: "e"}, ref)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-op.Done:
			case <-time.After(5 * time.Second):
				t.Fatal("timeout")
			}
			snap, _ := m.Query("issuer", OpKey{Session: "s", Epoch: 1, Entry: "e"})
			if snap.State != StateFailed || snap.Error == "" {
				t.Fatalf("state=%s error=%q, want failed with visible reason", snap.State, snap.Error)
			}
			if tc.wantSub != "" && !strings.Contains(strings.ToLower(snap.Error), tc.wantSub) {
				t.Fatalf("error %q does not contain %q", snap.Error, tc.wantSub)
			}
			digest, _ := ref.Digest()
			if _, err := os.Stat(filepath.Join(deps.WorkDir, digest, "final.mp3")); err == nil {
				t.Fatal("failed local prepare must not produce final representation")
			}
		})
	}
}

func TestPrepareLocalEpochCancelAndLateReady(t *testing.T) {
	root := t.TempDir()
	src := copyLocalFixture(t, filepath.Join("testdata", "valid_320k.mp3"),
		filepath.Join(root, "mp3", "slow.mp3"))
	gate := make(chan struct{})
	started := make(chan struct{}, 4)
	info := &LocalTrackInfo{SongID: 5, FilePath: src, MusicRoot: root, Tier: "mp3", State: "organized"}
	deps := localPrepareDeps(t, &countingResolver{next: func(ResolveRequest) (*ResolveResult, error) {
		return nil, errors.New("unexpected resolve")
	}}, info)
	deps.LocalTrack = func(ctx context.Context, songID int64) (*LocalTrackInfo, error) {
		started <- struct{}{}
		select {
		case <-gate:
			return info, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	m := NewManager(deps)
	ref, _ := MakeLocalRef(5)
	oldOp, err := m.StartPrepare("issuer", OpKey{Session: "s", Epoch: 1, Entry: "e"}, ref)
	if err != nil {
		t.Fatal(err)
	}
	<-started
	// 换代：旧代次被取消，迟到 ready 不可投送。
	newOp, err := m.StartPrepare("issuer", OpKey{Session: "s", Epoch: 2, Entry: "e"}, ref)
	if err != nil {
		t.Fatal(err)
	}
	if oldSnap, ok := m.Query("issuer", OpKey{Session: "s", Epoch: 1, Entry: "e"}); ok && oldSnap.State == StateReady {
		t.Fatalf("old epoch must not become ready: %+v", oldSnap)
	}
	close(gate)
	select {
	case <-newOp.Done:
	case <-time.After(5 * time.Second):
		t.Fatal("new epoch did not finish")
	}
	newSnap, _ := m.Query("issuer", OpKey{Session: "s", Epoch: 2, Entry: "e"})
	if newSnap == nil || newSnap.State != StateReady {
		t.Fatalf("new epoch state = %+v", newSnap)
	}
	// 旧 op 的 Done 必须已关闭且不能变 ready。
	select {
	case <-oldOp.Done:
	default:
		t.Fatal("old op Done not closed")
	}
	_ = oldOp
}
