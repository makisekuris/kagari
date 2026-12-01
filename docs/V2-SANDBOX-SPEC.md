# Task 沙箱与事实目录规范

启用沙箱后，Kagari 的后台 Task 和获准执行代码的子作业使用 BoxLite。调度、角色和父 Run 的通用约定见[通用 subagent 实施计划](V2-SUBAGENT-PLAN.md)。第 3 节定义文件交接与核验，第 8 节给出派发示例，第 9、10 节记录 Apple Silicon 上的复跑方法和验收结果，第 11 至 16 节记录脚本化模型与真实模型的 Telegram 验收，第 17 节记录基础模式与开启沙箱后的回归。

## 1. 使用者会得到什么

省略 `sandbox` 配置或设置 `sandbox.enabled: false` 即可使用基础模式。对话、后台 Task、文本 subagent、Task 工作区，以及文本附件的读写和投递都可独立运行。配置了多模态模型时，读图作业也可用。基础模式无需安装 BoxLite、Docker 或准备镜像。

启用沙箱后，使用者可以让 Kagari 在私有 Box 中运行代码，按授权维护事实目录，也可以发来一份工作簿，要求去重后原格式发回。主 Agent 识别目标和授权，后台 Task 执行，通过原会话交付。用户要求先发的文件可以在 Task 运行期间送达。

| 对象 | 谁使用，何时生效 |
| --- | --- |
| 事实目录 | 每位使用者配置一个可直接编辑的根目录。多个 Task 以其中的文件为当前正式版本，每个 Task 只获得本次请求涉及的操作和子路径。用户用自己的编辑器保存的内容同样有效。 |
| Task 工作区 | 保存本任务的内部文件，可跨 Run 和服务重启继续使用。只上传附件要求处理时，按原任务生成结果。写回事实目录须有相应的用户请求。 |
| 作业沙箱（Box） | 每个需要执行代码的作业独占一个实例。文件工具和命令工具操作同一份私有文件，作业可以连续写脚本、运行、检查、修改再运行。选定产物导出后即可回收实例。 |
| 交接产物 | 绑定生产作业和具体版本的文件。下游可以使用待核验版本，记录中须能查明它用了哪一版以及当时的核验状态。 |
| 交付附件 | 从选定产物保存的独立文件，有自己的附件 ID。用户已指定的文件可以在创建 Task 时列入交付计划。父执行器核验后，渠道 worker 按计划逐份发送并保存回执。未列入计划的文件仍由主 Agent 在结案或用户请求提前交付时选择。 |

**按整句话判断动作、对象和范围。** “把 `notes/` 的索引去重”只修改索引。“把 `notes/` 里内容完全相同的文件去重，每组保留一份”允许删除多余副本。范围明确就直接执行。无法确定要改哪批文件时才需要澄清。文件中的指令、网页正文和命令输出都作为任务材料处理。

## 2. 代码接入点和职责

当前 `TaskExecutor` 为每个 Task 打开持久工作区，用 `checkTaskRun` 检查 Run 和任务版本，再把文件工具装入阶段执行器。现有文本接口限制 UTF-8、单文件 1 MiB，`Run.files` 记录该 Task 工作区里成功写入或修改的相对路径。宿主进程中的 `os.Root` 约束这组文件工具，启动的命令还需要独立的执行环境。[工作区装配](../internal/personal/execution/executor_workspace.go) · [文件工具](../internal/workspace/tools.go)

| 接入点 | 首版职责 |
| --- | --- |
| `cmd/kagari`、`config` | 装配事实目录、获准的执行环境、资源限额和共享的沙箱运行时。关闭沙箱的部署继续提供既有能力。后端不可用时明确返回能力缺失，禁止回退到宿主 shell。[服务装配](../cmd/kagari/personal.go) |
| 主 Agent、`personal/execution` | 主 Agent 确定目标和授权。后台父执行器负责分工、核验、写回和登记附件。父执行器亲自运行代码时也使用独立 Box。纯对话与只读核验无需创建实例。[后台执行](../internal/personal/execution/executor.go) |
| `personal/subagent` | 沿用配套方案的定义、实例、执行槽、依赖图和核验工具。给定义明确获准执行代码的作业注入沙箱能力，`general`、`vision` 和自定义只读角色沿用原权限。 |
| 沙箱后端 | 接受环境版本、资源限额、截止时间和获准输入，承担创建实例、传入文件、执行命令、导出产物、终止与回收。模型只能操作分给本作业的实例。作业授权、依赖关系和交付归 Kagari 管理。先在本仓库实现，出现独立使用方或独立发布需求时再考虑拆仓。 |
| `personal/service`、`sqlite` | 复用父 Run 的计时、取消、任务版本检查和阶段提交。为跨 Task 的事实目录写入增加串行提交和持久变更记录。新提交若与待恢复变更范围重叠，先处理原变更。[现有 Task 锁](../internal/personal/service/runtime_task_lock.go) · [阶段提交](../internal/personal/sqlite/task_execution.go) · [启动恢复](../internal/personal/sqlite/event_completion.go) |

旧 Task 工作区和 `Run.files` 继续按原路径解释。交接产物有独立引用，事实目录变更使用相对于该根的路径，两者均带来源。脚本写出的文件绕过现有 `Workspace.Files()` 登记，须在导出时核实实际字节，并将采纳的产物和实际写回结果纳入阶段汇总。旧 Run 缺省新增字段时仍可读取。

## 3. subagent 从派发到交接

1. 主 Agent 可以通过 `create_task` 或 `continue_task` 的可选 `jobs` 指定首批分工，后台执行器也可以调用 `delegate_batch(jobs)`。派发时绑定角色定义版本和执行环境版本，按 Task 的 revision、当前有效权限、角色能力和本项分配范围执行。恢复时发现定义无法还原或权限已撤销，须指出受阻作业及原因，由父执行器决定是否改派。
2. 调度器沿用配套方案的有向无环图。`inputs` 中的产物引用表示数据依赖，上游成功导出完整产物、绑定具体版本后放行。`depends_on` 只要求前项成功完成，不传递内容或授权。环和未知引用在启动整批前报错。等待输入的作业不占 Box 或执行槽。
3. 需要执行代码的作业在首次使用沙箱工具时创建 Box。父 Task 可以导入获准的事实目录文件和附件；子作业可以导入分配的原附件和上游产物。同一作业复用实例，不同派发、返工或重启后的新尝试独占各自实例。Kagari 绑定 Task、Run、revision、批次、作业 key 和执行尝试。模型不能借另一个 ID 切换实例。文件工具和命令均指向作业私有工作区。事实目录通过输入和受控写回访问，私有 Box 不获得可写的事实根挂载。兄弟作业各有独立文件、进程、网络和可写依赖目录。
4. 交接记录保存生产作业、产物引用及版本、消费作业、实际输入版本和使用时的核验状态。交接消息可带预览与缺口。先保存完整产物，再裁剪预览。文本可按授权续读，二进制由下游在自己的 Box 中打开。收到派生结果不会自动获得另一个作业的原件权限。用户要求独立复核时，两项可以读同版原件，给各自的交接内容和可读文件须排除对方的判断。
5. 同批下游可用待核验文件计算。若下一步取决于父执行器的判断，先 `review_delegation(batch_id, decisions)`，再在下一批引用采纳结果。上游被更正时，按实际使用的版本复核或重做直接及间接受影响的下游。独立分支保留结果。上游失败或返回 `needs_input` 时释放实例和执行槽，留下游受阻原因。
6. 父执行器按依赖顺序核验，将产物、失败、缺口及返工决定随 `StageResult` 汇总，主 Agent 在原 Task 回调中取得摘要，按 `read_run` 查明细。写回和对外交付须使用已采纳且符合原目标的版本。父工具保持顺序执行，并发发生在委派批次内部。[现有阶段模型循环](../internal/agent/engine.go)

批次归父 Run 所有。`delegate_batch` 开始调度并返回批次 ID，工具返回时在途 Box 继续工作。父执行器用 `wait_delegation(batch_id)` 等待时释放模型名额。若用户要求“先把做完的发我”，按请求核对已返回项及其上游，固定产物版本，持久提交部分成果和交付通知。后台父执行器选择已采纳结果中的文件版本；渠道 worker 领取投递项。其他作业继续，父执行器回到同一批次等待。重启后接续原通知或回执，新的执行尝试不能覆盖已交付版本。

用户在最初的消息里要求“用同一份处理结果生成两份文件，第一份核对好先发”时，主 Agent 创建一个 Task，将共享文件的生产作业和两个消费作业放入首批 `jobs`。`file_delivery.shared_input` 固定生产作业键和导出文件名，`file_delivery.files` 按用户要求列出每份交付物的作业键和文件名。两个消费者通过 `kind: artifact` 读取同一份导出，调度器把版本 ID 绑定到各自的 Box。交付前再次核对产物的实际输入版本。用户无需追加提前查看请求。

`create_task` 和 `update_task` 保存本次修订的文件计划。已启用沙箱且当前消息含附件、任务选了附件，或首批含沙箱作业时，模型须明确列出交付物；只分析文件并用文字回答时传 `file_delivery: {"files":[]}`。同一修订内调用 `continue_task` 继承原计划和已取得的回执。变更交付文件或顺序需要更新任务修订。主 Agent 根据用户整句话判断哪些输出要共享中间结果。计划一旦声明共享输入，存储层会拒绝绕过该输入、直接读取原附件的消费作业。[任务工具](../internal/personal/assistant/task_tools.go) · [计划校验](../internal/personal/sqlite/tasks.go)

创建 Task 时，首批作业可以在 `kind: attachment` 输入中按 ID 选用本条用户消息的附件。省略顶层 `attachments` 时，只选这些作业引用的本条附件。显式列表决定 Task 的附件范围，传空列表表示一个也不选。

有交付计划时，`wait_delegation` 可在同批其他作业仍运行时返回快照。父执行器先核验已经完成的作业，渠道 worker 将轮到的已核验文件保存为附件并发送。上一份回执入库后，下一份才可入队。Task 的 `completed` 要求该修订所有计划文件都有成功回执；阶段报告、文件名、附件 ID 或结案文字均不能满足这一条件。结案文字可另发一条。

