// Package handlers — managed 托管播放入口（S-06/S-07/S-08 接线）。
// 全部 /managed/* 路由挂在 AuthMiddleware 之后（不进 publicPaths）；
// 唯一例外是 GET /media：票据即鉴权（设备播放器无法带 JWT 头）。
package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"songloft/internal/services"
	"songloft/internal/services/managed"
	"songloft/internal/services/requestidentity"
)

// ManagedHandler 托管播放 HTTP 面：BFF 命令、当前项准备、票据媒体、听音事件、ingest。
type ManagedHandler struct {
	bff     *managed.ManagedBFF
	manager *managed.Manager
	issuer  *managed.TicketIssuer
	events  *managed.EventLog
	ingest  *managed.IngestQueue
	media   *managed.MediaServer
	// ingestScan 单文件入库（app 装配期注入曲库扫描；nil 时 ingest 明确报错）。
	ingestScan managed.ScanFunc
	// bridge 是 BFF→bridge 的命令通道（B-08）；nil = 未配置，退回纯本地状态机。
	bridge   *managed.BridgeClient
	bridgeMu sync.Mutex
	// libraryDownloads 点播在线曲旁路触发的异步入库下载（可选）。
	libraryDownloads *services.LibraryDownloadService
	bridgeStates     map[string]*bridgeKeyState // "<session>|<epoch>" -> 该代次的桥接状态
}

// bridgeKeyState 是单个 (session, epoch) 的桥接状态：**按代次**加锁建会话，
// 不用一把全局锁跨 60s 的 HTTP；失败缓存 5s，避免手机重试风暴时反复建 bridge 会话。
type bridgeKeyState struct {
	mu      sync.Mutex
	sid     string
	entries map[string]string // BFF entry -> bridge entry_id
	err     error
	errAt   time.Time
}

// SetIngestScanFunc 注入曲库扫描实现（app 装配期调用一次）。
func (h *ManagedHandler) SetIngestScanFunc(f managed.ScanFunc) { h.ingestScan = f }

// SetLibraryDownloadService 注入点播触发入库下载服务（S-07）。
func (h *ManagedHandler) SetLibraryDownloadService(svc *services.LibraryDownloadService) {
	h.libraryDownloads = svc
}

// SetBridgeClient 注入 bridge 命令客户端（未配置时保持 nil，BFF 只维护本地状态）。
func (h *ManagedHandler) SetBridgeClient(c *managed.BridgeClient) {
	h.bridge = c
	h.bridgeStates = map[string]*bridgeKeyState{}
}

// bridgeState 取（必要时创建）某代次的状态对象；只持全局锁做 map 操作。
func (h *ManagedHandler) bridgeState(key string) *bridgeKeyState {
	h.bridgeMu.Lock()
	defer h.bridgeMu.Unlock()
	st := h.bridgeStates[key]
	if st == nil {
		st = &bridgeKeyState{}
		h.bridgeStates[key] = st
	}
	return st
}

// ensureBridgeSession 为某个 (session, epoch) 建 bridge 会话并把整队发过去。
// 同一代次只建一次；换代后旧 sid 不再复用（bridge 侧新会话接管，旧会话被停）。
func (h *ManagedHandler) ensureBridgeSession(ctx context.Context, session string, epoch int64,
	queue []managed.QueueEntry) (string, error) {
	key := fmt.Sprintf("%s|%d", session, epoch)
	st := h.bridgeState(key)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.sid != "" {
		return st.sid, nil
	}
	if st.err != nil && time.Since(st.errAt) < 5*time.Second {
		return "", st.err // 5s 内同代次重试复用失败原因，避免重试风暴反复建会话
	}
	sid, err := h.bridge.CreateSession(ctx)
	if err != nil {
		st.err, st.errAt = err, time.Now()
		return "", err
	}
	refs := make([]managed.BridgeRef, 0, len(queue))
	bffEntries := make([]string, 0, len(queue))
	for _, e := range queue {
		if e.Ref == nil || e.Ref.Source == "" || e.Ref.ID == "" {
			continue
		}
		refs = append(refs, managed.BridgeRef{Source: e.Ref.Source, ID: e.Ref.ID, Extra: e.Ref.Extra})
		bffEntries = append(bffEntries, e.Entry)
	}
	entryMap := map[string]string{}
	if len(refs) > 0 {
		ids, err := h.bridge.Enqueue(ctx, sid, refs)
		if err != nil {
			st.err, st.errAt = err, time.Now()
			return "", err
		}
		for i, bff := range bffEntries {
			if bff != "" && i < len(ids) {
				entryMap[bff] = ids[i]
			}
		}
	}
	st.sid = sid
	st.entries = entryMap
	st.err = nil
	return sid, nil
}

