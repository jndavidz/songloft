package app

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"songloft/internal/handlers"
	"songloft/internal/library"
	"songloft/internal/models"
	"songloft/internal/services"
	"songloft/internal/services/managed"
)

// setupManaged 装配托管播放组件（S-03…S-09）：票据签发、当前项准备、
// 听音事件、ingest 队列、BFF 状态机与票据媒体服务。
// kwqq v2 解析凭证经配置下发（缺省时 prepare 失败关闭，不影响其他路径）。
func (a *App) setupManaged() {
	// 装配失败不得阻断主服务启动（managed 域可整体缺席，legacy 路径不受影响）
	defer func() {
		if r := recover(); r != nil {
			slog.Error("managed: 装配 panic（已忽略，托管入口不可用）", "panic", r)
			a.managedHandler = nil
		}
	}()
	dataDir := filepath.Dir(a.config.DBPath)
	workDir := filepath.Join(dataDir, "managed")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		slog.Error("managed: 创建工作目录失败", "error", err)
		return
	}

	sqldb, ok := a.db.(interface{ DB() *sql.DB })
	if !ok {
		slog.Error("managed: 底层 DB 不支持导出 *sql.DB，托管组件未装配")
		return
	}

	issuer := managed.NewTicketIssuer(sqldb.DB())
	store := managed.NewSQLiteStateStore(sqldb.DB())
	resolver := &managed.KwqqClient{
		BaseURL: a.configService.GetString("kwqq_v2_base_url", "http://10.10.10.2:3003"),
		Token:   firstNonEmpty(a.configService.GetString("kwqq_service_token", ""), os.Getenv("KWQQ_SERVICE_TOKEN")),
	}
	downloader := func(ctx context.Context, result *managed.ResolveResult, destDir string) (string, int64, error) {
		return managed.DownloadToFile(ctx, result, destDir, managed.DownloadLimits{
			HostChecker: func(host string) error {
				if services.IsHostnameAllowed(host) {
					return nil
				}
				return fmt.Errorf("host %q refused by private-network policy", host)
			},
		})
	}
	mgr := managed.NewManager(managed.PrepareDeps{
		Resolver:   resolver,
		Downloader: downloader,
		Transcoder: func(ctx context.Context, input, destDir string) (string, error) {
			return managed.TranscodeToMP3(ctx, input, destDir, managed.TranscoderLimits{})
		},
		LocalTrack: func(ctx context.Context, songID int64) (*managed.LocalTrackInfo, error) {
			if a.songService == nil {
				return nil, fmt.Errorf("song service unavailable")
			}
			song, err := a.songService.GetByID(ctx, songID)
			if err != nil {
				return nil, err
			}
			if song.Type != models.TypeLocal {
				return nil, fmt.Errorf("song %d is not local", songID)
			}
			root := a.songService.MusicPath()
			info, ok := library.Classify(root, song.FilePath)
			if !ok || !info.Indexable {
				return nil, fmt.Errorf("local file outside unified library scope")
			}
			return &managed.LocalTrackInfo{
				SongID: song.ID, FilePath: song.FilePath, MusicRoot: root,
				Tier: info.Tier, State: info.State,
				Title: song.Title, Artist: song.Artist, Album: song.Album,
			}, nil
		},
		WorkDir: workDir,
	}).WithStore(store)
	if n, err := mgr.RecoverOnRestart(context.Background()); err != nil {
		slog.Warn("managed: 重启恢复准备操作失败", "error", err)
	} else if n > 0 {
		slog.Info("managed: 重启恢复", "interrupted_ops", n)
	}

	events := managed.NewEventLog(sqldb.DB())
	musicRoot := a.config.MusicDir
	var musicCfg struct {
		Path string `json:"path"`
	}
	if a.configService.GetJSON("music_path", &musicCfg) == nil && musicCfg.Path != "" {
		musicRoot = musicCfg.Path
	}
	if musicRoot != "" && !filepath.IsAbs(musicRoot) {
		if abs, err := filepath.Abs(musicRoot); err == nil {
			musicRoot = abs
		}
	}
	roots := []string{}
	if musicRoot != "" {
		roots = append(roots, musicRoot)
	}
	ingest := managed.NewIngestQueue(sqldb.DB(), managed.IngestLimits{LibraryRoots: roots})
	bff := managed.NewManagedBFF(issuer)
	media := managed.NewMediaServer(issuer, dataDir) // 表示记录已含 managed/ 前缀，Root 是其父目录

	// BFF→bridge 命令通道（B-08）：env 优先，未配置时 BFF 只维护本地状态机。
	h := handlers.NewManagedHandler(bff, mgr, issuer, events, ingest, media)
	h.SetLibraryDownloadService(a.libraryDownloads)
	h.SetBridgeClient(managed.NewBridgeClient(
		firstNonEmpty(os.Getenv("BRIDGE_BASE_URL"), a.configService.GetString("bridge_base_url", "")),
		firstNonEmpty(os.Getenv("BRIDGE_MUSIC_TOKEN"), a.configService.GetString("bridge_music_token", "")),
		firstNonEmpty(os.Getenv("BRIDGE_TARGET"), a.configService.GetString("bridge_target", "lx06")),
	))
	h.SetIngestScanFunc(func(ctx context.Context, n *managed.IngestNotification) error {
		// 统一音乐库：staging 完成事件交给幂等整理器（S-02/S-03）；
		// 非 staging 路径保留旧的同步单文件扫描入库（向后兼容）。
		if a.libraryService != nil && a.songService != nil {
			if _, ok := library.IsStagingSourcePath(a.songService.MusicPath(), n.FilePath); ok {
				_, err := a.libraryService.ProcessFileSync(ctx, n.FilePath)
				return err
			}
		}
		return a.songService.ScanAndImportIngest(ctx, n.FilePath)
	})
	a.managedHandler = h
	slog.Info("managed: 托管播放组件已装配", "workdir", workDir)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
