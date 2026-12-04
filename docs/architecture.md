# 当前实现

This repository contains the native Go language server ([VERSION](../VERSION)).
The standalone Zed extension (`extension.toml`, `native-server-version`, and
adapter CI) lives in
[`lazysnail1024/zed-argo-workflows`](https://github.com/lazysnail1024/zed-argo-workflows).
当前版本与 pin 统一见 [分发版本表](distribution.md#independent-versions)。修改 main 上的源码
不会更新已发布的同名二进制；运行身份应以 `version --json` 的 `sourceCommit`、
`toolkitVersion`、`catalogHash` 为准。

## 目标与产品边界

服务先识别属于 Argo Workflows 的 YAML，再为当前文件提供 schema、本地语义、补全、
悬停和符号查询；已知跨文件引用支持定义跳转和引用查找。证明输入完整、绑定唯一且位置精确后，
才提供 Rename 与安全 Quick Fix。当前文件不必等待整个父目录扫描结束。

支持的八种 CRD、精确版本边界及 `auto` 的整份版本 schema 选择见
[多版本支持](multi-version-support.md)。Workflow、WorkflowTemplate、
ClusterWorkflowTemplate、CronWorkflow 有工作流语义；其余四种提供 schema 检查。
服务做本地静态分析，不连接集群，不执行控制器或动态表达式。普通 YAML 的通用语法诊断由
通用 YAML 服务负责。Chart `templates/` 中没有 Helm action 的普通 YAML 保留正常分析；
实际 Helm 源文件有独立、保守的只读导航路径，不被当作已渲染资源。只有用户显式选择
`render-check` 或 saved-chart Code Action 才会调用 Helm。

## 模块划分

### 原生入口与运行支持

| 模块 | 当前职责与入口 |
| --- | --- |
| [cmd/argo-workflows-ls/main.go](../cmd/argo-workflows-ls/main.go) | 分派 `version`、`check`、`serve --stdio`、`explain-config` 等命令；CLI 组装报告并冻结终止状态，统一报告完整性和退出码 |
| [tools.go](../cmd/argo-workflows-ls/tools.go)、[Unix](../cmd/argo-workflows-ls/process_unix.go)/[Windows](../cmd/argo-workflows-ls/process_windows.go) 进程支持 | 显式 `render-check`、`lint-official`；子进程超时、合并输出预算及进程组/Job Object 回收 |
| [internal/workspace](../internal/workspace) | 产品配置、scope/target 选择、候选文件和 Helm 边界、稳定有界磁盘读取、CLI 一次性收集及请求输入预算 |
| [workspace/render.go](../internal/workspace/render.go) | CLI/LSP 共用的只读 RenderRequest；profile、root/scope、源文件及有序 values 身份；收集和解析动作不启动工具 |
| [internal/rendercache](../internal/rendercache) | 默认生成目录的持有句柄、来源标记和精确库存；显式列出/删除，拒绝更改、外来文件及路径替换；自定义输出不进入所有权登记 |
| [internal/helmsource](../internal/helmsource/source.go) | 识别真实 Helm action，按原始字节位置投影受支持的字面量和简单标量；结构性 action、动态键或不明确身份拒绝导航；Identity 投影只用于选择显式 render 动作 |
| [internal/fileuri](../internal/fileuri/fileuri.go) | 本地绝对路径和 file URI 互转；包含 Windows 盘符及转义边界 |
| [internal/buildinfo](../internal/buildinfo/info.go) | 原生版本、源码身份与 Go build metadata 中实际链接的 toolkit 版本 |
| [compat](../compat/catalog.go) | 只读嵌入 catalog，解析支持版本、GVK/schema 映射、上游来源与 catalog hash |
| [internal/assets](../internal/assets/schema.go)、[compact.go](../internal/assets/compact.go) | 加载嵌入 schema；拒绝外部 schema 下载；精确版本在冷编译私有副本中共享相同子 schema，原始字节和元数据查询不变；缓存不可变编译结果，单许可限制冷编译并发 |

`internal/workspace/config.go` 管理 `.argo-workflows-ls.yaml`、默认命名空间、引用策略和
scope 的有效 target。`stream.go` 的 `Describe` 只读取配置元数据，`Candidate` 统一过滤
排除目录、嵌套 root 和符号链接，`ReadText` 执行单文件读取；内容包含 Helm action 的模板
进入单独的源导航路径，普通模板 YAML 继续按资源处理。
`disk.go` 仍服务 CLI 的一次性收集：先筛选 scope，再验证该文件的 target，不为未选中的
未分配文件验证无关默认值。`budget.go` 将所有 root/依赖闭包的文本记入同一请求预算。
磁盘读取会检查文件类型、读取前后身份、大小和时间；这能拒绝观察到的替换/并发写入，
并不宣称文件系统提供事务快照。[相关实现](../internal/workspace/stream.go)

### LSP 与持续索引

| 文件 | 所有权和职责 |
| --- | --- |
| [stdio.go](../internal/lsp/stdio.go) | JSON-RPC framing、能力协商、请求路由、UTF-16 更新、LSP document version 和 unavailable 状态；借用共享 Documents 的不可变 snapshot |
| [serve.go](../internal/lsp/serve.go)、[request.go](../internal/lsp/request.go) | 独占可变 session 和所有传输写入；轻查询与重请求各一条固定 lane，每条最多一个 active 和八个 queued 请求，另有一个诊断 worker；复制 snapshot/启动 worker 前准入，实际输入 proof 决定读结果是否可交付 |
| [catalog.go](../internal/lsp/catalog.go) | 会话级 catalog、root/file 状态；原子接受输入并失效索引；WorkQueue 调度、两个文件 worker、`Index.Begin/Reuse/Commit`、依赖失效传播 |
| [catalog_discovery.go](../internal/lsp/catalog_discovery.go) | 配置刷新、可恢复 Scanner、目录优先级、Membership 扫描轮次、删除确认、scope 完整性与进度日志 |
| [catalog_readiness.go](../internal/lsp/catalog_readiness.go) | 在现有 file record 上记录对 root/scope 计数的贡献；新增、失效、重绑、拒绝、任务完成和删除同步调整，完整性检查不再遍历全部文件 |
| [catalog_inputs.go](../internal/lsp/catalog_inputs.go) | Documents read ticket、依赖闭包物化、逆向依赖、root/scope/file proof、诊断完成确认 |
| [catalog_symbols.go](../internal/lsp/catalog_symbols.go) | 按最多 64 个文件身份分页借用不可变 DomainSymbol 摘要；锁外可取消扫描、有界排序与位置证明；不复制全目录 URI 或在 catalog 锁内扫描全部符号 |
| [publication.go](../internal/lsp/publication.go) | 先判断资源归属并清空无关 YAML 的诊断，再执行本地/外部诊断；区分配置不可用、真实未完成和非本产品文件 |
| [document_workspace.go](../internal/lsp/document_workspace.go) | 为被 exclude 或内部目录隔离的 `opened:<URI>` buffer 重新获取当前输入；Quick Fix 不会误选磁盘 scope |
| [query_cache.go](../internal/lsp/query_cache.go) | 在获取当前输入后复用完整 scope 的最终查询结果；身份包含方法/参数、文本、配置及索引候选 generation |
| [edits.go](../internal/lsp/edits.go) | Rename/Code Action 协议，版本化 WorkspaceEdit，延迟 resolve 的 token、输入 fingerprint 与安全性复查 |
| [explanation.go](../internal/lsp/explanation.go) | 从当前 buffer/catalog 派生只读分析解释，区分文件和 scope 完整性；显式 source action/command 及标准错误 data，复用实际 prepareRename 检查，不保存第二套状态 |
| [reference_candidates.go](../internal/lsp/reference_candidates.go) | 为 namespace 未知的静态外部资源调用展示同名候选及只读打开动作；按当前源、配置、目标 revision/hash 重新验证并复用 catalog 发布 proof，不建立跨资源绑定 |
| [helm.go](../internal/lsp/helm.go) | 对受支持的 Helm 字面源提供原文件坐标的 Definition；同 chart 的静态目标才参与绑定，其他源查询保守返回空结果 |
| [render.go](../internal/lsp/render.go)、[workspace/chart.go](../internal/workspace/chart.go) | 发现最近祖先 Chart，创建并复核 saved-chart action；仅执行命令时调用有界 render 回调，检查未保存/过时输入并按客户端能力打开生成 YAML |

`initialize` 声明增量文本同步、UTF-16、补全、Hover、Definition、References、
DocumentSymbol、WorkspaceSymbol 和 workspace folder 变化；编辑能力还受客户端的
`workspace.workspaceEdit.documentChanges` 能力约束。实际 Helm 源不提供 schema 成功、
Completion、References 或 Rename；简单标量投影不等于运行 Helm。显式 render 命令生成
独立缓存目录和来源记录，诊断指向渲染结果。具体协议分支以 [stdio.go](../internal/lsp/stdio.go) 和
[edits.go](../internal/lsp/edits.go) 为准，未声明的 LSP 功能不视为已实现。

### 工作流语义与编辑

领域代码位于 [internal/analysis](../internal/analysis)，文件按实际分析阶段协作：

| 文件组 | 领域职责 |
| --- | --- |
| [ownership.go](../internal/analysis/ownership.go)、[schema.go](../internal/analysis/schema.go) | 识别 API group/kind、多文档归属；将 schema 检查结果投射到源码诊断，区分 schema 缺失与分析失败 |
| [projection.go](../internal/analysis/projection.go)、[semantic_origin.go](../internal/analysis/semantic_origin.go)、[expansion.go](../internal/analysis/expansion.go) | 调用公共 `yamlvalue.Project`，保留 Workflow 归属/版本校验、每个逻辑结果的展开预算与缓存准入；语义节点使用精确/派生/共享来源，普通 YAML 继续使用原 CST 位置 |
| [local.go](../internal/analysis/local.go)、[references.go](../internal/analysis/references.go)、[arguments.go](../internal/analysis/arguments.go)、[depends.go](../internal/analysis/depends.go) | 本地模板、参数和输出绑定，调用实参与 DAG/steps 依赖等静态规则 |
| [expressionreferences.go](../internal/analysis/expressionreferences.go) | 使用 Expr lexer/parser/AST 识别表达式引用和位置；不执行表达式，错误格式化补丁单独记录 |
| [external.go](../internal/analysis/external.go)、[external_exit.go](../internal/analysis/external_exit.go)、[inherited_parameters.go](../internal/analysis/inherited_parameters.go) | templateRef/workflowTemplateRef、命名空间、clusterScope、继承及调用方依赖，按 scope 处理不完整或歧义绑定 |
| [index.go](../internal/analysis/index.go) | 将当前资源投射成共享 `index.Facts` 与脱离原文的 DomainSymbol 摘要 |
| [queries.go](../internal/analysis/queries.go)、[query_context.go](../internal/analysis/query_context.go)、[query_schema.go](../internal/analysis/query_schema.go) | 未完成 YAML 的临时查询上下文，调用公共 `Lookup/Values/AllowsKey/Type/SelectShapes`；Workflow 自己选择 release catalog 并组装补全/悬停，不保留私有完整 schema walker |
| [domain_queries.go](../internal/analysis/domain_queries.go)、[domain_external_completion.go](../internal/analysis/domain_external_completion.go)、[symbols.go](../internal/analysis/symbols.go) | 域内/跨资源名称补全、定义、引用和符号位置 |
| [reference_candidates.go](../internal/analysis/reference_candidates.go) | 仅为精确静态 `templateRef.name` / `workflowTemplateRef.name` 且调用方 namespace 未知的场景查询当前 scope 的同名 WorkflowTemplate；严格重查候选声明原文，保留重复项与枚举截断 |
| [definition_recovery.go](../internal/analysis/definition_recovery.go) | 仅普通 YAML 的 Definition 请求在原路径无结果时，尝试有界 EOF 流式集合恢复；完整模板集合及调用位置必须保留原文，临时结果不参与引用完整性、诊断、索引或编辑 |
| [edits.go](../internal/analysis/edits.go)、[quickfixes.go](../internal/analysis/quickfixes.go)、[localrename.go](../internal/analysis/localrename.go)、[pin.go](../internal/analysis/pin.go) | 源码编辑计划、YAML 标量编码、绑定安全性和版本 pin 修复；拒绝不精确或不安全的修改 |
| [local_edits.go](../internal/analysis/local_edits.go) | 在当前文档内模拟修复，要求资源身份、导出模板和外部调用边界保持不变；可证明局部安全时不等待完整目录，否则使用完整 scope 验证 |
| [externalrename.go](../internal/analysis/externalrename.go) | 按当前 CST 的光标位置选择局部或资源 Rename；静态 WorkflowTemplate/ClusterWorkflowTemplate 资源名及引用复用现有资源/调用模型，检查全 scope、唯一声明、精确来源、新名捕获与批量修改后的语义 |
| [invocation.go](../internal/analysis/invocation.go)、[preparse.go](../internal/analysis/preparse.go)、[facts.go](../internal/analysis/facts.go)、[facts_store.go](../internal/analysis/facts_store.go)、[external_facts.go](../internal/analysis/external_facts.go) | 单次分析复用、CLI 有界预解析、catalog/请求共享的有界解析事实交接及外部诊断复用；缓存不改变输入准入或完整性判断 |

普通 YAML 尾部一个无关流式值尚未闭合时，例如完整 `templates` 后的 `arguments: [`，
Definition 可在临时文本末尾追加最多两个 `]` / `}`，逐一严格解析六种候选。原文的任何字节
均不删除、覆盖或移动；若原文以空白行结束，可沿用最后内容行的缩进追加最多 256 个空格，
使闭合符保持合法缩进，所有追加字节共同受 5 MiB 输入预算约束。追加闭合符必须实际闭合
流式集合，不能成为字符串内容。资源 header 必须完整，包围模板的根与 spec 必须是 block
mapping；整个 `templates` 集合以及选中调用所属的 `spec` 直接成员必须与原文完整对应。
因此完整 `hooks` 可以导航，
只有追加闭合符才能补全的 `hooks` 仍拒绝。调用和声明位置使用原文范围，
已有 binder 还须证明唯一的本地 template 身份。损坏触及模板集合、动态或继承目标不确定、
alias/merge 来源、重复声明等情况保守返回空结果。该路径不恢复任意 YAML 错误，也不扩大
Helm、References、DocumentSymbol、Schema 或 Rename/Quick Fix 的证明范围。临时候选
不读写解析事实缓存或域索引，返回位置仍由当前原文快照计算并接受既有 LSP 新鲜度检查。

namespace 未知时，显式分析解释中的 `referenceCandidates` 和
`source.openReferenceCandidate` 动作可展示当前 scope 的同名 WorkflowTemplate。
展示项携带 kind、name、namespace、文件位置及 `TARGET_UNKNOWN` 原因，始终说明 binding
unproven；已知 namespace、`clusterScope: true`、动态或派生调用来源不进入此路径。
索引查询最多保留 1000 个同 kind 的名称子串匹配，再严格筛选同名并最多展示 20 项；任一
截断都保留 `truncated: true`，不同文件或同文件不同文档的重复声明不会按名称去重。
候选声明需要当前严格 YAML 的精确原文位置，普通引号内的名字按 UTF-16 映射到客户端；
不能精确展示的声明使枚举 `complete: false`。已知的新鲜候选可在 scope 尚未就绪时展示，
但 `scopeComplete` 与枚举 `complete` 均为 false。枚举完整不等于绑定或引用完整。

候选动作只携带脱离源码的输入/目标身份；resolve 与 execute 都重新读取当前候选，检查
源版本、配置、scope、目标 revision/hash 和位置。命令不会产生 WorkspaceEdit，也不改变
Definition、References、Rename 或 Quick Fix 的身份规则。支持 `window/showDocument`
的客户端收到带精确 selection 的打开请求；其他客户端收到 Location 和手动打开说明。
命令不把发送请求当作已经打开。候选文本读取和索引遍历继续使用既有请求预算及取消路径；
最终响应、消息和打开请求由同一 owner proof 一并决定是否交付。

## 公共依赖与隔离边界

[go.mod](../go.mod) pins the published release `v0.0.1-alpha.2` (full commit
`2668c0767ff7fa23610306031593d2c1a272966e`).
[toolkit.lock.json](../contracts/toolkit.lock.json) records the source, Go module
ZIP, and contract SHA-256 digests (`published: true`); builds use the pinned
module version and committed vendor without a sibling checkout or local `replace`.
[toolkit-design-6.md](../contracts/toolkit-design-6.md) is the hash-verified API
contract.

| 共享能力 | 本仓落点 | 留在 Workflows 的决策 |
| --- | --- | --- |
| `source` | workspace、analysis、LSP 共同使用不可变 Snapshot/Revision/Span 和 UTF-16 映射 | URI 本地路径政策、LSP version、配置与资源限额 |
| `yamlview` | analysis 的语法视图和原文位置查找 | 哪些 GVK 属于 Workflows、schema 和诊断 |
| `yamlvalue` | `projection.go`/`query_context.go` 的严格有效值与 alias/merge 来源；`Shared` 标记共享来源 | 显式 tag 拒绝策略、GVK/版本门槛、跨资源逻辑展开总预算；动态 Argo 值不由 YAML 投影求值 |
| `schemaquery` | 直接查询 `jsonschema/v6` 已编译图，按有限兄弟约束筛选候选、类型和可用 key | 离线 catalog、版本选择、Kubernetes/Argo 语义、LSP 文案和可修复条件；公共错误不会触发第二套 walker |
| `edit` | analysis 产生编辑计划，LSP 输出 WorkspaceEdit | Rename/Quick Fix 可行性、候选唯一性、配置 identity 和客户端能力 |
| `workspace.Documents` | `newCatalog` 创建唯一实例；`session.accept` 在 catalog 锁内接受通知并同步失效；`readSnapshot` 使用 BeginRead/PublishRead | LSP document version、资源拒绝和恢复策略，当前输入的索引失效 |
| `workspace.Scanner/Membership` | `catalog_discovery.go` 有界枚举；open/change/close/watch 记录 observation，完整且当前轮次才能 sweep | root 归属、exclude、Helm、配置 epoch、scope 完整性与 Ready/Limited 判定 |
| `workspace.WorkQueue` | `catalog.go` 按 URI 合并优先级和运行中后续事件；worker 等待 Wake 并保证 Complete | 当前文件/相关目录优先级、具体任务内容、两个 worker 与各项预算 |
| `index.Index` | `analysis.Summarize` 产出符号、引用、未解析依赖和 digest；`SymbolsWithPrefixContext` 在候选上限前按不透明 key 前缀筛选，并约束累计访问量和取消 | key 编码、namespace/kind、依赖闭包、缺失/歧义语义和最终发布 proof；截断的修复候选不进入安全编辑 |

依赖方向是 Workflows → toolkit 公共包。toolkit 不回调 Workflows 的领域逻辑，不依赖 LSP、
Zed、Argo schema 或这个仓库；Workflows 与 Argo CD 插件互不 import。
两者可以使用相同共享源码，但各自拥有独立文档状态、索引、配置、资源判定、schema 和发布周期。
Expr 与 JSON Schema 是本仓实际使用并单独记录补丁的依赖，不因使用 toolkit 而隐去其来源。
公共包没有 Argo 资源注册器、通用 Rename 服务或 LSP 调度器。固定版本 schema 的未知字段
识别仍由 [fields.go](../internal/analysis/fields.go) 读取产品 schema 元数据，不能声称所有产品规则都已公共化。

公共投影可以省略 CST 已证明安全的尾部 ASCII 注释，减少多个分析阶段重复解码的成本。
原文档字节必须与快照匹配；含 TAB 的文档保留完整范围，非 ASCII 或控制字符仍留给严格解码器。
原 `Span`、块标量内容和来源坐标不变。插件的文件大小、open buffer 与请求总输入预算仍按原始文本计费，
不能使用缩短后的 `ContentSpan` 放宽配额。

## 输入、扫描与查询如何协作

1. **输入有唯一权威。** 已打开文档的文本、revision、读票据及总 open bytes 归 Documents。
   LSP buffer 只保留借用 snapshot、协议 version 和 unavailable；不同 revision 的计数和 LSP version
   不混用。同一 didChange 中的 UTF-16 edits 按顺序解释，整体成功后才提交；旧 version 或非法范围不覆盖当前输入。
2. **失效先于异步任务。** `session.accept` 在同一锁内更新 Documents 和 catalog。
   接受文件变更或发生资源/容量拒收时推进 stamp 并撤销旧位置；worker 提交需核对当前 root 对象、epoch 和 stamp。
   旧 version 和非法范围更新被忽略，不属于这类已接受变更。
   删除 workspace root 只撤销索引成员资格，仍打开的 buffer 继续由 Documents 保存。
3. **当前文件先响应。** 当前 buffer 的本地诊断独立于全目录扫描；当前文件/相关目录提升优先级。
   关闭文件的前台请求只等待 root 配置元数据，随后读取所需文件，不等待全量发现。
   后台 catalog 使用会话 context，文件任务与前台请求分别受五秒 deadline 约束。
4. **扫描可继续。** `Scanner.Next(ctx, 64)` 每次最多 64 个工作单位（包括目录打开和非 YAML 项），
   context 预算为 50 ms，不能硬中断阻塞的 OS 调用；每 root 最多 64 条目录提示。
   批次的路径先被接纳或记为失败，才公开 Done。WorkQueue 保管 ready、overflow、running 和合并后续任务，
   不另存一份 discovery backlog，也不每 10 ms 遍历全部文件补队列。
5. **只有完整扫描能确认缺失。** Membership 的 observation 覆盖扫描期间的 open/change/close/watch；
   必须仍是当前 root/epoch，且 scanner 成功 Complete，才能清除未见文件。
   scope A 的文件失败可以只影响 A；枚举失败或成员 scope 尚未知会影响整个 root 的完整性。
6. **前台只取需要的源码。** 正向闭包用于定义和普通调用方诊断；References/安全编辑按需要加入逆向依赖。
   scope 尚未完整时可返回已知正向候选。领域分析对未证明的缺失保留 unresolved 的 Information。
   确认资源缺失为 Error 要求 closed 策略、完整 scope 和已知 namespace/cluster 身份；
   References 要求所选 scope 完整且本地/外部合并绑定唯一，安全修改也要重新证明完整性与绑定。
   `opened:<URI>` 的隔离 scope 不会被重新绑定到另一个磁盘 scope。
7. **错过 watcher 也会收敛。** 一轮结束约 30 秒后开始下轮枚举并读取关闭文件，内容相同复用摘要，
   同 size/mtime 的字节变化也能被发现。查询重新获取已知依赖；完全未知的新文件由维护扫描发现。
   维护扫描本身有 I/O，不承诺无成本。
8. **发布和查询分别确认。** 只有接受的诊断 publication 能确认外部诊断已完成；普通 query 不修改此状态。

只读解释的字段由当前不可变 snapshot、有效 target 和 catalog readiness 生成；根、配置和
文档版本沿用现有请求 proof 检查。显式 command 使用 `window/showMessage` 展示结果，只有
用户请求时才发送。领域安全拒绝由 [analysis/explanation.go](../internal/analysis/explanation.go)
的类型化原因携带，原因码在拒绝发生的位置创建，不从错误字符串反推。解释中的可用状态不
作为编辑凭据；实际 Rename 仍重新运行相同检查。
   本地诊断先发后，scope 完整时补发外部诊断。结果带 root epoch、scope generation、file stamp/hash，
   失效后不能发布旧位置或恢复旧 Quick Fix；无变化的 Ready→Ready 不反复刷新全部已打开文件。

这些行为的直接依据是 [catalog](../internal/lsp/catalog.go)、
[扫描实现](../internal/lsp/catalog_discovery.go)、[输入与 proof](../internal/lsp/catalog_inputs.go)
及 [catalog 测试](../internal/lsp/catalog_test.go)。

### 当前请求的独立性与完整性证明

Hover、Completion 和 DocumentSymbol 使用轻查询 lane；其余请求使用重 lane。
两条 lane 各自至多一个运行请求、八个排队请求，取消不会在 worker 退出前释放运行槽。
这是固定请求准入，不是可扩展任务框架；两条 lane 仍共享进程内存和冷 schema 编译许可。

只读文档请求记录当前 buffer 的 revision/version、root 对象/epoch、有效设置，并在返回时
复核实际读取文件与 scope 的 proof。其他 scope 的编辑不会仅因全局 session epoch 改变而
取消当前有用结果。跨 epoch 的只读结果即使仍可交付，也不能把旧 query cache、解析 facts
或 external facts 写回当前 session；编辑请求继续要求严格的 session epoch。
[请求身份](../internal/lsp/request.go)、[交付与缓存](../internal/lsp/serve.go)

scope 就绪检查读取 root 的扫描完成状态、未知成员计数和目标 scope 的 unready 计数，
不为每次查询遍历全部文件。计数由现有 file record 的贡献派生，更新和撤销均在 catalog 锁内完成；
没有第二份资源注册表。空 scope 的 generation 来自它的成员状态，不借用其他 scope 的变化。
[完整性计数](../internal/lsp/catalog_readiness.go)

关闭文件读取若发现漏 watcher 的内容变化，会撤销旧索引并安排重建，同时只撤销该文件所属
scope 的完整性证明。此次读到的新内容仍可用于已知正向导航；需要完整闭包的缺失诊断、引用查找
或编辑不能把它当作完整索引。读取发布与 hash/stamp 绑定在同一 catalog 锁内完成，第二次新字节
观测会撤销仍在解析旧字节的票据；被动重排队和同字节索引追赶不递增输入 stamp。
返回 proof 保留实际 read 的身份，后续 watch 变化仍会拒绝旧结果，包括同字节通知。
同 URI 的磁盘读取至发布窗口使用可取消的短期占用，避免后台读取反过来撤销前台票据；
不同 URI、解析和索引不受该占用串行化，磁盘 I/O 不持有 catalog 锁。
[关闭文件自修复](../internal/lsp/catalog_inputs.go)、[并发读验证](../internal/lsp/catalog_query_repair_test.go)

后台索引完成的不可变 CST/投影与前台完成的解析结果进入同一个可选 `FactStore`。所有文件和
scope 共同使用 8 MiB 文本、512,000 节点上限；同 URI 替换，最近最少使用的条目先释放，session
不另存第二份持久批次。恢复前仍重新获取当前输入并比较 URI、revision、完整字节和 target version，
不会恢复旧配置、诊断、绑定结果或完整性结论。每个逻辑结果仍独立计算 alias/merge 展开准入；
超缓存预算仅放弃复用，不减少分析输入或放宽拒绝条件。保存由成功且当前的索引票据或请求 proof
验收；树计费在 worker 中完成，owner 保存时不重新遍历 CST。

打开文档的查询先取得当前 buffer 和配置 header proof，再向同一个 FactStore 恢复精确身份
匹配的事实，避免在最终查询结果缓存之前重复解析已经接受的源文本。关闭文件仍执行当前
磁盘读取后才恢复；合成/恢复查询文本仍调用 parser，直接查询投影也仍执行。命中最终结果
不代表这些前置工作为零，解析复用也不承诺减少投影、Schema 查询或领域检查。

### 资源索引表达什么

资源 key 为 `[kind, effective namespace, name]`，scope 使用配置 target ID。
ClusterWorkflowTemplate 不带 namespace；一个 YAML 文件可以有多个资源。
未找到的静态 target 仍进入依赖集合，后续创建、删除或变成歧义时可让调用方失效。
精确的独立标量记录可跳转 span；alias/merge 等派生或共享来源保留语义依赖，不伪造编辑位置。

digest 包含资源 spec 和 target/namespace/reference policy。仅注释变化可以更新位置而不改变语义签名；
模板参数、输出、继承等变化会沿依赖传播，并按 key/URI 去重。
`Index.Reuse` 仅在当前票据下、字节和有效配置未变时恢复 pending facts；旧位置在恢复/重建前不可见。
catalog 不另存 previous facts 副本。索引本身不证明目录完整，也不替插件解释 key。
[摘要实现与测试](../internal/analysis/index.go)、[行为测试](../internal/analysis/index_test.go)

候选修复先按 `[kind, effective namespace]` 的 key 前缀过滤，再应用 1,000 项上限。
因此无关 kind/namespace 的符号不能挤掉当前候选。公共 Index 只比较不透明前缀；
候选达到上限时显式拒绝依赖全量候选的修复，不把截断列表视为完整集合。

## 安全修改的证明范围

| 操作 | 当前证明和限制 |
| --- | --- |
| 当前文档 Quick Fix | 先模拟 schema/本地语义，资源身份、导出模板和外部引用边界必须不变；before/after 使用独立逻辑结果预算。可证明局部安全时不等待全目录，否则再检查完整 scope |
| 延迟 Code Action resolve | 复核原 snapshot revision、有效 target/config 与动作指纹；本地动作只依赖其实际文档/配置，完整 scope 动作保留 scope generation；无关 scope 的编辑不使已证明局部的动作失效 |
| 本地名称 Rename | 沿已有模板、参数、任务和输出绑定计算修改，要求精确位置与无新语义错误；普通 metadata/prose 不因字符串相似而被修改 |
| 资源 Rename | 只覆盖 WorkflowTemplate/ClusterWorkflowTemplate 的 `metadata.name` 及静态 `templateRef.name`/`workflowTemplateRef.name`；closed 策略、完整选定 scope、唯一声明、已知 namespace、精确独立来源及全部受影响文件的打开版本均必需 |

资源 Rename 使用当前资源/外部调用模型重新列举全部引用；动态引用、未知 namespace、未建模的
nested/inline 引用、schema-only 资源或共享/派生来源会阻止证明完整性。所有替换先一起应用到
临时快照，然后比较修改前后的调用到声明身份，拒绝已有声明冲突以及把原未解析引用捕获到新名称的情况，
再执行整个 scope 的错误增量检查。数字或 YAML 布尔字样的新名称通过标量编码保留字符串类型。

LSP 只返回带版本的 `documentChanges`；客户端如何原子应用多文件编辑由客户端实现决定。
服务不直接写用户文件，不提供通用 Kubernetes 资源 Rename，也不把部分正向导航结果当作安全编辑证明。
[局部边界](../internal/analysis/local_edits.go)、[资源改名](../internal/analysis/externalrename.go)、
[版本化编辑与 resolve](../internal/lsp/edits.go)

## 预算与生命周期

| 项目 | 当前上限或生命周期 |
| --- | --- |
| 单资源文本 / 配置文本 | 5 MiB / 1 MiB |
| 权威 open text / 每个请求保留的全部输入文本 | 各 128 MiB；请求先预留所有 open buffers，再计入关闭依赖；借用 open snapshot 不重复收费 |
| catalog 文件 / Documents entries | 100,000 / 100,002 |
| 索引符号 / 引用与依赖 / 逻辑字符串 | 1,000,000 / 2,000,000 / 128 MiB |
| 域符号摘要 | 总量 64 MiB、1,000,000 项；单文件构造 8 MiB |
| WorkQueue | ready 512；outstanding 100,002，含 overflow/running；文件 worker 2 |
| LSP 请求准入 | 轻/重两条固定 lane，各一个 active、八个 queued；另一个诊断 worker；每个 worker 五秒 deadline |
| CLI 一次性目录收集 | 最多 50,000 YAML 候选；五秒分析 deadline |
| YAML 投影与 schema 查询 | 每文档至多 100,000 展开/访问节点，单标量 1 MiB；alias/merge 的同一逻辑结果累计 100,000 有效节点；公共查询遵守其 work/depth 预算 |
| 请求内解析复用 / 可选跨 worker 解析事实 | 50 MiB / 全 catalog 与 session 共用 8 MiB 文本和 512,000 节点；超出可选缓存不扩大输入预算 |
| 外部诊断事实复用 | 最多 20,000 keys / 4 MiB；候选集合参与身份 |
| 名称候选 / workspace symbols | 1,000 / 20,000；修复/补全候选截断明确拒绝，workspace symbols 保留 URI/文件内顺序的前 20,000 项；冷索引不承诺全量结果 |
| 符号查询工作量 | 单请求最多 1,100,000 次文件/符号访问，含零命中；覆盖既有 100,000 文件与 1,000,000 符号容量；候选查询在多个 key/scope 间累计，不因解析缓存重置而重新授予预算 |
| 展示符号分页身份 | 最多 100,000 个 URI 槽位及 file record 中的槽号；移除 swap-delete 并撤销旧游标，追加不扩展已开始的查询；不复制第二份符号表或关闭文件全文 |
| 冷 schema 编译 | 一个可取消等待的许可；暖命中直接使用不可变缓存，失败不缓存 |
| LSP Go 软内存目标 | 288 MiB；保留更低的调用方限制，结束恢复原值；不等于进程 RSS 上限 |

Documents 和 catalog 文件条目不缓存关闭文件正文；唯一可选解析事实存储在上述总额内保留精确原文
及不可变解析对象，命中也不能替代新的磁盘读取。临时 Workspace、解析 context 和 buffer map 随 worker 释放；
摘要名称、容器名和编辑字符串复制所需片段，避免小 substring 持有整份旧原文。
资源或容量拒收会标记 unavailable，不能退回旧 buffer 或磁盘并声称成功；完整替换或 close/reopen 可恢复，条目数耗尽也不会终止服务。
旧 version 或非法 UTF-16 更新则被忽略，已接受快照保持有效，这与资源拒收不同。
内存预算覆盖的是明确对象，C parser、编译临时图、嵌入数据和 Go heap headroom 仍需要实际进程测量。

展示符号包含模板、参数等领域声明，不等于共享 Index 中只记录资源身份的绑定符号。
查询 worker 在初始取样和分页时可取消等待 catalog 锁，逐文件/逐符号计费；
失败不返回可被误作完整结果的候选。输出仍受 20,000 项上限，最终由协议所有者按既有
root epoch、文件 stamp/hash 证明交付；这不宣称所有 catalog writer 或协议交付步骤已经改成可取消。
worker 只携带证明，不重复建立证明分页或提前复核；提前检查无法替代交付时的唯一 fence。
资源修复与补全使用 Toolkit 的 `SymbolsWithPrefixContext`，只接受无错误的完整扫描；
领域 namespace/kind 过滤与候选唯一性仍由本仓解释。
[实现预算](../internal/workspace/budget.go)、[LSP 内存策略测试](../internal/lsp/memory_test.go)、
[CI 资源验收](CI.md)

## 实际工作观测

`ARGO_WORKFLOWS_LS_TRACE=1` 为默认关闭的 stderr 观测开关。每个请求、输入接收、后台索引
文件、配置刷新和诊断批次分别持有计数 context；并发 parser 使用固定原子计数器，不用进程
总量相减推测前台工作。关闭时，计数入口在 context 查询、分配和读时钟之前返回。
记录不保存正文、配置或 URI 清单，也不增加缓存、输入状态机或外部遥测服务。
[计数定义](../internal/worktrace/trace.go)、[请求生命周期](../internal/lsp/serve.go)

| 字段 | 计数边界 |
| --- | --- |
| `readAttempts` / `readFailures` | 有界输入获取及其失败终态，包括 stat、预算、身份或稳定性拒绝；配置不存在也保留失败 open 的成本，默认配置仍可正常使用 |
| `readFiles` / `readBytes` | 完成的实际字节读取次数及取得的字节数；后续稳定性拒绝不会抹掉已读取的工作，部分失败读取也计入 bytes |
| `parseCalls` / `parseBytes` | 每次产品调用实际 YAML parser 及其输入大小；普通、preparse、Helm、恢复和合成查询另有计数，命中 view 不算一次解析 |
| `projectionCalls` / `configDecodes` | 实际 YAML value 投影；配置 loader 的严格解码与字段存在性解码分别计数 |
| `schemaLoads` / `schemaCompiles` | 嵌入 Schema 的实际 JSON 解码与实际编译；请求调用、命中和冷编译许可等待分开记录 |
| `schemaQueries` | 产品调用 `Lookup`、`Type`、`Values`、`AllowsKey`、`SelectShapes` 的总次数及分类；不声称计量 Toolkit 内部遍历节点 |
| `domainPasses` / `domainResources` | 实际进入本地规则、外部解析准备或绑定收集，以及实际检查的资源；已有外部诊断事实命中另记，不伪装成重新执行资源规则 |
| `factsRestored` / `projectionsRestored` | 当前请求新接纳的精确文档 view 和投影；与 `resultCacheHits`、已发生的读取/解析分别记录 |

输入获取计数不包括目录枚举、生成缓存完整性检查和 Helm 子进程内部 I/O。`phase:index`
原有累计摘要保持原意。`parseBytes` 是提交给 parser 的输入大小，不表示取消前已处理全部
字节；`schemaLoadCalls` 只计 `Document` API 请求，实际 `schemaLoads` 也包含编译路径的
解码，两者不是简单的 attempts/hits 分区。`schemaQueries` 不包含 JSON Schema validation
或版本分支验证；`domainResources` 为每次进入检查的资源，一个 YAML 资源可在不同 pass 中
计数多次，不是唯一资源数量。request 的 queue 从准入到 goroutine 开始；service 到 worker 完成；
reply 与 release 相对准入分别记录。后台文件记录从实际开始处理计时，不声称观测了 Toolkit
WorkQueue 内部等待。显式取消先回复、后回收时，两段间隔分别保留；丢弃结果仍保留已发生的
计数。交付状态直接来自现有 owner 判断，计数不参与证明、调度或诊断。关闭进程或致命
transport I/O 可早于 worker 完成记录，因此这些记录不声称是完整进程总账。

前台 `start` 只表示 worker 已开始，不证明解析已发生。启用 trace 时，每个请求的首次实际
parser 调用入口另外发出一次 `parse-start`，包含请求身份、解析用途和提交的输入字节数，
不含正文。取消消费者观察该入口后再发送取消，并核对最终记录保留这些已提交的工作；
不靠固定延迟假定 parser 已开始，也不把解析前取消的零计数当作计数丢失。

正确性与节省工作分开验收。trace-off 必须给出相同结果；独立 inotify 仍要求外部查询重新读
选定关闭文件一次，其他 scope 零读取。合成/恢复补全和冷 Schema 编译作为正校准，避免遗漏
前置工作或全零计数被当成收益。编辑等价性实际应用版本化 Rename、补全和 resolve 后 Quick Fix，
比较独立全文预期、UTF-16/CRLF、其他 scope 和应用后的诊断/引用。延迟与 RSS 仍以现有外部
进程测量和原阈值为准；启用 tracing 的样本必须与同样启用 tracing 的基线比较。

## 构建、adapter 和发布隔离

| 边界 | 当前实现 |
| --- | --- |
| schema 生产 | [collect-catalog.py](../scripts/collect-catalog.py) 收集固定 upstream commit；[normalize-schemas.py](../scripts/normalize-schemas.py) 规范化、结构约束和内容去重；运行时只读取嵌入产物 |
| Go vendor | [vendor-native.py](../scripts/vendor-native.py) 恢复原生 parser 源码并验证 Expr/JSON Schema 补丁 hash；合同和 notice 随产物保留 |
| 原生交付 | [release.py](../scripts/release.py)、[package-native.py](../scripts/package-native.py) 产生可独立运行的原生包、身份与校验记录；[native.yml](../.github/workflows/native.yml) 验收，[release.yml](../.github/workflows/release.yml) 发布 |
| Zed extension | Maintained separately in [`lazysnail1024/zed-argo-workflows`](https://github.com/lazysnail1024/zed-argo-workflows) (`src/adapter.rs`, `src/distribution.rs`, `src/identity.rs`, standalone Cargo crate, WASI component, and `.github/workflows/ci.yml` / `release.yml`); does not build Go or embed domain analysis or schemas. |

原生构建不 import Rust/Zed 或读取 adapter 版本；adapter native pin 可以来自另一个原生源码 commit。
安装器在最终 `.gen2-*` 目录完成 hash 和 identity 验证后创建 `.complete/`，执行过的 EXE 不再被移动。
管理缓存每次使用都重新验证；细节和故障处理见 [分发与安装](distribution.md)。
[tests/native_isolation.py](../tests/native_isolation.py) 与 adapter 隔离测试检验这条边界。
验收分 Go 单元/race、真实 CLI/stdio、资源负载、WASI 安装运行时和真实 Zed GUI；
各自可证明的内容及命令统一放在 [CI](CI.md)，不把自动化通过写成 GUI 验收结论。
