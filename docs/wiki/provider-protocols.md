# Provider 协议

源码：[工厂](../../internal/providers/factory.go)、[统一接口](../../pkg/providerapi/provider.go)、[HTTP 路径与请求头](../../internal/providers/internal/providerhttp/http.go)。配置字段见[配置与模型](configuration.md)。

## 支持范围

| protocol / 实现 | 默认路径 | apiKey 认证 | 实际流式输出 |
| --- | --- | --- | --- |
| [openai-chat](../../internal/providers/openai/provider.go) | `/v1/chat/completions` | Bearer | SSE 正文和思考增量，工具调用收齐后交付 |
| [openai-responses](../../internal/providers/openairesponses/provider.go) | `/v1/responses` | Bearer | SSE 正文和推理摘要增量，终态确认工具调用 |
| [anthropic-messages](../../internal/providers/anthropic/provider.go) | `/v1/messages` | x-api-key | SSE 内容块和思考增量，终态确认工具调用 |
| [gemini-generate-content](../../internal/providers/gemini/provider.go) | `/v1beta/models/{model}:generateContent` | x-goog-api-key | streamGenerateContent SSE 文本和思考增量 |

四者均支持文本消息和工具调用转换。默认响应头等待上限 60 秒、请求总时限 10 分钟，调用方可设更短期限。非流式响应上限 4 MiB。统一事件为 delta、thinking_delta、tool_call、complete，由 Engine 转成前端事件。用量包含输入、输出、总 token 及服务返回的缓存读写量。见[前端事件](usage.md)。

protocol 推荐使用上表规范名，与 JSON Schema 一致。运行时 protocol / type 也接受以下别名，不区分大小写；都省略时默认 Chat，同时填写必须等价：

| 协议 | 别名 |
| --- | --- |
| Chat | `openai-chat-completions`、`chat-completions`、`openai-compatible`、`openai-compat`、`ollama`、`lmstudio`、`llamacpp`、`vllm`、`litellm` |
| Responses | `openai`、`responses` |
| Anthropic | `anthropic`、`anthropic-compatible`、`claude` |
| Gemini | `gemini`、`google`、`google-generative-ai` |

## 认证与装配

[启动快照](../../internal/providerconfig/snapshot.go)一次解析 provider 的密钥和请求头，并记录解析错误；[工厂](../../internal/providers/factory.go)把已解析的 `APIKey` 和 headers 直接交给适配器。请求期间不再读取 env 或密钥文件，首次使用其他模型也沿用同一快照。主模型和已启用功能的角色依赖必须通过本地配置解析，其他受影响模型选择时返回原因；修改配置或密钥后需重启。

Engine 启动时创建主模型适配器，其余按需创建并复用。`starscode config validate` 不创建适配器、不请求服务，因此不能确认远端认证、模型能力或服务兼容性。

工厂依赖 providerconfig 的已解析配置，各适配器使用 providerapi 消息与协议类型，不依赖 tools。四种协议共用 providerhttp 的路径、请求头、有界读取、SSE 帧读取、网络错误分类和 Retry-After 解析。Chat 的服务错误诊断包含 param，用于 responseFormat 回退。Anthropic 查询 modelcatalog 作为输出预算的回退来源。

## 路径与请求参数

baseURL 必须为绝对 HTTP(S)，不得带 userinfo、查询参数或 fragment。completionPath 是以 `/` 开头的路径，可带查询参数；与基址路径拼接时只消除重复的 `/v1`。Gemini 基址通常只写服务根，自定义路径必须含 `{model}` 和 `:generateContent`；流式调用替换为 `:streamGenerateContent?alt=sse`。

headers 覆盖同名默认头。Anthropic 默认版本头为 `2023-06-01`，可用 anthropicVersion 覆盖。

| 模型设置 | Chat | Responses | Anthropic | Gemini |
| --- | --- | --- | --- | --- |
| temperature | temperature | temperature | temperature | generationConfig.temperature |
| maxTokens | max_tokens | max_output_tokens | max_tokens | generationConfig.maxOutputTokens |
| reasoningEffort | reasoning_effort | reasoning.effort | 不支持 | 不支持 |

配置的 maxTokens 是调用方输出请求的上限，取两者较小值。配置未指定输出上限时，Engine 取目录输出上限、16384、窗口四分之一的最小值；未知输出上限采用 4096 再受窗口约束。

Chat 的 responseFormat 在内部请求带 ResponseSchema 时生效。auto 先用 json_schema，遇到对应不支持错误再回退 json_object。当前主循环和压缩使用普通回复，CLI `--json` 只控制事件封装。

## 完成终态与工具派发

