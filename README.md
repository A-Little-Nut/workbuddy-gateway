# WorkBuddy 网关

把 CodeBuddy / WorkBuddy 账号变成 OpenAI 兼容接口的自托管网关，自带管理界面与 Windows 桌面托盘程序，无需额外安装面板。

- 兼容 OpenAI 客户端：`/v1/chat/completions`（流式与非流式）、`/v1/models`
- 兼顾国服与国际服：支持 `codebuddy.cn` 与 `workbuddy.ai`（模型目录自动兼容 `/v3/config`）
- Windows 桌面体验：支持直接双击 `wb2api.exe` 无黑框运行，提供系统托盘图标、自动打开管理后台与单实例保护
- 多账号轮换：自动切换可用账号，处理冷却与失效；可选临期账号优先
- 内置管理界面：账号、模型、积分、任务、设置
- 每日签到、活跃上报、令牌保活，均可按计划自动执行并查看记录
- 积分分两本账：余额与收支按采样推算，按模型的消耗直接取上游响应里的 `usage.credit`

## 快速开始

### 方式一：Windows 桌面版（下载 Release，推荐）

1. 前往仓库的 **Releases** 页面下载 `workbuddy-gateway-v*-windows-amd64.zip` 并解压到任意有写入权限的文件夹（不要放在 `Program Files` 等只读系统目录）。
2. **直接双击 `wb2api.exe` 启动**（无需提前手动改配置文件或跑命令行）：
   - **首次自动初始化**：如果目录里还没有 `config.json`，程序会自动生成一份 `config.json` 与随机 `wb-...` 开头的 `api_key`，并自动在默认浏览器打开首次初始化页面 <http://127.0.0.1:7863/ui/setup>。
   - 在浏览器里设置管理员登录密码（也可查看或自定义 `api_key`），点保存后即自动登录进入管理后台。
   - **托盘与后台运行**：程序以纯桌面后台模式启动，不弹出命令行黑框；右下角系统托盘会出现 `WB` 图标，左键单击可直接打开管理界面，右键菜单提供 **打开管理后台 / 打开网关目录 / 查看运行日志 / 检查更新 / 重启网关 / 退出**（管理后台侧栏与总览页也支持检查 GitHub Releases、校验 SHA-256 后一键升级并自动重启）。
   - **单实例防重**：网关已在运行时再次双击 `wb2api.exe`，会直接打开管理界面，不会重复启动导致端口冲突。
   - **日志与排错**：运行日志保存在 `data\wb2api.log`（超过 5MB 自动轮转）；如端口被占用或目录不可写，会弹出提示框说明原因。
   - **可选参数**：`wb2api.exe -no-open` 可在启动时不自动弹出浏览器（适合加入开机自启）。

> 如需自动化/无头部署，仍可先复制 `config.example.json` 为 `config.json`，手动修改 `api_key` 并通过 `.\wb2api-cli.exe hash-password` 生成 `ui.password_hash`。

### 方式二：Linux / macOS 或命令行运行

1. 从 Releases 下载对应平台的压缩包并解压（或从源码编译），直接启动：

```bash
./wb2api
```

2. 首次启动会自动创建 `config.json` 与随机 `api_key`；打开管理界面 <http://127.0.0.1:7863/ui/> 按页面提示设置管理员密码即可完成初始化（也可先复制 `config.example.json` 并运行 `./wb2api hash-password` 手动配置）。

### 从源码编译

需要 Go 1.25+：

```bash
# Linux / macOS / 通用命令行版
make build

# Windows 桌面版（无黑框 + 系统托盘 + 内嵌图标）与命令行版
go build -trimpath -tags wingui -ldflags "-H=windowsgui" -o wb2api.exe ./cmd/wb2api
go build -trimpath -o wb2api-cli.exe ./cmd/wb2api
```

## 添加账号

打开管理界面 → **账号** → **添加账号** → 选择区服（国服 `codebuddy.cn` / 国际服 `workbuddy.ai`）。

页面会显示二维码和授权链接。用手机扫码，或者在浏览器里打开链接完成登录；确认之后账号会自动出现在列表里，不需要手动点"完成"。

账号凭据仅保存在本地 `auths/` 目录，不会上传到任何第三方服务器。删掉对应文件或直接在管理界面移除即可退出该账号。

> 隐私与安全提示：如果你要 Fork 或二次分发本项目，切勿提交自己的 `config.json`、`auths/` 或 `data/` 目录（`.gitignore` 已默认忽略这些路径）。

## 接入客户端

网关对客户端来说就是一个 OpenAI 兼容服务：

```bash
curl http://127.0.0.1:7863/v1/chat/completions \
  -H "Authorization: Bearer <你的 api_key>" \
  -H "Content-Type: application/json" \
  -d '{"model": "deepseek-v4.1-flash", "messages": [{"role": "user", "content": "你好"}]}'
```

`GET /v1/models` 会列出当前可用的模型。作为 new-api、LobeChat、Open WebUI、Claude Code / Cherry Studio 等客户端上游时，填写 Base URL `http://<地址>:7863/v1` 和上面设置的 `api_key` 即可。

