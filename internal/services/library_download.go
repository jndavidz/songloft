package services

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/hanxi/tag"

	"songloft/internal/fileutil"
	"songloft/internal/httputil"
	"songloft/internal/library"
)

// ErrLibraryNoQualified320k 表示四平台都没有合格的真实 320k MP3（业务未命中）。
var ErrLibraryNoQualified320k = errors.New("no qualified 320k mp3 candidate")

// LibraryTrackRef 是点播在线曲的 TrackRef 身份（用于去重与透传给选源服务）。
type LibraryTrackRef struct {
	Source string         `json:"source"`
	ID     string         `json:"id"`
	Extra  map[string]any `json:"extra,omitempty"`
}

// PlayDownloadRequest 是点播旁路触发入库下载的请求。
type PlayDownloadRequest struct {
	SongID     int64
	Title      string
	Artist     string
	Album      string
	Track      string
	Disc       string
	TrackRef   *LibraryTrackRef
	AppContext string
}

// LibraryMetadata 是选源下载所需的曲目元数据。
type LibraryMetadata struct {
	Title       string `json:"title"`
	Artist      string `json:"artist"`
	Album       string `json:"album"`
	AlbumArtist string `json:"album_artist,omitempty"`
	Track       string `json:"track,omitempty"`
	Disc        string `json:"disc,omitempty"`
}

// LibrarySelectionRequest 是四平台选源请求。
type LibrarySelectionRequest struct {
	Title    string
	Artist   string
	Album    string
	Track    string
	Disc     string
	TrackRef *LibraryTrackRef
}

// LibrarySelection 是 kwqq 四平台选源结果（已通过 K-01 元数据筛选的 320k MP3 候选）。
type LibrarySelection struct {
	Platform        string            `json:"platform"`
	Source          string            `json:"source"`
	ID              string            `json:"id"`
	Title           string            `json:"title"`
	Artist          string            `json:"artist"`
	Album           string            `json:"album"`
	AlbumArtist     string            `json:"album_artist"`
	Track           string            `json:"track"`
	Disc            string            `json:"disc"`
	URL             string            `json:"url"`
	Headers         map[string]string `json:"headers"`
	Ext             string            `json:"ext"`
	BitrateKbps     int               `json:"bitrate_kbps"`
	SizeBytes       int64             `json:"size_bytes"`
	DurationS       float64           `json:"duration_s"`
	DeliveryQuality string            `json:"delivery_quality"`
	Content         []byte            `json:"-"`
}

// LibrarySourceSelector 是四平台选源能力的 seam（生产实现为 kwqq-api，测试可 fake）。
type LibrarySourceSelector interface {
	SelectLibrary320k(ctx context.Context, req LibrarySelectionRequest) (*LibrarySelection, error)
}

// KwqqLibrarySelector 调用 kwqq-api 统一四平台选源端点 POST /v1/select320（K-01）。
// 请求固定 {artist,title,return_content:true}：由 kwqq 完成四平台匹配、320k 元数据筛选、
// 下载后逐帧复验并返回已复验字节（content_base64），Songloft 只负责落 staging 与标签/整理。
type KwqqLibrarySelector struct {
	BaseURL    string
	APIKey     string // 可选：musicdl v1 API_KEY（内网可信网段可免）
	HTTPClient *http.Client
	// EndpointPath 默认 /v1/select320；联调期可配置。
	EndpointPath string
}

