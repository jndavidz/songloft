# 统一音乐库（unified-music-library）Songloft 侧实现契约

> **分级**：L1 权威｜**状态**：现行（S-01~S-07 实现）｜**更新**：2026-12-19
> 跨项目主 spec：`repos: open-xiaoai/.scratch/unified-music-library/spec.md`；架构裁决：`repos: open-xiaoai/docs/plan/unified-music-library-architecture-20261219.md`。
> 本仓责任区：索引边界与 staging 检索态、自动整理器与 CLI、下载完成触发、待入库/ promote、managed prepare local、下载模板与落点、点播触发异步入库下载。接口定义以 `docs/swagger.json` 为准。

## 1. 布局与索引边界

```
<music_path>/
  lossless/<album_artist 或 artist>/<album>/[Disc N/][NN - title].flac   # 正式无损库（仅 FLAC 分轨）
  mp3/<album_artist 或 artist>/<album>/[Disc N/][NN - title].mp3        # 正式 MP3 库（真实 320k）
  staging/
    {musicdl,songloft,cloud,manual}/...   # 各来源暂存（只写自己的子目录）
    pending/<tier>/<canonical path>       # 待入库区（预排最终路径镜像）
    pending/.records/<id>.json            # 合规记录
    quarantine/<source>/                  # 门禁隔离区（附 <file>.reason.json）
    quarantine/conflict/                  # 内容冲突隔离区
```

- `songs` 新增 `library_tier`（`lossless` / `mp3` / `staging`）与 `library_state`（`organized` / `unorganized`）。
- 扫描只索引 `lossless/`、`mp3/` 与 `staging` 已完成下载的 mp3（来源子目录 + `pending/mp3/`）。
  staging mp3 必须是结构完整的 MP3；临时/半成品扩展名、隐藏项、加密件、`staging/quarantine/**`、
  `archive_mp3/`、`archive_ape/`、`booklets/`、`cache/`、旧 `tmp/` 等均不进入索引。
- staging mp3 以 `library_state=unorganized` 入库；默认 App 曲库列表/搜索/统计/分面/目录视图不返回未整理项，
  进入 `mp3/`（promote）后变为 `organized` 正常显示。
- 自动扫描配置修复：`auto_scan` 读取以 `scan_config`（`auto_scan` / `scan_interval`）为底，
  `auto_scan` 业务设置键存在时覆盖；`PUT /api/v1/settings/auto-scan` 同时合并写回 `scan_config`。
- 曲目移动/删除/重扫：扫描清理失效/越界记录，重扫幂等并回填档位状态。

## 2. 自动整理器与手动 CLI（S-02）

- 实现：`internal/library`（纯文件系统、零网络）+ CLI `cmd/library-organize`。
- 处理流程：门禁校验 → 仅用文件内标签与 sidecar 补缺失基础标签并写回文件 → 按规范预排路径 →
  移入 `staging/pending/<tier>/...` → 生成合规记录（`rule_version=unified-library-v1`、文件 SHA-256、大小、
  预排最终路径、标签、平台/来源、码率/时长读数）。
- 门禁：
  - `lossless/` 仅收 FLAC 分轨：`.flac` 且无嵌入 CUESHEET（整轨拒绝）；APE/WAV/DFF/DSF 等非 FLAC 无损拒绝。
  - `mp3/` 仅收真实 320k MP3：逐帧 MPEG Layer III、所有帧 320kbps、帧流完整。
  - 必填 `title` / `artist` / `album` / `track`；合辑（`COMPILATION=1`/`TCMP`）必填 album artist。
  - 非法路径字符（`/ \ : * ? " < > |`、控制字符、首尾空白/点、超长）拒绝。
  - 不合规 → `staging/quarantine/<source>/` + 原因 JSON（规则/字段/详情），不自动重试。
- 确定性补标签 sidecar：`<audio>.meta.json`，字段 `title/artist/album/album_artist/track/disc/compilation/platform/source`。
- 冲突策略：目标（库根或待入库）已存在且大小+哈希一致 → 清理 staging 源文件；内容不同 → `staging/quarantine/conflict/`。
- 手动 CLI：
  ```bash
  go run ./cmd/library-organize --music /volume1/music --source all
  go run ./cmd/library-organize --music /volume1/music --source musicdl,manual --json
  ```

## 3. 下载完成触发（S-03）

- 统一入口：`LibraryService.NotifyDownloadComplete(path)` / `ProcessFileSync(ctx, path)` / `PatrolOnce(ctx)` / CLI。
- 事件：musicdl 文件 outbox（`staging/<source>/.outbox/completed-*.json`，后台每 5 秒消费并在处理后删除；另兼容 `POST /api/v1/managed/ingest`，路径在 staging 来源目录时交由整理器）、
  Songloft 下载/自动下载完成、点播触发下载完成；同路径重复通知合并去重（文件已移走直接忽略）。
- 低频巡检：启动后立即一次，此后按周期（默认 5 分钟，可用配置 `library_organizer.patrol_interval_seconds` 设置，
  最小 10 秒）扫描全部 staging 来源目录。
- 观测：`GET /api/v1/library/organizer/status` 返回运行状态、计数与最近 100 条事件；
  整理暂态错误最多重试 3 次，隔离原因 JSON 持久化；整理失败不影响下载/播放主链。

