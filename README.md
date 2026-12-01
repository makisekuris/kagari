# Kagari

Kagari 是一个 Go 个人 Agent。`kagari run` 启动面向单一使用者的 Telegram 或微信私聊服务，持续推进后台任务并维护长期记忆。

Kagari is a personal agent written in Go. `kagari run` starts a Telegram or Weixin private-chat service for one owner, continuing background tasks and maintaining long-term memory.

运行需要 Go 1.27；进程锁使用 `flock`，支持 macOS 和 Linux。部署者提供模型 endpoint，并配置 Telegram bot 或扫码绑定微信；服务只向绑定的使用者私聊回复。

Requires Go 1.27. The process lock uses `flock` and supports macOS and Linux. You provide the model endpoint and configure Telegram or sign in to Weixin; the service replies only to the bound owner in private chat.

任务材料在采集后即保存，模型按页回查，并在后续阶段继承累计进展与未处理输入。请按端点实际容量设置必填的 `model.context_window`；超过容量的请求会明确失败，不会删掉当前任务要求后继续。数据与恢复规则见[上下文管理实现方案](docs/CONTEXT-MANAGEMENT-IMPLEMENTATION.md)。

Collected task material is saved immediately and read in pages. Later stages retain cumulative progress and unprocessed inputs. Set the required `model.context_window` to the endpoint's actual capacity. Requests that exceed it fail explicitly without dropping current task requirements. See the [context management implementation](docs/CONTEXT-MANAGEMENT-IMPLEMENTATION.md) for persistence and recovery rules.

## 日常操作 / Everyday commands

在项目根目录运行 `make` 或 `make help` 查看命令。需要 Go 和 Make；macOS 和 Linux 的 Make 均可使用。

Run `make` or `make help` from the project root to list commands. Requires Go and Make; Make on macOS and Linux is supported.

| 命令 / Command | 用途 / Purpose |
| --- | --- |
| `make init` | 复制示例配置，保留已有文件 / Copy example configuration, preserving existing files |
| `make build` | 为当前平台构建 `bin/kagari` / Build `bin/kagari` for the current platform |
| `make build-mac` | 构建 macOS arm64 产物 / Build for macOS arm64 |
| `make build-linux` | 构建 Linux amd64 产物 / Build for Linux amd64 |
| `make run` | 构建并启动所选 personal 渠道 / Build and start the selected personal channel |
| `make cli ARGS='...'` | 构建并执行任意 CLI 子命令 / Build and execute any CLI subcommand |
| `make check` | 运行全部测试和 `go vet` / Run all tests and `go vet` |
| `make test` / `make vet` | 单独运行测试或静态检查 / Run tests or static checks separately |
| `make fmt` | 格式化 Go 代码 / Format Go code |

GitHub Actions 在每次 push 和 PR 上运行 `make check`，Go 版本取自 `go.mod`。

GitHub Actions runs `make check` on pushes and pull requests, using the Go version in `go.mod`.

```sh
make cli ARGS='tasks'
make cli ARGS='tasks 1'
make cli ARGS='runs 1'
make cli ARGS='memories "answer style"'
make cli ARGS='memory-history answer_style'
make run CONFIG=path/to/config.yaml
```

`run` 和 `cli` 每次先构建，构建失败则停止。`CONFIG` 默认是 `config.yaml`，可在这两个目标上覆盖；`.env` 仍从当前工作目录读取。`ARGS` 按 shell 参数解析，包含空格的单个参数需像上面的 `memories` 查询一样加引号。检查命令输出 JSON。

`run` and `cli` build first on every invocation and stop if the build fails. `CONFIG` defaults to `config.yaml` and can be overridden for either target; `.env` is still loaded from the current working directory. `ARGS` is parsed as shell arguments; quote individual arguments containing spaces as shown with the `memories` query. Inspection commands print JSON.

跨平台构建关闭 CGO，产物名称包含平台和架构。macOS 默认使用 Apple Silicon 的 `arm64`，Intel Mac 使用 `MAC_ARCH=amd64`；Linux 默认使用 `amd64`，ARM 服务器使用 `LINUX_ARCH=arm64`：

Cross-platform builds disable CGO and include the platform and architecture in the output name. macOS defaults to `arm64` for Apple Silicon; use `MAC_ARCH=amd64` for Intel Macs. Linux defaults to `amd64`; use `LINUX_ARCH=arm64` for ARM servers:

```sh
make build-mac                    # bin/kagari-darwin-arm64
make build-mac MAC_ARCH=amd64     # bin/kagari-darwin-amd64
make build-linux                  # bin/kagari-linux-amd64
make build-linux LINUX_ARCH=arm64 # bin/kagari-linux-arm64
```