// forwardCommand 把 BFF 命令转发给 bridge（幂等键绑定 session/epoch/命令/entry）。
func (h *ManagedHandler) forwardCommand(ctx context.Context, session string, epoch int64,
	cmd managed.Command) (map[string]any, error) {
	key := fmt.Sprintf("%s|%d", session, epoch)
	st := h.bridgeState(key)
	st.mu.Lock()
	sid := st.sid
	entryMap := st.entries
	st.mu.Unlock()
	if sid == "" {
		return nil, fmt.Errorf("bridge session not established for this epoch")
	}
	kind := cmd.Name
	payload := map[string]any(nil)
	// BFF 的 entry 是手机侧标签（如 e1），bridge 的 entry_id 是 e-<uuid>：
	// 转发前必须翻译，否则 bridge 会以 unknown queue entry 拒绝。
	// 只有 jump/play 用 entry 定位；next/prev/stop/pause 的 entry 仅供幂等键区分。
	if cmd.Name == "jump" || (cmd.Name == "play" && cmd.Entry != "") {
		bridgeEntry, ok := entryMap[cmd.Entry]
		if !ok || bridgeEntry == "" {
			return nil, &unknownEntryError{Entry: cmd.Entry}
		}
		payload = map[string]any{"entry_id": bridgeEntry}
	}
	if cmd.Name == "jump" {
		kind = "play"
	}
	idem := fmt.Sprintf("songloft-%s-%d-%s-%s", session, epoch, cmd.Name, cmd.Entry)
	receipt, replayed, err := h.bridge.Command(ctx, sid, kind, idem, payload, nil)
	if err != nil {
		return nil, err
	}
	// 幂等重放的是**上一次的回执**：若上次设备执行失败（state=failed），
	// 直接返回 200 replay 会把失败包装成成功。此时换新幂等键重试一次。
	if replayed && receiptState(receipt) == "failed" {
		retryKey := fmt.Sprintf("%s-retry-%d", idem, time.Now().UnixNano())
		receipt, _, err = h.bridge.Command(ctx, sid, kind, retryKey, payload, nil)
		if err != nil {
			return nil, err
		}
	}
	if receiptState(receipt) == "failed" {
		return receipt, fmt.Errorf("bridge device execution failed for %s", cmd.Name)
	}
	return receipt, nil
}

// unknownEntryError 是调用方输入错误，HTTP 层应映射 4xx 而不是 502。
type unknownEntryError struct{ Entry string }

func (e *unknownEntryError) Error() string {
	return fmt.Sprintf("unknown entry %q for this epoch", e.Entry)
}

func receiptState(receipt map[string]any) string {
	if receipt == nil {
		return ""
	}
	state, _ := receipt["state"].(string)
	return state
}

func NewManagedHandler(
	bff *managed.ManagedBFF,
	mgr *managed.Manager,
	issuer *managed.TicketIssuer,
	events *managed.EventLog,
	ingest *managed.IngestQueue,
	media *managed.MediaServer,
) *ManagedHandler {
	return &ManagedHandler{bff: bff, manager: mgr, issuer: issuer, events: events, ingest: ingest, media: media}
}

// MediaHandler 暴露票据媒体端点（公开注册，票据自鉴权）。
func (h *ManagedHandler) MediaHandler(w http.ResponseWriter, r *http.Request) {
	h.media.ServeMedia(w, r)
}

func (h *ManagedHandler) decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return false
	}
	return true
}

