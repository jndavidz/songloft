# Spec pointer: 统一音乐库（Songloft）

唯一跨项目主 spec：[open-xiaoai `.scratch/unified-music-library/spec.md`](../../../open-xiaoai/.scratch/unified-music-library/spec.md)。
架构裁决：`dev: docs/projects/ecosystem/plan/unified-music-library-architecture-20261219.md`。

本文件不复制需求或契约。Songloft 负责：曲库索引范围与 staging mp3 检索态（未整理标记、App 视图隐藏）、自动整理器（门禁校验/确定性 tag 补全/预排路径进待入库区/合规记录/quarantine/冲突/幂等 CLI）、下载完成触发接线（事件+定时兜底）、待入库清单与 promote（哈希复验、移动入库根、入库）、`managed prepare` 支持 local 曲目（跳过 resolve/下载、本地 mp3 直出表示不转码、票据/代次/撤票不变）、Songloft 下载模板扩展与落点切换、点播触发异步入库下载。kwqq/musicdl 负责四平台 320k 选源与下载；bridge 负责语音本地优先检索与托管播放编排；Lyrion 保持只读 `/music/lossless`。

## 本地依赖图

- S-01 索引边界收窄与 staging mp3 检索态：无本地阻塞。
- S-02 自动整理核心与手动 CLI：无本地阻塞。
- S-03 下载完成触发整理接线：Blocked by S-02。
- S-04 待入库清单 API 与 promote：Blocked by S-01、S-02。
- S-05 managed prepare 支持 local 曲目：Blocked by S-01。
- S-06 Songloft 下载模板扩展与落点切换：Blocked by S-02、S-03。
- S-07 点播触发异步入库下载：Blocked by S-02、S-03；跨区依赖 K-01（musicdl 四平台选源）。

每张 ticket 使用 `Status: ready-for-agent`。外部依赖只阻塞对应联调／发布，不当然阻塞本地离线施工。部署、真机与提交推送分别授权。
