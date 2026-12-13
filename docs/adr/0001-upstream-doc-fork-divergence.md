# ADR-0001 上游文档 fork 分歧登记（songloft）

> **状态**：已定案（2026-12-13）｜**分级**：L1 权威（就地修订 · 不勘误不追加）
> **判据**：`dev: docs/doc-discipline.md`「上游 fork 文档不改」；用户 2026-12-13 裁决：**涉及 fork 代码的上游文档改动，接受为 fork 分歧并补 ADR 说明**。

## 背景

`songloft` 是 `songloft-org/songloft` 的 fork（`origin` = jndavidz/songloft，`upstream` = songloft-org/songloft，主干 `main`）。
本地对 **12 个上游已存在的文档文件**有改动（9 个手改 + 3 个 swag 生成物）。全局纪律要求上游文档不改，因此逐个判定归属并登记。

## 裁决

**全部 12 个文件都涉及 fork 代码事实，接受为 fork 分歧，不回滚。**

判定依据（VERIFIED，`git -c core.quotepath=false diff --numstat upstream/main -- <文件>`，2026-12-13）：

### 手改的 9 个文件

| 上游文件 | 改动量 | 改动内容 | 判定 |
|---|---|---|---|
| `AGENTS.md` | +54/−8 | fork 侧指针块：统一 L0 头 + 路由 2 行 + Agent skills + 部署唯一权威 + fork 侧文档体系 | **受控例外**（见下） |
| `AGENTS.en.md` | +54/−8 | 同上英文版（与中文版 hunk 对称） | **受控例外** |
| `docs/architecture_backend.md` | +1/−1 | 迁移编号 `0041`→`0046` | 涉及 fork 代码（本地迁移编号与上游冲突，合入时重编） |
| `docs/en/architecture_backend.md` | +1/−1 | 同上英文版 | 涉及 fork 代码 |
| `docs/issue-546.md` | +1/−1 | 同类事实订正 | 涉及 fork 代码 |
| `docs/en/issue-546.md` | +1/−1 | 同上英文版 | 涉及 fork 代码 |
| `docs/js-plugin-development-guide.md` | +3/−2 | `minHostVersion` fail-closed、`capabilities` 宿主能力、插件票据由百年改为 1 小时代次票 | 涉及 fork 代码（插件执行门与凭据 S-02） |
| `docs/pitfalls.md` | +20/−1 | 「新增上下文类型必须前后端同批落地」+ 插件执行门与凭据踩坑 | 涉及 fork 代码（`browse` 上下文、插件票据代次） |
| `docs/en/pitfalls.md` | +22/−1 | 同上英文版 | 涉及 fork 代码 |

### swag 生成物 3 个（非手改）

| 上游文件 | 改动量 | 来源 |
|---|---|---|
| `docs/docs.go` | +962/−97 | `make swagger` 重生成（fork 侧路由与类型变更） |
| `docs/swagger.json` | +962/−97 | 同上 |
| `docs/swagger.yaml` | +571/−9 | 同上 |

生成物**不手改**：改源码 → `make swagger` → 入库。同步上游时若上游也重生成，按「改源再生成」处理，不做文本合并。

## 受控例外：AGENTS.md / AGENTS.en.md

上游 AGENTS.md 属**指令文件**（agent 每轮自动加载）。fork 侧若不承载任何路由，agent 无法发现自研文档体系
（`docs/agents/` · `docs/plan/` · `docs/adr/`）与全局纪律。因此这两个文件**允许承载 fork 侧指针块**，但必须满足：

1. **不改上游正文语义**：只追加 / 改写 fork 侧路由与纪律指针，不删除上游原有判据；
2. **自有内容有独立真源**：仓级权威内容写在自研路径（`docs/agents/README.md` 为自研文档 L2 索引），AGENTS.md 只做路由；
3. **中英对称**：fork 侧指针块在两个文件里 hunk 对称（当前各 6 个 hunk、+54/−8），改一侧必须同步另一侧；
4. **同步冲突时以本 ADR 为准**：上游重写 AGENTS.md 时，按本 ADR 的例外口径重新合并，不整文件覆盖。

## 已知上游腐坏（登记，不修）

| 位置 | 现象 | 处置 |
|---|---|---|
| `AGENTS.md`「构建与部署」节里指向 `docs/quick-start.md` 的「快速开始」链接 | 目标在本仓与上游树都不存在（该页由根 `README` 生成、未入库） | 按「不改上游正文语义」不修；登记在 `repos: dual-pc-infra/check/known-rot.txt`，门禁据此豁免这一条，不掩盖其余检查 |

## 同步策略

- 只走 `main` 上 `git fetch upstream && git merge upstream/main`（**merge，不 rebase**）；再 `git merge main` 回工作分支。
- **永不 push upstream**。
- 每次同步后重跑本 ADR 的差异表：新增被改上游文件必须在此登记，否则视为违规。
- 取数命令：`git -c core.quotepath=false diff --numstat upstream/main -- AGENTS.md AGENTS.en.md docs/`（**必须加 `-c core.quotepath=false`**，否则中文路径被转义漏计）。

## 不做的事

- 不因「上游文档不改」而回滚上述 12 个文件（回滚会丢失 fork 代码事实，文档与代码将不一致）。
- 不把 fork 侧**非代码事实**（如纯环境说明、纯流程约定）写进上游文档——那类内容一律写自研路径。
- 不手改 swag 生成物。
