# CPA-Qwen

CLIProxyAPI v8 的 Qwen 凭证插件。仓库是 [williamxhero/CPA-Qwen](https://github.com/williamxhero/CPA-Qwen)。运行标识是 `cpa-credential-qwen`，提供商是 `qwen`。

原 [CPA-Aliyun-Quota](https://github.com/williamxhero/CPA-Aliyun-Quota) 的额度工具已迁入本库。维护和构建以下三个产物只需本库及兼容的 Core 源码，无需检出旧库。已有部署请先核对[额度来源、兼容配置与迁移边界](docs/aliyun-quota-compatibility.md)。

## 长请求与内部流式聚合

支持能力协商的 [CPA-Core-ex](https://github.com/williamxhero/CPA-Core-ex) 默认自动选择内部流式。插件选定模型、端点和协议后，先检查原始请求和转换结果，再向 Core 查询本次发送方式。对兼容的非流式 Chat 请求，插件按目录选定的 Chat Completions 协议接收事件，最后返回一份 JSON。新模型不需要逐个加入名单。

客户端使用 `stream: true` 时仍逐段接收原生流。托管工具、多模态和无法无损还原的请求沿用原路径。只有 Core 可以根据明确的上游拒绝证据、重放安全性和剩余预算决定是否改走原路径，插件不会自行补发。

旧配置仍可在 `plugins.configs.cpa-credential-qwen` 下限制聚合范围。例如

```yaml
aggregate-chat-models: [glm-5.4, deepseek-v4.1-flash, qwen4-max]
request-timeout: 5m
```

- 删除 `aggregate-chat-models` 即交给 Core 自动选择。显式列表只允许其中的上游模型 ID，`[]` 关闭此插件的内部聚合。全局关闭或人工排除始终优先。
- 旧宿主没有能力协商时，仅处理明确列入名单的兼容请求。未配置名单、名单为空或新宿主协商失败时，保持原请求的传输方式。

原生流和内部聚合使用 Core 选定的空闲窗口。未设置全局窗口时沿用插件的 `request-timeout`，默认 5 分钟。新增推理、摘要、正文或工具参数片段会重新计时，心跳和状态通知不会。原生非流式上游在完整响应前无法报告进度。调用方取消或整笔截止优先。

构建时在临时 modfile 中将 `github.com/router-for-me/CLIProxyAPI/v8` 替换为同工作区含 `sdk/chatstream` 协商接口的 Core。


## 产物与入口

| 产物 | 用途 |
| --- | --- |
| `cpa-credential-qwen` | 千问推理凭证插件，兼容旧百炼额度配置 |
| [`aliyun-bss-quota`](cmd/aliyun-bss-quota-plugin/) | 兼容旧额度配置：`bss` 查账户金额，`command` 读取账户级额度；不参与推理 |
| [`bailian-quota`](cmd/bailian-quota/) | 百炼额度 CLI，与原生凭证插件配合读取旧 Coding Plan 用量 |

## 千问 Token Plan

新建凭证时，千问中国站的建议推理地址是 `https://token-plan.maas.qianwenaiapi.com/compatible-mode/v1`。保存时把地址和 API Key 一起写入凭证。模型发现和推理均使用 CPA 所选凭证保存的地址。

插件默认使用 `quota-source: manager`。CPA Manager 使用官方 `qianwen` CLI 的登录会话读取账号级额度。Core 的单凭证额度复查只接受与该凭证及额度范围匹配的读数，因此 Manager 取得的账号额度仅用于展示。

```yaml
plugins:
  enabled: true
  configs:
    cpa-credential-qwen:
      enabled: true
      quota-source: manager
```

从百炼迁移时可以移除 `command`、`command-args`、`command-timeout` 和旧额度绑定。继续使用百炼推理的凭证应保留原 `base_url`。插件 YAML 中旧式 `api-keys` 没有显式 `base-url` 时，沿用百炼北京地址。继续使用百炼额度查询的部署可以保留已有的 CLI 配置。为兼容旧配置，只填 `command` 时仍会启用 `command` 模式。

## 功能

- 每个密钥对应一个稳定的认证文件。推理使用宿主选中的那把密钥。
- 把 OpenAI Chat Completions 和 Anthropic Messages 转成上游 Chat Completions。
- Coding Plan 额度走 `bailian-quota`。三个请求窗口仍按严格协议校验；源库依赖浏览器会话时，后台刷新会受浏览器常开和登录状态影响，本 fork 改用官方 `bl` CLI、缓存和严格窗口语义。对应 [issue #1](https://github.com/williamxhero/CPA-Qwen/issues/1)。
- 缓存里如果只有一个真实的月度窗口，插件读出这一个窗口，不补 5 小时或周窗口，沿用上方已归档的严格窗口语义，避免把不存在的窗口伪造成零额度。
- 同模块另有只读的 `aliyun-bss-quota`，查的是账户金额，不是 Coding Plan 请求额度；旧的额度仓库能力已合并到本仓库，避免两份实现分叉。对应 [issue #8](https://github.com/williamxhero/CPA-Qwen/issues/8)。
- **完整上游模型目录**：源库在发现失败时用三个硬编码模型和 `qwen/` 前缀冒充完整目录，容易漏模型并误导路由。本 fork 发布上游返回的完整原始模型 ID，发现失败时保持空目录并等待刷新，不伪造候选。对应 [issue #3](https://github.com/williamxhero/CPA-Qwen/issues/3)。
- **百炼登录失效可恢复**：源库把官方 CLI 的登录过期误报为 `invalid_response`，用户看不到真正原因，也不会被引导重新登录。本 fork 识别官方错误码，提示并打开控制台登录页，登录恢复后继续刷新额度。对应 [issue #4](https://github.com/williamxhero/CPA-Qwen/issues/4) 和 [issue #5](https://github.com/williamxhero/CPA-Qwen/issues/5)。
- **凭证保存回滚一致性**：源库生成 Qwen 凭证时遗漏 `base_url`，面板保存后的运行时校验把正常保存误判为失败并回滚。本 fork 持久化完整字段并让保存前后校验与运行时文件一致。对应 [issue #6](https://github.com/williamxhero/CPA-Qwen/issues/6)。

## 验证

本插件依赖 CPA-Core-ex 的扩展 SDK；检查时显式选择宿主源码。脚本使用临时模块文件，不修改两个仓库的 `go.mod` 或 `go.sum`。

```powershell
python -B scripts/check-go.py --core-source '..\CPA-Core-ex'
python -B scripts/check-go.py --core-source '..\CPA-Core-ex' --mode vet
```

仓库中的 `internal/bailianquota` 包含 CLI 生命周期、取消和清理测试，不需要真实账户或额度请求。Go 测试还需 `node`（用于离线执行额度页 JavaScript，不安装依赖）。使用 [Coding Plan 验证记录](docs/coding-plan-quota.md#evidence-and-finite-outstanding-work)所引用的兼容 Core SDK 快照；仅靠公开 v8.0.0 SDK 不能验证本仓。

自有契约、测试节点及环境限制见 [需求注册表](docs/fork/REQUIREMENTS.md)和其[权威 JSON](docs/fork/requirements.json)。独立脚本级离线测试用 `python -B -m unittest discover -s scripts -v`；Windows 刷新测试须按 QWEN-11/16 运行每个 `-Case`。默认不执行 `live` 门禁、实机登录或部署。

## 构建

```powershell
python -B scripts/build-artifacts.py --core-source 'D:\path\to\CPA-Core-ex' --output 'D:\path\to\new-candidate'
```

需要 Go 1.26.10 或更高，以及带 `CGO_ENABLED=1` 的 GCC。产物是 `cpa-credential-qwen.dll`、`aliyun-bss-quota.dll` 和 `bailian-quota.exe`。

> 完成 issue 归档更新时间：2026-11-09 08:34:40 SGT（UTC+08:00）。已列入上述条目的 issue 后续不再重复归档。
