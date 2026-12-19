package services

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"songloft/internal/library"
	"songloft/internal/models"
)

// DownloadCompletionNotifier 由下载完成事件入口调用，统一进入幂等整理器。
type DownloadCompletionNotifier interface {
	NotifyDownloadComplete(filePath string)
}

// OrganizerEvent 是整理器最近一次处理的可观测记录（内存环形缓冲 + 日志）。
type OrganizerEvent struct {
	At        time.Time `json:"at"`
	File      string    `json:"file"`
	Event     string    `json:"event"` // notify / patrol / manual / ingest
	Status    string    `json:"status"`
	FinalPath string    `json:"final_path,omitempty"`
	Error     string    `json:"error,omitempty"`
	Attempts  int       `json:"attempts,omitempty"`
}

// LibraryOrganizerStatus 是整理器运行状态快照。
type LibraryOrganizerStatus struct {
	Running      bool             `json:"running"`
	PatrolPeriod string           `json:"patrol_period"`
	LastPatrolAt *time.Time       `json:"last_patrol_at,omitempty"`
	Counters     map[string]int64 `json:"counters"`
	Recent       []OrganizerEvent `json:"recent"`
}

// LibraryService 是统一音乐库的服务端协调层：下载完成事件/定时巡检/手动触发
// 统一调用同一幂等整理器，并在 promote/事件后同步 Songloft 曲库索引。
type LibraryService struct {
	rootFunc      func() string
	songService   *SongService
	configService *ConfigService

	orgMu sync.Mutex
	root  string
	org   *library.Organizer

	mu         sync.Mutex
	queued     map[string]bool
	counters   map[string]int64
	recent     []OrganizerEvent
	lastPatrol *time.Time
	patrolStop context.CancelFunc
	patrolDone chan struct{}
	patrolPer  time.Duration
	wg         sync.WaitGroup
}

// DefaultOutboxPollInterval 是 musicdl 文件 outbox 的事件轮询周期（事件通道，快于低频巡检）。
const DefaultOutboxPollInterval = 5 * time.Second

// NewLibraryService 创建统一音乐库服务。rootFunc 返回当前 music_path。
func NewLibraryService(rootFunc func() string, songService *SongService, configService *ConfigService) *LibraryService {
	if rootFunc == nil {
		rootFunc = func() string { return "" }
	}
	return &LibraryService{
		rootFunc:      rootFunc,
		songService:   songService,
		configService: configService,
		queued:        map[string]bool{},
		counters:      map[string]int64{},
		patrolPer:     5 * time.Minute,
	}
}

// SetSongService 注入曲库服务（promote 后更新索引/LocalSearch 使用）。
func (s *LibraryService) SetSongService(songService *SongService) { s.songService = songService }

// SetPatrolPeriod 设置定时巡检周期（默认 5 分钟；最小 10 秒）。
func (s *LibraryService) SetPatrolPeriod(d time.Duration) {
	if d <= 0 {
		d = 5 * time.Minute
	}
	if d < 10*time.Second {
		d = 10 * time.Second
	}
	s.mu.Lock()
	s.patrolPer = d
	s.mu.Unlock()
}

func (s *LibraryService) musicRoot() string {
	root := filepath.Clean(strings.TrimSpace(s.rootFunc()))
	if root == "" || root == "." {
		return ""
	}
	return root
}

func (s *LibraryService) organizer() (*library.Organizer, string) {
	root := s.musicRoot()
	if root == "" {
		return nil, ""
	}
	s.orgMu.Lock()
	defer s.orgMu.Unlock()
	if s.org == nil || s.root != root {
		s.root = root
		s.org = library.NewOrganizer(root)
	}
	return s.org, root
}

// NotifyDownloadComplete 异步入队一次下载完成事件（不阻塞调用方；同路径合并去重）。
func (s *LibraryService) NotifyDownloadComplete(filePath string) {
	clean, err := filepath.Abs(filePath)
	if err != nil {
		clean = filepath.Clean(filePath)
	}
	s.mu.Lock()
	if s.queued[clean] {
		s.mu.Unlock()
		return
	}
	s.queued[clean] = true
	s.mu.Unlock()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.queued, clean)
			s.mu.Unlock()
		}()
		s.processPathWithRetry(context.Background(), clean, "notify")
	}()
}

