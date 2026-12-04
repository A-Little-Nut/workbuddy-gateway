# WorkBuddy 网关

把 CodeBuddy 账号变成 OpenAI 兼容接口的自托管网关，自带管理界面，不需要再装第二个面板。

- 兼容 OpenAI 客户端：`/v1/chat/completions`（流式与非流式）、`/v1/models`
- 多账号轮换：自动切换可用账号，处理冷却与失效；可选临期账号优先
- 内置管理界面：账号、模型、积分、任务、设置
- 每日签到、活跃上报、令牌保活，都能在界面里看执行记录
- 积分按余额采样推算，能看到每天的收入与支出

## 快速开始

```bash
cp config.example.json config.json
```

编辑 `config.json`：

- `api_key`：调用 `/v1` 接口时要带的密钥，自己设一个随机串
- `ui.password_hash`：管理界面的登录密码哈希，用下面的命令生成

```bash
bin/wb2api hash-password    # 输入密码，把输出的哈希粘进 config.json
```

启动：

```bash
bin/wb2api
```

默认监听 `127.0.0.1:7863`，管理界面在 <http://127.0.0.1:7863/ui/>。

## 添加账号

打开管理界面 → 账号 → 添加账号 → 选择区服（国服 `codebuddy.cn` / 国际服 `workbuddy.ai`）。

页面会显示二维码和授权链接。用手机扫码，或者在浏览器里打开链接完成登录；确认之后账号会自动出现在列表里，不需要手动点"完成"。

账号凭据保存在 `auths/` 目录，只在本机。删掉对应的文件就等于移除账号。

## 接入客户端

网关对客户端来说就是一个 OpenAI 兼容服务：

```bash
curl http://127.0.0.1:7863/v1/chat/completions \
  -H "Authorization: Bearer <你的 api_key>" \
  -H "Content-Type: application/json" \
  -d '{"model": "deepseek-v4.1-flash", "messages": [{"role": "user", "content": "你好"}]}'
```

`GET /v1/models` 会列出当前可用的模型。作为 new-api、LobeChat、Open WebUI 之类的上游时，填 Base URL `http://<地址>:7863/v1` 和上面的 `api_key` 即可。

`GET /healthz` 返回 200 表示还有账号能服务，503 表示当前没有可用账号。

## 界面里能做什么

| 页面 | 用途 |
|---|---|
| 总览 | 账号数、可用数、冷却、今日收支 |
| 账号 | 添加/禁用/移除账号，调整优先级，看余额与冷却，批量签到 |
| 模型 | 每个模型在哪些账号上可用，上下文长度、输出上限、思考档位、倍率 |
| 任务 | 签到、活跃上报、令牌保活，各自的计划时间与执行记录 |
| 积分 | 按账号或全部账号看余额变化与收支流水 |
| 设置 | 监听地址、上游参数（含指纹净化的额外词表）、账号池策略、任务时间等，保存后写回配置文件 |

设置修改会写入 `config.json`，**重启后生效**——账号池、上游连接和限流器都在启动时初始化。

## 配置文件

完整配置项见 [config.example.json](config.example.json)。常用的几项：

- `listen`：监听地址
- `api_key`：`/v1` 接口密钥
- `ui.enabled` / `ui.password_hash`：管理界面开关与登录密码
- `tasks.hours`：签到、活跃上报、保活分别在几点执行
- `pool.*`：账号选择与冷却策略
- `features.*`：上游新增黑名单时补的特征串与替换对，见下一节

## 指纹净化

上游内容审核对客户端写死的模板句做**逐字匹配**，不做语义审核：Claude Code、Codex、DSH 这些 CLI 的 system prompt 里有几句固定模板，原样出现就整单拒绝（`400 blocked by security policy`，或 `code=11-128`）。只要换掉其中一个词，同一句话就放行——语义没变，正常请求不再被误伤。

网关默认开启净化，内置 9 条特征与 7 组改写，两者分工不同：

- **特征**决定这份请求体要不要净化：命中任一条才进入清洗，普通对话原样发出，没有额外开销。
- **改写**是实际动作：把命中的模板句换成同义写法，其余内容逐字不动。header 键值之类的纯指纹整段剥离，不参与改写。