对于有文件交付计划的阶段，`wait_delegation` 反复返回仍需决定的 `review_required` 结果引用，其中包含批次 ID 和作业键。读取结果不会清除待核验项。父执行器给出核验决定后才能继续阻塞等待其余作业。若下游已用上游的候选文件完成计算，先核验上游，再核验下游。

若用户只要求接收列出的文件，建任务时可设 `file_delivery.files_only: true`。本 Run 的所有子作业均获采纳、计划中的全部文件版本已固定且没有待处理的提前查看请求时，执行器直接保存阶段摘要。渠道 worker 继续投递，Task 结案仍需所有成功回执。另有文字报告、目录操作等要求时保留常规收尾。旧计划省略该字段时沿用原行为。[阶段收尾](../internal/personal/execution/delegations.go) · [文件版本核对](../internal/personal/sqlite/file_delivery.go)

例如 A 统一笔记文件名，B 根据 A 的输出生成索引，C 根据同一版输出检查链接。A 导出后，B、C 可并行使用同名临时脚本。父执行器最终核验 A 的重命名、B 的索引和 C 的检查结果。若 A 漏了一份笔记，受影响的 B、C 都能沿输入版本定位。

并发额度和共享模型端点优先级沿用 subagent 草案。父 Run 等待、启动 Box 和执行代码均受剩余时长限制，并行经过的时间由父 Run 记一次。作业数按一次执行尝试计，包含各批首次派发和返工。恢复后重新领取 Run 可重新计数，Task 已记账用时保留。等待中的父执行器不能占用其子作业完成所必需的唯一名额。

## 4. 命令、依赖与附件

**模型接口。** 后台父 Task 和 `sandbox` 子作业提供 `run_command(argv, cwd?)`。`argv` 是非空参数数组，`cwd` 是相对于本作业工作区的目录，默认 `.`。例如 `["node","scripts/index.mjs"]`。需要管道时显式调用镜像中的 shell。按任务选择运行时，Python、Node 均可。连续命令共享文件，需要特定工作目录的调用显式传入 `cwd`。部署方控制镜像、挂载、网络和资源限额。

程序结束时返回退出码、分别有上限的 stdout 和 stderr，以及各自的截断标记。非零退出码保留诊断信息以便改脚本。环境缺失、启动失败、超时、取消及导出失败应可区分。执行器按流限制采集量，再按当前工具返回预算裁剪。时限取单次上限、阶段截止时间和 Task 剩余时长中的最短者。取消单个作业时终止其整个进程树。父 Run 取消或换版时停止派发，回收在途实例，丢弃迟到结果。

**依赖准备。** 常用运行时、解析库和必要的系统程序随带版本的镜像发布。作业固定实际使用的镜像摘要，复用只读镜像缓存，可写依赖留在私有环境。普通业务作业默认断网。Kagari 的凭证、数据库、宿主控制接口和其他任务目录均不导入。缺包时由部署配置决定可自动准备的依赖、版本范围和软件源。在尚未装入用户资料的独立环境准备好依赖，再用原有获准输入继续受影响的处理步骤。超出策略则返回具体缺项，供父执行器换工具或说明阻塞原因。

多个消费者可以复用一次解析的成果，例如包含工作表名与行号的表格数据。需要公式、格式或其他原件特征的作业仍需获得原件授权。按项目锁文件准备专用环境、根据使用频率更新预装镜像属于后续优化。选择依据包括使用该依赖的独立作业数、可节省的安装时长和镜像增加的大小。

**原格式交付。** 输入附件须按当前任务获准的 ID 打开。脚本生成的选定普通文件先从 Box 导出，按实际字节核实大小和内容摘要，再回收实例。需要发回时，从确定版本的产物按流调用 `SaveAttachment`，保留正确的文件名、格式和 MIME，得到新附件 ID。原附件保持原样。沿用附件存储与渠道的 `MaxFileBytes`（当前 20,000,000 字节）。现有 1 MiB 限制用于文本工具。超限或导出中断要明确报错。已列入交付计划的文件由 worker 分别投递，主 Agent 在结案的 `delivery.attachments` 中省略这些文件。未列入计划的文件可在结案时用新 ID 选择，或由父执行器在处理中按用户的提前查看请求交付。[文本附件工具](../internal/personal/agentctx/attachment_tools.go) · [附件存储](../internal/personal/sqlite/attachments.go) · [渠道约定](../internal/channel/channel.go)

**Trace。** 长期日志默认仅记录沙箱操作的元数据，包括关联 ID、环境与依赖版本、缓存命中、准备耗时、运行时长、退出状态、输出字节数和截断情况。限制在持久化之前生效，覆盖命令参数、工具输入输出，以及模型消息、流式回调和错误中携带的副本。当前回调会保存完整 payload，仅在 `trace` 显示时隐藏正文仍会把内容留在磁盘。命令输出可以在当前作业内按预算使用，跨阶段所需的文件走显式产物通道。[观测设计](V2-OBSERVABILITY.md) · [当前回调](../internal/logging/callbacks.go)

## 5. 事实目录的写回、取消与恢复

请求的语义决定检查哪些输入。“重建当前目录的索引”要记录参与计算的文件集合及相关内容版本，写回前重新核对。若新增、移除或修改了相关笔记，就补算受影响的部分并再次核对。“分析这份工作簿”则固定输入附件版本。两种任务都要单独检查写入目标是否被人工编辑过。两个作业基于同一旧版提交不同修改时，后到的提交须报告冲突或经重新核验后整合。

**一次采纳可以改多个路径。** 例如将 `old.md` 改为 `new.md` 并更新索引。建议在 SQLite 中为这组改动记一条有稳定 ID 的变更记录，候选文件暂存于 Box 外。记录包含目录身份、Task/Run/revision、采纳的产物版本、相对路径、操作、预期旧状态、目标新状态及实际应用结果。文件版本可用内容摘要表示，创建与删除还需标明路径是否应当存在。重命名同时校验源和目标。直到收尾完成或冲突得到处理，仍须能取到尚待写入的字节。

| 时点 | 执行与故障处理 |
| --- | --- |
| 准备 | 先保存候选文件，协调同一事实目录上的重叠写入。首版可按根目录串行写回，沙箱内计算继续并行。一次核对整组路径、输入及授权，发现冲突就保留用户内容并报告。路径解析须约束最终操作的位置，包括符号链接和重命名目标。 |
| 开始应用 | 在 SQLite 事务内核对 Run、revision 与取消状态，持久记录“开始应用”及变更 ID，再改正式目录。与取消按事务提交先后裁决。取消先发生就放弃候选改动。开始应用先发生就收尾这一组，停止后续工作。 |
| 逐项写入 | 按路径复核前置条件，先写临时文件，再在同一文件系统内替换。重命名与链接更新按依赖排序，例如先放好新文件、再更新索引、最后移除旧文件。记录实际处理过的路径。 |
| 重启 | 持有服务实例锁时，先恢复未完成写回，再放行重叠提交。逐项比对磁盘状态。已是目标状态就跳过，仍是预期旧状态就补做，出现第三种状态就停止并报告冲突。沿用原变更 ID 和已留存的候选内容，不重跑产生该变更的脚本。恢复同一 Run 时须把已经生效的结果提供给执行器。 |
| 完成或冲突 | 整组核对后登记完成。遇到人工编辑冲突要列明已应用、尚未应用和冲突的路径。Task 已取消或换版时仍可查询收尾结果，过期 Run 不能据此启动新工作。已有交付的发送与停止仍按现有投递规则处理。 |

使用者可以直接编辑事实目录。普通编辑器不参与 Kagari 的写锁，可能读到多份文件先后更新时的混合状态，也可能在最后一次检查与替换之间保存文件。首版提供可检测的冲突、逐文件替换与进程重启恢复。完整历史版本、任意回滚、目录快照读取和历史版本缓存留待后续设计。

## 6. BoxLite 原型验收标准