// WaitIdle 等待所有已入队的异步整理事件处理完成（测试与优雅关闭使用）。
func (s *LibraryService) WaitIdle(ctx context.Context) error {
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

// ProcessFileSync 同步处理单个 staging 文件（供 ingest 回调与手动入口使用）。
// 返回 error 仅表示暂态失败（调用方可重试）；门禁隔离/冲突属于已处理结果。
func (s *LibraryService) ProcessFileSync(ctx context.Context, filePath string) (library.FileResult, error) {
	org, root := s.organizer()
	if org == nil {
		return library.FileResult{File: filePath, Status: library.ResultIgnored}, errors.New("music path not configured")
	}
	info, ok := library.Classify(root, filePath)
	if !ok || info.Class != library.ClassStaging || !library.IsSourceName(info.Source) {
		return library.FileResult{File: filePath, Status: library.ResultIgnored}, nil
	}
	res := org.ProcessFile(ctx, info.Source, filePath)
	s.recordEvent(filePath, "manual", res, 1)
	s.afterProcess(root, res)
	if res.Status == library.ResultError {
		return res, errors.New(res.Error)
	}
	return res, nil
}

// processPathWithRetry 对事件触发的文件做有界重试（最多 3 次），仅暂态 IO 错误重试。
func (s *LibraryService) processPathWithRetry(ctx context.Context, filePath, event string) {
	org, root := s.organizer()
	if org == nil {
		return
	}
	if _, err := os.Stat(filePath); err != nil {
		return // 文件已被处理/移除：重复通知直接忽略
	}
	info, ok := library.Classify(root, filePath)
	if !ok || info.Class != library.ClassStaging || !library.IsSourceName(info.Source) {
		return
	}
	const maxAttempts = 3
	var res library.FileResult
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		res = org.ProcessFile(ctx, info.Source, filePath)
		if res.Status != library.ResultError {
			s.recordEvent(filePath, event, res, attempt)
			s.afterProcess(root, res)
			return
		}
		if attempt < maxAttempts {
			select {
			case <-ctx.Done():
			case <-time.After(time.Duration(attempt) * 100 * time.Millisecond):
			}
		}
	}
	s.recordEvent(filePath, event, res, maxAttempts)
	slog.Warn("library: 整理失败（已重试上限）", "file", filePath, "error", res.Error)
}

// ConsumeOutboxOnce 读取各 staging 来源目录下 .outbox/completed-*.json（musicdl K-02
// 完成事件通道），逐条触发同一幂等整理器并消费事件文件；暂态失败保留事件待下次重试。
func (s *LibraryService) ConsumeOutboxOnce(ctx context.Context) []library.FileResult {
	org, root := s.organizer()
	if org == nil {
		return nil
	}
	var results []library.FileResult
	for _, source := range library.SourceNames {
		outboxDir := filepath.Join(org.SourceDir(source), ".outbox")
		entries, err := os.ReadDir(outboxDir)
		if err != nil {
			continue
		}
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			names = append(names, entry.Name())
		}
		sort.Strings(names)
		for _, name := range names {
			if err := ctx.Err(); err != nil {
				return results
			}
			eventPath := filepath.Join(outboxDir, name)
			data, err := os.ReadFile(eventPath)
			if err != nil {
				continue
			}
			var notice struct {
				ID     string `json:"id"`
				Path   string `json:"path"`
				Notify string `json:"notify"`
				Ingest bool   `json:"ingest"`
			}
			if err := json.Unmarshal(data, &notice); err != nil {
				slog.Warn("library: outbox 事件解析失败，跳过", "file", eventPath, "error", err)
				continue
			}
			if notice.Path == "" {
				_ = os.Remove(eventPath)
				continue
			}
			abs, err := filepath.Abs(notice.Path)
			if err != nil {
				abs = filepath.Clean(notice.Path)
			}
			if _, ok := library.Classify(root, abs); !ok {
				_ = os.Remove(eventPath)
				continue
			}
			if _, err := os.Stat(abs); os.IsNotExist(err) {
				_ = os.Remove(eventPath) // 文件已被处理/移走：事件消费完成
				continue
			}
			info, ok := library.Classify(root, abs)
			if !ok || info.Class != library.ClassStaging || !library.IsSourceName(info.Source) {
				_ = os.Remove(eventPath)
				continue
			}
			res := org.ProcessFile(ctx, info.Source, abs)
			results = append(results, res)
			s.recordEvent(abs, "outbox", res, 1)
			s.afterProcess(root, res)
			if res.Status != library.ResultError {
				_ = os.Remove(eventPath)
			}
		}
	}
	return results
}