内置项随版本更新，设置页「上游 CodeBuddy → 指纹净化」里只读展示。额外词表放在 `features` 里，叠加在内置项之后：

```json
"features": {
  "sanitize_extra_features": ["new upstream blocked phrase"],
  "sanitize_extra_rewrites": [
    { "from": "new upstream blocked phrase", "to": "new upstream allowed phrase" }
  ]
}
```

什么时候需要加：上游新增黑名单、请求开始返回 400 `blocked by security policy` 时，不必等发版。加一条特征串让请求进入净化，再加一条替换对把词换掉，改 `config.json` 重启即可。设置页也能编辑这两项，保存一样写回配置文件、重启后生效。

注意：

- 替换对只改一个词就好，不要整段重写语义。它的目的是绕开逐字匹配，不是改写内容。
- `from` 留空、或者 `from` 与 `to` 相同的条目会被**拒绝**并在报错里指出是第几项，不会静默丢弃——静默丢弃会让人以为配置生效了，实际请求仍在带着指纹出站。
- 加完请重启网关：额外词表和其余配置一样，只在启动时读取。

## 为什么没有请求统计

这个项目只做一件事：把 CodeBuddy 账号变成 OpenAI 兼容接口（一个 2API 服务）。**请求数量、token 用量、成本账本这类统计一律不做**，全部交给下游。

原因是职责划分：

- 网关只知道"这次请求发给哪个账号、成没成功"，不知道"这个请求属于谁、该记多少额度"。这些信息在调用方，不在网关。
- 真正需要统计的场景，前面基本都会挂 new-api、LobeChat 这类带用户、分组、额度体系的网关。它们本来就会记账，网关再记一遍只会产生两套对不上的数字。
- 统计要做准，就得引入数据库、按 key 聚合、处理并发写入和历史归档——这些与"简单网关"的定位相冲突，还会成为故障点。

所以网关只保留和"让上游可用"直接相关的能力：账号池、冷却与熔断、签到/保活、指纹净化、SSE 与工具调用透传。

界面上的「积分」页是个例外，它的数据来源不是请求统计，而是**余额采样**：定时查一次上游余额，用相邻两次的差值推算收入和支出。这也解释了为什么它标注「按余额采样推算，非上游账单」——它不追踪单个请求，只看余额变化。

需要精确的请求级统计，请在下游做，那是它的职责。

## 部署

单二进制，无外部依赖，不需要数据库。数据只有三样，都在本地：

- `config.json`：配置
- `auths/`：账号凭据
- 状态目录：账号状态、积分采样、执行记录

容器部署：

配置必须放在**可写目录**里：设置页保存时会在 `config.json` 同目录创建临时文件再原子替换；只读的单文件挂载会报 `read-only file system`，无法保存。

```bash
mkdir -p config
# 已有 config.json 时先移进去：mv config.json config/config.json
podman build -t workbuddy-gateway .
podman run -d --name workbuddy-gateway \
  -p 7863:7863 \
  -v $PWD/config:/app/config:rw \
  -v $PWD/auths:/app/auths \
  -v $PWD/data:/app/data \
  --entrypoint wb2api \
  workbuddy-gateway -config /app/config/config.json
```

用 Quadlet 常驻时把上面的参数写成 `.container` 单元即可：`Volume=` 指向 config 目录，并用 `Entrypoint=wb2api`、`Exec=-config /app/config/config.json` 覆盖镜像默认路径。

## 常见问题

**界面打不开或一直跳登录页**
先看进程日志有没有启动错误；确认 `ui.enabled` 是 `true`，密码是用 `hash-password` 生成后填进 `ui.password_hash` 的。

**`/healthz` 返回 503**
说明当前没有可用账号。进界面看账号状态，可能是凭据过期需要重新登录，或者账号被手动禁用了。

**积分显示的和官网不一致**
网关没有上游的账单明细接口，积分是按余额定时采样推算的，页面里也标注了这一点。刚添加账号时余额可能还是 0，等下一次采样或手动刷新。

**签到没执行**
确认 `tasks.enabled` 是 `true`，且 `tasks.hours` 里填了执行时间；任务页能看到每次执行的时间、账号、耗时和结果。

## 许可

代码 MIT 许可。账号凭据只存在你自己的机器上，不上传任何地方。