将对应产物与本地配置放到目标机器，直接运行该文件；`make run` 和 `make cli` 使用本机的 `bin/kagari`。

Place the matching binary and local configuration on the target machine and run that binary directly. `make run` and `make cli` use the native `bin/kagari`.

## Quickstart / 快速开始

### 1. 配置 / Configure

复制示例文件，保留已有的本地配置：

Copy the examples, leaving existing local files unchanged:

```sh
make init
```

在 `.env` 中填写 `KAGARI_MODEL_BASE_URL`、`KAGARI_MODEL_NAME`、`KAGARI_MODEL_API_KEY` 和 `KAGARI_TELEGRAM_TOKEN`。在 `config.yaml` 中填入唯一一个正数 `telegram.allowed_user_ids`；`run` 不支持多个 owner 或群聊目标。

Set `KAGARI_MODEL_BASE_URL`, `KAGARI_MODEL_NAME`, `KAGARI_MODEL_API_KEY`, and `KAGARI_TELEGRAM_TOKEN` in `.env`. In `config.yaml`, set exactly one positive `telegram.allowed_user_ids` entry; `run` does not support multiple owners or group destinations.

```yaml
telegram:
  allowed_user_ids: [123456789]

personal:
  task_concurrency: 4
  task_budget: 30m
```

### 微信与附件 / Weixin and attachments

将 `personal.channel` 设为 `weixin`，使用新的 `storage.path`，然后构建、扫码并运行。微信模式不要求 Telegram token 或用户 ID。`login` 不调用模型；`run` 仍需要模型配置。

Set `personal.channel: weixin` and choose a new `storage.path`. Weixin does not require Telegram credentials. Login does not call the model; the service still needs model configuration.

```sh
make build
./bin/kagari -config config.yaml weixin login -qr /tmp/kagari-login.png
./bin/kagari -config config.yaml channel status
./bin/kagari -config config.yaml run
```

二维码在终端显示；`-qr` 可选，图片路径须不存在。二维码过期后该图片会更新。同一微信用户重新 `login` 后，运行中的服务自动重载凭证；更换用户须先停止服务，再执行 `weixin rebind`。登录 token 更新后，请向 Bot 发一条新消息以恢复待发送结果。凭证保存在 `<storage.path>.channels/weixin.json`。状态命令展示本地配置与已保存账号，不代表平台当前可用。

The terminal displays the QR code. Optional `-qr` saves and refreshes a PNG at a previously unused path. Repeating `login` for the same user reloads credentials in the running service; changing users requires stopping the service and running `weixin rebind`. After a login token changes, send a new message to the bot to resume pending deliveries. Credentials are stored at `<storage.path>.channels/weixin.json`. Status reports saved configuration, not live platform availability.

两渠道支持文字和普通文件，单文件收发上限为 20,000,000 字节。Telegram 可以直接接收聊天图片，发出的 JPEG 或 PNG 符合 Telegram 图片尺寸和 10 MB 大小限制时，会直接显示在聊天中。微信收发图片使用普通文件消息。

Both channels support text and ordinary files up to 20,000,000 bytes each. Telegram accepts chat photos and displays outgoing JPEG or PNG attachments inline when they meet its photo dimensions and 10 MB size limit. Weixin handles images as ordinary files.

配置 `multimodal_model` 后，可以随 PNG、JPEG 或 WebP 图片提问，例如「截图里的错误码是什么？」。主 Agent 把问题和指定图片交给视觉模型，拿到文字结果后在同一轮回答。后台 Task 也可以分析分配给它的图片。文本附件支持读取最多 1 MiB 的 UTF-8 文本。附件保留至显式删除。

Configure `multimodal_model` to ask about an attached PNG, JPEG, or WebP, for example “What error code is in this screenshot?” The main agent delegates the image and question to the vision model and uses its text result to answer in the same turn. Background tasks can analyze images assigned to them. UTF-8 text attachments support reads up to 1 MiB. Files remain until explicitly deleted.

```sh
./bin/kagari attachments list
./bin/kagari attachments delete ATTACHMENT_ID
```

切换渠道需停止服务、修改 `personal.channel` 并使用同一新结构数据库重启。对话、任务、记忆和 persona 共享，待发送结果走当前渠道；成功或结果不确定的投递不会自动重发。旧 personal 数据库不迁移也不自动删除。删除附件保留既有分析与记忆，也不撤回已发送文件。更多细节见[渠道设计](docs/CHANNEL-DESIGN.md)。

