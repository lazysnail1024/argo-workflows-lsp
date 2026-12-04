# 经验教训

这里只保留已经发生的问题、被验证的根因和当前防回归方法。
“用户故障”来自实际启动/编辑反馈，“CI 故障”来自真实构建或消费测试，
“审计/资源实验”来自有对照的复现；后者不写成已发生的线上事故。
实现分工见 [architecture](architecture.md)，运行命令与证据规则见 [CI](CI.md)。

## 1. Windows 验证成功后仍无法激活原生服务

**用户故障。** 用户先看到 `Cannot activate verified server: Permission denied (os error 2)`，
随后临时目录清理也失败。旧安装器在下载、hash 和实际运行 EXE 后才重命名整个目录；
Windows 不允许删除共享的句柄可以同时阻止移动和清理。确认的是此设计弱点，
原机器上哪个进程持有句柄没有被观察到；WASI 返回的数字不能直接当作 Win32 错误码。

**当前修复。** 预留最终 `.gen2-*` 路径，在该路径完成验证，最后原子创建 `.complete/`。
不移动已执行的 EXE，不替换其他进程使用的 generation；未完成的新目录不能被离线安装器误认为缓存。
每次复用仍检查类型、大小、hash 和原生身份；旧缓存布局独立验证。

**防回归。** 原 Rust `FakeHost` 不执行下载的 EXE，因而 Windows runner 通过也不能覆盖真实句柄行为。
现在同时检查原生 Rust 协议测试与 WASI 运行时：固定路径、未完成目录、并发安装、旧缓存和
受控 Windows 禁止删除句柄；后者仍不代表真实 Zed GUI 或原用户的句柄来源。
[`zed-argo-workflows` installer](https://github.com/lazysnail1024/zed-argo-workflows/blob/main/src/distribution.rs),
[WASI runtime test](https://github.com/lazysnail1024/zed-argo-workflows/blob/main/tests/cache_runtime_e2e.py),
[distribution ablation](https://github.com/lazysnail1024/zed-argo-workflows/blob/main/tests/ablate_distribution.py).

## 2. 普通 YAML 被报成 Workflow 分析超时

**用户故障。** adapter 挂到 YAML/Helm buffer 后，服务曾先获取 workspace、执行外部引用分析，
再判定文件是否属于 Workflows。配置错误会污染 Deployment/Application/values 文件；
一个慢 Workflow 耗尽共享发布 deadline 后，未访问的无关文件也收到 `WF_ANALYSIS_INCOMPLETE`。

**当前修复。** 先依据顶层 API group/kind 判断归属，并先清空外部 YAML 的诊断。
八种正向 GVK、quoted/flow identity、有界 alias/merge 和混合文档流都参与识别；
无法从损坏 YAML 确定归属时记日志，通用 YAML 服务处理语法诊断。真实 Workflow 超时和显式 buffer 拒绝仍可见。

**防回归。** 用无效配置、六 root 慢分析控制、八种资源和未保存的归属变化检查实际 stdio publication，
包括 Workflow 改成普通 YAML 后清空旧诊断；移除 ownership 检查必须触发指定失败。
[publication.go](../internal/lsp/publication.go)、
[归属测试](../tests/e2e/wf-diagnostic-ownership.py)、
[deadline 测试](../tests/e2e/wf-diagnostic-deadline.py)

## 3. 大目录发现绑定到一次请求的 deadline

**重构与慢 I/O 审计。** 原来编辑器按请求获取 workspace，持续输入会取消旧工作；
若把目录发现绑定到五秒 context，过期 context 和重复全目录读取会阻止索引持续收敛。
冷 workspace-symbols 的串行解析也曾在 CI 负载中超时。

**当前修复。** catalog 使用会话 context；单文件工作、前台请求和诊断 worker 各有自己的 deadline。
当前 buffer 本地检查和相关目录优先，前台只物化所需依赖；workspace symbols 使用摘要。
CLI 保留一次性收集，通过最多四个 parser、每批 64 KiB 的有界预解析改善吞吐。

**防回归。** `wf-persistent-slowio` 在真实单文件读边界加 15 ms，保留生产 deadline 并持续编辑，
要求 discovery 超过五秒后仍能 Ready；dense-resource 测试检查当前文件响应、完整收敛和进程 RSS。
[catalog](../internal/lsp/catalog.go)、[预解析](../internal/analysis/preparse.go)、
[慢 I/O 控制](../tests/e2e/wf-persistent-slowio.py)、[持续索引](../tests/e2e/wf-persistent-workspace.py)

## 4. 生命周期边界不能由重复状态“碰巧同步”

**重构审计反例。** 去掉 root/epoch 检查会让旧扫描删除新 root 的文件；
漏记 close observation 会把扫描后创建并保存的文件清掉；取消时 Done 不代表完整扫描。
root 移除也不能关闭仍由编辑器持有的文本。拒绝输入若不推进 stamp，尚未取得 index ticket 的旧 worker 仍可能交付。
这些是代码控制实证，不是另报一组用户事故。

**当前修复。** Documents 作为文本权威，WorkQueue 管理 ready/overflow/running，Membership 管理扫描观察。
输入接受与失效在同一 catalog 锁内完成；只有当前 root/epoch 的完整扫描能 sweep。
资源条目满后保留协议身份并报告 unavailable，释放槽位后的完整替换可恢复，服务不退出。

**防回归。** [catalog_test.go](../internal/lsp/catalog_test.go) 覆盖 UTF-16 顺序更新、非法批次原子性、
过时 version、配置 1 MiB、拒绝恢复、root 移除、obsolete sweep、close observation 和取消扫描。
[七个独立负向控制](../tests/e2e/ablate-shared-lifecycle.py) 先要求相同 Go 测试基线通过，
每个 mutant 单独编译并命中指定断言；编译失败、panic、超时和找不到测试不能算检测成功。

## 5. 查询返回正确，不代表外部诊断已发布

**审计中复现。** 前台查询曾推进外部诊断完成标志，使漏 watcher 的创建/删除在查询后不再触发应有诊断。
其他反例包括 scope 改名后保留旧依赖、候选资源新增却复用旧 completion、配置错误走错诊断路径，
以及 excluded buffer 的 Quick Fix resolve 重新获取了错误 scope。

**当前修复。** 只有被接受的 publication 确认诊断工作；query cache 在取得当前输入后使用，
并包含脱离源码闭包的候选 generation。配置错误有独立诊断，`opened:<URI>` 重新按当前 buffer 归属取得输入。
维护轮次恢复漏 watcher，同时无变化的维护不废弃仍有效的 Quick Fix。

**防回归。** 同时观察 query/no-query 客户端和真实维护轮次，检查无 watcher 的创建与删除、
空闲 token、配置修复和最终应用字节；I/O 测试确认本地查询零资源读、外部查询不读无关 scope。
[诊断确认](../internal/lsp/catalog_inputs.go)、[query cache](../internal/lsp/query_cache.go)、
[维护测试](../tests/e2e/wf-reaudit-reconciliation.py)、[动作测试](../tests/e2e/wf-reaudit-actions.py)、
[I/O 测试](../tests/e2e/wf-reaudit-query-io.py)

## 6. 文本相似不能证明绑定和可编辑位置

**语义审计反例。** metadata 的字面量曾被当作 Argo 引用，导致 Rename 修改普通 annotation，
或普通 prose 意外阻止 Rename。alias/merge、继承和动态值还可能具有语义依赖，但没有唯一可编辑位置。

**当前修复。** 域分析区分字段角色、标记表达式、原始引用和字面量；记录 exact/derived/shared 来源。
共享索引仅接受插件提供的 key/span，插件保留无精确位置的依赖，安全编辑重新证明作用域与绑定。
缺失 target 也必须保留依赖，才能在其后来出现时更新调用方。

**防回归。** 检查最终替换字节、未修改的 metadata、歧义拒绝和缺失资源创建后的失效，不能只检查“有返回值”。
[Rename 审计](../tests/e2e/wf-reaudit-rename.py)、[语义来源](../internal/analysis/semantic_origin.go)、
[摘要位置测试](../internal/analysis/index_test.go)

## 7. 逻辑缓存预算不能代表进程内存

**资源实验。** 关闭源码 LRU 在先读文件后查缓存，保留整份文本却没有省掉 I/O；
大目录试验触发既有 RSS 门槛。另一个真实 stdio 控制把 open text 填满后，
依赖闭包只计算自身文本，仍允许获取新关闭依赖。纠正预算后，并发冷 schema 编译和已结束 worker 的引用保留又暴露额外内存峰值。

**当前修复。** 移除 catalog 关闭文本 LRU，摘要复制所需短字符串；请求先预留所有 open buffers，
再为关闭依赖收费。冷编译一个许可，暖命中直达；完成 worker 释放 context/maps，编辑计划复制字符串。
LSP 使用 288 MiB Go 软目标并保留更低外部限制，不把此值描述为硬 RSS 上限。

**防回归。** 保持精确 128 MiB 输入、溢出拒绝、释放后恢复、摘要查询与真实进程 RSS 断言；
不要用删小 transport channel 或仅看缓存计数替代根因验证。预算耗尽时，独立本地修复仍可精确 resolve，
但不得打开关闭的依赖；跨文件 Rename 则因 scope 不完整拒绝。用实际文件打开事件核验零依赖读取，
再释放预算并要求同一 Rename 返回双方的精确版本化编辑，避免把所有操作一律拒绝误当作预算正确。
[快照预算测试](../tests/e2e/wf-bounded-snapshot-budget.py)、
[分配前预算](../tests/e2e/wf-preflight-budget.py)、
[冷编译许可测试](../internal/assets/schema_test.go)、[内存策略测试](../internal/lsp/memory_test.go)、
[大目录测试](../tests/e2e/wf-persistent-workspace.py)

## 8. 第三方错误格式化和编译队列也会成为热点

**性能审计/负载故障。** Expr 的错误指针缩进逐字符拼接产生二次分配；
JSON Schema 编译每次入队线性扫描 pending graph，增加冷启动成本并影响既有 CLI deadline。
它们发生在实际依赖路径，不能通过增加 timeout 掩盖。

**当前修复。** Expr 只将缩进构造替换为 Builder；JSON Schema 用 `urlPtr` map 查找并保留有序队列。
模块版本、词法/解析语义和错误坐标不变，原始输入、patch 和结果 hash 明确记录。

**防回归。** 再生成 vendor 必须走验证脚本；Expr 检查 ASCII/tab/multibyte/multiline 的精确错误文本，
schema 检查冷/暖加载、版本语义和原有 10,000 文件 deadline。
[补丁操作规则](VENDORED_PATCHES.md)、[Expr 精确文本测试](../tests/e2e/wf-expr-error-text.py)、
[表达式预算](../tests/e2e/wf-bounded-expressions.py)、[原负载消费者](../tests/e2e/wf-bounded-full.py)

## 9. 报告已完整，stdout 阻塞却改变退出码

**真实 CI 故障。** 分析在五秒内完成，较大的报告写入 stdout 越过 deadline；
写完后再次读取 `ctx.Err()`，把已发布 `analysisComplete: true` 的结果改成退出码 3。

**当前修复。** 分析结束时冻结终止状态，报告、target 完整性和退出码使用同一结果；
输出反压不会把完成的分析追溯改成超时，真正未完成的分析仍报告不完整并退出 3。

**防回归。** 真实消费进程读取首字节后暂停超过五秒，再排空 stdout；完整 JSON 成功/错误和 human
输出分别应返回 0/1/0。恢复旧检查的 mutation 必须命中三个 `exitMatchesPublishedOutcome` 断言。
[报告入口](../cmd/argo-workflows-ls/main.go)、[反压测试](../tests/e2e/wf-report-deadline.py)、
[真实超时/计数测试](../tests/e2e/wf-bounded-external-counts.py)

## 10. 多版本总耗时与单版本产品 deadline 要分开

**真实 CI 故障。** macOS Intel 的多版本消费者跑到 300 秒时只完成 121/146 个版本。
已完成的分析语义仍正确，其他套件也变慢；同一代码树的对比支持 runner 性能波动，
不能据此认定版本语义回归，也不能接受残缺报告。

**当前修复。** 将 146 个版本分成 37/37/36/36 四个串行 shard，每条命令仍 300 秒，
单版本子进程 watchdog 仍 20 秒，产品分析仍五秒。最终按锁定目录核对 146 版本、1,052 个
版本/资源对，无重复遗漏；最后 shard 保留其他 CLI/LSP 语义断言。
首轮合成自测还暴露 macOS `/var` 与 `/private/var` 路径别名，证据根统一 canonicalize。

**防回归。** 聚合验证器自测拒绝缺 shard、遗漏/重复版本、字符串 true、伪造 CLI 报告、
缺少原始输出、指标越界和身份不匹配；每个原生平台仍运行真实版本消费者。
[聚合验证](../tests/ci/run.py)、[自测](../tests/ci/test_multi_version.py)、
[版本消费者](../tests/e2e/wf-multi-version.py)

## 11. 测试本身会产生虚假通过或虚假失败

**CI 与消融控制中观察。** 仅凭子进程退出码、空结果或 truthy 字符串会误判通过；
编译失败/超时不能证明 mutation 被正确检测。另一次 schema 展开控制只有一个有效输入超时，
旧判定却要求两个都超时，造成“未检测到回归”的虚假失败。

**当前规则。** 正常门禁同时要求进程成功、完整非空 case 集合和精确布尔断言。
mutation 要求通过基线、成功构建、相同 case/assertion inventory 和预期语义断言失败。
schema 资源控制接受已完成有效样本与明确分析 deadline 样本的合法组合，同时保留大小和 RSS 比例门槛；
其他错误码、异常诊断和不相关 incomplete 都不能代替证据。

**防回归。** 同时检查正向与反向分类器；保存源码/二进制 hash、原始输出和命令回执。
[mutation 门禁](../tests/e2e/ablate-ci.py)、[版本消融及 self-test](../tests/e2e/wf-multi-version-ablation.py)、
[当前证据验证](../tests/ci/run.py)

## 12. 跨平台相同源码还需要相同身份和输入字节

**CI 故障。** Windows 盘符错误进入 file URI authority；夹具换行被宿主转换，
字节 hash/源码范围不一致。大小写同名文档也曾令 macOS/Windows checkout 变脏；
用短时间“没有消息”推断语义正确则在慢 runner 上不稳定。

**当前规则。** 所有本地 URI 使用统一转换函数；夹具显式选择 UTF-8 和 LF/CRLF；
交付要求干净源码及 commit/catalog 身份一致。路径不得依赖仅大小写区别，
时序测试等待对应输入版本与内容的结果，不能拿旧空 publication 或短暂静默充当通过。

**防回归。** 五个平台实际运行 CLI/stdio 与打包验证，检查版本/范围/应用字节和 exact source identity。
[file URI](../internal/fileuri/fileuri.go)、[字节规则](../.gitattributes)、
[CLI/LSP 生命周期](../tests/e2e/wf-remediation-lifecycle.py)、[包验证](../tests/e2e/native-package.py)

## 13. 严格 YAML 投影也要保留正在输入的键

**共享接入中暴露。** 直接要求原文是完整 YAML，会拒绝 `paral`、`outp` 这类正在输入的键；
但若先用特殊 marker 替换原键，又会掩盖原输入中同名键重复的问题。显式 tag、未知 alias 和
共享 anchor 也不能在临时恢复时被当作普通字面量擦除。

**当前修复。** 仅在不完整的当前键末尾追加 `: null`，保留原键拼写，先由公共 `yamlvalue.Project`
检查原始语义，再建立独立 marker 查询快照。普通文档仍用 CST 精确位置，公共投影负责 alias/merge
值和共享来源。Workflow 显式传入 tag 拒绝与预算策略；失败不会回退到另一套宽松解码器。

**消费端性能回归。** 接入公共投影后，原 128 MiB 边界中的小资源和大段尾注释被多个分析阶段反复
严格解码，耗尽原有五秒 deadline。修复位于公共 `yamlview`/`yamlvalue`：在完整来源匹配后，仅省略
CST 证明安全的 ASCII 注释解码输入，原文本和输入配额不变。含 TAB 的文档及非 ASCII/控制字符
保留原严格解码行为；Unicode 换行与注释间 TAB 的真实反例证明，不能直接删除所有注释或尾部空白。

**防回归。** 真实 stdio 消费者检查根键/模板键、CRLF、当前键重复、标准显式 tag，以及 didChange 后
恢复诊断和 Hover。两项可编译消融分别移除原来源拒绝与 tag 策略，必须命中对应具体用例。
原精确 128 MiB 用例仍须在同一产品期限内完成，超出一字节仍拒绝；公共投影另有分配量与字符语义消融。
[临时输入恢复](../internal/analysis/query_context.go)、
[共享投影消费者](../tests/e2e/wf-shared-yaml-projection.py)、
[投影反向控制](../tests/e2e/ablate-shared-yaml-projection.py)

## 14. 代码下沉后，旧消融注入点会失效

**重构中发现。** 私有 schema walker 被公共 `schemaquery` 取代后，旧脚本仍匹配 `queryAllowsKey`
和分支过滤循环。此时“没有观测到坏结果”并不能说明删除保护是安全的，实验可能根本没有修改执行路径。
公共形状查询还需区分用于选择版本的字段结构与无关值断言；不能因 schema 存在 `not` 就拒绝所有结构候选。

**当前规则。** `Lookup/Values/AllowsKey/Type/SelectShapes` 直接使用实际编译图，产品选择 release catalog。
消融选择器随调用路径迁移，保留精确命中、构建成功与指定消费者断言失败的条件；预算、取消和
不支持的查询由错误返回显式传播，不伪装成成功的空候选。

**防回归。** 原生 CRD 的版本查询、独立合成 schema 合同分别执行。key closure 控制移除消费端
实际的 `AllowsKey` 判断；兄弟字段控制在隔离副本的公共包中修改实际查询路径，验证无关错误不应屏蔽补全。
[schema gate](../tests/ci/run.py)、[边界消融](../tests/e2e/ablate-schema-query-boundaries.py)、
[兄弟约束消融](../tests/e2e/ablate-schema-query-sibling.py)

## 15. 全局 epoch 和单一前台队列会压制当前文件操作

**请求调度审计。** 单一前台 worker 让慢重操作排在 Hover/Completion 前面；任意文件的 didChange
又令所有旧 session epoch 请求无效，持续编辑无关文件也会取消当前文件的有效读结果。

**当前修复。** 固定轻/重两条有界 lane，在复制请求状态之前准入，取消后仍等待 worker 真正退出。
只读请求复核自身 buffer revision/version、root epoch 和实际依赖；跨全局 epoch 的有效读结果可以返回，
但其缓存不能写回当前 session。编辑请求保留严格 epoch，当前 buffer 或依赖变更仍拒绝旧结果。

**防回归。** 同时检查慢重请求期间轻查询能返回、无关编辑期间查询确实成功、当前文件变更仍拒绝
旧读结果，以及取消/队列满后不产生额外运行槽。性能断言必须伴随正确内容，不能只统计快速返回的错误。
[请求输入证明](../internal/lsp/request.go)、[调度与交付](../internal/lsp/serve.go)

## 16. 自己修复索引后，不能把新读到的输入也一并判旧

**关闭文件读取控制。** 漏 watcher 后的前台读取可以发现真实新内容并使旧索引失效；如果仍携带
读取前的“完整 scope generation”，查询会因自己触发的修复而收到 ContentModified。反过来用稍后的
catalog stamp 覆盖实际 read stamp，又可能掩盖并发 watcher 通知。

**真实 CI 暴露的并发缺口。** macOS ARM 上第二次同步写入已完成，未打开文件的第一个
DocumentSymbol 仍被判旧。确定性交错重现了两条路径：被新读取取代的旧 worker 以 ErrStale
结束，其被动重排队却递增输入 stamp；另一个仍在解析旧字节的 worker 被 `queue.Pending`
算作已安排工作，令第二次新字节读取跳过失效。前者没有真实输入变化却撤销新 proof，后者允许
旧解析覆盖新观察。旧单测还把第一种错误撤销写成了预期，因此修复同时更正行为断言。

**当前修复。** 在同一 catalog 锁下发布读取并记录已观测的 hash/stamp；每次观测到不同字节都
撤销旧解析票据，队列是否已有 worker 不改变这个要求。被动重排队不改变输入 stamp，索引追上
同一字节也不改变它。只撤销被修复 scope 的完整性证明，新的正向导航结果可用，需要完整 scope
的操作仍等待其重新就绪。删除同 hash 跨 stamp 的豁免，真实后续 watcher 即使字节相同也不能
使旧 proof 恢复有效。同 URI 的磁盘读取/发布窗口可取消地串行，防止后台新读票反过来撤销
前台的有效读取；不同文件和解析阶段继续并行。scope 就绪继续由现有文件记录的增量贡献计数决定。

**防回归。** 读后并发变化必须拒绝；自修复读取可以返回实际新内容且不声称完整；无关 scope 的
变更不能污染空 scope 的 generation。成员重绑、队列后续事件、拒绝、删除和 root 替换后计数都需收敛。
[读取修复测试](../internal/lsp/catalog_query_repair_test.go)、
[确定性交错与后续通知](../internal/lsp/catalog_query_race_test.go)、
[计数生命周期测试](../internal/lsp/catalog_readiness_test.go)

## 17. 局部修复和跨文件改名需要不同范围的证明

**编辑控制中暴露。** 对独立字段修复强制等待整个 scope，使冷索引中的当前文件无法纠错；
把本地修复的配置身份扩大到其他 scope，也会让无关配置变更使 resolve 失效。相反，仅根据正向
定义位置生成跨文件 Rename，会遗漏未解析的新名引用、动态值或未建模的 nested/inline 引用。

**当前修复。** 本地修复证明资源身份、导出模板和外部调用边界不变，前后分析各用独立逻辑预算。
资源 Rename 要求完整 closed scope 和所有受影响打开文件的版本，批量模拟后重新比较调用到声明的身份，
并检查新增错误；普通未解析引用也参与新名捕获判定。公共库只提供投影、索引和文本计划，不承载 Argo Rename 规则。

**CI 暴露的错误分流。** 资源 Rename 接入时，曾把任何局部 Rename 错误都作为资源分支的回退条件，
导致 Expr 的精确解析错误、深度和预算拒绝被无关的资源名错误覆盖。现在先按当前 CST 的光标位置
选择重命名领域，各自保留原始失败原因；资源分支仍执行完整 scope、命名空间、唯一绑定及打开版本证明。

**防回归。** 检查局部修复在冷索引和无关编辑后仍可 resolve，原文件或有效配置变化则拒绝；
资源改名检查精确最终字节、名称碰撞、原未解析引用的新绑定、动态/共享来源、namespace 及关闭文件拒绝。
表达式消费者同时检查 ASCII、tab、多字节、多行的原始错误文本，以及拒绝后正常请求能够恢复。
[局部边界](../internal/analysis/local_edits.go)、[资源改名消费者](../tests/e2e/wf-resource-rename.py)、
[资源改名消融](../tests/e2e/ablate-resource-rename.py)、[表达式错误文本](../tests/e2e/wf-expr-error-text.py)、
[有界表达式请求](../tests/e2e/wf-bounded-expression-lsp.py)

## 18. 返回项上限不等于查询工作量上限

**源码审查发现。** workspace symbols 曾在 catalog 锁内复制并排序全部 URI，再遍历展示符号；
20,000 仅限制命中结果，低命中或零命中仍会完整扫描。共享资源符号查询的旧接口也只有返回数量上限。
把分析放在 worker 并不自动消除它对接收编辑事件所需锁的占用。

**当前修复。** 展示查询只维护轻量 URI 分页身份，最多借用 64 个文件的不可变摘要后解锁扫描，
逐文件/逐符号计费并检查取消；删除使旧游标失效。模板/参数展示信息不被简化为资源索引。
共享候选查询使用可取消、有工作量状态的 API，并在同一请求的多个查询间累计预算。
超预算、取消或身份失效不交付部分候选来暗示不存在或唯一；最终位置证明仍需复核。
该证明只由协议所有者在交付边界复核；worker 提前重复建立证明分页既不能替代最终 fence，
也不能关闭检查后再次变化的窗口。消融后移除了这一重复层，保留末尾取消检查与最终交付证明。

**防回归。** 检查零命中成本、低命中越过输出上限、稳定排序、实际取消后的容量恢复、
并发编辑后的新位置，以及等待 catalog 锁时取消能够结束查询。
[真实 stdio 消费者](../tests/e2e/wf-symbol-query-budget.py)、
[分页/取消边界](../internal/lsp/catalog_symbols_test.go)、
[请求累计预算](../internal/analysis/index_queries_test.go)

## 19. 相同请求很快，不能证明新的查询位置也很快

**真实 CI 与 CPU profile。** 三个高密度查询消费者返回了正确语义，却超过原有每请求 100 ms。
完全相同的请求可直接命中结果缓存，掩盖了新位置的重复工作：相同字节命中共享 CST 后没有复用
其投影；序列每取一个元素又复制整段 CST children，产生平方级分配；首次逆向闭包还重新解析了
后台索引已经处理过的调用方文件。参数声明位置另有不需要的继承使用查询和局部绑定构造。

**当前修复。** 投影按字节、release、文档 span 共享，URI/revision 仍分别进入逻辑结果准入；
序列 children 只取一次，并保留每个元素的精确/派生来源。catalog 和请求只共享不可变解析事实，
使用一个总额有界的 FactStore；所有新查询仍重新读取当前输入并证明其身份。只在语义操作实际
需要时建立绑定或查找继承使用，不用快速空结果替代应返回的位置。

**被优化暴露的测试时序。** 更快的 Schema 分析可在索引完成前发布合法的本地诊断；旧消费者
把第一条通知当成全局就绪，曾在只有 31–39 个候选建立时就要求返回全部 50 个。现在先观察
当前打开内容对应的完整 `Ready` 回执，再发原来的计时查询。空诊断和完整索引分别断言，
不能用空数组证明完整诊断 worker 已完成；不通过额外查询预热、重试或固定等待掩盖时序。
同样，保留测试的原 20 次 warm 操作可能在 10,000 文件仍在建索引时就结束；现在在首次
didOpen 前等待该索引明确就绪，再执行相同的 20/100/20 阶段。原 1.10 比例、中位数窗口及
全量输入不变，等待阶段仍采集 RSS 并进入峰值检查，避免把初始目录增长误当成查询保留。

**防回归。** 原三个真实进程消费者继续检查每个新位置的精确内容及 100 ms；基准分别扩大序列
元素数量，区分线性与平方级分配。身份测试分别改变 URI、revision、字节和 release，配置策略
独立重新计算；文本和节点预算分别触发驱逐，驱逐后重新分析仍返回精确位置。同字节的不同 URI
也必须各自消耗 alias/merge 逻辑额度。真实进程保留跨版本及 100 个 scope 的内存趋势门禁。
[投影与逻辑准入](../internal/analysis/projection_cache_test.go)、
[事实身份与总额](../internal/analysis/facts_store_test.go)、
[跨 scope 真实进程保留](../tests/e2e/wf-query-handoff-retention.py)

## 20. 精确版本 Schema 的冷编译也占用产品 deadline

**真实 CI 与 CPU profile。** macOS Intel 的 4.0.0 八种资源检查在进入文件分析前耗尽五秒；
10,000 文件工作负载的五次采样也有一次未完成。精确版本的展开 Schema 含大量相同对象，
冷编译反复创建相同结构并增加 GC，不能通过扩大分析期限或省略 release 来解决。

**当前修复。** 只对精确版本编译时的私有解码文档作结构去重，完整保留断言和注释元数据。
只遍历 Schema 位置，const/enum/default/examples 和扩展中的对象仍是原始数据；含引用、标识符
或其他作用域敏感关键字的文档不移动子树。auto 继续使用构建期去重的完整版本备选图。
嵌入字节、catalog hash、原始 Document 接口和单许可冷编译保持原合同，也不额外持久缓存原始文档。

**防回归。** 比较原始图和优化图的 required/type/enum/数值/互斥约束及诊断实例位置，检查真实
字段说明和默认值、字面对象与作用域保护。原 146 版本、1,052 版本/资源组合、Schema 查询和
构建期去重负对照继续执行，单版本五秒及完整工作负载五样本门槛保持原值。
[编译与等价性检查](../internal/assets/schema_test.go)、
[真实版本矩阵](../tests/e2e/wf-multi-version.py)、
[兼容机制负对照](../tests/e2e/wf-multi-version-ablation.py)

## 21. 归档自洽不代表材料完整或消费者通过

**可观察问题。** 新的收据传输原型曾把 ZIP 声明的解压大小作为读到 EOF 的依据；恶意包
把声明改成零并重签外层 hash，底层仍有非空压缩流，却能返回成功。另一处先预检 lane，
后按同一路径重开包，允许间隙中的合法包替换改变已选择的 lane。真实 render consumer
还保留 file symlink；原 `--move-payload` 移动的是链接本体，会使 referent 丢失或留下
不能独立交付的 payload。

**当前修复。** 传输解析绑定 local/central 物理头和边界，实际有界解压并核对 CRC、EOF、
内容 hash 与大小；整套恢复绑定预检文件身份、返回 lane 和最终输入集合。物化先复制所有
已选文件链接，按原 evidence digest 复核 link/target 身份，成功后才移动普通 referent。
收据、producer manifest 和子报告保留原字节；恢复文件相互独立，传输指标不混入 gate 树。

**防回归。** 固定输入控制保留了零声明但非空流、真实预检后替换、逐文件读取后的新增
目录成员、选中链接变化，以及同内容不同 mode 的独立副本。真实 profiles 材料链经过
物化、pack/hydrate 后仍由原 consumer verifier 复核。生产验证器合同要求的原始子流缺失、
错误 source/attempt 和零 cases 即使重签传输 hash 仍须被匹配原身份的生产验证器拒绝。
首轮误选未被旧验证器要求的非聚合流，旧验证器接受的结果作为 oracle 校准失败保留，不能
据此宣称任意 raw stream 都会被该历史版本检查。历史材料重放不记为新消费者执行。
打包或上传失败的 raw fallback 同时覆盖已移动 receipt 和剩余 evidence。

**有界解压的尾部。** GitHub gate 又暴露了合法大对象被拒绝的路径：一次有界 deflate
读取可以消费最后一个压缩字节，却仍在解码器内保留输出。仅按压缩输入剩余量循环会误报
截断；恰好整 MiB 的测试也可能看不到该问题。读取达到输出上限后继续用空输入有界排空，
再验证实际 EOF、大小与 CRC。真实 pack/hydrate 正例覆盖一 MiB 前后一个字节、跨第二个
输出块及不可压缩的多输入块；原大小伪造、内容 hash、归档截断和路径拒绝控制继续执行。
[传输控制](../tests/ci/transport_e2e.py)、
[物化与保留控制](../tests/ci/receipt_materialization_e2e.py)、
[下载后领域复核](../tests/ci/downloaded_material_e2e.py)

## 22. 未观察到磁盘配置变化时，索引 epoch 仍可能有效

**真实宿主观察与 stdio 复现。** 多仓库验收曾在外部修改配置后短暂显示旧的完整分析状态。
Workflows 未请求动态文件 watch 注册，后台配置刷新有 30 秒节流。随后对冻结二进制的独立
stdio fixture 在一秒内改变磁盘 policy、scope、target 或写入无效键，不发送配置事件，
实际 Rename 和已 resolve Quick Fix 仍返回了可应用编辑。宿主观察本身未执行这次改名；
实际错误编辑由临时 fixture 的字节、版本和完整原始协议复现。

**当前修复。** 产生 WorkspaceEdit 的三个出口记录实际采用的配置身份；会话 owner 在交付
前重新取得有效配置，保持打开的 config overlay 优先、磁盘读取有界。不同或不可用的配置
返回 `STALE_INPUT`，不把新配置拼进旧的 scope/语义证明。读取后再次检查输入和 catalog
proof；普通 Hover、补全及只读解释不承担这次编辑专用读取。它不保证原子文件系统快照，
也不把之前可用的 Prepare Rename 或 Explain 结果当作最终编辑许可。

**防回归。** 原 Rename/action 消费者增加无事件磁盘变化、有效 overlay、配置恢复和实际
应用后的独立字节/绑定/诊断预期。已观察的无关 scope 配置变化仍保留 isolated-local 编辑
正例；未观察的完整配置身份变化可以保守拒绝。原生交付测试另固定结果构造后才发生变化，
证明旧内存 epoch 校验本身不足以发现磁盘配置改变。
恢复后的跨文件编辑验收先用只读解释确认两个 buffer 的当前版本、文本 hash 与完整 scope，
再各执行一次精确 definition/references 检查。forward definition 已有结果不代表 reverse
scope 已索引完整；后者未就绪时 references 按合同保守返回空集，不能据此前者推断操作失败。
[编辑交付](../internal/lsp/serve.go)、[配置证明](../internal/lsp/edits.go)、
[资源改名消费者](../tests/e2e/wf-resource-rename.py)、
[Action 生命周期消费者](../tests/e2e/wf-reaudit-actions.py)

## 23. 无关尾部语法错误会遮住完整的本地模板绑定

**编辑体验对照中复现。** 在完整 Workflow 的 `templates` 后追加未闭合的 `arguments: [`，
前面 `entrypoint: main` 的 Definition 返回空；删除这段未完成输入后恢复。当前 YAML 接口
在此输入上暴露损坏根节点，严格本地 binder 因整个资源不完整而拒绝，不能只遍历根节点
假定能取到完整子树，也不能放宽共用 binder 并让所有查询继承恢复结果。

**当前修复。** 只在普通 YAML 的 Definition 原路径没有结果时尝试有界的 EOF 补全，
使用同一严格解析与投影。整个模板集合及包含所选调用的字段必须已经完整地存在于原文；
原文位置、唯一静态绑定、资源作用域和来源边界都要成立。补全自身闭合模板或 hook 调用容器
时拒绝，临时候选不进入真实事实缓存。可返回一个确定的本地定义，不代表资源、引用集合
或安全编辑已完整；Helm、References、诊断和编辑继续遵守各自原有合同。

**防回归。** 真实 stdio 消费者先固定输入 token 与期望位置，再检查完整→损坏→恢复的
同会话结果，包含 CRLF、非 BMP 字符、多文档同名模板与完整 hooks。模板/调用作用域损坏、
重复或派生声明、动态和继承引用必须拒绝；损坏输入的原始 hash、不完整状态、编辑拒绝、
磁盘字节与正常生命周期分别断言，不能用一个成功跳转掩盖其他能力被意外放宽。
[Definition 恢复](../internal/analysis/definition_recovery.go)、
[真实协议消费者](../tests/e2e/wf-definition-recovery.py)

这些规则描述当前源码要求；某次修复是否已经交付，应核对实际 release 和二进制身份。
CI、WASI 运行时与真实 Zed 编辑会话的结果分别记录，不能互相代替。
