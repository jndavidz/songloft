# S-07: 点播触发异步入库下载

**What to build:** 在线曲点播（Songloft App 远程播放与托管 prepare 请求）旁路触发一次入库下载：异步调用 kwqq 四平台选源能力取得 320k MP3，落到 staging 并触发自动整理；不阻塞起播，按 TrackRef 去重，已有本地/staging 同曲不重复下载，下载失败只记录不影响播放。

**Blocked by:** S-02 自动整理核心与手动 CLI；S-03 下载完成触发整理接线

**External blocked by:** K-01 四平台同名匹配 320k 选源与校验下载（musicdl）

**Status:** resolved（2026-12-20：点播在线曲旁路触发异步入库下载，按 TrackRef 去重不阻塞起播（commit 84d60ba））

- [ ] 在线曲点播/托管 prepare 产生异步下载任务，不阻塞起播响应
- [ ] 下载统一调用 kwqq 四平台选源能力取 320k MP3，落 `staging/songloft`，写入基础标签并触发整理
- [ ] 同一 TrackRef 重复点播或本地/staging 已有同曲时不重复下载
- [ ] 下载失败（含四平台无合格 320k）只记录失败，不影响播放与既有点播兜底
- [ ] 测试覆盖触发、去重、异步不阻塞、失败隔离与完成触发整理
