# S-01: 索引边界收窄与 staging mp3 检索态

**What to build:** Songloft 的自动扫描按配置稳定启动，并且只把 `lossless/`、`mp3/` 与 staging 下已完成下载的 mp3 纳入曲库索引。staging 中的 mp3 以“未整理”状态进入检索索引、可被语音本地优先检索命中，但不出现在 Songloft App 的曲库与搜索视图中；进入 `mp3/` 后才正常显示。历史存量目录、隔离区、临时目录、加密件与不完整文件不进入索引。

**Blocked by:** None（can start immediately）

**Status:** resolved（2026-12-20：自动扫描键修正+启动，索引限 lossless/mp3/staging 已完成 mp3，staging 未整理态不进 App 视图（commit 84d60ba））

- [ ] 自动扫描修复后按配置周期启动；扫描范围只产生 `lossless/`、`mp3/`、staging 已完成 mp3 的本地曲目，`archive_mp3/`、`archive_ape/`、`booklets/`、`cache/`、旧 `tmp/`、`staging/quarantine/`、临时/加密/不完整文件不产生曲目记录
- [ ] staging mp3 以“未整理”标记入库并可经本地检索契约命中；默认 App 曲库列表与搜索不返回未整理项
- [ ] 本地检索契约返回曲目身份、所在档位/状态（正式 `mp3/`、`lossless/` 或未整理 staging）及歌手/歌名等检索字段，供 bridge 复用
- [ ] 文件移动/删除/重扫后索引状态与路径保持一致；重扫幂等
- [ ] 测试使用临时音乐目录覆盖扫描边界、视图过滤、staging 排除规则（临时/隔离/加密件/不完整文件）