// issuerIdentity 取认证主体作为 issuer；无主体（系统/内部调用）走显式系统身份。
func issuerIdentity(r *http.Request) string {
	if id, ok := requestidentity.FromContext(r.Context()); ok && id.Kind == requestidentity.KindUser {
		return "user:" + id.ClientID
	}
	return "system:songloft-managed"
}

// @Summary 提交托管播放队列
// @Description 手机/BFF 只提交 TrackRef 身份；bridge 是 LX06 队列权威，请求不得携带直链或长期凭证。
// @Tags 托管播放
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body map[string]interface{} true "session/epoch/items(source,id,extra)"
// @Success 200 {object} models.SuccessResponse
// @Failure 400 {object} models.ErrorResponse
// @Failure 401 {object} models.ErrorResponse
// @Failure 409 {object} models.ErrorResponse "代次过期"
// @Router /managed/queue [post]
// SetQueue POST /managed/queue：手机提交整队（仅 TrackRef 身份）。
func (h *ManagedHandler) SetQueue(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Session string `json:"session"`
		Epoch   int64  `json:"epoch"`
		Entries []struct {
			Entry     string `json:"entry"`
			RefDigest string `json:"ref_digest"`
			Kind      string `json:"kind"`
			SongID    int64  `json:"song_id"`
			Ref       *struct {
				Kind   string         `json:"kind"`
				Source string         `json:"source"`
				ID     string         `json:"id"`
				Extra  map[string]any `json:"extra"`
				SongID int64          `json:"song_id"`
			} `json:"ref"`
		} `json:"entries"`
	}
	if !h.decode(w, r, &body) {
		return
	}
	entries := make([]managed.QueueEntry, len(body.Entries))
	for i, e := range body.Entries {
		entry := managed.QueueEntry{Entry: e.Entry, RefDigest: e.RefDigest}
		if e.Ref != nil {
			// 队列里保留完整身份：BFF→bridge 转发只发 source/id/extra，不发 URL
			var ref *managed.Ref
			var err error
			if e.Ref.Kind == "local" || e.Ref.SongID > 0 || e.Kind == "local" || e.SongID > 0 || strings.EqualFold(e.Ref.Source, "local") {
				id := e.Ref.SongID
				if id == 0 {
					id = e.SongID
				}
				if id == 0 {
					id, _ = strconv.ParseInt(e.Ref.ID, 10, 64)
				}
				ref, err = managed.MakeLocalRef(id)
			} else {
				ref, err = managed.MakeRef(e.Ref.Source, e.Ref.ID, e.Ref.Extra, nil)
			}
			if err != nil {
				respondJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			if entry.Entry == "" {
				entry.Entry, _ = ref.Digest()
			}
			if entry.RefDigest == "" {
				entry.RefDigest, _ = ref.Digest()
			}
			entry.Ref = ref
		}
		entries[i] = entry
	}
	if err := h.bff.SetQueue(body.Session, body.Epoch, entries); err != nil {
		respondJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// @Summary 请求从手机原生 DLNA 交接到托管播放
// @Description 两段式 handoff 的第一段：登记期望代次与队列；旧续播职责未 Stop 前不允许起播。
// @Tags 托管播放
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body map[string]interface{} true "session/epoch/items"
// @Success 200 {object} models.SuccessResponse
// @Failure 400 {object} models.ErrorResponse
// @Failure 401 {object} models.ErrorResponse
// @Failure 409 {object} models.ErrorResponse "代次不一致"
// @Router /managed/handoff/request [post]
// RequestHandoff POST /managed/handoff/request。
func (h *ManagedHandler) RequestHandoff(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Session string `json:"session"`
	}
	if !h.decode(w, r, &body) {
		return
	}
	phase, err := h.bff.RequestHandoff(body.Session)
	if err != nil {
		respondJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"phase": phase})
}