// PatrolOnce 扫描全部 staging 来源目录，拣起漏事件的已完成文件。
func (s *LibraryService) PatrolOnce(ctx context.Context) ([]library.FileResult, error) {
	org, root := s.organizer()
	if org == nil {
		return nil, errors.New("music path not configured")
	}
	results, err := org.ProcessAll(ctx)
	for _, res := range results {
		s.recordEvent(res.File, "patrol", res, 1)
		s.afterProcess(root, res)
	}
	now := time.Now().UTC()
	s.mu.Lock()
	s.lastPatrol = &now
	s.mu.Unlock()
	return results, err
}

// afterProcess 在文件进入待入库区后触发待入库目录的定向扫描，使 staging mp3 立即进入检索索引。
func (s *LibraryService) afterProcess(root string, res library.FileResult) {
	if res.Status != library.ResultPending || res.PendingPath == "" || s.songService == nil {
		return
	}
	if !library.IsIndexablePath(root, filepath.Join(root, filepath.FromSlash(res.PendingPath))) {
		return
	}
	go func() {
		dir := filepath.Dir(filepath.Join(root, filepath.FromSlash(res.PendingPath)))
		if err := s.songService.ScanAndImportWithMetadataReset(false, []string{dir}, false); err != nil {
			slog.Debug("library: 待入库索引扫描跳过", "error", err)
		}
	}()
}

// StartPatrol 启动低频定时巡检（应用启动时调用；Stop 优雅停止）。
func (s *LibraryService) StartPatrol(ctx context.Context) {
	s.mu.Lock()
	if s.patrolStop != nil {
		s.mu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	period := s.patrolPer
	s.patrolStop = cancel
	s.patrolDone = done
	s.mu.Unlock()

	go func() {
		defer close(done)
		// 启动后先消费 outbox 并巡检一次，拣起离线期间遗漏的文件。
		s.ConsumeOutboxOnce(runCtx)
		if _, err := s.PatrolOnce(runCtx); err != nil && runCtx.Err() == nil {
			slog.Warn("library: 启动巡检失败", "error", err)
		}
		ticker := time.NewTicker(period)
		defer ticker.Stop()
		outboxTicker := time.NewTicker(DefaultOutboxPollInterval)
		defer outboxTicker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-outboxTicker.C:
				s.ConsumeOutboxOnce(runCtx)
			case <-ticker.C:
				// 先消费 outbox 事件，再全量巡检兜底。
				s.ConsumeOutboxOnce(runCtx)
				if _, err := s.PatrolOnce(runCtx); err != nil && runCtx.Err() == nil {
					slog.Warn("library: 定时巡检失败", "error", err)
				}
			}
		}
	}()
}

// Stop 停止定时巡检（应用关闭时调用）。
func (s *LibraryService) Stop() {
	s.mu.Lock()
	cancel := s.patrolStop
	done := s.patrolDone
	s.patrolStop, s.patrolDone = nil, nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
		if done != nil {
			<-done
		}
	}
}

func (s *LibraryService) recordEvent(file, event string, res library.FileResult, attempts int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.counters[res.Status]++
	if event == "patrol" {
		s.counters["patrol_files"]++
	}
	ev := OrganizerEvent{
		At: time.Now().UTC(), File: file, Event: event, Status: res.Status,
		FinalPath: res.FinalPath, Error: res.Error, Attempts: attempts,
	}
	s.recent = append(s.recent, ev)
	if len(s.recent) > 100 {
		s.recent = s.recent[len(s.recent)-100:]
	}
}

// Status 返回整理器运行状态与最近事件（可观测面）。
func (s *LibraryService) Status() LibraryOrganizerStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	counters := make(map[string]int64, len(s.counters))
	for k, v := range s.counters {
		counters[k] = v
	}
	recent := append([]OrganizerEvent(nil), s.recent...)
	st := LibraryOrganizerStatus{
		Running:      s.patrolStop != nil,
		PatrolPeriod: s.patrolPer.String(),
		LastPatrolAt: s.lastPatrol,
		Counters:     counters,
		Recent:       recent,
	}
	return st
}

// ListPending 返回待入库清单（实时复验，不移动文件）。
func (s *LibraryService) ListPending(ctx context.Context) ([]library.PendingItem, error) {
	org, _ := s.organizer()
	if org == nil {
		return nil, errors.New("music path not configured")
	}
	return org.ListPending(ctx)
}