Stop the service, change `personal.channel`, and restart with the same new-schema database to switch channels. Conversations, tasks, memory and persona are shared. Pending results use the active channel; sent or uncertain deliveries are not replayed automatically. Older personal databases are neither migrated nor deleted. Deleting a file preserves analysis and memory and does not recall remote copies. See the [channel design](docs/CHANNEL-DESIGN.md).

### 文件归档 / Document archive

在 `config.yaml` 中启用 `archive.enabled`，填写 S3 API 的 `archive.endpoint` 和已有私有桶的 `archive.bucket`。签名区域默认为 `us-east-1`。通过环境变量或本地 `.env` 设置 `KAGARI_ARCHIVE_ACCESS_KEY_ID` 和 `KAGARI_ARCHIVE_SECRET_ACCESS_KEY`。配置示例见 [config.example.yaml](config.example.yaml)。

Enable `archive.enabled` in `config.yaml` and set the S3 API endpoint and an existing private bucket. The default signing region is `us-east-1`. Supply `KAGARI_ARCHIVE_ACCESS_KEY_ID` and `KAGARI_ARCHIVE_SECRET_ACCESS_KEY` through the environment or your local `.env`. See [config.example.yaml](config.example.yaml).

发来文件后，可以说「把这份归档为厨房报价」「这是厨房报价的新版」或「找到提过防水质保的报价」。原件上传和轻总结在后台执行。Agent 按请求选版本，原件可下载后可以签发 15 分钟的链接。打开链接的设备需要能访问配置的 S3 地址。

After sending a file, ask Kagari to archive it, add it as a new version of an existing document, or find it by title, note, or summary. Upload and summarization run in the background. The agent selects the requested version and can issue a 15-minute link once the original is available. The device opening the link needs access to the configured S3 endpoint.

轻总结支持 UTF-8 文本和 `.docx` 正文。安装 Poppler 的 `pdftotext` 后可提取 PDF 前三页的文字层，配置 `multimodal_model` 后可概述 PNG、JPEG 和 WebP。对于暂时读不到正文的文件，可以随归档请求附上一句便于搜索的说明。版本规则见 [文件归档规划](docs/DOCUMENT-ARCHIVE-PLAN.md)。

Summaries support UTF-8 text and `.docx` bodies. Poppler's `pdftotext` enables sampling the first three PDF pages, and `multimodal_model` enables PNG, JPEG, and WebP summaries. Include a short description when archiving a file whose content Kagari cannot read. See the [archive plan](docs/DOCUMENT-ARCHIVE-PLAN.md) for version behavior.

### 后台分工 / Subagents

主对话可把较重的工作交给一个后台任务。默认关闭沙箱。文本分工、Task 工作区和文本附件收发无需安装 BoxLite 或 Docker。配置多模态模型后还可派发读图作业。启用沙箱后，上游一导出指定文件，下游就能在各自的 Box 中处理同一版本。父执行器可以先发回已核验的文件，再等其他分支完成。任务进行时可以继续提问，也可以要求先看已经核验的部分。自定义角色的示例见 [config.example.yaml](config.example.yaml)，作业字段、配额和验证命令见 [subagent 实施规格](docs/V2-SUBAGENT-PLAN.md)。

### 2. 启动服务 / Start the service

启动所选渠道后，在已绑定账号的私聊中直接发送任务或偏好：

Start the selected channel, then send a task or preference in the bound owner's private chat:

```sh
make run
```

```text
调查 https://example.com 的方案和主要风险。
以后回答请简洁一些，但保留关键依据。
```

后台任务成功入队后默认安静等待结果，不发送统一回执或定时等待提示。如果能根据用户输入给出具体的初步判断，可以先回复这部分分析。只发送网页链接时，Agent 会先做范围有限的初步阅读，再回复简短理解、判断和依据。相关的连续链接可以合并阅读，后补材料沿用当前任务；需要补充信息、执行失败和最终结果仍会通知。普通阅读回复默认不显示 Task/Run 编号，可引用消息或用任务内容继续追问。

Queued background work stays silent until results are available, unless the assistant can give a concrete initial analysis based on the user's input. There are no generic receipts or timed waiting notices. Sending a bare link starts a bounded first read, followed by a concise interpretation and supporting evidence. Related links can be read together, and later material can join the existing task. Required input, failures, and final results still receive replies. Ordinary reading replies omit Task/Run IDs; quote a message or describe the work to follow up.

模型只有显式返回 `reply_kind="content"`、`attachments=[]` 的严格 JSON 回复，且正文不超过 200 个 Unicode 字符时，才会在工具调用旁发送一条简短的面向用户的即时内容。其他混合文本、思考内容和超长正文会被静默忽略，不会截断；后续执行和最终回复继续进行，也不会额外调用模型生成概览。

