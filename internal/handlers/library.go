package handlers

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"songloft/internal/library"
	"songloft/internal/services"
)

// LibraryHandler 提供统一音乐库的人工入库（待入库清单/promote）、本地检索契约与整理器状态。
type LibraryHandler struct {
	service *services.LibraryService
}

func NewLibraryHandler(service *services.LibraryService) *LibraryHandler {
	return &LibraryHandler{service: service}
}

// RegisterRoutes 注册 /api/v1/library/*（鉴权组内）。
func (h *LibraryHandler) RegisterRoutes(r chi.Router) {
	r.Get("/library/pending", h.ListPending)
	r.Post("/library/promote", h.Promote)
	r.Get("/library/local-search", h.LocalSearch)
	r.Get("/library/organizer/status", h.OrganizerStatus)
}

// ListPending 待入库清单
// @Summary 获取待入库清单
// @Description 读取整理器生成的合规记录并实时复验待入库文件（重算哈希/门禁/规范路径），返回待确认项、合规读数与预排最终路径。不移动任何文件。
// @Tags 歌曲管理
// @Produce json
// @Success 200 {object} map[string]any "items 待入库项列表，total 总数"
// @Failure 500 {object} map[string]string "服务器错误"
// @Security BearerAuth
// @Router /library/pending [get]
func (h *LibraryHandler) ListPending(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		respondError(w, http.StatusInternalServerError, "统一音乐库服务未装配", nil)
		return
	}
	items, err := h.service.ListPending(r.Context())
	if err != nil {
		respondError(w, http.StatusInternalServerError, "获取待入库清单失败", err)
		return
	}
	if items == nil {
		items = []library.PendingItem{}
	}
	respondJSON(w, http.StatusOK, map[string]any{"items": items, "total": len(items)})
}

type promoteRequest struct {
	ID  string   `json:"id"`
	IDs []string `json:"ids"`
}

// Promote POST /api/v1/library/promote
// @Summary 人工确认入库（promote）
// @Description 人工选择待入库项后执行 promote：重算哈希并复验全部规则与规范路径，通过才移入库根并更新曲库索引；不一致则拒绝并保留现场。目标已存在且内容一致时跳过并清理待入库源文件；内容不同时进冲突隔离区。幂等且并发安全。
// @Tags 歌曲管理
// @Accept json
// @Produce json
// @Param request body promoteRequest true "待入库项 ID（id 或 ids）"
// @Success 200 {object} map[string]any "results 每项结果，ok 是否全部成功"
// @Failure 400 {object} map[string]string "请求格式错误或缺少 ID"
// @Failure 500 {object} map[string]string "服务器错误"
// @Security BearerAuth
// @Router /library/promote [post]
func (h *LibraryHandler) Promote(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		respondError(w, http.StatusInternalServerError, "统一音乐库服务未装配", nil)
		return
	}
	var req promoteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "请求格式错误", err)
		return
	}
	ids := make([]string, 0, len(req.IDs)+1)
	if strings.TrimSpace(req.ID) != "" {
		ids = append(ids, strings.TrimSpace(req.ID))
	}
	for _, id := range req.IDs {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		respondError(w, http.StatusBadRequest, "缺少待入库项 ID", nil)
		return
	}
	results := h.service.Promote(r.Context(), ids)
	ok := true
	for _, res := range results {
		switch res.Status {
		case "promoted", "deduped", "already_promoted":
		default:
			ok = false
		}
	}
	respondJSON(w, http.StatusOK, map[string]any{"results": results, "ok": ok})
}