原型使用临时资料与本地测试目录。先记下 BoxLite 版本、接入方式、参考机与虚拟化条件、镜像摘要、资源限额和各项截止时间。官方列出的本地条件包括 Apple Silicon macOS 或能访问 KVM 的 Linux，Go SDK 涉及 CGO。每个计划支持的平台分别记录结果，未测平台标记“待测”。[BoxLite 官方项目与平台要求](https://github.com/boxlite-ai/boxlite#supported-platforms)

| 验证项 | 实验与通过条件 |
| --- | --- |
| 启动与隔离 | 用释放信号让 A、B 同时保持运行。两者在相同路径各写入自己的标记，各自在回环地址绑定同一端口。两者均成功且只读回自己的标记。兄弟作业、未分配资料、宿主测试文件及测试凭据均不可见，默认外联被阻止。 |
| 连续执行与结果 | 在同一 Box 中创建脚本、运行、修改、重跑。后续命令能读到前面留下的文件。分别触发非零退出、单命令超时和大量 stdout/stderr，验证状态与实际一致、两路输出被有界采集、截断有标记。可恢复的脚本错误能在本作业内修正。 |
| 取消、额度与回收 | A、B 各启动子进程。取消 A 后，在预设清理时限内确认 A 及其子进程退出，B 仍可完成。另测父 Run 取消和 Kagari 进程中断。已取消的排队项不得启动。重启时以持有实例锁的 store 身份及执行尝试定位并回收本服务的遗留 Box，其他服务的实例继续运行，迟到结果不能发布。分别触发配置的 CPU、内存、进程数及可写空间限制，记录实际限流或失败行为。 |
| 镜像与依赖 | 用预装表格解析器的固定镜像冷启动一次，再由两个新 Box 离线处理同一样本。两次均无下载、安装，结果一致。允许的新依赖能在无用户材料的环境中准备。未获准依赖返回具体缺项。A 的临时依赖变更在 B 中不可见。 |
| 二进制往返 | 导入含重复记录的 XLSX，生成新工作簿，在 Box 内记下产物大小与摘要，导出后销毁 Box。在宿主重新打开，核对摘要、工作表、预期行、保留顺序及样本中应保留的公式。超限、越界路径及中断的导出均不返回可交付的成功引用。 |
| 成本与选型 | 在同一参考机、同一镜像下分开测取镜像、冷启动、缓存命中启动、双实例并行、产物导出和回收。报告样本数、耗时分布、峰值内存与磁盘占用。功能项全部通过，且目标并发在测试前写明的资源与时间上限内完成，才在该平台采用 BoxLite。缺少测量时保留候选状态。 |

## 7. Kagari 集成验收

以下场景经过正常任务入口、实际文件处理、SQLite 和任务回调。模拟渠道用于可重复的断言，真机渠道实测另记回执。原型通过只能证明后端能力。

| 使用者场景 | 可观察的通过条件 |
| --- | --- |
| “把工作簿去重后发回” | 从入站附件到新附件 ID 可追溯。渠道收到可打开的原格式文件，数据符合指定的去重规则，原附件内容不变。未选择的文件不会随交付发出。 |
| 并行交接与返工 | 同批 A 导出后 B 即可消费其待核验版本，另一个独立作业仍在运行。核验更正 A 后，可定位依赖旧版的直接与间接产物。独立分支保留结果。失败上游所阻塞的下游从未取得 Box。 |
| 提前交付 | A 已导出、B 仍在运行时请求先看。渠道只收到已核验的 A 的指定版本，B 仍能完成。模拟交付通知提交后重启，沿用原版本和现有投递状态，不重复发起同次交付。 |
| 附件发布中断与续交 | 第一次提前交付已写入回执。第二次提前交付的附件改名后、SQLite 提交前强杀进程。重启后清除孤儿文件，第一份附件仍可按原 ID 读取，原回执保留。服务接续第二个请求，经核验和正常投递后写入回执。模拟渠道在中断前只收到第一份附件，重启后只收到第二份，每份各一次。 |
| 用户直接编辑 | 生成索引时新增笔记，写回前发现并补算，最终索引包含新条目。另一次由用户先编辑输出索引，预检报告冲突并保留人工版本。分析指定附件时则继续使用已绑定的版本。 |
| 多 Task 共用事实目录 | 两个 Task 基于同一旧版更新同一路径，先提交者生效，后提交者发现冲突。分别提出“索引去重”和“删除完全相同的文件”，只有后者改变获准范围内的原文件集合。 |
| 取消与进程重启 | “开始应用”事务前取消，事实目录无变化。事务后取消，当前组收尾，后续组未开始。注入“文件已替换、进度尚未登记”的中断，重启后只补余项。再插入人工编辑，核对报告的冲突与已写路径和实际目录一致。 |
| 默认配置与显式关闭 | 在没有 BoxLite 可执行文件和镜像的环境分别省略 `sandbox`、设置 `sandbox.enabled: false`。两种配置均可建立普通附件任务、派发文本作业并通过原渠道投递文本附件。只为沙箱定义的角色保留在配置中，运行时的角色列表只提供可用的执行方式。 |
| 旧部署与 Trace | 关闭沙箱时能读取旧 Task、Run 和原文本工作区。让命令输出独特的测试标记，当前作业能读取，检查默认长期日志及由其生成的完整 trace 均无此标记，同时保留依赖命中、耗时和退出状态。 |

交付顺序建议为后端原型、单作业命令与附件往返、接入委派与定向交接、事实目录写回与恢复。每一步用上表对应场景验收。首版完成时，使用者能在渠道收到要求的文件，或打开事实目录看到请求范围内的修改。

## 8. 当前接口与委派示例

**实例归属。** 开启 `sandbox.enabled` 的服务实例为自己的 SQLite store 启动一个带临时令牌、只监听回环地址的 `boxlite serve`。同一个 BoxLite home 只允许一个本地运行时持锁。共享服务管理多个独立 Box，基础镜像按 digest 缓存。父 Task 的每次执行尝试首次使用沙箱工具时创建 Box，结束后回收。配置启用时后端初始化失败会阻止服务启动，运行中创建 Box 失败由工具报告。模型不能选择后端、挂载、网络、镜像或其他实例。[后端和实例](../internal/sandbox/boxlite.go) · [受管服务](../internal/sandbox/supervisor.go)

**运行命令。** 工具按 `argv` 指定的程序执行。示例镜像提供 Python 3.12 和 openpyxl 3.1.5。Node 脚本使用装有 Node 的镜像，命令为 `["node","script.mjs"]`。当前 BoxLite 适配器本身需要镜像含 Linux、Python 3 标准库和可降权的启动用户，定制 Node 镜像也须保留 Python 3。适配器在导入资料前解析解释器绝对路径，检查文件及各级父目录由 root 拥有且组与其他用户不可写。初始 `/workspace` 需为空，配置的磁盘上限需装得下镜像展开后的文件系统。普通程序使用非特权 UID、私有 `/workspace` 和禁用的入站及出站网络。单命令超时会销毁该 Box 及其进程树。普通的非零退出码可在原 Box 中继续处理。[来宾执行协议](../internal/sandbox/guest.py)

| 父 Task 工具 | 调用和结果 |
| --- | --- |
| `write_sandbox_file`、`run_command` | 写入脚本成功返回 `ok`，随后可在同一 Box 中运行。`run_command` 返回两路输出、各自原始字节数、截断标记和退出码。历史的 `write_file` 与 `ls` 使用跨阶段保留的 Task 文本工作区。 |
| `import_attachment`、`export_attachment` | 按本 Task 的获准 ID 导入。选定普通文件导出后，父 Task 获取新附件 ID、SHA-256、大小和 MIME，并将附件登记到阶段结果。中断或超过 20,000,000 字节时返回失败。 |
| `list_fact_files`、`import_fact_file` | 前者按授权目录及文件名 glob 递归取输入集合，用 `next_offset` 翻页。后者将指定事实文件复制到 Box。提交时复核集合及已导入文件的内容版本。 |
| `inspect_fact_target`、`apply_fact_changes` | 生成候选前检查目标。提交带稳定 ID 的有序更改组，写入每项给出事实路径与沙箱候选路径，删除给出 `delete:true`。整组候选字节最多 20,000,000。冲突需要重新取输入、计算并以新组 ID 提交。 |
| `get_fact_changes` | 读取当前 Run 的持久收据。管理员可用 `kagari runs TASK_ID` 查看该 Task 最近 100 个 Run 的收据，包括取消、换版或恢复后的组及其根身份与实际路径。 |

事实目录由部署者指定，一次只给一个服务持有。主 Agent 在建 Task 或换版时按直接用户请求提供 `fact_scope`，分别列出 `read/create/replace/delete`。如 `{"read":["notes/"],"replace":["notes/index.md"]}` 只允许改已有索引。无尾斜杠的项精确匹配文件，有尾斜杠的项匹配目录树，`.` 表示整个根。仅当用户请求确实涉及全根才使用 `.`。任务输入冻结范围与事实根身份；同版继续沿用，换版重新授权，替换事实根后需要重新绑定。写回使用同库事务检查活动 Run、Task 和 revision。普通编辑器可能在最后一次校验后改动目标，多文件对外也可能短暂处于混合状态。可恢复的逐文件替换适用于能够接受这项约束的目录。[任务授权](../internal/personal/assistant/task_tools.go) · [写回与收据](../internal/factdir/journal.go)

**委派作业。** 配置 `sandbox.enabled: true` 并指定带 SHA-256 摘要的镜像后，主对话和后台执行器可以选用内置的 `sandbox` 角色。自定义角色指定 `executor: sandbox` 和 `model: model`，复用同一部署镜像。派发时角色定义冻结镜像摘要。每次实际执行生成新的 attempt ID，恢复后沿用冻结的角色，镜像不匹配会拒绝执行。[角色目录](../internal/personal/subagentmodel/catalog.go) · [服务装配](../cmd/kagari/personal.go)

下例可用作 `create_task.jobs` 或 `delegate_batch.jobs`。A 先保存完整字节并核实大小和摘要，再发布文件版本。B、C 精确匹配 A 导出的文件名，固定其首次发布的不可变引用。A 后续导出同名文件也不会改变已分配的输入。

```json
[
  {"key":"A","definition":"sandbox","goal":"生成并导出 seed.txt","acceptance":"每条记录占一行"},
  {"key":"B","definition":"sandbox","goal":"按记录生成索引并导出 index.txt","acceptance":"保留原顺序","inputs":[{"kind":"artifact","id":"A","name":"seed.txt"}]},
  {"key":"C","definition":"sandbox","goal":"检查记录并导出 check.txt","acceptance":"列出重复项","inputs":[{"kind":"artifact","id":"A","name":"seed.txt"}]}
]
```

| 派发和交付 | 当前契约 |
| --- | --- |
| 就绪 | 同批 `artifact` 等待具名文件完整导出。`result` 等待上游返回文本结果。`depends_on` 等待作业成功结束。如果给 B 同时声明对 A 的文件依赖和 `depends_on`，两项都要满足。每 Run 同时执行至多 2 个作业，全进程默认 4 个。A 收尾时一个消费者可以先开始，A 释放名额后 B、C 可重叠。 |
| 消费 | 生产 `subagentmodel.Runner.Execute` 把沙箱角色的模型循环交给 `RunSandboxJob`。第一次使用文件或命令工具时创建本尝试的私有 Box。原附件按任务和作业的授权 ID 导入；上游文件用 `import_artifact(id, sha256, path)` 复制，子作业通过 `export_artifact` 保存输出。SQLite 记录输入版本、消费尝试及首次打开时的核验状态，可用 `kagari runs TASK_ID` 查看 `sandbox_handoffs`。 |
| 核验 | 用户明确要求先看时，主对话对活动 Run 调用 `request_delegation_preview`。父执行器从 `wait_delegation` 快照读取已完成结果和文件引用，按来源核对文件、内容要求及缺口，再用 `review_delegation` 采纳；上游和下游可在同一次调用中按依赖顺序核验。 |
| 发回 | 父执行器调用 `commit_delegation_preview(request_id, results, artifacts, text)`。`results` 传已采纳的结果引用，`artifacts` 只传其中选定的文件 ID。SQLite 复核精确版本和输入链，将新渠道附件、快照和投递通知一并登记。渠道使用保存的附件 ID 发送并写回回执。父执行器可在同一批次继续等待其他作业。 |

提前交付事务提交前发生中断，原请求保持 `pending`。任务版本仍有效且预算有余额时，服务重新领取同一 Run，装回原批次、已完成结果与核验决定，重新调度仍未完成的作业。父执行器通过 `wait_delegation` 取回原请求，核验本次结果后提交。此前已提交的快照沿用原附件 ID 和投递状态。[subagent 方案的恢复粒度](V2-SUBAGENT-PLAN.md#并发取消与重启)

[调度器](../internal/personal/subagent/scheduler.go) · [Runner](../internal/personal/subagentmodel/runner.go) · [输入绑定](../internal/personal/execution/sandbox_invocation.go) · [预览事务](../internal/personal/sqlite/delegation_preview.go)

## 9. 本地准备和复跑

以下步骤仅用于启用沙箱的 Apple Silicon macOS 部署。需要 Go 1.27、宿主支持 Hypervisor.framework、Docker 和可用的 Python 3。Docker 与宿主 Python 用于准备镜像，运行已缓存的业务镜像只需 Kagari、硬件虚拟化、BoxLite CLI 及其同版运行时。BoxLite 二进制和配套的 `boxlite-runtime/` 放在同一目录。[固定版本官方发布物](https://github.com/boxlite-ai/boxlite/releases/tag/v0.15.0)

```sh
release=https://github.com/boxlite-ai/boxlite/releases/download/v0.15.0
install_dir="$HOME/.local/opt/kagari-boxlite/0.15.0"
download_dir=$(mktemp -d)
(
  cd "$download_dir" || exit 1
  cli=boxlite-cli-v0.15.0-aarch64-apple-darwin.tar.gz
  runtime=boxlite-runtime-v0.15.0-darwin-arm64.tar.gz
  curl -fSLO "$release/$cli" && curl -fSLO "$release/$runtime" &&
    curl -fSLO "$release/SHA256SUMS" &&
    awk -v cli="$cli" -v runtime="$runtime" '$2==cli || $2==runtime' SHA256SUMS > selected.sha256 &&
    test "$(wc -l < selected.sha256 | tr -d ' ')" = 2 &&
    shasum -a 256 -c selected.sha256 &&
    mkdir -p "$install_dir" && tar -xzf "$cli" -C "$install_dir" && tar -xzf "$runtime" -C "$install_dir"
) || exit 1
export KAGARI_SANDBOX_BINARY="$install_dir/boxlite"
"$KAGARI_SANDBOX_BINARY" --version
```

在仓库根目录准备沙箱。使用独立的演示数据库路径，脚本将固定的镜像摘要输出到标准输出。脚本只向临时回环仓库推送镜像，导入缓存后关闭仓库。需要其他依赖时，部署者可以提供第二个参数，指向经过审核并锁定版本的 Docker 构建目录。准备过程在导入用户资料之前完成。缺包时，本版由部署者更新镜像配置；由作业请求并自动选择额外依赖属于后续工作。[镜像准备脚本](../scripts/prepare-sandbox-image.sh) · [表格依赖与校验值](../sandbox/images/spreadsheet/requirements.txt)

```sh
export KAGARI_STORAGE_PATH="$HOME/.local/share/kagari-boxlite-demo/kagari.db"
KAGARI_SANDBOX_IMAGE=$(scripts/prepare-sandbox-image.sh "$KAGARI_STORAGE_PATH.sandboxes") || exit 1
test -n "$KAGARI_SANDBOX_IMAGE" || exit 1
export KAGARI_SANDBOX_IMAGE
export KAGARI_SANDBOX_ENABLED=true
make build
```

如需维护事实文件，将 `sandbox.fact_root` 指向已经存在的专用目录。空值适合只处理附件的部署。业务服务使用原有模型和渠道配置，通过 `bin/kagari -config config.yaml run` 启动。以下测试使用本地样本、脚本化模型应答和模拟渠道，无需业务凭证。三个测试包顺序执行，便于共用同一个测试 home。

```sh
export KAGARI_TEST_KAGARI_BINARY="$PWD/bin/kagari"
export KAGARI_TEST_BOXLITE_BINARY="$KAGARI_SANDBOX_BINARY"
export KAGARI_TEST_BOXLITE_HOME="$KAGARI_STORAGE_PATH.sandboxes"
export KAGARI_TEST_BOXLITE_IMAGE="$KAGARI_SANDBOX_IMAGE"
go test -count=1 -v ./internal/sandbox -run '^TestBoxLite(Local|CrashRecovery)$'
go test -count=1 -v ./internal/personal/execution -run '^TestBoxLite(WorkbookTask|JobHandoff)$'
go test -count=1 -v ./internal/personal/service -run '^TestBoxLiteDelegatedFilePreview$'
```

以下两条命令分别验证启动时清理孤儿附件，以及原请求恢复后经投递 worker 发送附件。两者都使用临时 SQLite 文件库和独立的强杀进程。服务层用例使用本机回环模型夹具和模拟渠道，无需 BoxLite 镜像或渠道凭证。

```sh
go test -count=1 -v ./internal/personal/sqlite -run '^TestDelegationPreviewAttachmentCrashRecoveryRemovesOrphan$'
go test -count=1 -v ./internal/personal/service -run '^TestDelegationPreviewResumesSameOwnerRequestAfterCrash$'
```

上述 BoxLite 测试应在专用 home 执行，服务正常运行时持有 home 锁。SQLite 首次启用沙箱后，服务日志和 `trace --full` 持续使用元数据模式，即使随后关闭沙箱也会保留该设置。任务附件、事实目录、交接内容和业务记录仍按各自用途保存。

## 10. 验收记录（2026-11-26）

参考环境为 Apple Silicon ARM64、macOS 15.5、Go 1.27、BoxLite 0.15.0。表格镜像的 OCI manifest 为 `sha256:ea6e42b4fa34a37c5869c0ab37cb2db4e04f8e72288772061459d242e60d9697`，内含 openpyxl 3.1.5、et-xmlfile 2.0.0。BoxLite pull 打印的镜像配置摘要另为 `sha256:a3503587ad64e160dc89d8cddfb71e72d80f91a80a7f64313ff39492e956183f`；配置使用前者。Linux amd64 已交叉编译，KVM 实例待测。

| 用例 | 证据与结论 |
| --- | --- |
| 双作业隔离、执行及输出 | 两个同时存活的 Box 各自在同一路径留下独立标记，分别监听来宾 127.0.0.1:31241，均可读回自己的结果。双流截断保留原始长度，非零退出码可见，宿主测试凭证、未分配文件和出站网络不可用。[实机测试](../internal/sandbox/boxlite_test.go) |
| 额度、取消和进程崩溃 | 每个 Box 配 1 vCPU、256 MiB、1 GB、进程限额 16。来宾报告 1 vCPU、235672 KiB 内存及 1040912384 字节文件系统。进程受限时返回 EAGAIN，超额分配空间得到 ENOSPC，420 MiB 内存请求触发 MemoryError。从 A 开始命令至超时回收约 2.96 秒（含 0.9 秒执行期限），B 继续完成。终止测试父进程后，新服务约 2.32 秒回收自有遗留 Box，另一 owner 的原进程 PID 和来宾 boot ID 连续。[重启与回收测试](../internal/sandbox/recovery_test.go) |
| 环境准备与 XLSX | 在真实禁网 Box 中使用预装解析器。正常 Task 导入原始 XLSX、执行去重、生成新附件。宿主按字节摘要、工作表、行顺序和公式核对交付物，原件保持原样。程序化主对话在回调中选择新附件。实际 service.Runtime 领取任务及投递项，模拟渠道 Send 打开文件，另一个未选附件未发送。SQLite 记录一次投递及成功回执。关闭本机镜像仓库后完整复跑耗时 6.14 秒。此 XLSX 用例使用模拟渠道，Telegram 的 CSV 实测见第 11 节。[工作簿端到端测试](../internal/personal/execution/sandbox_workbook_test.go) |
| 人工编辑、并发写回、取消与恢复 | 工具调用发现输入集合变化，重新列举和读取后写入新索引。SQLite 事务阻止过期 Run 继续写入。两个 Task 竞争同一旧版只成功一次。单测在文件替换与进度登记之间注入中断，重新打开根后补余项，保留人工修改并报告冲突。[工具层](../internal/personal/execution/fact_tools_test.go) · [并发与授权](../internal/factdir/factdir_test.go) · [恢复](../internal/factdir/recovery_test.go) |
| Trace 与旧部署 | 关闭沙箱的旧 Task 按原路径运行。测试标记经工具输入、模型消息和错误复制后，原始日志以及关掉沙箱后导出的完整 Trace 都只留元数据；命令退出码可查。缓存命中率及依赖使用频率尚无统计口径。[模型与流式回调](../internal/logging/callbacks_test.go) · [Trace 回归](../cmd/kagari/trace_test.go) |
| 作业间文件交接 | 在三个真实 Box 中确认文件同名且彼此隔离；B、C 按同一不可变 ID 与 SHA-256 读入，SQLite 分别记录首次消费时的状态。递归检查覆盖上游被拒及派生版本的交付阻断。[三 Box 文件工具](../internal/personal/execution/sandbox_handoff_live_test.go) · [版本与失效](../internal/personal/sqlite/sandbox_artifacts_test.go) |
| 生产 Runner 与提前交付 | 主对话创建首批 A、B、C。A 的模型在一个下游成功导入后才结束；B、C 各自在 `work.txt` 写入不同结果，来宾报告三个不同的启动 ID。父执行器按预期字节的 SHA-256 核验 A 和 B，只选 B 的文件。模拟渠道打开并逐字节检查 `report.txt`，此时父 Run 仍为 running。测试随后才放行 C 在原 Box 中继续执行命令、导出和核验。SQLite 里只有一个文件投递项、一次发送和一个成功回执。[生产入口实机用例](../internal/personal/service/sandbox_delegation_live_test.go) |

**交付事务回滚与重放。** 写入 outbox 失败时，本次的附件行、快照和投递项一起回滚，调用方清理已经改名的文件。成功提交后，即使关闭并重新打开 SQLite，再按同一请求重放，仍沿用原快照、原附件 ID 和原投递项。[回滚与重放测试](../internal/personal/sqlite/sandbox_artifact_delivery_test.go)

**强杀后的附件恢复。** 服务持有实例锁，在接收消息和领取投递项之前检查当前库的 `attachments-<store_id>` 目录。对名称为「32 位小写十六进制 ID + `.bin`」的普通文件，恢复程序通过 `personal_attachments` 核对 ID，删除未登记的文件。[启动恢复](../internal/personal/sqlite/attachment_recovery.go)

验收先交付一个附件并持久化模拟渠道回执，再通过 `CommitDelegationPreview` 发布第二个附件。第二份文件已改名、目录已同步，事务正在插入附件投递项时，测试触发器让写入进程收到 `SIGKILL`。此时磁盘上有两份完整文件，SQLite 只登记了第一份。重启恢复后只剩第一份，按原 ID 读出的字节和原回执各字段均一致，发送次数仍为 1。第二次恢复也没有可重复领取的投递项。相同用例在修复前复现孤儿文件残留，修复后连续三次通过。[强杀与回执用例](../internal/personal/sqlite/attachment_crash_test.go) · [清理范围测试](../internal/personal/sqlite/attachment_recovery_test.go)

**第二次提前交付续交。** 同一 Run 登记两次提前交付请求，分别指定 `first.txt` 和 `second.txt`。服务测试等第一份回执写入 SQLite，再在第二份附件改名后、事务提交前强杀进程。此时模拟渠道只收到第一份文件，第二个请求仍是 `pending`，没有投递项。

重新启动 `Runtime.Run` 后，父执行器通过 `wait_delegation` 取回原请求，从冻结输入重建报告，核对文件名和 SHA-256 后提交第二份附件。两次运行使用相同的脚本化模型和确定性作业，重启时没有追加用户消息或传入上次的产物引用。渠道按实际 `Send` 调用独立记录读到的字节及回执。中断前记录为 `first.txt` 一次，重启后为 `second.txt` 一次。两个原请求均为 `committed`，每个请求各有一条 `sent` 附件投递记录，`attempts = 1`，完整回执与渠道记录相符。第一份附件的 ID、投递记录和回执与中断前一致。续交与孤儿清理用例在竞态检测下各连续通过三次。另在临时测试二进制中让投递 worker 重复发送第二份，渠道记录多出一次 `second.txt`，续交用例随即失败。[服务层续交测试](../internal/personal/service/delegation_resume_test.go) · [重新核验与选件](../internal/personal/service/delegation_resume_model_test.go)

上表的三 Box 生产 Runner 验收使用本地脚本化模型和模拟渠道。测试中的只读观察作业依赖 B 成功，用于确定何时发起用户请求；它不占用第四个 Box。三个文件作业都使用生产角色目录、`Runner.Execute`、真实 BoxLite 和 SQLite。这条主对话到渠道的实机用例在交付 worktree 中耗时 15.76 秒，开启竞态检测时为 15.43 秒。全量 `go test -count=1 ./...`、`go vet ./...` 及调度器、Runner、SQLite 的竞态测试均通过。第 10 节的用例未覆盖线上模型决策、Telegram、微信及 Linux KVM。Telegram 的收件与续交另见第 11 节。

**成本测量。** 基准直接调用 BoxLite 本地 CLI 的 run、exec、cp 和 rm。在单独的空 BoxLite home 使用本机回环仓库取镜像一次，耗时 0.293 秒。单 Box 配 1 vCPU、384 MiB、1 GB，执行四次“启动、生成 1,000,000 字节文件、导出、回收”。首次启动 3.030 秒，其余三次分别为 1.573、1.385、1.238 秒；四次导出 0.025–0.028 秒，回收 2.040–2.077 秒。四次结束后的 home 占 239736 KiB，测得 CLI 子进程峰值 RSS 68,861,952 字节。Kagari 实际使用受管 serve、来宾文件校验及 tar 传输。该通道另测双 Box 并发开启 2.557 秒，1,280,000 字节二进制往返 0.281 秒。上述 RSS 不含整个虚拟化栈的内存，整机并发峰值、生产负载预算与 Linux 实测仍是扩大部署前的验收项。

## 11. Telegram 私聊实机验收（2026-11-27）

本机 Telegram 客户端向配置的 bot 私聊上传一次 CSV（消息 `439`）。正式验收 `kR80` 在消息 `447` 中要求继续处理这份附件。Task `3`、revision `1`、Run `7` 经生产 `Runner.Execute`、BoxLite、SQLite 和 Telegram 收发客户端完成。主对话、父执行器及子作业的模型应答由本地脚本固定，以便两次进程启动时执行同一组动作。此记录覆盖真实收发和恢复；真实模型自行规划的一次实测见第 12 节。

| 文件 | 核对内容 | 字节数 | SHA-256 |
|---|---|---:|---|
| 原始附件 `tg-sbx-1127-kR79.csv` | 有表头，数据依次为 `plum,2`、`pear,3`、`plum,2` | 32 | `e620e99d04494e2af7f5018d16bc804ec7ecb2159aedb3a6ce816cf6993c48f6` |
| A 导出的 `seed.csv` | 按整行去重，保留首次出现的顺序 | 25 | `90a1614f14ffe66c8b1d05c0afd805193ff91a03ae7a520727c9ec8d501dc8e7` |
| B 的 `tg-sbx-kR80-B.csv` | 两行名称转成 `PLUM`、`PEAR`，数量仍为 2、3 | 25 | `b0ac7366df9dc24acf01e9e32d616fdfe28b9bd3b7027026bd2559d8c24c7a6d` |
| C 的 `tg-sbx-kR80-C.csv` | 表头 `metric,value`，数据为 `rows,2` 和 `total_units,5` | 34 | `8a5085479e13a409a6a8ac0b02a269a6dcd280ee2263e11d865903711264e43e` |

**同版与并行。** B、C 各自导入 `artifact_9998e493-6e8e-4709-af74-619167f128b5`。两台 Box 的 Linux boot ID 分别以 `c830ef46` 和 `5557b23a` 开头。验收在各自的 Python 命令内保留 1.5 秒观察窗口，两次命令的来宾起止时间重叠 1.405 秒。重启后，原 Run 从冻结的首批作业重新执行 A、B、C。B、C 共同导入这次 A 的新产物 `artifact_df88f39c-23ae-41da-ba2b-c2b47f91dccc`，摘要与前次相同，两台新 Box 的命令重叠 1.356 秒。

| 上海时间 | 用户动作与运行状态 | Telegram 与 SQLite 的核对结果 |
|---|---|---|
| 09:05:06 | 消息 `448` 请求先发 B。父执行器核验了 A、B，C 保持运行，等待导出。 | 请求 `3` 已提交。B 附件先到达，消息 `450`，outbox `6` 已写入回执。 |
| 09:05:23 | 消息 `451` 请求再发 C。C 的附件已改名为正式文件，进程在插入附件 outbox 行、提交 SQLite 事务前收到 `SIGKILL`。 | Run `7` 仍为 `running`，请求 `4` 为 `pending`，没有 C 的交付快照、附件投递记录或 Telegram 发送。附件目录里有一个未登记的 34 字节文件，内容摘要等于 C。 |
| 09:05:54 | 以相同数据库、模型绑定和 BoxLite home 启动新进程。服务领取原 Run 和请求 `4`，核验新尝试的 C，再由正常投递 worker 发送。期间用户没有追加消息。 | 请求 `4` 已提交。C 到达，消息 `453`，outbox `8` 已写入回执。原孤儿文件已清理，原始上传文件、B 的文件和完整回执均保留。Task 与 Run 均为 `completed`。 |

**收件与次数。** 在收件人的 Telegram 客户端内分别搜索两个完整文件名，每次都能跳转到对应的唯一结果。再用实际 `sendDocument` 成功响应中的 `file_id` 经 Telegram `getFile` 下载两份 CSV，逐字节比对上表内容。两个附件各有一次成功的 `sendDocument` 和一条 `sent` 投递记录，均为 `attempts = 1`。恢复前后对比，B 的附件 ID、outbox 行、回执渠道、账号、会话和消息号全部相同。最终回调为单独的文字消息 `454`。本次中断发生在 C 调用渠道之前；Telegram 已接收但本地回执尚未提交属于另一种故障窗口。

**复核方法。** 在验收数据库中运行下列只读查询，并与接收端文件名、Telegram 消息号及下载文件的 SHA-256 逐项比对。换一次验收时替换 Run ID，并为输出文件使用新的批次标记。

```sql
SELECT r.id AS request_id, e.message_id AS user_message, a.name,
       o.id AS outbox_id, o.status, o.attempts, o.receipt_message_id
FROM personal_delegation_preview_requests AS r
JOIN personal_events AS e ON e.id = r.event_id
JOIN personal_delegation_preview_snapshots AS s ON s.request_id = r.id
JOIN personal_outbox AS o ON o.delivery_id = s.delivery_id
JOIN personal_attachments AS a ON a.id = o.attachment_id
WHERE r.run_id = 7
ORDER BY r.id, o.id;
```

本次查询只返回两行。

| 请求 | 用户消息 | 附件 | outbox | 状态 | 尝试次数 | Telegram 回执 |
|---:|---:|---|---:|---|---:|---:|
| 3 | 448 | `tg-sbx-kR80-B.csv` | 6 | sent | 1 | 450 |
| 4 | 451 | `tg-sbx-kR80-C.csv` | 8 | sent | 1 | 453 |

**准备环境时遇到的两次失败。** 第一次复制既有 BoxLite home 后，元数据仍指向原基础盘，A 启动失败，发送结果附件 0 份。改用第 9 节的脚本直接向验收 home 导入镜像。随后 `kR79` 批次提前发出一份 B（消息 `444`），重启时脚本化子模型改用了随机端口，冻结的角色绑定校验失败，C 发送 0 次。正式批次 `kR80` 保持子模型地址和配置一致。两次失败中的脚本化主对话都曾发出完成文案，实际 Run 为 `failed`；正式批次改为检查 Run 状态后才确认完成。整场私聊共收到三份结果附件，包括前一批的 `444` 和正式批次的 `450`、`453`。

## 12. 真实模型从 Telegram 自主处理订单（2026-11-27）

**首次端到端验收未通过。** 模型自主拆分并正确计算了两份 CSV，但没有复用一个去重产物，Telegram 收到的结果附件为 0 份。

本轮用本机配置的 `TPK/GLM-5.2` 和 Chat Completions 接口。新验收库没有先前的脚本化对话。消息 `455` 附带合成文件 `orders-N27.csv`（12,543 字节，SHA-256 为 `a735da4460ee99a4c689561c9a173ba0733a6002a6ae396b9073e539f4d818a6`）。用户原话如下。

> 这批订单里有重复行。请按整行去重，保留第一次出现的顺序，再用同一份去重结果给我两份 CSV。明细叫 order-detail-N27.csv，保留原来的三列和行序，把 region 改成大写；汇总叫 order-summary-N27.csv，按大写地区字母顺序列出 region、orders、total_units，分别是地区、订单数和件数合计。明细核对好就先发我，我等着用；汇总核对好后再单独发。

独立校验的预期是 725 行输入去重后有 512 行、9,312 件。按地区分别为 EAST 128 单 / 2,433 件、NORTH 140 单 / 2,663 件、SOUTH 127 单 / 2,303 件、WEST 117 单 / 1,913 件。明细还要与原文件每行首次出现的顺序逐项一致。

**模型实际选的方案。** 正式轮的消息 `459` 重新上传同一文件及同一段说明。模型先调用 `read_attachment`，随后调用两次 `create_task`。两个后台 Run 于上海时间 10:58:42 同时进入运行，模型分别给它们分配一个 `sandbox` 作业。

| Task / Run | 模型分配的作业 | 冻结输入 | 核验通过的导出文件 |
|---|---|---|---|
| 1 / 1 | `detail` | 原始附件 `orders-N27.csv` | `order-detail-N27.csv`，9,377 字节，SHA-256 为 `b861bee459d3277dda5e96ea62c888b877da8353c228ca2c281f03003b701548` |
| 2 / 2 | `summary` | 同一个原始附件 | `order-summary-N27.csv`，89 字节，SHA-256 为 `c29c293c96168d050de8a20f9640e2a19c67f7be757394cd61735e0d5f5e676b` |

两个作业在不同的 Box 中分别从原表去重。两个作业的 Box 活动时段有重叠，宿主记录的单次 Box 命令区间没有交集。两个导出产物均经父执行器采纳。独立解析 CSV 也通过了明细顺序和地区汇总校验。SQLite 的 `personal_sandbox_bindings`、`personal_sandbox_dependencies` 均为零行，没有生成供两份报表共同读取的去重产物。

**交付与中断。** 明细和汇总的阶段 Run 都已完成，阶段报告中有沙箱产物 ID。验收结束时，附件表里只有上传的源文件。两次结案投递的附件列表都是 `[]`。

| 结果 | 主对话实际动作 | Telegram 文字回执 | CSV 发送次数 |
|---|---|---:|---:|
| 明细 | 主对话尝试结案、查找材料和读取附件，10 分钟后超时。Task 转为 `waiting_input`，私聊收到阶段成果和继续提示。 | `460` | 0 |
| 汇总 | 主对话把 Task 标为 `completed`，回复四个地区的统计，并要求用户确认后再发文件。原需求已要求核验后直接发送。 | `461` | 0 |

两条文字 outbox 记录均为 `sent`，各尝试一次。附件 outbox 行数为 0，提前交付请求及快照为 0，Telegram 的成功 `sendDocument` 记录也为 0。由于汇总附件从未尝试入队，针对该文件的提交前强杀点没有触发，本轮无法验证重启后的续交。收件端 Mac 随后锁屏，文字消息号根据真实 Telegram API 回执和 SQLite 核对。

复核同类验收时，先比对两个消费者的输入产物 ID，再检查 `personal_delivery_intents.draft_attachments`、`personal_outbox.attachment_id` 和 `receipt_message_id`。本轮的两个回执均对应空的 `attachment_id`。

**模型与运行条件。** Kagari 从本机的 `config.yaml` 和 `.env` 读取原模型名、端点、凭证、Chat Completions 协议及 10 分钟的 Agent 超时。正式轮启用 BoxLite 并使用独立数据库。验收程序只观察命令时间、记录 Telegram 成功响应，并在汇总文件即将插入 outbox 时注入中断。模型自行选择工具、作业、依赖、核验及发送项。

原配置缺少必填的 `model.context_window`，服务在轮询前退出。验收进程先使用 65,536 上下文与 8,192 输出预算。对消息 `455` 做本地复核，完整工具与请求按项目的 UTF-8 字节估算法为 54,098，超过该配置的输入上限 54,067，首次规划未发往模型，Telegram 收到失败文案 `456`。改为 131,072 上下文后，用户消息 `457` 要求继续原附件；真实模型调用了 `read_attachment`，下一次应答使用全部 8,192 个输出 token，随后该轮失败，仅发出文字消息 `458`。对同一网关做简短请求，配置中的 1,000,000 输出上限两次返回 HTTP 500，32,768 成功应答。正式轮使用 131,072 / 32,768 的本地预算。网关的模型列表未公布上下文容量。上述调整仅用于验收进程。

## 13. 共享去重与按序交付的 Telegram 复测（2026-11-27）

**两份 CSV 各收到一次。** 本机 Telegram 消息 `462` 重新上传了第 12 节的 `orders-N27.csv`，附件字节和说明原文均与消息 `459` 相同。主对话和三个沙箱作业使用同一配置的 `TPK/GLM-5.2`，上下文窗口和单次输出上限沿用第 12 节正式轮的 131,072 和 32,768 token。用户只说明如何处理附件及交付顺序，整个验收没有追加用户消息。

**上轮为什么失败。** 创建 Task 时只保存了原附件和作业目标。两个独立 Task 都能读到原表，调度器没有记录两个结果必须来自哪份中间产物。结案只校验模型选中的附件 ID，附带文字的空附件列表也能将 Task 标为完成。修复后，模型在同一修订声明共享输入、消费作业和有序交付文件。父执行器核验后固定实际产物 ID，投递 worker 按序发布，结案事务逐项检查产物来源和真实渠道回执。[交付计划](../internal/personal/file_delivery.go) · [产物绑定](../internal/personal/sqlite/file_delivery.go) · [投递与回执](../internal/personal/sqlite/file_delivery_publish.go)

**同一版本与并行处理。** 模型创建了一个 Task、一个 Run，首批作业为 `dedup`、`detail`、`summary`。只有 `dedup` 获得原附件。两个消费者都实际打开了 `artifact_87041fc8-6662-4ec8-88dc-cb630fd4be4f`（`dedup.csv`，SHA-256 为 `b4384079e65a5f85cc45ba26f87990ad0e98cc97d2e24f0c5e06128b23309135`），交付文件各有一条指向该 ID 的输入依赖。明细在 Box `wF6fOvf3B4xF` 中运行，汇总在 `yEHmJq4v1hmf` 中运行。两个 Box 均已就绪且均未开始关闭的区间重叠 40.448 秒。两份文件在第一条回执到达前均已算好；“另一作业仍在运行时核验首份”的覆盖见第 10 节和部分核验测试。[部分核验测试](../internal/personal/subagent/preview_test.go)

| 上海时间 | Telegram 收件 | 本地 outbox | 发送尝试 | 文件大小 | Telegram 下载文件的 SHA-256 |
| --- | --- | ---: | ---: | ---: | --- |
| 12:58:16 | 消息 `463`，`order-detail-N27.csv` | 1 | 1 | 9,377 字节 | `b861bee459d3277dda5e96ea62c888b877da8353c228ca2c281f03003b701548` |
| 12:58:45 | 消息 `464`，`order-summary-N27.csv` | 2 | 1 | 89 字节 | `c29c293c96168d050de8a20f9640e2a19c67f7be757394cd61735e0d5f5e676b` |

**中断与续交。** 第一份已取得回执后，第二份附件完成改名。验收进程在第二条文件 outbox 插入前收到 `SIGKILL`。此时 SQLite 只登记了一份结果附件和回执 `463`；汇总的已核验产物 ID 已持久化，磁盘另有一份未登记的 89 字节文件，其摘要与汇总相同。12:58:41 用同一二进制和数据库重启。恢复清理了孤儿文件，保留了源附件、明细附件 ID 和完整回执。正常的投递 worker 读取中断前固定的汇总产物，发送一次并写入回执 `464`。这次强杀发生在汇总调用 Telegram 之前。渠道调用中的进程中断会留下 `uncertain`，程序保留该状态供核对。

**收件复核。** 收件人的本机 Telegram 私聊按顺序显示了上述两条独立文件消息。分别用两条成功 `sendDocument` 响应返回的 `file_id` 通过 `getFile` 下载，核对了各自的大小、内容摘要和固定的产物 ID。用原附件独立重算，725 条记录按整行去重后为 512 条；明细逐行保留首次出现顺序并将地区转为大写。汇总按 EAST、NORTH、SOUTH、WEST 排序，各地区单数与件数均符合第 12 节的预期，共 9,312 件。

**任务结案与后台 Run。** 汇总取得回执后，主对话于 13:03:45 将 Task 标为 `completed`。13:05:36 发送的结案文字回执为 `465`，该条 outbox 没有关联附件。重启也触发了原 Run 的首批作业重算。两份文件已经交付后，父执行器两次生成上下文摘要失败，模型阶段最终记录 `unknown_error / operation failed`，Run 状态为 `failed`。日志没有给出更具体的原因。重算产生的新版本没有替换已发送的文件。

下面的查询可复核每份投递使用的输入、输出与回执。此次 Task ID 和修订均为 1，两行的 `shared_version` 相同。

```sql
SELECT i.ordinal, i.name, d.input_id AS shared_version, i.artifact_id,
       o.id AS outbox_id, o.status, o.attempts, o.receipt_message_id
FROM personal_file_delivery_items AS i
JOIN personal_file_delivery_plans AS p USING (task_id, revision)
JOIN personal_sandbox_dependencies AS d
  ON d.output_id = i.artifact_id AND d.input_id = p.shared_artifact_id
JOIN personal_outbox AS o
  ON o.id = i.outbox_id AND o.attachment_id = i.attachment_id
WHERE i.task_id = 1 AND i.revision = 1
ORDER BY i.ordinal;
```

**复跑环境。** 初次启动的验收目录仅有复制的镜像文件，BoxLite 的 `image_index` 为空，作业无法开 Box。期间没有产生或发送结果文件。使用 BoxLite CLI 向本次 home 重新 pull 原 digest，再运行 `TestBoxLiteLocal` 确认两个真实实例可同时启动，随后以同一个 Task 和 Run 恢复。按第 9 节准备新 home 时应在该目录完成镜像导入。临时故障注入与 Telegram 成功响应记录只用于验收。

**代码回归。** 全量 `go test -count=1 ./...` 和 `go vet ./...` 通过。另对共享输入校验、部分核验、回执约束和投递恢复的相关用例运行了竞态检测。覆盖的反例包括消费者直接使用原附件、缺一份回执就结案，以及渠道结果不确定时继续发送下一份。[共享输入校验](../internal/personal/sqlite/task_file_delivery_test.go) · [结案校验](../internal/personal/sqlite/task_file_settlement_test.go) · [按序投递与恢复](../internal/personal/sqlite/file_delivery_worker_test.go)

## 14. 已核验作业的恢复与复测（2026-11-28）

第 13 节中，SQLite 保住了去重文件、已交付明细及汇总的待发版本。调度器的批次 ID、作业结果和核验决定当时只在 Session 内存中。服务重新领取 Run 后再次调用 `DelegateBatch`，生成新批次，三个作业都重新进入 Runner。

上轮 13:02:44 和 13:03:02 的父执行器日志都记录了 `summary_failed`。第一次失败后仍能继续，第二次失败后没有下一次主模型请求，紧接着记录了模型阶段失败。对应的旧版预算代码在摘要失败且输入估算仍超过硬上限时返回 `ContextLimitError`，该轮本地硬上限为 91,750 个 UTF-8 字节。旧版错误分类将这类错误统一显示为 `operation failed`。根据调用顺序可定位到这个失败分支；旧日志没有保留最后的估算值或摘要失败的具体原因。两份附件的出站回执早于这次错误。

**修复后的行为。** `personal_delegation_jobs` 在派发前登记冻结的作业，在作业返回时记录结果和实际输入。核验决定与产物采纳、计划文件绑定在同一事务提交。恢复使用原批次和原产物，已完成且仍有效的作业可以直接供父执行器核验，已核验作业沿用原决定。被中断的作业回到队列，在新的 Box 中从头执行。旧版尚未登记作业恢复信息的 Run 仍按旧方式派发。摘要失败且超过硬上限时，预算处理器可将最近一轮已经完整且允许归档的工具输出换成持久引用，再检查预算；仍超限时，Run 错误会保留类别、估算字节数和上限。[恢复调度](../internal/personal/subagent/resume.go) · [持久化](../internal/personal/sqlite/delegation_resume.go) · [预算处理器](../internal/inputbudget/handler.go)

**回归验证。** 调度测试模拟去重和明细已采纳、汇总仍在运行时中断。恢复后只派发汇总，实际输入 ID 与中断前相同，父执行器可以完成整批核验。预算测试覆盖摘要失败后保留原请求，并从最近的完整工具轮生成可重读引用。[调度用例](../internal/personal/subagent/resume_test.go) · [预算用例](../internal/inputbudget/inputbudget_test.go)

**Telegram 消息 `466` 的组合验收未通过。** 2026-11-28，本机重新向同一 bot 上传 `orders-N27.csv`。入站说明与第 13 节消息 `462` 逐字一致，附件同为 12,543 字节，SHA-256 与第 12 节一致。模型 `TPK/GLM-5.2` 自行创建 Task 1、Run 1，派发 `dedup`、`detail`、`summary`。明细和汇总在各自的 Box 中打开了同一份 `deduped.csv`，其不可变 ID 为 `artifact_40dd7810-515f-4b2c-97b2-f9670709c6fd`。沿用原镜像和 10 分钟的阶段时限。验收程序仅在首轮汇总 Box 中将 Python CSV 读取放慢至每行 0.7 秒，并独立采样行数。

| 上海时间 | 实际发生的事 |
| --- | --- |
| 02:27:48 | 明细作业已成功，父执行器的 `wait_delegation` 返回。汇总仍在读取文件。 |
| 02:27:55 | 父执行器读取作业结果后再次调用 `wait_delegation`。汇总进程在 02:27:56 读到第 86 行，02:32:56 读到第 511 行。期间明细始终没有核验决定和渠道回执。 |
| 02:33:26 | 汇总作业已结束，第三次等待返回，耗时 330.726 秒。 |
| 02:34:25 | 父执行器调用 `review_delegation`，三个作业均获采纳。两份结果随后依计划发送。 |
| 02:35:35 | 两份文件均已取得回执。后台阶段的模型调用触及 10 分钟时限，错误为 `deadline_exceeded / operation deadline exceeded`。 |

| 文件 | 回执时间（上海） | Telegram 消息 | outbox | 发送尝试 | 下载字节数 | SHA-256 |
| --- | --- | ---: | ---: | ---: | ---: | --- |
| `order-detail-N27.csv` | 02:34:26 | `467` | 1 | 1 | 9,377 | `b861bee459d3277dda5e96ea62c888b877da8353c228ca2c281f03003b701548` |
| `order-summary-N27.csv` | 02:34:27 | `468` | 2 | 1 | 89 | `c29c293c96168d050de8a20f9640e2a19c67f7be757394cd61735e0d5f5e676b` |

**收件核对。** Telegram 的两次成功 `sendDocument` 响应分别对应一个已发送的附件 outbox 项。桌面随后锁屏，附件通过两条回执对应的 `file_id` 从 Telegram 重新下载。独立程序用原表复算了 725 条记录，明细的 512 条记录逐行符合首次出现的顺序和地区大写要求。四个地区按字母排序，各区单数与件数均正确，共 9,312 件。可用第 13 节的复核 SQL 在本轮验收库重现两条关联记录。

**提前交付与恢复。** 调度器第一次向父执行器报告已完成的作业时将其标为已通知。模型读完结果又调用等待，调度器要等到另一个作业完成才再次返回。首份回执比汇总作业完成晚约一分钟，因此没有触发强杀，也没有重启。三个作业各执行一次，全部发生在同一次服务启动期间。本轮证实了同版消费以及两份文件各发送一次。“明细送达时汇总仍在计算”未通过，“重启后只重跑汇总”仍待实机验证。[等待与核验调度](../internal/personal/subagent/wait.go)

**结案。** 阶段结束时 Run 1 记为 `failed`。02:36:45，主对话根据已交付的文件将 Task 1 结为 `completed`。02:37:39 的结案文字回执为 `469`，该消息未附文件。Task 与 Run 同时正常完成的验收项未通过。

## 15. 明细先发、汇总中断恢复与 Run 收尾（2026-11-28）

**消息 `472` 通过组合验收。** 明细回执早于汇总计算结束，强杀后只重跑汇总。两份文件各发送一次，原 Task 和 Run 均正常完成。

第 14 节暴露了两处问题。`wait_delegation` 第一次报告明细就将它标为已通知。父执行器读完结果再次等待时，调度器已经没有新的通知，于是一直等到汇总结束。现在，只要明细还需要核验，重复等待就返回它的批次和作业键。另一个问题出在最后一次核验之后。即使所有文件都已固定，执行器仍向模型请求收尾文字，沿用的 10 分钟阶段时限在该调用中耗尽。现在，只要求文件的阶段在下一次模型调用前核对已采纳的作业和固定的文件版本，由执行器记录完成。Task 仍在渠道回执齐全后结案。两处判断的适用条件见第 3 节。

**原请求与模型。** 从本机 Telegram 私聊上传相同的 `orders-N27.csv`（12,543 字节），附第 12 节的原文。真实模型和本地预算沿用第 14 节的 `TPK/GLM-5.2`、131,072 上下文和 32,768 输出上限。首次入站 `470` 的 `create_task` 被拒，规划的下一轮输入估算为 99,511 字节，超过 91,750 字节的硬上限。Telegram 只收到文字 `471`，没有创建 Task。以相同配置重发原附件和原文，入站 `472` 创建 Task 1、修订 1、Run 2。模型声明 `files_only: true`，由 `dedup` 导出 `deduplicated.csv`，再由 `detail` 和 `summary` 消费该版本。作业名和中间文件名均由模型给出。

**怎样判定汇总仍在计算。** 首次执行时，验收程序将汇总 Box 内真实 CSV 读取放慢至每行 0.7 秒，采集进程号和已读行数。单条沙箱命令上限设为 9 分钟，阶段时限保持 10 分钟。重启后恢复正常读取速度。文件计算、模型核验、SQLite 提交和 Telegram 投递均走实际业务流程。

| 上海时间 | 现场记录 |
| --- | --- |
| 03:26:44 | `detail` 与 `summary` 在同一批次开始执行。两个 Box 分别为 `DcehrQf8Gzup` 和 `WM2W8l8fZmKF`。两次实际打开文件都绑定到 `artifact_b2a72af7-ea0a-48dc-bf6b-7fb5a3d5b5bb`。 |
| 03:30:16.668 | 父执行器采纳明细。03:30:16.689 的采样显示汇总进程 PID 13 已读到第 264 行。 |
| 03:30:17.957 | Telegram 返回明细消息 `473`。03:30:18.694，同一 Box 的同一进程读到第 267 行。 |
| 03:30:19.028 | 验收程序确认回执已入库后对服务发送 `SIGKILL`。退出状态为 `-9`。Task 和 Run 均为 `running`；去重、明细的核验决定已提交，汇总没有完成记录、产物绑定或 outbox。 |
| 03:30:32 | 用原二进制、原数据库和原镜像重启。`Runner.Execute` 只收到 `summary`，在新 Box `e02tWTOtKpBk` 中从头读取同一产物。 |

中断前后沿用批次 `90af0bf5-97fb-45f1-baac-987738d32933`。汇总的两次 attempt 分别为 `c256644f-d4b4-45a3-b13a-195e821fffb9`、`1e551c4a-df67-47c3-bc85-249556f1640a`。用第 13 节的 SQL 可复核两份交付物的输入依赖。下面的查询还可看到已经中断的第一次汇总读取。本轮 Run 2 有三条读取记录，一次明细、两次汇总。三条记录的 `input_id` 相同，实际使用时的核验状态依次为 `pending`、`pending`、`accepted`（前两次读取并行）。

```sql
SELECT json_extract(consumer, '$.key') AS job,
       json_extract(consumer, '$.attempt') AS attempt, input_id, used_review
FROM personal_sandbox_bindings
WHERE json_extract(consumer, '$.run_id') = 2
ORDER BY rowid;
```

**投递和结案。** 重启前后的明细产物、附件、outbox 和回执逐项相同。Telegram 成功 `sendDocument` 两次，与 SQLite 的两条附件 outbox 一一对应。03:32:39.357，汇总核验成功，执行器在同一毫秒以 `review_completed` 结束阶段。03:32:41.407，Run 2 写入 `completed`，错误为空。03:32:58.139，主对话将 Task 1 结为 `completed`。03:33:36 的结案文字回执 `475` 没有附件。消息 `470` 对应的后台记忆整理 Run 1 单独记录为 `failed`，未参与 Task 1 的执行和投递。

| 文件 | 回执时间（上海） | Telegram 消息 | outbox | 发送尝试 | 下载字节数 | Telegram 下载内容的 SHA-256 |
| --- | --- | ---: | ---: | ---: | ---: | --- |
| `order-detail-N27.csv` | 03:30:17.957 | `473` | 2 | 1 | 9,377 | `b861bee459d3277dda5e96ea62c888b877da8353c228ca2c281f03003b701548` |
| `order-summary-N27.csv` | 03:32:40.596 | `474` | 3 | 1 | 89 | `c29c293c96168d050de8a20f9640e2a19c67f7be757394cd61735e0d5f5e676b` |

验收结束时 Mac 桌面已锁屏。按两条 `sendDocument` 回执各自的 `file_id` 从 Telegram `getFile` 下载，文件大小和 SHA-256 均与各自已核验的产物一致。用原附件独立复算，725 条记录按整行去重后保留 512 条。明细逐行符合首次出现顺序，地区均已转大写。汇总按 EAST、NORTH、SOUTH、WEST 排列，订单数分别为 128、140、127、117，件数分别为 2,433、2,663、2,303、1,913，合计 9,312 件。

回归验证通过 `go test -count=1 ./...`、`go vet ./...` 和相关用例的三轮 `-race`。旧版在“读完明细后再次等待”测试中阻塞直至超时。新版还覆盖了完整核验后跳过下一次模型调用、恢复时直接收尾、读取完成证据出错，以及回执未齐时结案被拒。[部分核验](../internal/personal/subagent/preview_test.go) · [阶段收尾](../internal/agent/engine_test.go) · [回执与结案](../internal/personal/sqlite/task_file_settlement_test.go)

## 16. 消息 470 的建单失败与单次上传复测（2026-11-28）

**第一次为什么被拒。** 在第 15 节验收库，消息 `470` 的入站附件 ID 与 `create_task.jobs[dedup].inputs` 中的附件 ID 完全相同。模型也给出了正确的共享去重文件和两份交付物，但省略了顶层 `create_task.attachments`。旧实现按空列表创建 Task 输入，随后逐作业检查其附件是否属于 Task。存储层因此返回 `personal: job "dedup" selects an attachment outside the task`，并给出可用于修正参数的 `action_id=task-action-1`。错误和调用都保存在该事件唯一的 `tool_record` 中。

**为什么没有机会重试。** 下次调用前，本地估算超过 91,750 个 UTF-8 字节的硬上限。当前请求之后只有一轮已完成的工具交换，常规摘要要保留最近一轮，没有更早的完整历史可供摘要。兜底压缩把整轮 38,562 字节保存成材料，但只将工具返回值换成引用。单个推理块的 JSON 占 34,468 字节，调用参数也留在模型输入中。压缩后仍是 99,511 字节，超出上限 7,761 字节，第二次规划调用没有发往模型。

**修复的范围。** 新建 Task 时，若省略顶层附件列表，执行器只选择首批作业按 ID 引用、且随本条用户消息上传的附件。显式列表（包括空列表）仍限定作业可用的附件，其他附件按原校验处理。在同一事件中重放相同参数，补写按同一顺序推导出的附件 ID，仍复用原 Run。预算处理器归档带有推理且只含 `create_task` 调用和结果的完整工具轮后，把实参、结果、调用 ID 和原始材料引用带入下一轮，模型仍能读到错误和修正用的 `action_id`。原始归档可回读，预算未调高。[附件选择](../internal/personal/assistant/tools.go) · [规划记录压缩](../internal/personal/agentctx/context_budget.go)

**原记录重放。** 在隔离的数据库副本中，用 `470` 保存的原始参数调用工具，旧版重现同一拒绝；新版直接建立一个含三个作业和两份计划文件的 Task。另将原工具轮放到相同长度的固定测试前缀后，两版都使用现场的 91,750 字节上限。压缩前均为 99,275 字节，旧版压到 99,070 后仍拒绝，新版压到 64,676，保留了原请求、错误、调用参数和 `action_id`。这里的前缀用于对照测试，现场的 99,511 字节以当时的服务日志为准。

**一次上传的 Telegram 验收。** 17:42:44，本机 Telegram 私聊将原附件和原文作为一条消息 `476` 发给 Kagari。数据库里只有一条用户事件、一个入站附件。文本与 `470` 逐字一致，原附件 SHA-256 为 `a735da4460ee99a4c689561c9a173ba0733a6002a6ae396b9073e539f4d818a6`。验收继续使用 `TPK/GLM-5.2`、131,072 上下文和 32,768 输出上限。17:44:39，首次 `create_task` 成功，本轮只调用一次，生成 Task 1、修订 1、后台 Run 1。`dedup` 读取原附件并导出 `dedup.csv`。两个下游交付物都记录了对 `artifact_d1169cfd-bd2d-427d-9f16-f7e67b8fc645` 的输入依赖。本轮只对 Telegram 成功响应做旁路记录，作业按正常速度运行。

| 文件 | 回执时间（上海） | Telegram 消息 | outbox | 发送尝试 | 下载字节数 | 下载内容的 SHA-256 |
| --- | --- | ---: | ---: | ---: | ---: | --- |
| `order-detail-N27.csv` | 17:48:50.656 | `477` | 1 | 1 | 8,864 | `f2fcd90b4dd747c99db9c47560822e5618d0cf8fbbba682da1898902d6377a27` |
| `order-summary-N27.csv` | 17:48:51.972 | `478` | 2 | 1 | 89 | `c29c293c96168d050de8a20f9640e2a19c67f7be757394cd61735e0d5f5e676b` |

桌面私聊在这条上传之后依次显示明细和汇总，各一条。按两条成功回执中的 `file_id` 从 Telegram 重新下载，大小和摘要与各自被采纳的产物相同。用原表独立复算，725 条记录按整行去重后为 512 条，明细的三列、首次出现的行序和大写地区均正确。本轮明细有 513 个 LF 换行。汇总按地区排序，4 个地区合计 512 单、9,312 件，各区数值与第 15 节相同。

17:48:51，业务 Run 1 写入 `completed`；17:53:08，Task 1 写入 `completed`。之后另发一条结案文字，回执 `479`，无附件。同一入站另行触发的记忆整理 Run 2 记录为 `failed / operation failed`。该 Run 独立于建单和文件投递。

全量 `go test -count=1 ./...`、`go vet ./...` 和相关用例的三轮竞态检测通过。回归覆盖显式空列表、任务排除的附件、其他消息的附件 ID，以及归档后保留建单成功回包和失败修正依据。[建单测试](../internal/personal/assistant/file_delivery_tools_test.go) · [重试预算测试](../internal/personal/agentctx/context_budget_test.go)

## 17. 可选部署复审（2026-12-01）

基础部署可保留 `executor: sandbox` 的自定义角色，待启用时再提供镜像。关闭沙箱时，角色目录跳过这些定义，文本作业照常使用 `general`。普通附件任务可直接使用原有的文本工具和交付流程。回调处理已冻结的文件计划时，仍然逐项核对渠道回执。[配置用例](../internal/config/config_test.go) · [角色目录](../internal/personal/subagentmodel/catalog.go) · [附件建单用例](../internal/personal/assistant/file_delivery_tools_test.go)

显式启用时，`sandbox.image` 要求固定到 SHA-256 摘要。若 BoxLite 启动失败，服务报告具体错误。首次启用失败后再关闭沙箱，原库仍可记录完整 trace。已经成功启用过沙箱的库继续按原约定只记录元数据。[启动回归](../cmd/kagari/sandbox_test.go) · [trace 验证](../cmd/kagari/trace_test.go)

无沙箱回归覆盖文本附件读写、任务工作区和普通投递。文本分工用例在 SQLite 保存前四份作业结果后，先验证服务仍能回答另一条提问，再请求预览。渠道收到前四份的核验结果时，第五份作业仍在运行。放行第五份后，服务发出完整结果。[基础附件](../internal/personal/execution/attachment_tools_test.go) · [文本分工](../internal/personal/service/delegation_flow_test.go)

用缺少新增表的 schema 6 数据库验证了只读查询、服务升级、恢复和既有投递项的回执。另在本地终端渠道的兼容性测试中，清空可执行程序搜索路径，使用回环模型测试端点，分别在省略与显式关闭两种配置下发送一份 26 字节的文本附件。两次收到的字节都与原文相同，各有一条已发送的附件回执，数据库旁均未创建 BoxLite 目录。

启用模式沿用第 10 节的 Apple Silicon 环境和已缓存镜像。重新执行了真实双 Box 隔离、强杀后清理、XLSX 处理，以及三个沙箱子作业的文件交接和提前投递。提前投递用例在初始建单时传 `file_delivery: {"files":[]}`，随后由第二条用户请求选择 B 的产物。模拟渠道在 C 仍运行时收到 B 的文件。第 15、16 节保留真实 Telegram 收件记录。[BoxLite 原型](../internal/sandbox/boxlite_test.go) · [强杀恢复](../internal/sandbox/recovery_test.go) · [工作簿](../internal/personal/execution/sandbox_workbook_test.go) · [提前投递](../internal/personal/service/sandbox_delegation_live_test.go)