// @Summary 确认旧客户端已显式停止
// @Description 两段式 handoff 的第二段：只有确认旧续播职责已 Stop 后才把阶段推进到 managed。
// @Tags 托管播放
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body map[string]interface{} true "session/epoch"
// @Success 200 {object} models.SuccessResponse
// @Failure 401 {object} models.ErrorResponse
// @Failure 409 {object} models.ErrorResponse
// @Router /managed/handoff/confirm [post]
// ConfirmHandoffStop POST /managed/handoff/confirm：旧续播职责已显式 Stop。
func (h *ManagedHandler) ConfirmHandoffStop(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Session string `json:"session"`
		Epoch   int64  `json:"epoch"`
	}
	if !h.decode(w, r, &body) {
		return
	}
	if err := h.bff.ConfirmHandoffStop(body.Session, body.Epoch); err != nil {
		// 幂等只对**同一代次**已经 managed 生效：旧代次的 confirm 必须 409，
		// 否则会用旧 epoch 的幂等键建新桥会话、把当前代次正在播的内容顶掉。
		state := h.bff.State(body.Session)
		if state.Phase != managed.PhaseManaged || state.Epoch != body.Epoch {
			respondJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
	}
	// managed 生效：把整队交给 bridge 并由 bridge 起播（Songloft 不持有设备队列）。
	if h.bridge != nil && h.bridge.Enabled() {
		state := h.bff.State(body.Session)
		sid, err := h.ensureBridgeSession(r.Context(), body.Session, body.Epoch, state.Queue)
		if err != nil {
			respondJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		receipt, replayed, err := h.bridge.Command(r.Context(), sid, "play",
			fmt.Sprintf("songloft-%s-%d-handoff-play", body.Session, body.Epoch), nil, nil)
		if err != nil {
			respondJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		if replayed && receiptState(receipt) == "failed" {
			// 上次起播失败后用同一幂等键重试只会拿回失败回执——换键重试一次
			receipt, _, err = h.bridge.Command(r.Context(), sid, "play",
				fmt.Sprintf("songloft-%s-%d-handoff-play-retry-%d", body.Session, body.Epoch,
					time.Now().UnixNano()), nil, nil)
			if err != nil || receiptState(receipt) == "failed" {
				respondJSON(w, http.StatusBadGateway,
					map[string]any{"error": "bridge play failed", "bridge": receipt})
				return
			}
		}
		respondJSON(w, http.StatusOK, map[string]any{"ok": true, "bridge": map[string]any{"session_id": sid}})
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// @Summary 执行托管播放命令
// @Description play/pause/resume/next/prev/stop：带幂等键与期望代次；回执区分 accepted/applied/observed/failed。
// @Tags 托管播放
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body map[string]interface{} true "session/epoch/command/idem_key/payload"
// @Success 200 {object} models.SuccessResponse
// @Failure 400 {object} models.ErrorResponse
// @Failure 401 {object} models.ErrorResponse
// @Failure 409 {object} models.ErrorResponse "幂等键冲突或代次过期"
// @Router /managed/command [post]
// Execute POST /managed/command。
func (h *ManagedHandler) Execute(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Session string `json:"session"`
		managed.Command
	}
	if !h.decode(w, r, &body) {
		return
	}
	if body.Session == "" {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "session required"})
		return
	}
	if err := h.bff.Execute(r.Context(), body.Session, body.Command); err != nil {
		respondJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	var receipt map[string]any
	if h.bridge != nil && h.bridge.Enabled() && body.Command.Name != "" {
		var err error
		receipt, err = h.forwardCommand(r.Context(), body.Session, body.Command.Epoch, body.Command)
		if err != nil {
			// 未知 entry 是调用方输入错误（4xx），其余是桥/设备失败（5xx）
			var unknown *unknownEntryError
			if errors.As(err, &unknown) {
				respondJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
				return
			}
			respondJSON(w, http.StatusBadGateway,
				map[string]any{"error": err.Error(), "bridge": receipt})
			return
		}
	}
	respondJSON(w, http.StatusOK, map[string]any{"ok": true, "bridge": receipt})
}

// @Summary 托管会话换代
// @Description 换代后旧命令、旧票据与旧恢复资格整体失效；换代不恢复 owner。
// @Tags 托管播放
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body map[string]interface{} true "session/expected_epoch"
// @Success 200 {object} models.SuccessResponse
// @Failure 401 {object} models.ErrorResponse
// @Failure 409 {object} models.ErrorResponse
// @Router /managed/epoch [post]
// NewEpoch POST /managed/epoch：换代，旧命令/票据整体失效。
func (h *ManagedHandler) NewEpoch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Session string `json:"session"`
	}
	if !h.decode(w, r, &body) {
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"epoch": h.bff.NewEpoch(body.Session)})
}