流式与非流式适配器提供统一终态和协议结束原因。主循环只派发终态完整且调用 ID 唯一的批次。

| 协议 | 完整 | 截断 |
| --- | --- | --- |
| Chat | `stop`、`tool_calls`、`function_call` | `length` |
| Responses | `completed` | `incomplete` 且原因为 `max_output_tokens` |
| Anthropic | `end_turn`、`tool_use`、`stop_sequence` | `max_tokens`、`model_context_window_exceeded` |
| Gemini | `STOP` | `MAX_TOKENS` |

Chat 用 `choice.index=0` 定位正文、思考和工具调用。单候选可以省略索引。同一条流中出现非零索引或多候选帧时，整条流的候选都须给出索引，混用会返回协议错误。空 `choices` 帧不参与判断。含多个候选的响应或流帧须恰有一个索引为 `0` 的候选，每项都须给出索引。表中的完整终态遇到旧式 `message.function_call` 或 `delta.function_call` 字段时会报协议错误。缺少 `finish_reason` 时，主候选有正文、所有候选均未出现工具片段、拒绝或显式非完整终态，且流式请求收到 `[DONE]`，才按纯文本完整回复处理。任意候选拒绝或报告非完整终态都会阻止同批工具派发。拒绝正文仍会保留。

主循环收到截断或其他非完整终态时，保存可展示的正文、思考和完成事件携带的用量，并报告原因。`response.failed` 和中途断流会报错，并保存此前收到的正文和思考。通用摘要压缩收到完整终态和非空正文才写入摘要并推进 `summary_through`。

Chat 收到 `event: error` 或含非空错误对象的帧时返回服务错误。Anthropic 的内容块事件必须提供索引，所有块都必须在 `message_delta` 报告 `stop_reason` 前关闭，并收到 `message_stop` 才完成流。Gemini 的 `promptFeedback.blockReason` 直接结束被拦截的输入。候选给出 `finishReason` 后只接收用量更新，服务端响应体自然结束且通过 SSE 长度检查后才交付终态。传输中断或本地读取超限会报错并阻止工具交付，即使已收到 `STOP`。

Responses 的终态事件与响应状态冲突时会报协议错误。`incomplete` 使用 `incomplete_details.reason` 报告原因。拒绝事件、`content_part` 和 `output_item` 的 `added` 或 `done` 帧、最终快照都可登记拒绝。空拒绝也会拦截同批工具，最终快照省略拒绝块时仍保留拒绝终态。拒绝正文按输出索引和内容索引合并，避免重复展示各帧携带的同一段正文。消息项和工具项在 `response.output_item.done` 或最终快照中给出显式非完成状态时，整批按非完整处理。工具项加入时给出 `in_progress` 以外的显式非完成状态也会拦截整批。

## 原始状态、压缩与错误

统一消息分别保存正文、可展示思考、工具调用和协议原始回传块。Responses 保留 reasoning 的 encrypted_content 与完整 output。Anthropic 保留 thinking、redacted_thinking 和 signature。Gemini 保留原始非空对象 part，包括 thoughtSignature 和未映射的扩展字段。Chat 保留兼容服务的 reasoning_content。回传要求 provider、协议和实际模型均匹配。无正文和工具调用的历史 assistant 记录只有当前模型可回放时才发送。Anthropic 只含空文本块的旧记录也会跳过。Gemini 按用量字段更新 token 计数，尾帧中省略的字段沿用前值。

Responses 使用 `store=false`。模型项显式设 `nativeCompaction=true` 时，按原调用顺序配对工具结果后请求对应的 `/responses/compact`。返回的 `output` 须为非空数组，每项须为含精确键名 `type` 的对象，类型值须为非空白字符串。任一元素无效都会使整窗返回协议错误。合法窗口保留未知类型、扩展字段、密文和原顺序，可用于同 provider、协议和实际模型的下一次请求。

切换 provider 或模型时使用最多 12,000 UTF-8 字节的文字备份。优先完整保留旧摘要与本次重点，剩余空间用于本批记录的可见摘录。必保文字放不下时改用通用摘要。完整原始对话仍保存在会话日志中。原生压缩默认关闭，支持情况取决于服务端。

仅在尚未向前端交付任何事件时重试可恢复错误，最多额外两次；等待遵循 Retry-After，超过 30 秒则返回错误供用户后续处理。已输出的中断响应保存为部分文本，不重放已执行的工具。流必须收到协议终态才算完成；错误保留有界的服务诊断。

源码：[有界 SSE](../../internal/providers/internal/providerhttp/stream.go)、[原生压缩](../../internal/providers/openairesponses/compact.go)、[重试与工具调度](../../internal/agent/execution.go)。
