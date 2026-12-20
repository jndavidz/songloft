# S-05: managed prepare 支持 local 曲目

**What to build:** Songloft 托管准备（managed prepare）支持 `kind=local + song_id` 的本地曲目：跳过 kwqq resolve 与下载，本地合规 mp3 直接作为最终表示出票、不转码、不改源文件；票据、代次与撤票语义与在线曲目完全一致。

**Blocked by:** S-01 索引边界收窄与 staging mp3 检索态

**Status:** resolved（2026-12-20：managed prepare 支持 kind=local+song_id，跳过 resolve/下载、本地 mp3 直出表示（commit 84d60ba））

- [ ] 本地曲目（正式 `mp3/` 与 staging 已完成下载的 mp3）可发起 prepare，且不产生任何 online resolve 或下载
- [ ] ready 返回可播放票据与时长；渲染端经统一票据链播放本地 mp3，原文件不被转码或修改
- [ ] 换代、取消、撤票与重试语义与现有托管准备一致；迟到 ready 不可投送
- [ ] 隔离区、临时/不完整/缺失文件被拒绝且失败可见
- [ ] 在线 remote 曲目准备行为不回归；测试覆盖 local 出票、代次/撤票、失败路径与不转码