func (c *KwqqLibrarySelector) SelectLibrary320k(ctx context.Context, req LibrarySelectionRequest) (*LibrarySelection, error) {
	if strings.TrimSpace(req.Title) == "" || strings.TrimSpace(req.Artist) == "" {
		return nil, errors.New("library select: title and artist are required")
	}
	body := map[string]any{
		"artist":         req.Artist,
		"title":          req.Title,
		"return_content": true,
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimSpace(c.EndpointPath)
	if endpoint == "" {
		endpoint = "/v1/select320"
	}
	httpClient := c.HTTPClient
	if httpClient == nil {
		httpClient = httputil.NewClient(60 * time.Second)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(c.BaseURL, "/")+endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(c.APIKey) != "" {
		httpReq.Header.Set("X-API-Key", strings.TrimSpace(c.APIKey))
	}
	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("library select: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 100<<20))
	if err != nil {
		return nil, fmt.Errorf("library select: read body: %w", err)
	}
	var envelope struct {
		Code int             `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("library select: http=%d non-envelope response", resp.StatusCode)
	}
	// K-01 契约：业务未命中为 HTTP 200 + code 404（data.status=miss）；上游故障为 HTTP 502。
	if envelope.Code == http.StatusNotFound || resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%w: %s", ErrLibraryNoQualified320k, envelope.Msg)
	}
	if resp.StatusCode != http.StatusOK || envelope.Code != http.StatusOK {
		return nil, fmt.Errorf("library select: http=%d code=%d msg=%s", resp.StatusCode, envelope.Code, envelope.Msg)
	}
	var data struct {
		Status   string `json:"status"`
		Platform string `json:"platform"`
		TrackRef struct {
			Source string         `json:"source"`
			ID     string         `json:"id"`
			Extra  map[string]any `json:"extra"`
		} `json:"track_ref"`
		Download struct {
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"download"`
		Quality struct {
			Ext          string  `json:"ext"`
			BitrateKbps  int     `json:"bitrate_kbps"`
			SampleRateHz int     `json:"sample_rate_hz"`
			DurationS    float64 `json:"duration_s"`
			SizeBytes    int64   `json:"size_bytes"`
		} `json:"quality"`
		Name          string `json:"name"`
		Singer        string `json:"singer"`
		Album         string `json:"album"`
		Verified      bool   `json:"verified"`
		ContentBase64 string `json:"content_base64"`
		Attempts      []any  `json:"attempts"`
	}
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		return nil, fmt.Errorf("library select: decode data: %w", err)
	}
	if data.Status != "" && data.Status != "selected" {
		if data.Status == "miss" {
			return nil, fmt.Errorf("%w: %s", ErrLibraryNoQualified320k, envelope.Msg)
		}
		return nil, fmt.Errorf("library select: status %q", data.Status)
	}
	sel := &LibrarySelection{
		Platform:    data.Platform,
		Source:      data.TrackRef.Source,
		ID:          data.TrackRef.ID,
		Title:       data.Name,
		Artist:      data.Singer,
		Album:       data.Album,
		URL:         data.Download.URL,
		Headers:     data.Download.Headers,
		Ext:         data.Quality.Ext,
		BitrateKbps: data.Quality.BitrateKbps,
		SizeBytes:   data.Quality.SizeBytes,
		DurationS:   data.Quality.DurationS,
	}
	if sel.Platform == "" {
		sel.Platform = sel.Source
	}
	if sel.Source == "" {
		sel.Source = sel.Platform
	}
	if sel.Ext == "" {
		sel.Ext = "mp3"
	}
	sel.DeliveryQuality = fmt.Sprintf("%dkbps", sel.BitrateKbps)
	if strings.TrimSpace(data.ContentBase64) != "" {
		content, derr := base64.StdEncoding.DecodeString(data.ContentBase64)
		if derr != nil {
			return nil, fmt.Errorf("library select: decode content_base64: %w", derr)
		}
		sel.Content = content
	}
	if len(sel.Content) == 0 && strings.TrimSpace(sel.URL) == "" {
		return nil, fmt.Errorf("library select: empty media url/content")
	}
	return sel, nil
}

// 点播触发入库下载任务状态。
const (
	LibraryDownloadQueued          = "queued"
	LibraryDownloadDownloading     = "downloading"
	LibraryDownloadDone            = "done"
	LibraryDownloadFailed          = "failed"
	LibraryDownloadSkippedExisting = "skipped_existing"
)

// LibraryDownloadTask 是可观测的点播下载任务记录。
type LibraryDownloadTask struct {
	Key       string           `json:"key"`
	SongID    int64            `json:"song_id,omitempty"`
	TrackRef  *LibraryTrackRef `json:"track_ref,omitempty"`
	Title     string           `json:"title,omitempty"`
	Artist    string           `json:"artist,omitempty"`
	State     string           `json:"state"`
	Error     string           `json:"error,omitempty"`
	Path      string           `json:"path,omitempty"`
	Platform  string           `json:"platform,omitempty"`
	CreatedAt time.Time        `json:"created_at"`
	UpdatedAt time.Time        `json:"updated_at"`
}

// LibraryDownloadService 负责在线曲点播时的旁路异步入库下载（不阻塞起播）。
type LibraryDownloadService struct {
	rootFunc func() string
	selector LibrarySourceSelector
	notifier DownloadCompletionNotifier

	existingCheck func(ctx context.Context, artist, title string) (bool, error)
	metaLookup    func(ctx context.Context, source, id string) (*LibraryMetadata, error)
	// FetchAudio 可替换音频拉取/落盘实现（测试 seam）；nil 使用默认下载+校验。
	FetchAudio func(ctx context.Context, sel *LibrarySelection, destDir string) (string, error)
	// HostChecker 默认封禁私网/回环；测试可替换。
	HostChecker func(host string) error
	// VerifyDownload 默认对下载文件做真实 320k MP3 校验；测试可替换。
	VerifyDownload func(path string) error

	mu    sync.Mutex
	tasks map[string]*LibraryDownloadTask
	wg    sync.WaitGroup
}

func NewLibraryDownloadService(rootFunc func() string, selector LibrarySourceSelector, notifier DownloadCompletionNotifier) *LibraryDownloadService {
	if rootFunc == nil {
		rootFunc = func() string { return "" }
	}
	return &LibraryDownloadService{
		rootFunc: rootFunc,
		selector: selector,
		notifier: notifier,
		tasks:    map[string]*LibraryDownloadTask{},
		HostChecker: func(host string) error {
			if IsHostnameAllowed(host) {
				return nil
			}
			return fmt.Errorf("host %q refused by private-network policy", host)
		},
	}
}

// SetExistingChecker 注入“本地/staging 同曲已存在”检查。
func (s *LibraryDownloadService) SetExistingChecker(fn func(ctx context.Context, artist, title string) (bool, error)) {
	s.existingCheck = fn
}

// SetMetadataLookup 注入按 TrackRef 查曲目元数据（托管 prepare 请求缺 title/artist 时使用）。
func (s *LibraryDownloadService) SetMetadataLookup(fn func(ctx context.Context, source, id string) (*LibraryMetadata, error)) {
	s.metaLookup = fn
}

// TriggerPlay 异步旁路触发一次入库下载，立即返回（不阻塞起播）。
// 同一 TrackRef 重复点播去重：已存在任务（queued/downloading/done/failed/skipped）不再重复下载。
func (s *LibraryDownloadService) TriggerPlay(req PlayDownloadRequest) {
	if s == nil || s.selector == nil {
		return
	}
	key := playDownloadKey(req)
	if key == "" {
		return
	}
	s.mu.Lock()
	if _, exists := s.tasks[key]; exists {
		s.mu.Unlock()
		return
	}
	task := &LibraryDownloadTask{
		Key: key, SongID: req.SongID, TrackRef: req.TrackRef,
		Title: req.Title, Artist: req.Artist,
		State: LibraryDownloadQueued, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	s.tasks[key] = task
	s.mu.Unlock()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.runPlayDownload(key, req)
	}()
}

func playDownloadKey(req PlayDownloadRequest) string {
	if req.TrackRef != nil && strings.TrimSpace(req.TrackRef.Source) != "" && strings.TrimSpace(req.TrackRef.ID) != "" {
		extra := ""
		if len(req.TrackRef.Extra) > 0 {
			if b, err := json.Marshal(req.TrackRef.Extra); err == nil {
				extra = string(b)
			}
		}
		return "ref:" + req.TrackRef.Source + ":" + req.TrackRef.ID + ":" + extra
	}
	if req.SongID > 0 {
		return fmt.Sprintf("song:%d", req.SongID)
	}
	if a, t := library.NormalizeText(req.Artist), library.NormalizeText(req.Title); a != "" && t != "" {
		return "track:" + a + "|" + t
	}
	return ""
}

func (s *LibraryDownloadService) updateTask(key string, fn func(*LibraryDownloadTask)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if task, ok := s.tasks[key]; ok {
		fn(task)
		task.UpdatedAt = time.Now().UTC()
	}
}

func (s *LibraryDownloadService) runPlayDownload(key string, req PlayDownloadRequest) {
	s.updateTask(key, func(t *LibraryDownloadTask) { t.State = LibraryDownloadDownloading })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	if strings.TrimSpace(req.Title) == "" || strings.TrimSpace(req.Artist) == "" {
		if req.TrackRef != nil && s.metaLookup != nil {
			meta, err := s.metaLookup(ctx, req.TrackRef.Source, req.TrackRef.ID)
			if err == nil && meta != nil {
				if req.Title == "" {
					req.Title = meta.Title
				}
				if req.Artist == "" {
					req.Artist = meta.Artist
				}
				if req.Album == "" {
					req.Album = meta.Album
				}
				if req.Track == "" {
					req.Track = meta.Track
				}
				if req.Disc == "" {
					req.Disc = meta.Disc
				}
			}
		}
	}
	if strings.TrimSpace(req.Title) == "" || strings.TrimSpace(req.Artist) == "" {
		s.updateTask(key, func(t *LibraryDownloadTask) {
			t.State = LibraryDownloadFailed
			t.Error = "missing title/artist for library download"
		})
		return
	}

	if s.existingCheck != nil {
		exists, err := s.existingCheck(ctx, req.Artist, req.Title)
		if err == nil && exists {
			s.updateTask(key, func(t *LibraryDownloadTask) { t.State = LibraryDownloadSkippedExisting })
			return
		}
	}

	sel, err := s.selector.SelectLibrary320k(ctx, LibrarySelectionRequest{
		Title: req.Title, Artist: req.Artist, Album: req.Album,
		Track: req.Track, Disc: req.Disc, TrackRef: req.TrackRef,
	})
	if err != nil {
		s.failTask(key, err)
		return
	}
	if sel == nil || (len(sel.Content) == 0 && strings.TrimSpace(sel.URL) == "") {
		s.failTask(key, errors.New("selector returned empty media result"))
		return
	}
	if sel.Ext != "" && !strings.EqualFold(strings.TrimPrefix(sel.Ext, "."), "mp3") {
		s.failTask(key, fmt.Errorf("%w: selected ext %q", ErrLibraryNoQualified320k, sel.Ext))
		return
	}
	if sel.Title == "" {
		sel.Title = req.Title
	}
	if sel.Artist == "" {
		sel.Artist = req.Artist
	}
	if sel.Album == "" {
		sel.Album = req.Album
	}
	if sel.Track == "" {
		sel.Track = req.Track
	}
	// K-01 选源响应不返回轨号/碟号；缺失时用确定性兜底轨号 1，避免整理器按缺必填标签隔离。
	if strings.TrimSpace(sel.Track) == "" {
		sel.Track = "1"
	}
	if sel.Disc == "" {
		sel.Disc = req.Disc
	}
	if sel.Platform == "" {
		sel.Platform = "unknown"
	}

	root := filepath.Clean(strings.TrimSpace(s.rootFunc()))
	if root == "" || root == "." {
		s.failTask(key, errors.New("music path not configured"))
		return
	}
	stagingDir := filepath.Join(root, library.DirStaging, "songloft")
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		s.failTask(key, err)
		return
	}
	tmpDir, err := os.MkdirTemp(stagingDir, ".library-dl-*")
	if err != nil {
		s.failTask(key, err)
		return
	}
	defer os.RemoveAll(tmpDir)

	downloadPath, err := s.fetchAudio(ctx, sel, tmpDir)
	if err != nil {
		s.failTask(key, err)
		return
	}
	verify := s.VerifyDownload
	if verify == nil {
		verify = verifyStrict320k
	}
	if err := verify(downloadPath); err != nil {
		s.failTask(key, err)
		return
	}
	if err := tag.WriteTag(downloadPath, tag.WriteOptions{
		Incremental: true,
		Title:       sel.Title,
		Artist:      sel.Artist,
		Album:       sel.Album,
		AlbumArtist: sel.AlbumArtist,
		Track:       sel.Track,
		Disc:        sel.Disc,
	}); err != nil {
		s.failTask(key, fmt.Errorf("write basic tags: %w", err))
		return
	}
	published, err := publishStagingFile(downloadPath, stagingDir, stagingFileName(sel.Artist, sel.Title, sel.Album, sel.Platform))
	if err != nil {
		s.failTask(key, err)
		return
	}
	if err := library.WriteSourceMetadata(published, library.SourceMetadata{
		Title:       sel.Title,
		Artist:      sel.Artist,
		Album:       sel.Album,
		AlbumArtist: sel.AlbumArtist,
		Track:       sel.Track,
		Disc:        sel.Disc,
		Platform:    sel.Platform,
		Source:      "songloft",
	}); err != nil {
		_ = os.Remove(published)
		s.failTask(key, fmt.Errorf("write source metadata: %w", err))
		return
	}
	if s.notifier != nil {
		s.notifier.NotifyDownloadComplete(published)
	}
	s.updateTask(key, func(t *LibraryDownloadTask) {
		t.State = LibraryDownloadDone
		t.Path = published
		t.Platform = sel.Platform
		t.Title, t.Artist = sel.Title, sel.Artist
	})
	slog.Info("library: 点播触发入库下载完成", "key", key, "path", published, "platform", sel.Platform)
}

func (s *LibraryDownloadService) failTask(key string, err error) {
	s.updateTask(key, func(t *LibraryDownloadTask) {
		t.State = LibraryDownloadFailed
		t.Error = err.Error()
	})
	slog.Warn("library: 点播触发入库下载失败（不影响播放）", "key", key, "error", err)
}

func (s *LibraryDownloadService) fetchAudio(ctx context.Context, sel *LibrarySelection, destDir string) (string, error) {
	if s.FetchAudio != nil {
		return s.FetchAudio(ctx, sel, destDir)
	}
	if sel == nil {
		return "", errors.New("download: empty selection")
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", err
	}
	if len(sel.Content) > 0 {
		dstPath := filepath.Join(destDir, "source.mp3")
		if err := os.WriteFile(dstPath, sel.Content, 0o644); err != nil {
			return "", err
		}
		return dstPath, nil
	}
	if strings.TrimSpace(sel.URL) == "" {
		return "", errors.New("download: empty media url")
	}
	client := httputil.NewDownloadClient()
	follower := *client
	follower.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	client = &follower
	headers := make(map[string]string, len(sel.Headers))
	for k, v := range sel.Headers {
		headers[k] = v
	}
	current := sel.URL
	const maxBytes = 256 << 20
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	for hop := 0; hop <= 5; hop++ {
		u, err := url.Parse(current)
		if err != nil {
			return "", fmt.Errorf("download: bad url: %w", err)
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return "", fmt.Errorf("download: refused scheme %q", u.Scheme)
		}
		if s.HostChecker != nil {
			if err := s.HostChecker(u.Hostname()); err != nil {
				return "", fmt.Errorf("download: host refused: %w", err)
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, current, nil)
		if err != nil {
			return "", err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			return "", fmt.Errorf("download: %w", err)
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			loc := resp.Header.Get("Location")
			resp.Body.Close()
			if loc == "" {
				return "", fmt.Errorf("download: %d redirect without Location", resp.StatusCode)
			}
			next, err := u.Parse(loc)
			if err != nil {
				return "", fmt.Errorf("download: bad redirect target: %w", err)
			}
			if next.Host != u.Host {
				headers = nil
			}
			current = next.String()
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			return "", fmt.Errorf("download: http %d", resp.StatusCode)
		}
		if sel.SizeBytes > 0 && resp.ContentLength >= 0 && resp.ContentLength != sel.SizeBytes {
			resp.Body.Close()
			return "", fmt.Errorf("download: declared size %d != content-length %d", sel.SizeBytes, resp.ContentLength)
		}
		dstPath := filepath.Join(destDir, "source.mp3")
		dst, err := os.Create(dstPath)
		if err != nil {
			resp.Body.Close()
			return "", err
		}
		n, copyErr := io.Copy(dst, io.LimitReader(resp.Body, maxBytes+1))
		closeErr := dst.Close()
		resp.Body.Close()
		if copyErr != nil {
			os.Remove(dstPath)
			return "", fmt.Errorf("download: %w", copyErr)
		}
		if closeErr != nil {
			os.Remove(dstPath)
			return "", closeErr
		}
		if n > maxBytes {
			os.Remove(dstPath)
			return "", fmt.Errorf("download: exceeded byte cap %d", maxBytes)
		}
		if sel.SizeBytes > 0 && n != sel.SizeBytes {
			os.Remove(dstPath)
			return "", fmt.Errorf("download: size mismatch declared=%d actual=%d", sel.SizeBytes, n)
		}
		return dstPath, nil
	}
	return "", errors.New("download: too many redirects")
}

func verifyStrict320k(path string) error {
	probe, err := library.ProbeAudioFile(path)
	if err != nil {
		return fmt.Errorf("verify downloaded mp3: %w", err)
	}
	if !probe.IsTrue320K() {
		return fmt.Errorf("%w: downloaded mp3 frames %d-%dkbps avg %dkbps",
			ErrLibraryNoQualified320k, probe.FrameMinKbps, probe.FrameMaxKbps, probe.AvgKbps)
	}
	return nil
}

func stagingFileName(artist, title, album, platform string) string {
	part := func(v, fallback string) string {
		if out := library.SanitizeComponent(v); out != "" {
			return out
		}
		return fallback
	}
	return part(artist, "Unknown Artist") + " - " + part(title, "Unknown") + " - " +
		part(album, "Unknown Album") + " - " + part(platform, "unknown") + ".mp3"
}

func publishStagingFile(src, stagingDir, baseName string) (string, error) {
	ext := filepath.Ext(baseName)
	stem := strings.TrimSuffix(baseName, ext)
	for n := 1; n < 10000; n++ {
		name := baseName
		if n > 1 {
			name = fmt.Sprintf("%s (%d)%s", stem, n, ext)
		}
		target := filepath.Join(stagingDir, name)
		err := fileutil.LinkOrCopyExclusive(src, target)
		if err == nil {
			_ = os.Remove(src)
			return target, nil
		}
		if errors.Is(err, os.ErrExist) {
			continue
		}
		return "", err
	}
	return "", errors.New("too many staging file collisions")
}

// WaitIdle 等待所有在途点播下载任务结束（测试/优雅关闭使用）。
func (s *LibraryDownloadService) WaitIdle(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Tasks 返回当前全部点播下载任务快照（可观测/测试）。
func (s *LibraryDownloadService) Tasks() []LibraryDownloadTask {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]LibraryDownloadTask, 0, len(s.tasks))
	for _, t := range s.tasks {
		out = append(out, *t)
	}
	return out
}