// @Summary 读取托管会话状态
// @Description 返回阶段、代次、当前项与位置快照；读取需要独立 scope。
// @Tags 托管播放
// @Produce json
// @Security BearerAuth
// @Param session query string true "会话 id"
// @Success 200 {object} models.SuccessResponse
// @Failure 401 {object} models.ErrorResponse
// @Failure 404 {object} models.ErrorResponse
// @Router /managed/state [get]
// State GET /managed/state?session=
func (h *ManagedHandler) State(w http.ResponseWriter, r *http.Request) {
	session := r.URL.Query().Get("session")
	if session == "" {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "session required"})
		return
	}
	local := h.bff.State(session)
	// read-through（P4/ticket 05a）：已 handoff 的会话以 bridge 快照为权威，
	// 本地 BFF 仅作未 handoff / bridge 不可达时的回落（fail-soft）。
	if h.bridge != nil {
		st := h.bridgeState(fmt.Sprintf("%s|%d", session, local.Epoch))
		if st.sid != "" {
			snap, err := h.bridge.Snapshot(r.Context(), st.sid)
			if err == nil {
				respondJSON(w, http.StatusOK, projectBridgeState(snap, st))
				return
			}
		}
	}
	respondJSON(w, http.StatusOK, local)
}

// projectBridgeState 把 bridge 快照映射成对外 BFFSession 同形态（只读投影）。
// bridge entries[].entry_id → BFF entry 的翻译走 bridgeKeyState.entries（唯一翻译层）。
func projectBridgeState(snap map[string]any, st *bridgeKeyState) managed.BFFSession {
	out := managed.BFFSession{Session: strVal(snap["session_id"])}
	if e, ok := toInt64(snap["epoch"]); ok {
		out.Epoch = e
	}
	out.Phase = managed.BFFPhase(strVal(snap["phase"]))
	entries, _ := snap["entries"].([]any)
	for _, raw := range entries {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		bid := strVal(item["entry_id"])
		be := bid // 未登记翻译时用 bridge id 原值（fail-soft）
		for bff, bridged := range st.entries {
			if bridged == bid {
				be = bff
				break
			}
		}
		out.Queue = append(out.Queue, managed.QueueEntry{Entry: be})
	}
	if idx, ok := toInt(snap["current_index"]); ok {
		out.Current = idx
	}
	return out
}

func strVal(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func toInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	}
	return 0, false
}

func toInt(v any) (int, bool) {
	n, ok := toInt64(v)
	return int(n), ok
}