// Promote 人工确认入库；通过后更新曲库索引。
func (s *LibraryService) Promote(ctx context.Context, ids []string) []library.PromoteResult {
	org, _ := s.organizer()
	if org == nil {
		results := make([]library.PromoteResult, 0, len(ids))
		for _, id := range ids {
			results = append(results, library.PromoteResult{ID: id, Status: library.PromoteError, Error: "music path not configured"})
		}
		return results
	}
	hooks := library.PromoteHooks{AfterMove: s.afterPromoteMove}
	results := org.Promote(ctx, ids, hooks)
	for _, res := range results {
		s.recordEvent(res.FinalPath, "promote", library.FileResult{Status: res.Status, FinalPath: res.FinalPath, Error: res.Error}, 1)
	}
	return results
}

func (s *LibraryService) afterPromoteMove(ctx context.Context, rec *library.ComplianceRecord, oldPendingAbs, finalAbs string, deduped bool) error {
	if s.songService == nil {
		return nil
	}
	return s.songService.UpsertPromotedLocalSong(ctx, oldPendingAbs, finalAbs, rec)
}

// UpsertPromotedLocalSong 把 promote 后的本地曲目同步到 songs 索引（可见 local，状态 organized）。
func (s *SongService) UpsertPromotedLocalSong(ctx context.Context, oldPendingAbs, finalAbs string, rec *library.ComplianceRecord) error {
	if rec == nil {
		return errors.New("nil compliance record")
	}
	songs, err := s.songs.ListLocalSongsForSearch(ctx)
	if err != nil {
		return err
	}
	var oldSong, finalSong *models.Song
	for _, song := range songs {
		if filepath.Clean(song.FilePath) == filepath.Clean(oldPendingAbs) {
			oldSong = song
		}
		if filepath.Clean(song.FilePath) == filepath.Clean(finalAbs) {
			finalSong = song
		}
	}
	if oldSong != nil && finalSong != nil && oldSong.ID != finalSong.ID {
		if _, err := s.songs.BatchDelete(ctx, []int64{oldSong.ID}); err != nil {
			return err
		}
		oldSong = nil
	}
	apply := func(song *models.Song) {
		song.Type = models.TypeLocal
		song.FilePath = finalAbs
		song.Title = rec.Tags.Title
		song.Artist = rec.Tags.Artist
		song.Album = rec.Tags.Album
		song.Track = rec.Tags.Track
		song.Disc = rec.Tags.Disc
		song.Format = rec.Format
		song.BitRate = rec.BitRateKbps
		song.Duration = rec.DurationSec
		song.FileSize = rec.FileSize
		song.LibraryTier = rec.Tier
		song.LibraryState = library.StateOrganized
		if info, err := os.Stat(finalAbs); err == nil {
			mt := info.ModTime()
			song.FileModifiedAt = &mt
		}
	}
	if oldSong != nil {
		apply(oldSong)
		return s.songs.Update(ctx, oldSong)
	}
	if finalSong != nil {
		apply(finalSong)
		return s.songs.Update(ctx, finalSong)
	}
	song := &models.Song{Type: models.TypeLocal}
	apply(song)
	return s.songs.Create(ctx, song)
}

// LocalSearchParams 是本地检索契约的查询条件（供 bridge 复用）。
type LocalSearchParams struct {
	Artist  string // 规范化后与 artist 字段精确匹配
	Title   string // 规范化后与 title 字段精确匹配
	Keyword string // 规范化后子串匹配 title/artist/album
	Tier    string // 可选：lossless/mp3/staging
	State   string // 可选：organized/unorganized
	Limit   int
}

// LocalTrackRef 是本地曲目的统一身份（kind=local + song_id）。
type LocalTrackRef struct {
	Kind   string `json:"kind"`
	Source string `json:"source"`
	ID     string `json:"id"`
	SongID int64  `json:"song_id"`
}

// LocalSearchItem 是本地检索契约返回项。
type LocalSearchItem struct {
	SongID   int64         `json:"song_id"`
	Kind     string        `json:"kind"`
	Tier     string        `json:"tier"`
	State    string        `json:"state"`
	Title    string        `json:"title"`
	Artist   string        `json:"artist"`
	Album    string        `json:"album"`
	Duration float64       `json:"duration"`
	FilePath string        `json:"file_path"`
	Format   string        `json:"format"`
	BitRate  int           `json:"bit_rate"`
	Track    string        `json:"track,omitempty"`
	Disc     string        `json:"disc,omitempty"`
	Ref      LocalTrackRef `json:"ref"`
}