The model may send one short user-facing interim reply alongside a tool call only when it explicitly returns a strict JSON response with `reply_kind="content"`, `attachments=[]`, and text no longer than 200 Unicode characters. Other mixed text, reasoning, and longer text are silently ignored without truncation; execution continues toward the final reply, with no extra model call to generate an overview.

## 配置 / Configuration

所有命令都会读取**当前工作目录**的 `.env`，无需手动 `source`。配置优先级为 **系统环境变量 > .env > YAML > 默认值**；显式设置的空值也会覆盖低优先级配置。`-config` 只指定 YAML 路径，不改变 `.env` 查找目录。

Commands load `.env` from the current working directory; no `source` command is needed. Precedence is **process environment > .env > YAML > defaults**. An explicitly set empty value overrides lower-priority values. `-config` selects the YAML file without changing where `.env` is loaded from.

| 设置 / Setting | 默认值 / Default | 说明 / Description |
| --- | --- | --- |
| `model.apiType` / `KAGARI_MODEL_API_TYPE` | `responses` | 选择 Responses（默认）或 Chat Completions，空值按 `responses` 处理 / Selects Responses (default) or Chat Completions. Empty values use `responses` |
| `multimodal_model` | 可选 / optional | 图片理解端点，单独配置 `base_url`、`name` 和 `KAGARI_MULTIMODAL_MODEL_API_KEY` / Independent image model endpoint, model name and API key. See [config.example.yaml](config.example.yaml). |
| `model.context_window` | 必填 / required | 端点输入加输出总 token 容量，不从模型别名推断 / endpoint input plus output token capacity |
| `storage.path` | `data/kagari-context.db` | SQLite 数据库 / SQLite database |
| `profile_path` | `profile.md` | V2 Agent 的 owner 背景与表达偏好 / Owner context and style for the V2 agent |
| `agent.streaming` | `false` | 为所选 API 启用 SSE 流式响应 / Enables SSE streaming for the selected API |
| `personal.task_concurrency` | `4` | 并行 Task worker 数，必须为正数 / Concurrent task workers; must be positive |
| `personal.task_budget` | `30m` | 每个 Task 的累计执行时长上限 / Total execution time limit per Task |
| `personal.timezone` | `Asia/Shanghai` | 新计划的默认 IANA 时区 / Default IANA timezone for new schedules |

`.env`、`config.yaml` 和 `profile.md` 已被 Git 忽略。不要将真实凭证写入示例文件或提交到仓库。

`.env`, `config.yaml`, and `profile.md` are Git-ignored. Keep real credentials out of example files and commits.

### 人格替换 / Persona injection

V2 `run` 通过 `persona.Default()` 读取人格提示词，并在启动时载入 `profile.md`。角色选择集中在 `internal/persona/main.go`；替换实现后重新构建并重启服务，修改 `profile.md` 后重启服务。

V2 `run` reads the persona prompt through `persona.Default()` and loads `profile.md` at startup. Persona selection lives in `internal/persona/main.go`; rebuild and restart after changing the implementation, and restart after changing `profile.md`.