// LocalSearch 本地检索契约
// @Summary 本地曲目检索（bridge 本地优先）
// @Description 在本地 mp3 检索域（mp3/、lossless/ 与 staging 已完成下载的 mp3，含待入库区）检索曲目。artist/title 按规范化文本精确匹配（去首尾/连续空格、全半角折叠、统一小写）；keyword 为子串匹配；tier/state 可选过滤。返回曲目身份（kind=local + song_id）、所在档位/状态（正式 mp3/lossless 或未整理 staging）及歌手/歌名等检索字段。
// @Tags 歌曲管理
// @Produce json
// @Param artist query string false "规范化后精确匹配歌手"
// @Param title query string false "规范化后精确匹配歌名"
// @Param keyword query string false "关键字（title/artist/album 子串）"
// @Param tier query string false "档位过滤：lossless/mp3/staging"
// @Param state query string false "状态过滤：organized/unorganized"
// @Param limit query int false "返回上限（默认 200，最大 1000）"
// @Success 200 {object} map[string]any "items/total"
// @Failure 500 {object} map[string]string "服务器错误"
// @Security BearerAuth
// @Router /library/local-search [get]
func (h *LibraryHandler) LocalSearch(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		respondError(w, http.StatusInternalServerError, "统一音乐库服务未装配", nil)
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	res, err := h.service.LocalSearch(r.Context(), services.LocalSearchParams{
		Artist:  q.Get("artist"),
		Title:   q.Get("title"),
		Keyword: q.Get("keyword"),
		Tier:    q.Get("tier"),
		State:   q.Get("state"),
		Limit:   limit,
	})
	if err != nil {
		respondError(w, http.StatusInternalServerError, "本地检索失败", err)
		return
	}
	respondJSON(w, http.StatusOK, res)
}

// OrganizerStatus 整理器状态
// @Summary 获取统一整理器状态
// @Description 返回整理器运行状态、巡检周期、最近一次巡检时间、处理计数与最近事件（含隔离/失败原因摘要）。
// @Tags 歌曲管理
// @Produce json
// @Success 200 {object} services.LibraryOrganizerStatus
// @Security BearerAuth
// @Router /library/organizer/status [get]
func (h *LibraryHandler) OrganizerStatus(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		respondError(w, http.StatusInternalServerError, "统一音乐库服务未装配", nil)
		return
	}
	respondJSON(w, http.StatusOK, h.service.Status())
}

// Page 待入库管理 Web 页面
// @Summary 待入库管理页面
// @Description 首版简单 Web 页面：查看待入库清单、合规读数与预排最终路径，逐条/批量确认入库。页面为公开静态资源，接口调用需携带登录 token。
// @Tags 歌曲管理
// @Produce html
// @Success 200 {string} string "HTML 页面"
// @Router /library [get]
func (h *LibraryHandler) Page(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(libraryPendingPage))
}

