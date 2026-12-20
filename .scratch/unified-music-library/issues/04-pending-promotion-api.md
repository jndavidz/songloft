# S-04: 待入库清单 API 与 promote

**What to build:** Songloft 服务端提供待入库清单与人工确认入库（promote）能力，首版提供简单 Web 页面与等价 API：人工逐条/批量选择待入库项，系统重算哈希并复验全部规则，与合规记录一致且合规才移动入库根并更新曲库索引；不一致则拒绝并保留现场。

**Blocked by:** S-01 索引边界收窄与 staging mp3 检索态；S-02 自动整理核心与手动 CLI

**Status:** resolved（2026-12-20：GET /library/pending 与 POST /library/promote（哈希复验/冲突隔离）完成（commit 84d60ba））

- [ ] 待入库清单展示待确认项、合规读数与预排最终路径；未人工选择时不会移动任何文件
- [ ] promote 时重算哈希并复验门禁规则与规范路径；通过后文件移动到库根规范路径，并在 Songloft 曲库中作为本地曲目可见
- [ ] 文件在待入库区被改动或不合规时 promote 被拒绝并保留现场、记录失败规则
- [ ] 目标路径已存在且内容一致时跳过并清理 staging 源文件；内容不同时进 `staging/quarantine/conflict/` 待人工裁决
- [ ] promote 幂等、并发安全；首版 Web 页面可完成列表查看与逐条/批量确认
- [ ] 测试覆盖复验通过/拒绝、冲突、幂等与索引更新