`GET /healthz` 返回 `200` 表示还有账号能服务，`503` 表示当前没有可用账号。

## 界面里能做什么

| 页面 | 用途 |
|---|---|
| 总览 | 账号数、可用数、冷却、今日签到、今日请求与 API 接入信息（Base URL / 密钥复制） |
| 账号 | 添加/禁用/移除账号，调整优先级，看余额与冷却，批量签到 |
| 模型 | 每个模型在哪些账号上可用，上下文长度、输出上限、思考档位、倍率 |
| 任务 | 签到、活跃上报、令牌保活，各自的计划时间与执行记录 |
| 积分 | 余额、收支流水（按采样推算），以及按模型的请求数、token、缓存命中与积分消耗（来自上游 usage） |
| 设置 | 监听地址、上游参数（含指纹净化的额外词表）、账号池策略、任务时间等，保存后写回配置文件 |

设置修改会写入 `config.json`，**重启后生效**——账号池、上游连接和限流器都在启动时初始化。

## 配置文件

完整配置项见 [config.example.json](config.example.json)。常用的几项：

- `listen`：监听地址（仅本机使用保持 `127.0.0.1:7863`，局域网访问可改为 `0.0.0.0:7863`）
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

## 用量与积分统计

网关只做一件事：把 CodeBuddy 账号变成 OpenAI 兼容接口。调用方的归属、额度体系、成本账本仍然交给下游——网关看不到"这个请求属于谁"。

唯一自己记账的是**上游声明的用量**：上游在每个响应的 `usage` 里除了 token，还给出 `credit`（本次请求的真实扣费）。这个数字只有网关看得到（它在下游拿不到的响应体里），而且它天生能归到模型和账号上，所以「积分」页把它记下来。

两本账，来源不同，不能混着看：

| 数字 | 来源 | 页面标注 |
|---|---|---|
| 余额、今日收入/支出、流水 | 定时采样余额，相邻两点做差 | 「按余额采样推算，非上游账单」 |
| 按模型的请求数、输入/输出 token、缓存命中、积分消耗 | 上游响应 `usage`（`credit` 是单次扣费） | 「来自上游响应 usage.credit」 |

按模型那张表按「天 × 模型 × 账号」聚合，保留 30 天，写在状态目录的 `usage.json`。写入做 30 秒去抖：聊天是热路径，每次请求都重写文件不值得；进程被 `kill -9` 时最多丢一个间隔，正常退出会补写。

三条口径，决定了数字怎么读：

- **只采信上游**：token 不按字符估算，`credit` 不做本地定价；上游没给的数不猜。
- **缺失 ≠ 0**：响应里没有 `credit` 字段表示"没观测到扣费"，不是免费。这类请求计入请求数，单独列在「未观测」列，不加进积分。
- **中断算未观测**：客户端提前断开时上游可能不发末帧 usage，那次请求没有用量可记，页面上一行都不会多出来。

仍然不做：按调用方的统计（哪个下游 key 花了多少）、对外统计接口。前者网关没有数据源，后者会把简单的 2API 服务拖成带数据库的计费系统——需要精确到用户的账本，请在下游做。

## 容器部署

单二进制，无外部依赖，不需要数据库。数据只有四样，都在本地：

- `config.json`：配置
- `auths/`：账号凭据
- `data/`：账号状态、积分采样（`samples.json`）、执行记录（`runs.json`）、按模型用量（`usage.json`）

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

**Windows 双击 `wb2api.exe` 无法自动生成 `config.json` 或保存失败**
请确认没有把解压目录放在无写入权限的系统目录（如 `Program Files`），确保当前用户对程序所在目录有读写权限；如从旧版升级遇到 `ui.password_hash` 校验报错，可将 `ui.password_hash` 留空后重启，在浏览器初始化页重新设置密码。

**按模型那张表是空的**
它只统计"上游响应里带 usage 的请求"。刚启动、这段时间没有调用，或者客户端半路断开（上游不发末帧 usage）都会是空的。另外它需要状态目录可写——`usage.json` 写不进去时日志里有一行 `WARN: [usage]`，请求本身不受影响。

**界面打不开或一直跳登录页**
先看进程日志（Windows 查看 `data\wb2api.log`）有没有启动错误；确认 `ui.enabled` 是 `true`，密码是用 `hash-password` 生成后填进 `ui.password_hash` 的。

**`/healthz` 返回 503**
说明当前没有可用账号。进界面看账号状态，可能是凭据过期需要重新登录，或者账号被手动禁用了。

**积分显示的和官网不一致**
网关没有上游的账单明细接口，积分是按余额定时采样推算的，页面里也标注了这一点。刚添加账号时余额可能还是 0，等下一次采样或手动刷新。

**签到没执行**
确认 `tasks.enabled` 是 `true`，且 `tasks.hours` 里填了执行时间；任务页能看到每次执行的时间、账号、耗时和结果。

## 许可

代码 MIT 许可。账号凭据只存在你自己的机器上，不上传任何地方。