内置永雏塔菲（默认）和明前奶绿。使用奶绿时，将 `internal/persona/main.go` 的导入改为 `nailv "kagari/internal/persona/nailv"`，并在 `Default()` 中返回 `nailv.Nailv{}`。奶绿人格参考[公开角色资料](https://laplace.live/about)，采用花店店员的背景和亲切、慵懒、偶尔吐槽的语气。

Built-in personas are Taffy (default) and Mingqian Nailv. To use Nailv, change the import in `internal/persona/main.go` to `nailv "kagari/internal/persona/nailv"` and return `nailv.Nailv{}` from `Default()`. Nailv draws on the [public character profile](https://laplace.live/about), using a flower shop assistant background and a friendly, laid-back tone with occasional teasing.

### 模型输出 / Model output

两种 API 均支持 `agent.streaming` SSE 流式响应。

Both APIs support SSE streaming through `agent.streaming`.

主对话和读取阶段在调用工具时不附加 JSON Schema 输出约束，最终结果由程序校验。主对话格式不合格时，只额外进行一次无工具的严格格式整理，不重做操作；自动记忆提取也使用严格 JSON Schema，因此模型端点仍需支持该能力。Task 执行器直接返回文字摘要。

Conversation and reading tool loops omit wire-level JSON Schema and validate the final result locally. A malformed conversation reply gets one tool-free formatting attempt without replaying actions. Automatic memory extraction also uses strict JSON Schema, so the endpoint must still support it. The Task executor returns a text summary directly.

## CLI 命令 / CLI commands

全局 `-config` 必须写在子命令之前。以下命令适用于本地构建的 `bin/kagari`：

Place the global `-config` flag before the subcommand. These examples use the locally built `bin/kagari`:

```sh
./bin/kagari -config config.yaml tasks
./bin/kagari -config config.yaml tasks 1
./bin/kagari -config config.yaml runs 1
./bin/kagari -config config.yaml memories 'answer style'
./bin/kagari -config config.yaml memory-history answer_style
```

- V2 `tasks [TASK_ID]` 输出最近 Task 或单个 Task 的 JSON；`runs TASK_ID` 输出该 Task 的 Run 记录。
- V2 `memories [QUERY]` 以不区分大小写的子串搜索当前有效的记忆；省略查询时列出最近记忆。`memory-history [KEY]` 输出最近记忆变更；传入 KEY 时精确筛选该键，历史中可能包含已遗忘前的值。这些命令只读 personal 表，不恢复或修改服务状态。

V2 `tasks [TASK_ID]` prints recent Tasks or one Task as JSON; `runs TASK_ID` prints that Task's Run records. `memories [QUERY]` performs a case-insensitive substring search over active memory keys and values; omitting QUERY lists recent memories. `memory-history [KEY]` prints recent memory changes, optionally filtered by an exact key. History can include values from before a memory was forgotten. These commands read personal tables without recovering or changing service state.

V2 通过 Telegram owner 私聊接收任务、取消或继续任务，也可自然表达稳定偏好、纠正和遗忘请求。例如：

V2 accepts tasks and requests to cancel or continue them in the owner's Telegram private chat. Stable preferences, corrections, and forgetting can also be phrased naturally. For example:

```text
调查 https://example.com 的方案和主要风险。
这个任务进展如何？
取消任务 #1。
继续任务 #1，补查兼容性；我授权按当前配置延长一次执行时间。
以后回答请简洁一些，但保留关键依据。
更正：我现在主要使用 Rust。
忘记我偏好简洁回答这件事。
```

每条直接用户消息处理后都会异步检查稳定事实和偏好。自动记忆检查始终静默，包括失败和需要澄清的情况；结果与错误保留在 Run 中，查询个人记忆可确认已生效的内容。用户明确要求保存、更正或遗忘时，主对话会同步提交记忆、变更历史和请求记录；成功后才可报告已生效，校验或版本冲突会作为工具错误返回。

After each direct user message, a background reviewer checks for durable facts and preferences. Automatic memory review stays silent, including failures and clarification; results and errors remain in Runs. When the user explicitly asks to save, correct, or forget a memory, the conversation synchronously commits the memory, its change history, and the request record. It can report success only after the commit; validation and version conflicts return as tool errors.

两个渠道的文字回复均使用普通文本，每条 outbox 分段最多 2,000 字节，按 UTF-8 字符边界切分；每段或每个文件总共最多尝试三次，包含首次尝试。发送结果未知时不会自动重发，避免重复消息。

Both channels use plain text replies, split into outbox parts of at most 2,000 bytes at UTF-8 character boundaries. Each text part or file gets at most three total attempts, including the first. An unknown send outcome is not retried automatically, to avoid duplicate messages.

V2 的 Task 状态、阶段成果、已用执行时间与时长上限、记忆和回执保存在 `storage.path` 指向的 SQLite 文件中。Worker 领取 Task Run 时，用时长上限减去该 Task 已用的执行时间，得到本次可用的时间；这个计算结果不单独保存。服务重启后，中断的后台阶段重新排队，已用时间不会清零。中断的主对话保留已经提交的操作并说明中断，未提交的要求需要重新提出，以免重复建任务。发送中断的消息标记为结果不确定；旧 V1 表不会迁移为 personal Task。当前 V2 schema 不兼容旧 V2 personal 数据库；使用新的 `storage.path` 启动，程序不会自动迁移或删除旧数据库。

V2 Task states, stage results, elapsed execution times and time limits, memories, and receipts are saved in the SQLite file at `storage.path`. When a worker claims a Task Run, it subtracts the Task's elapsed execution time from its time limit to find the time available for that Run. This calculated value is not stored separately. Restarting the service requeues interrupted background stages without resetting elapsed time. An interrupted conversation keeps committed actions and reports the interruption; the owner must repeat uncommitted requests, avoiding duplicate task creation. Interrupted sends are marked uncertain. V1 tables are not migrated into personal Tasks. The current V2 schema is incompatible with older V2 personal databases; start with a new `storage.path`. Kagari does not migrate or delete the old database automatically.

Task 执行器可以读取网页，也可以用 `ls`、`read_file`、`write_file`、`edit_file` 读写当前 Task 工作区内的 UTF-8 文本文件，每个文件最多 1 MiB。执行器还可用 `read_attachment` 读取选定材料、用 `write_attachment` 保存独立文本附件。启用 `sandbox` 后，后台 Task 可以在私有 Box 中运行命令、处理二进制附件，并按本次授权写回事实目录。[环境准备和验收](docs/V2-SANDBOX-SPEC.md)。浏览器工具用于读取、搜索和页面导航；提示词禁止发布、删除、购买或提交个人数据，但网站操作本身不受通用只读沙箱保护。

The Task executor can read web pages and use `ls`, `read_file`, `write_file`, and `edit_file` to read and write UTF-8 text files in the current Task's workspace, up to 1 MiB per file. It can also use `read_attachment` for selected materials and `write_attachment` to save independent text attachments. The sandbox is off by default. Text subagents, workspace tools, and text attachment delivery work without BoxLite or Docker. With `sandbox.enabled`, background Tasks can run commands in private Boxes, process binary attachments, and apply authorized changes to the configured fact directory. See the [sandbox specification and setup](docs/V2-SANDBOX-SPEC.md). Browser tools are intended for reading, search, and navigation. Prompts prohibit publishing, deleting, purchasing, and submitting personal data, but website actions are not protected by a general read-only sandbox.

每个 Task 的文件保存在 `<storage.path>.workspaces/<store_id>/tasks/<task_id>/`。继续任务或重启服务后，执行器仍使用这个目录。`edit_file` 要求待替换文本在文件中恰好出现一次。文件写入成功后就会保留，即使阶段随后失败或取消，也不会撤销修改。Run 的 `files` 列出本次成功写入或修改的文件相对路径；这些路径指向当前文件，不保存历史版本，也不表示文件已作为附件发送。选定文本成果需通过 `write_attachment` 保存，再由主 Agent 选择附件 ID 发送；工作目录文件不会自动转为附件。备份时需同时保留数据库、工作区、附件和凭证。

Each Task stores its files at `<storage.path>.workspaces/<store_id>/tasks/<task_id>/`. The executor uses the same directory when the Task continues or the service restarts. `edit_file` requires the text to replace to appear exactly once. A successful write is kept even if the stage later fails or is cancelled. A Run's `files` field lists the relative paths of files it successfully wrote or modified. These paths refer to the current files; they do not preserve older versions or indicate that the files were sent as attachments. Save selected text deliverables with `write_attachment`; the main Agent chooses attachment IDs to send. Workspace files are not automatically exported. Back up the database, workspace, attachments, and credentials together.

同一个数据库只能由一个 `run` 进程持有锁；只读检查命令可在服务运行时使用。

Only one `run` process can hold a database's lock. Read-only inspection commands remain available while the service runs.

### 定时计划 / Schedules

在私聊发“现在开始一轮番茄钟，专注 30 分钟、休息 10 分钟，到点提醒我”。计时提醒在第 30 分钟和第 40 分钟各发送一条消息，随后结束。明确说“循环”会重复整组阶段。也可以说“每周一至周五早上九点发一句‘起来走走’”，到点会直接投递这句话。可问“有哪些定时提醒”，或说“取消计时提醒 #1”。计时状态保存在 SQLite，服务恢复后按原定时间继续，只补最近一个到期阶段。

For a countdown, ask for one 30-minute focus session followed by a 10-minute break. Kagari sends the two messages at minutes 30 and 40 and finishes. Request a loop to repeat the steps. Calendar reminders such as “send ‘stretch’ at 09:00 every weekday” deliver the requested text directly. Ask for active reminders or cancel a timer by its reminder ID. After downtime, the service resumes the original timeline and queues only the latest due step.

在私聊中登记周期目标，例如“每天上海时间 9 点生成一道 Go 练习题”。普通计划每次创建独立 Task；连续检查计划只在完整检查已保存区间后推进进度。首次登记从未来的正常周期开始，不立即执行。停机错过多个周期时只创建一次任务；同计划仍有排队、执行或待决回调时跳过本次触发。稳定等待输入或执行时间用完的 Task 不阻止下一周期。

Register a recurring goal in chat, such as a daily Go exercise at 09:00 in Shanghai. Each activation creates an independent Task. Continuous checks advance their saved coverage only after a complete assessment. Registration starts at a future activation. Missed periods coalesce into one task; active work or an unresolved callback prevents overlapping automatic runs. Tasks waiting for input or more execution time do not block later cycles.

暂停或取消计划会取消尚未开始的 Task，已经开始的 Task 保留原输入。主动恢复从恢复时刻积累新的检查范围；固定附件或时间规则故障后的恢复保留原检查进度。回复某次结果默认只修改那一次 Task；明确说“以后每次”才修改计划。背景与当前记忆冲突时，程序附上具体建议；用户确认前不改计划，过期建议需重新确认。

Pausing or cancelling removes unstarted tasks while started tasks retain their input. Manual resume begins a new coverage scope; recovery from an attachment or schedule fault preserves the previous progress. Replies affect one Task unless the owner explicitly requests changes to future cycles. Background suggestions show concrete replacements and require confirmation; stale suggestions require another confirmation.

只读查询 / Read-only inspection:

```sh
make cli ARGS="schedules -limit 20"
make cli ARGS="schedules 1"
make cli ARGS="schedule-history -before 100 -limit 20 1"
```

计划详情包含待处理建议、近期 Task 摘要和投递状态。执行完成与消息送达分别记录。完整规则见[功能设计](docs/SCHEDULE-DESIGN.md)和[实现方案](docs/SCHEDULE-IMPLEMENTATION.md)。

Schedule details include pending suggestions, recent Task summaries, and delivery states. Execution completion and delivery are recorded separately. See the [design](docs/SCHEDULE-DESIGN.md) and [implementation plan](docs/SCHEDULE-IMPLEMENTATION.md).

### 从旧版本更新 / Updating from older versions

V1 阅读归档及其 `read`、`analyze`、`digest`、`status`、`export`、`retry`、`retry-delivery`、`db` 命令已移除。旧数据库和旧表不会自动删除，也不会导入 personal Task。上下文管理与定时计划使用 schema 6；请指定新的 `storage.path`，保留旧数据库及其工作区、附件和凭证，不执行迁移。

V1 reading archives and the `read`, `analyze`, `digest`, `status`, `export`, `retry`, `retry-delivery`, and `db` commands have been removed. Old databases and tables are neither deleted automatically nor imported into personal Tasks. Context management and schedules use schema 6. Choose a new `storage.path` and retain the old database, workspace, attachments, and credentials; no migration is performed.

从旧配置删除 `weekly`、`max_attempts`、`reader.cache_ttl` 和 `telegram.target_chat_ids`，以及对应的 `KAGARI_*` 环境变量。YAML 仍严格校验，保留这些旧键会报错。网页读取只在同一次 Task 阶段内复用 HTTP 结果。

Remove `weekly`, `max_attempts`, `reader.cache_ttl`, and `telegram.target_chat_ids`, plus their corresponding `KAGARI_*` environment variables. YAML validation remains strict and rejects these removed keys. HTTP results are reused only within one Task stage.

## 行为与限制 / Behavior and limits

- HTTP + Readability 读取网页，限制超时、响应大小、正文长度和链接数，并默认拒绝非公网地址。只有显式配置 `reader.allowed_non_public_cidrs` 才会放行指定网段。 / HTTP + Readability fetches web pages with timeout, response-size, content-length, and link limits. Non-public IPs are blocked by default; only explicitly configured CIDRs are allowed.
- X 通过公开 oEmbed 读取单帖，并提取正文中的裸链接与短链。Agent 自主选择追读，未读内容不能当成已核实证据；oEmbed 可能缺少长帖、线程或链接卡片。 / X oEmbed provides public post text and extracted links. The agent chooses further reads; long posts, threads and link cards may be incomplete.
- `read_url` 通过 HTTP GET 获取网页并提取正文与链接；显式启用 `browser.enabled` 后，`browse_url` 可在同一 Playwright MCP 会话中导航、读取快照、点击、输入、按键、等待或返回。省略 `action` 时默认为 `navigate`，兼容只传 `url` 的旧调用。`PageDown` 可向下滚动，`Enter` 可提交搜索。浏览器需要 Node.js 18+ 和本机 Google Chrome；每次 Task 阶段使用独立无头会话，不继承 Codex 或个人 Chrome 的登录状态。每次浏览器操作都会返回新快照；快照中的 `ref` 可用于点击或输入。仅支持这些交互，不提供任意代码、文件上传下载或标签页操作。 / `read_url` fetches pages over HTTP GET and extracts text and links. When `browser.enabled` is explicitly enabled, `browse_url` can navigate, read snapshots, click, type, press keys, wait, or go back in one Playwright MCP session. Omitting `action` defaults to `navigate`, preserving URL-only calls. `PageDown` scrolls down; `Enter` can submit a search. Requires Node.js 18+ and local Google Chrome. Each Task stage gets an isolated headless session without personal or Codex login state. Every browser operation returns a fresh snapshot; use its `ref` values to click or type. Only these interactions are supported; arbitrary code, file uploads/downloads, and tab operations are unavailable.
- `browse_url` 调用示例（每行都是一次工具调用；每次调用都会返回新快照，后续 ref 从最近一次结果中选择，以下省略快照正文） / `browse_url` examples (each line is a separate tool call; every call returns a fresh snapshot, so choose each later ref from the latest result; snapshot content is omitted below):

  ```json
  {"action":"navigate","url":"https://example.com"}
  {"action":"click","ref":"e5"}
  {"action":"type","ref":"e8","text":"search terms"}
  {"action":"press_key","key":"Enter"}
  {"action":"wait_for","seconds":2}
  {"action":"back"}
  ```

  单独刷新快照 / To request a snapshot explicitly:

  ```json
  {"action":"snapshot"}
  ```

- 默认每次 Task 阶段共享 6 次网页操作预算；每次有效浏览器操作都计数，包括失败，浏览器观察不会通过 URL 缓存复用。首次 `read_url` 请求会计数；同一 URL 后续读取可复用本阶段的 HTTP 结果且不再计数。默认最多 10 次模型迭代、3 分钟阶段时限。 / The default shared per-stage source budget is six operations. Each valid browser operation counts, including failures, and browser observations are not reused through the URL cache. The first `read_url` request counts; later reads of the same URL reuse this stage's HTTP result and do not count again. Ten model iterations and a three-minute timeout bound each Task stage.

## 日志与隐私 / Logs and privacy

数据库首次启用沙箱后，该服务的文件日志和完整 Trace 只保留运行元数据。后续关掉沙箱，这项约束继续生效。任务交付所需的正文仍由业务存储保存。下述完整调用日志适用于从未启用沙箱的数据库。

V2 `make run` 在 stderr 显示阶段、关联 ID、耗时和结果摘要；应用将完整调用记录保存为 JSONL。默认 `data/kagari-context.db` 对应 `data/kagari-context.logs/`，按约 50 MiB 轮转，保留最近 7 天且总量不超过 1 GiB，先触发的限制生效。`logging` 配置可修改这些值；V2 的 `log_level` 只调整终端阈值，文件始终保留 info 及以上记录。

V2 writes concise progress to stderr and full application call records to JSONL files. For `data/kagari-context.db`, the default directory is `data/kagari-context.logs/`. Files rotate around 50 MiB and expire after 7 days or when total storage reaches 1 GiB, whichever comes first. Configure these values under `logging`; V2 `log_level` controls the terminal threshold while files retain info and above.

```sh
./bin/kagari -config config.yaml events --limit 20
./bin/kagari -config config.yaml trace --event 42
./bin/kagari -config config.yaml trace --task 3 --full
```

`events` 提供近期事件 ID；`trace` 将关联日志与数据库当前状态放在一起，默认隐藏正文，`--full` 显示脱敏后的调用内容。查询使用只读数据库连接，不启动服务或恢复工作。记录范围、故障边界和验证依据见[观测性说明](docs/V2-OBSERVABILITY.md)。

`events` lists recent event IDs. `trace` combines related historical records with current database state; `--full` includes redacted payloads. Inspection uses a read-only connection and does not start workers or recover work. See the [observability guide](docs/V2-OBSERVABILITY.md) for coverage, failure behavior, and test rationale.

SQLite 保存 owner 私聊、Task 目标与成果、个人记忆及投递记录。它可能包含敏感个人信息和消息历史；妥善保管 `storage.path` 指向的数据库与本地日志。

SQLite stores owner messages, Task goals and results, personal memories, and delivery records. It can contain sensitive personal information and message history; protect the database at `storage.path` and local logs.

文件日志默认保留聊天正文、模型上下文与响应、工具定义、参数和结果。已配置的模型密钥、Telegram token 和明确的凭证字段会被屏蔽；普通正文中未知的秘密仍可能保留。日志目录权限为 0700、文件为 0600；请使用专用日志目录。

After a store first enables the sandbox, its service logs and full trace exports retain operational metadata only. For stores that have always had the sandbox disabled, file logs retain message bodies, model context and responses, tool definitions, arguments, and results. Configured model and Telegram credentials and explicit credential fields are redacted; unknown secrets in ordinary prose may remain. Log directories use mode 0700 and files 0600. Use a dedicated log directory.

本地测试和构建不能代替真实外部联调。模型 endpoint、X 页面和 Telegram bot 需要在目标部署环境分别验证。

Local tests and builds do not replace external integration checks. Validate the model endpoint, X pages, and Telegram bot in the target environment.

## 设计 / Design

Task、记忆、恢复边界和 CLI 见[设计说明](docs/V2-DESIGN.md)。

See the [design](docs/V2-DESIGN.md) for Tasks, memory, recovery, and CLI behavior.
