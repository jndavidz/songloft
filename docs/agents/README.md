# songloft 自研文档索引

> **分级**：L2 索引（fork 侧自研文档唯一入口）｜**状态**：现行｜**更新**：2026-12-15
> 本仓 `docs/` **绝大多数是上游文档**（`songloft-org/songloft`）：`docs/*.md` · `docs/en/*.md` · `docs/repowiki/` —— **不改、常拉取**。
> 本索引只登记 **fork 侧自研文档**。分级口径见 `dev: docs/doc-discipline.md`（全局主本）。
> **新增 / 改名 / 迁移自研文档 → 同批更新本索引与仓根 `AGENTS.md`**；无 pointer 触达 = 不存在。
> 双语例外（有意为之）：`docs/agents/` 与 `docs/plan/` 下的 fork 侧文档**只维护中文版**，不建 `docs/en/` 对应文件。

## 自研文档

| 文档 | 分级 | 定位 | 状态 |
|---|---|---|---|
| [../managed-playback.md](../managed-playback.md) | L1 权威 | 托管播放服务契约：本仓责任区 = 当前项准备 / 固定表示与票据化媒体服务 / 听音事件 / BFF 交接状态机 / ingest；**LX06 队列与命令仲裁归 bridge，本仓不建第二队列**。接口定义见 `docs/swagger.json`（`/managed/*` 与 `/media`） | 现行；跨项目主 spec = `repos: open-xiaoai/.scratch/music-voice-managed-playback/spec.md` |
| [../unified-music-library.md](../unified-music-library.md) | L1 权威 | 统一音乐库 Songloft 侧契约：布局与索引边界、整理器/CLI/触发/待入库与 promote、本地检索契约、managed prepare local、下载模板与落点、点播触发下载；`/api/v1/library/*` 与 `/library` | 现行（S-01~S-07 实现）；跨项目主 spec = `repos: open-xiaoai/.scratch/unified-music-library/spec.md` |
| [../plan/songloft-deployment-and-integration-20261028.md](../plan/songloft-deployment-and-integration-20261028.md) | L3 计划 | NAS 部署现状与生态集成调查：与 musicdl（kwqq-api）、open-xiaoai（bridge + LX06）的交互关系、能力面与缺口 | 2026-10-28 基线；**结论为该时点取证，现状以代码与 NAS 实测为准** |
| [../plan/dlna-lyrics-follow.md](../plan/dlna-lyrics-follow.md) | 墓碑 | 🪦 已迁至 `repos: open-xiaoai/docs/plan/pending-followups/SL-001-dlna-lyrics-follow.md` | **勿据其判断现状** |
| [../adr/0001-upstream-doc-fork-divergence.md](../adr/0001-upstream-doc-fork-divergence.md) | L1 权威 | 上游文档 fork 分歧登记：9 个被改上游文件的逐个判定 + `AGENTS.md` / `AGENTS.en.md` 受控例外条款 + 同步策略 | 已定案（2026-12-13）；**每次上游同步后重跑其差异表**，新增被改上游文件必须登记 |
| `../design/*.html` | L6 生成 | 设计稿：`library-search-consolidation` · `vinyl-groove-palette-options` · `vinyl-kugou-concept` · `vinyl-rotation-comparison` | 静态产物，无索引必要 |

## 归属判定（怎么区分上游 / 自研）

```bash
# 上游已有文件清单
git -c core.quotepath=false ls-tree -r --name-only upstream/main -- docs/
# 本地被改的上游文件（必须全部登记在 docs/adr/0001）
git -c core.quotepath=false diff --stat upstream/main HEAD -- docs/
# 自研文件 = 本地有、上游无
comm -13 <(git ls-tree -r --name-only upstream/main -- docs/ | sort) <(git ls-files -- docs/ | sort)
```

**子模块文档不在本索引范围**：`clients/*` · `plugins/*` · `tools/*` · `integrations/*` 共 21 个子模块，各自根目录的 `AGENTS.md` / `README.md` 归子模块仓管，父仓只记指针。

## 跨仓指针

| 主题 | 去向 |
|---|---|
| 本仓待办 / 活项 | `repos: open-xiaoai/docs/plan/pending-followups.md` **SL 区**（详情一条一文件在同目录 `pending-followups/`） |
| 音乐生态路线图 | `dev: docs/projects/MUSICDL/music-ecosystem-roadmap.md` |
| 文档纪律（全局主本） | `dev: docs/doc-discipline.md` |
| 文档纪律（工作区细则从属篇） | `repos: open-xiaoai/docs/agents/doc-discipline.md`（只加严不放宽） |
| 逆向过程层 | `dev: reverse/`（取证 / 实验 / 假设台账；事实提升回 `repos: <p>/docs/devices/<device>/`） |