// LocalSearchResult 是本地检索契约响应。
type LocalSearchResult struct {
	Items []LocalSearchItem `json:"items"`
	Total int               `json:"total"`
}

// LocalSearch 查询本地 mp3 检索域（mp3/ 正式库 + lossless/ + staging 未整理 mp3），
// 默认返回所有状态；调用方按点播意图传入 artist/title 做精确匹配。
func (s *LibraryService) LocalSearch(ctx context.Context, params LocalSearchParams) (*LocalSearchResult, error) {
	if s.songService == nil {
		return nil, errors.New("song service not configured")
	}
	root := s.musicRoot()
	if root == "" {
		return nil, errors.New("music path not configured")
	}
	songs, err := s.songService.songs.ListLocalSongsForSearch(ctx)
	if err != nil {
		return nil, err
	}
	normArtist := library.NormalizeText(params.Artist)
	normTitle := library.NormalizeText(params.Title)
	normKeyword := library.NormalizeText(params.Keyword)
	limit := params.Limit
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	items := make([]LocalSearchItem, 0, min(len(songs), limit))
	for _, song := range songs {
		info, ok := library.Classify(root, song.FilePath)
		if !ok || !info.Indexable {
			continue
		}
		if params.Tier != "" && info.Tier != params.Tier {
			continue
		}
		if params.State != "" && info.State != params.State {
			continue
		}
		if _, err := os.Stat(song.FilePath); err != nil {
			continue // 文件已缺失/不可读，不返回陈旧索引项
		}
		if (info.Class == library.ClassStaging || info.Class == library.ClassPending) && !library.IsCompleteMP3(song.FilePath) {
			continue
		}
		if normArtist != "" && library.NormalizeText(song.Artist) != normArtist {
			continue
		}
		if normTitle != "" && library.NormalizeText(song.Title) != normTitle {
			continue
		}
		if normKeyword != "" {
			hay := library.NormalizeText(song.Title + " " + song.Artist + " " + song.Album)
			if !strings.Contains(hay, normKeyword) {
				continue
			}
		}
		items = append(items, LocalSearchItem{
			SongID: song.ID, Kind: "local", Tier: info.Tier, State: info.State,
			Title: song.Title, Artist: song.Artist, Album: song.Album,
			Duration: song.Duration, FilePath: song.FilePath, Format: song.Format,
			BitRate: song.BitRate, Track: song.Track, Disc: song.Disc,
			Ref: LocalTrackRef{Kind: "local", Source: "local", ID: int64String(song.ID), SongID: song.ID},
		})
		if len(items) >= limit {
			break
		}
	}
	return &LocalSearchResult{Items: items, Total: len(items)}, nil
}

func int64String(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// FindExistingTrack 判断本地或 staging 是否已有同曲（规范化后的 artist+title 精确匹配）。
func (s *LibraryService) FindExistingTrack(ctx context.Context, artist, title string) (bool, error) {
	normArtist, normTitle := library.NormalizeText(artist), library.NormalizeText(title)
	if normArtist == "" || normTitle == "" {
		return false, nil
	}
	if s.songService != nil {
		res, err := s.LocalSearch(ctx, LocalSearchParams{Artist: artist, Title: title, Limit: 1})
		if err == nil && res.Total > 0 {
			return true, nil
		}
	}
	org, _ := s.organizer()
	if org == nil {
		return false, nil
	}
	// 检查合规记录（待入库项可能尚未被扫描索引）。
	if records, err := org.Store.List(); err == nil {
		for _, rec := range records {
			if rec.Status == library.RecordPending &&
				library.NormalizeText(rec.Tags.Artist) == normArtist &&
				library.NormalizeText(rec.Tags.Title) == normTitle {
				return true, nil
			}
		}
	}
	// 检查 staging 中尚未整理的文件（按文件标签/sidecar）。
	found := false
	for _, source := range library.SourceNames {
		dir := org.SourceDir(source)
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || found {
				if d != nil && d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				if path != dir && strings.HasPrefix(d.Name(), ".") {
					return filepath.SkipDir
				}
				return nil
			}
			if !library.IsAudioCandidateExt(path) || library.IsSidecarName(d.Name()) || library.IsTempOrEncryptedName(d.Name()) {
				return nil
			}
			artist, title := library.ReadTrackIdentity(path)
			if library.NormalizeText(artist) == normArtist && library.NormalizeText(title) == normTitle {
				found = true
			}
			return nil
		})
		if found {
			return true, nil
		}
	}
	return false, nil
}
