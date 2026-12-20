# S-02: 自动整理核心与手动 CLI

**What to build:** 一个可独立手动运行的幂等整理器（CLI，代码落 Songloft 仓库），对任意 staging 子目录（`staging/{musicdl,songloft,cloud,manual}`）执行：准入校验 → 仅用确定性来源补齐缺失基础标签 → 按规范预排最终路径并移入待入库区 → 生成合规记录。不合规文件进 `staging/quarantine/<来源>/` 并写失败原因；自动阶段零额外网络请求、不联网刮削。

**Blocked by:** None（can start immediately）

**Status:** resolved（2026-12-20：门禁校验/补标签/预排路径/quarantine/幂等 CLI 完成（commit 84d60ba））

- [ ] 对四个来源子目录均可手动运行整理，重复运行幂等且不重复移动/生成记录
- [ ] 合规的 FLAC 分轨或真实 320k MP3 且满足必填标签（title/artist/album/track，合辑含 album artist）→ 按规范路径预排并移入待入库区，生成含文件哈希、预排最终路径、规则版本的合规记录
- [ ] 整轨/非 FLAC 分轨进入 `lossless/`、非真实 320k 或低码率 MP3、缺必填标签、非法路径/字符 → 进 `staging/quarantine/<来源>/` 并附失败原因 JSON，不自动重试
- [ ] 标签补全只使用文件内已有标签与下载源随文件返回的元数据；整理器不发起任何外部元数据网络请求
- [ ] 目标路径已存在且内容一致（大小/哈希）→ 跳过并清理 staging 源文件；内容不同 → 进 `staging/quarantine/conflict/`，不覆盖、不自动加后缀
- [ ] 入库根内不出现任何未经人工确认的文件；测试用临时目录覆盖门禁、补标签、预排路径、隔离、冲突与幂等