// @Summary 准备当前曲的固定表示
// @Description 只准备当前项：remote 曲目走 resolve→下载→校验≤320k MP3→冻结 final 表示；支持 kind=local + song_id（或 ref.kind=local），跳过 resolve/下载并校验本地 mp3 后直接复制为 final 表示（不转码、不改源文件）；返回短期票据媒体地址；不预取队列。
// @Tags 托管播放
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body map[string]interface{} true "session/epoch/entry/ref 或 kind=local+song_id"
// @Success 202 {object} models.SuccessResponse
// @Failure 400 {object} models.ErrorResponse
// @Failure 401 {object} models.ErrorResponse
// @Failure 422 {object} models.ErrorResponse "不可播放的候选（非 MP3/加密件/超码率）"
// @Router /managed/prepare [post]
// StartPrepare POST /managed/prepare：当前项准备（remote: resolve→download→verify→ready；local: 校验本地 mp3→复制表示→ready）。
func (h *ManagedHandler) StartPrepare(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Session string `json:"session"`
		Epoch   int64  `json:"epoch"`
		Entry   string `json:"entry"`
		Kind    string `json:"kind"`
		SongID  int64  `json:"song_id"`
		Title   string `json:"title"`
		Artist  string `json:"artist"`
		Album   string `json:"album"`
		Track   string `json:"track"`
		Disc    string `json:"disc"`
		Ref     struct {
			Kind   string         `json:"kind"`
			Source string         `json:"source"`
			ID     string         `json:"id"`
			Extra  map[string]any `json:"extra"`
			SongID int64          `json:"song_id"`
		} `json:"ref"`
	}
	if !h.decode(w, r, &body) {
		return
	}
	var ref *managed.Ref
	var err error
	localKind := body.Kind == "local" || body.Ref.Kind == "local" || body.SongID > 0 || body.Ref.SongID > 0 || strings.EqualFold(body.Ref.Source, "local")
	if localKind {
		songID := body.SongID
		if songID == 0 {
			songID = body.Ref.SongID
		}
		if songID == 0 {
			songID, _ = strconv.ParseInt(body.Ref.ID, 10, 64)
		}
		ref, err = managed.MakeLocalRef(songID)
	} else {
		ref, err = managed.MakeRef(body.Ref.Source, body.Ref.ID, body.Ref.Extra, nil)
	}
	if err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	op, err := h.manager.StartPrepare(issuerIdentity(r),
		managed.OpKey{Session: body.Session, Epoch: body.Epoch, Entry: body.Entry}, ref)
	if err != nil {
		respondJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	// S-07：在线曲托管准备旁路触发异步入库下载（不阻塞准备/起播；本地曲目不触发）。
	if !ref.IsLocal() && h.libraryDownloads != nil {
		h.libraryDownloads.TriggerPlay(services.PlayDownloadRequest{
			Title: body.Title, Artist: body.Artist, Album: body.Album, Track: body.Track, Disc: body.Disc,
			TrackRef: &services.LibraryTrackRef{Source: body.Ref.Source, ID: body.Ref.ID, Extra: body.Ref.Extra},
		})
	}
	respondJSON(w, http.StatusAccepted, map[string]any{
		"state": op.State, "ref_digest": op.RefDigest, "kind": ref.Kind,
	})
}

// @Summary 查询当前曲准备状态
// @Description 返回 pending/ready/failed；ready 时带票据化 media_url（固定表示，支持 Range）。
// @Tags 托管播放
// @Produce json
// @Security BearerAuth
// @Param session query string true "会话 id"
// @Param epoch query int true "代次"
// @Param entry query string true "队列项 id"
// @Success 200 {object} models.SuccessResponse
// @Failure 401 {object} models.ErrorResponse
// @Failure 404 {object} models.ErrorResponse
// @Router /managed/prepare [get]
// PrepareState GET /managed/prepare?session=&epoch=&entry=：
// 查询准备状态；ready 时签发票据并返回可播放的 /media URL。
func (h *ManagedHandler) PrepareState(w http.ResponseWriter, r *http.Request) {
	session := r.URL.Query().Get("session")
	entry := r.URL.Query().Get("entry")
	epoch, err := strconv.ParseInt(r.URL.Query().Get("epoch"), 10, 64)
	if session == "" || entry == "" || err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "session/epoch/entry required"})
		return
	}
	op, ok := h.manager.Query(issuerIdentity(r), managed.OpKey{Session: session, Epoch: epoch, Entry: entry})
	if !ok {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "no such prepare op"})
		return
	}
	out := map[string]any{"state": op.State, "ref_digest": op.RefDigest,
		"resolved_source": op.ResolvedSource, "fallback_reason": op.FallbackReason,
		"duration_s":        op.DurationSec,
		"validation_status": op.ValidationLevel, "validation_reason": op.ValidationReason}
	if op.Error != "" {
		out["error"] = op.Error
	}
	if op.State == managed.StateReady {
		tk, terr := h.issuer.Issue(r.Context(), managed.TicketRequest{
			RefDigest: op.RefDigest, Representation: "managed/" + op.RefDigest + "/final.mp3",
			Session: session, Epoch: epoch, Entry: entry, Target: "device",
			Subject: issuerIdentity(r),
		})
		if terr != nil {
			respondJSON(w, http.StatusInternalServerError, map[string]string{"error": terr.Error()})
			return
		}
		out["media_url"] = "/media?media_ticket=" + tk.Token
		out["lease_id"] = tk.LeaseID
		out["expires_at"] = tk.ExpiresAt.Unix()
	}
	respondJSON(w, http.StatusOK, out)
}