const libraryPendingPage = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Songloft 待入库清单</title>
<style>
 body{font-family:system-ui,-apple-system,"Segoe UI",sans-serif;margin:24px;color:#1f2328;background:#f6f8fa}
 h1{font-size:20px;margin:0 0 12px}
 .bar{display:flex;gap:8px;align-items:center;flex-wrap:wrap;margin-bottom:16px}
 input,button{padding:6px 10px;border-radius:6px;border:1px solid #d0d7de;font-size:14px}
 button{cursor:pointer;background:#fff}
 button.primary{background:#1f883d;color:#fff;border-color:#1f883d}
 .item{border:1px solid #d0d7de;background:#fff;border-radius:8px;padding:12px;margin-bottom:10px}
 .item.invalid{border-color:#cf222e;background:#ffebe9}
 .meta{color:#57606a;font-size:13px;margin-top:4px}
 .rules{color:#cf222e;font-size:13px;margin-top:6px}
 .path{font-family:ui-monospace,monospace;font-size:13px;word-break:break-all}
 pre{font-size:12px;background:#fff;border:1px solid #d0d7de;border-radius:6px;padding:8px;overflow:auto}
 #msg{margin:12px 0;color:#57606a}
</style>
</head>
<body>
<h1>待入库清单</h1>
<div class="bar">
 <input id="token" type="password" placeholder="访问 token（默认读取本地登录态）">
 <button onclick="load()">刷新</button>
 <button class="primary" onclick="promoteSelected()">确认入库选中项</button>
 <span id="summary"></span>
</div>
<div id="msg"></div>
<div id="list"></div>
<pre id="result" hidden></pre>
<script>
const base = location.pathname.replace(/\/library\/?$/, '');
function authToken(){
  const input = document.getElementById('token').value.trim();
  if (input) return input;
  try {
    const raw = localStorage.getItem('songloft-auth');
    if (raw) { const obj = JSON.parse(raw); if (obj && obj.accessToken) return obj.accessToken; }
  } catch (e) {}
  return '';
}
function headers(){
  const h = {'Content-Type':'application/json'};
  const t = authToken();
  if (t) h['Authorization'] = 'Bearer ' + t;
  return h;
}
function el(tag, cls, text){ const e=document.createElement(tag); if(cls)e.className=cls; if(text!==undefined)e.textContent=text; return e; }
async function api(path, opts){
  const res = await fetch(base + path, Object.assign({headers: headers()}, opts||{}));
  const text = await res.text();
  let data; try { data = JSON.parse(text); } catch(e) { data = {error:text}; }
  if (!res.ok) throw new Error(data.error || ('HTTP '+res.status));
  return data;
}
async function load(){
  const list = document.getElementById('list');
  const msg = document.getElementById('msg');
  list.innerHTML = '';
  msg.textContent = '加载中…';
  try {
    const data = await api('/api/v1/library/pending');
    const items = data.items || [];
    document.getElementById('summary').textContent = '共 ' + items.length + ' 项';
    msg.textContent = items.length ? '' : '暂无待入库项';
    for (const it of items){
      const card = el('div', 'item' + (it.valid ? '' : ' invalid'));
      const cb = el('input'); cb.type='checkbox'; cb.value=it.id; cb.className='pick';
      const title = el('strong', '', (it.tags && it.tags.title) ? it.tags.title : it.id);
      const line = el('div');
      line.appendChild(cb); line.appendChild(document.createTextNode(' ')); line.appendChild(title);
      const btn = el('button', '', '确认入库');
      btn.style.marginLeft = '10px';
      btn.onclick = () => promote([it.id]);
      line.appendChild(btn);
      card.appendChild(line);
      card.appendChild(el('div', 'meta', '歌手：' + ((it.tags && it.tags.artist) || '') +
        ' ｜ 专辑：' + ((it.tags && it.tags.album) || '') +
        ' ｜ 档位：' + (it.tier||'') + ' ｜ 来源：' + (it.source||'') +
        (it.platform ? (' ｜ 平台：' + it.platform) : '')));
      card.appendChild(el('div', 'meta', '哈希：' + (it.file_hash||'') + ' ｜ 大小：' + (it.file_size||0) +
        ' 字节 ｜ 码率：' + (it.bit_rate_kbps||0) + 'kbps ｜ 规则版本：' + (it.rule_version||'')));
      card.appendChild(el('div', 'path', '预排路径：' + (it.final_path||'')));
      if (!it.valid) card.appendChild(el('div', 'rules', '复验未通过：' + (it.validation_error||'') +
        ((it.failed_rules||[]).length ? ' (' + it.failed_rules.map(r=>r.rule).join(', ') + ')' : '')));
      list.appendChild(card);
    }
  } catch(e) {
    msg.textContent = '加载失败：' + e.message;
  }
}
function pickIds(){
  return Array.from(document.querySelectorAll('.pick:checked')).map(c=>c.value);
}
async function promote(ids){
  if (!ids.length) return;
  const out = document.getElementById('result');
  out.hidden = false;
  out.textContent = '提交中…';
  try {
    const data = await api('/api/v1/library/promote', {method:'POST', body: JSON.stringify({ids})});
    out.textContent = JSON.stringify(data, null, 2);
    await load();
  } catch(e) {
    out.textContent = '入库失败：' + e.message;
  }
}
function promoteSelected(){ promote(pickIds()); }
load();
</script>
</body>
</html>
`