## 4. 待入库与 promote（S-04）

- 合规记录：`staging/pending/.records/<id>.json`，`id=sha256("/"+final_path)[:16]`，状态 `pending/promoted/conflict`。
- API（需登录 token）：
  - `GET /api/v1/library/pending`：待确认项 + 实时复验读数（当前哈希、门禁失败规则、预排最终路径、合规记录）。
  - `POST /api/v1/library/promote`：`{"ids":["..."]}` 或 `{"id":"..."}`；逐项重算哈希并复验全部规则与规范路径，
    与记录一致且合规才移动到库根并更新曲库索引；不一致拒绝并保留现场；目标已存在同内容 → `deduped`（清理待入库源），
    不同 → 冲突隔离 `conflict`；重复 promote → `already_promoted`；并发由整理器锁串行化。
  - `GET /api/v1/library/organizer/status`：整理器状态。
- 首版 Web 页面：`GET /library`（页面公开，接口调用携带登录 token；支持逐条/批量确认）。

## 5. 本地检索契约（S-01，供 bridge 复用）

`GET /api/v1/library/local-search?artist=&title=&keyword=&tier=&state=&limit=`

- 检索域：`mp3/`、`lossless/` 与 staging 已完成 mp3（含待入库区）；`artist`/`title` 按规范化文本
  （全半角折叠、去首尾/连续空白、大小写统一）精确匹配；`keyword` 为子串匹配。
- 返回项：
  ```json
  {"song_id": 12, "kind": "local", "tier": "mp3", "state": "organized",
   "title": "...", "artist": "...", "album": "...", "duration": 255.2,
   "file_path": "...", "format": "mp3", "bit_rate": 320,
   "ref": {"kind": "local", "source": "local", "id": "12", "song_id": 12}}
  ```
- `tier`：`lossless` / `mp3` / `staging`；`state`：`organized` / `unorganized`。本地优先点播由 bridge 过滤
  `tier=mp3` 或 `staging`（`lossless/` 不参与语音本地优先）。

## 6. managed prepare 支持 local（S-05）

- `POST /api/v1/managed/prepare` 支持 `kind=local + song_id`（或 `ref.kind=local` + `ref.id/song_id`），
  也兼容既有 remote `ref{source,id,extra}`。
- local 分支跳过 kwqq resolve 与下载：校验本地 mp3（正式 `mp3/` 或 staging 已完成 mp3；拒绝隔离区、临时/加密件、
  缺失/不完整文件与 lossless 档位）→ 帧级校验 ≤320k → 复制为固定表示 `managed/<digest>/final.mp3`
  （不转码、不修改源文件）→ ready；票据、代次、撤票/取消与迟到 ready 语义复用同一状态机。

## 7. 下载模板与落点（S-06）

- 路径模板占位符：`title`、`artist`、`album`、`year`、`genre`，新增 `track`（两位轨号）、`disc`（碟号）、
  `platform` / `source`（来源平台标识，来自 `source_data.s` 或插件 entryPath）。校验规则保持不变。
- 默认落点 `staging/songloft/`，默认模板 `{artist} - {title} - {album} - {platform}`；
  自定义 `target_dir` 必须位于 `staging/songloft/` 之下。
- 下载完成无条件写入基础标签 `title/artist/album`（有则含 track/disc），写确定性 sidecar 元数据，
  只触发统一整理器，不改判曲目为 local、不写库根；本地曲目记录只在人工 promote 时产生。

## 8. 点播触发异步入库下载（S-07）

- 触发：在线曲实际播放（`GET /api/v1/songs/{id}/play`）与远程曲 `POST /api/v1/managed/prepare`；异步旁路，不阻塞起播。
- 去重：同一 TrackRef（或 song_id / 规范化 artist+title）只保留一个任务；本地/staging/待入库已有同曲跳过。
- 选源：`KwqqLibrarySelector` 调用 kwqq-api（K-01）`POST /v1/select320`（可选 `X-API-Key`）：
  请求 `{artist, title, return_content:true}`；响应信封 `{code,msg,data}`，成功 `data.status=selected`，
  含 `platform`、`track_ref{source,id,extra}`、`download{url,headers}`、`quality{ext,bitrate_kbps,sample_rate_hz,duration_s,size_bytes}`、
  `name/singer/album`、`verified` 与已复验字节 `content_base64`。业务未命中为 HTTP 200 + `code=404`
  （`data.status=miss`，映射 `ErrLibraryNoQualified320k`），上游故障为 HTTP 502。
- K-01 选源结果缺轨号/碟号，Songloft 写入基础标签时对缺失 track 使用确定性兜底 `1`（或沿用点播歌曲已有 track/disc）。
- 落盘前再次本地复验真实 320k MP3、写入基础标签与 sidecar、落 `staging/songloft/歌手 - 歌名 - 专辑 - 平台.mp3`，
  完成通知统一整理器；四平台无合格 320k 或下载/复验失败只记录任务失败，不影响播放。
- 配置：`kwqq_v2_base_url`（默认 `http://10.10.10.2:3003`）、可选 `kwqq_api_key` / 环境变量 `KWQQ_API_KEY`（缺省回落 `kwqq_service_token` 发送 `X-API-Key`；同网可信网段免 key）。