// @Summary 断连补偿的事件回放
// @Description 按 seq 增量返回听音事件（Last-Event-ID 语义）；缺口时返回 reset 让客户端重取快照。
// @Tags 托管播放
// @Produce json
// @Security BearerAuth
// @Param after query int false "已确认的最大 seq"
// @Success 200 {object} models.SuccessResponse
// @Failure 401 {object} models.ErrorResponse
// @Router /managed/events [get]
// PendingEvents GET /managed/events?after=N：断连补偿 replay（Last-Event-ID 语义）。
func (h *ManagedHandler) PendingEvents(w http.ResponseWriter, r *http.Request) {
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	evs, err := h.events.Pending(r.Context(), after, 200)
	if err != nil {
		respondJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	maxSeq, err := h.events.MaxSeq(r.Context())
	if err != nil {
		respondJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"events": evs, "max_seq": maxSeq})
}

// @Summary 确认事件消费进度
// @Description 有界清理已确认事件，避免 outbox 无限增长。
// @Tags 托管播放
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body map[string]interface{} true "session/upto_seq"
// @Success 200 {object} models.SuccessResponse
// @Failure 401 {object} models.ErrorResponse
// @Router /managed/events/ack [post]
// AckEvents POST /managed/events/ack {upto_seq}。
func (h *ManagedHandler) AckEvents(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UptoSeq int64 `json:"upto_seq"`
	}
	if !h.decode(w, r, &body) {
		return
	}
	if err := h.events.Ack(r.Context(), body.UptoSeq); err != nil {
		respondJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// @Summary 接收 WebGUI 下载完成通知
// @Description 根目录白名单、临时/加密件与未发布文件明确拒绝（422，不退化 500）；notif_id 幂等，通过后触发增量扫描。
// @Tags 托管播放
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body map[string]interface{} true "notif_id/identity/file_path"
// @Success 200 {object} models.SuccessResponse
// @Failure 401 {object} models.ErrorResponse
// @Failure 422 {object} models.ErrorResponse "路径外/临时件/未发布"
// @Router /managed/ingest [post]
// Ingest POST /managed/ingest：WebGUI completed outbox 接收端。
// 校验失败明确拒绝（rejected 落审计行）；通过后立即尝试处理一轮。
func (h *ManagedHandler) Ingest(w http.ResponseWriter, r *http.Request) {
	var body struct {
		NotifID  string `json:"notif_id"`
		FilePath string `json:"file_path"`
		Identity string `json:"identity"`
	}
	if !h.decode(w, r, &body) {
		return
	}
	state, err := h.ingest.Submit(r.Context(), &managed.IngestNotification{
		NotifID: body.NotifID, FilePath: body.FilePath, Identity: body.Identity,
	})
	if err != nil && !errors.Is(err, managed.ErrPathOutsideLibrary) &&
		!errors.Is(err, managed.ErrTempOrEncrypted) && !errors.Is(err, managed.ErrNotPublished) {
		respondJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if state == managed.IngestRejected {
		respondJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"state": state, "error": err.Error(),
		})
		return
	}
	done, failed, _, perr := h.ingest.ProcessAll(r.Context(), h.ingestScan)
	if perr != nil {
		respondJSON(w, http.StatusInternalServerError, map[string]string{"error": perr.Error()})
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{
		"state": state, "scanned_done": done, "scanned_failed": failed,
	})
}

// RegisterRoutes 把 /managed/* 注册到鉴权组；/media 由调用方公开注册。
func (h *ManagedHandler) RegisterRoutes(r chi.Router) {
	r.Post("/managed/queue", h.SetQueue)
	r.Post("/managed/handoff/request", h.RequestHandoff)
	r.Post("/managed/handoff/confirm", h.ConfirmHandoffStop)
	r.Post("/managed/command", h.Execute)
	r.Post("/managed/epoch", h.NewEpoch)
	r.Get("/managed/state", h.State)
	r.Post("/managed/prepare", h.StartPrepare)
	r.Get("/managed/prepare", h.PrepareState)
	r.Get("/managed/events", h.PendingEvents)
	r.Post("/managed/events/ack", h.AckEvents)
	r.Post("/managed/ingest", h.Ingest)
}
