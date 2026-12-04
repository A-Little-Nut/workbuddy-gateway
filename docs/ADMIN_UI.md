# 管理界面实现方案

状态：已落地。本文描述 `internal/webui` 的最终实现：templ 组件 + Datastar + 随二进制嵌入的静态资源。草稿 `drafts/c2-franken/`（Franken UI）已并入本实现，`templates/`、daisyUI 与 htmx 已删除。

## 原则

- 服务端渲染：每个页面是一个 `a-h/templ` 组件，生成结果 `*_templ.go` 与源码一起提交。改 `.templ` 后必须跑 `make generate`，否则 CI 会红。
- 交互用 Datastar：动作请求带 `Datastar-Request: true`，处理器回 SSE 片段补丁；不带该头的普通表单提交仍得到 303 跳转。两条路径共用同一套处理器与同一份 CSRF 校验。
- 零前端构建链：Franken UI 与 Datastar 都是 vendored 文件，`go:embed` 进二进制，不需要 Node/Tailwind CLI。
- 协议层 `/v1/*` 不动，本方案只碰控制面。

## 文件

| 文件 | 作用 |
|---|---|
| `webui.go` | 路由、会话 cookie 与 CSRF、`page` 数据、页头页脚之外的公共处理器（登录、退出、视图分发） |
| `shell.templ` | 整页外壳：侧栏、顶栏、主题切换、toast 容器、内联样式与客户端助手（`wbToggleTheme` / `wbToggleNav` / `wbToast`） |
| `login.templ` | 登录页 |
| `overview.templ` `accounts.templ` `models.templ` `tasks.templ` `credits.templ` `settings.templ` | 六个视图的整页与片段 |
| `*_page.go` | 视图的数据装配（`fillModels` / `fillCredits` / `fillUsage` / `fillTasks`、设置表单）与渲染助手 |
| `add_account.templ` | `AddAccountPage`：`GET /ui/accounts/new` 的降级整页 |
| `login_wait.templ` | `LoginWaitPage` + `LoginStatus`：设备码登录等待页与轮询状态片段 |
| `actions.go` | 账号动作（禁用/启用/清冷却/刷积分）与设备码登录流程 |
| `sse.go` | `wantsDatastar`、SSE 写出、`mergeFragments` |
| `sampler.go` | 积分余额采样循环（5 分钟一次） |
| `secret.go` | 会话签名密钥的生成与读取 |
| `assets/datastar.js`、`assets/franken/{core.min.css,utilities.min.css,core.iife.js,icon.iife.js}` | 嵌入资源 |

## 路由

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/ui/` | 未登录跳 `/ui/login`，已登录跳 `/ui/overview` |
| GET/POST | `/ui/login` | 登录页与提交（旧路径 `GET /ui/signin` 仍 303 到 `/ui/login`） |
| POST | `/ui/logout` | 退出（`/ui/signout` 是旧别名） |
| GET | `/ui/{view}` | 封闭集合：`overview` `accounts` `models` `tasks` `credits` `settings`，其余 404。`credits` 接受 `?account=` `?window=`（`today`/`7d`/`30d`）`?model=`：带任一参数且是 Datastar 请求时只回两张卡的片段 |
| GET | `/ui/models/avail` | 模型可用账号弹层片段 |
| POST | `/ui/tasks/{key}/run` | 立即执行一个任务 |
| GET/POST | `/ui/tasks/{key}/config` | 任务设置弹层的读取与保存 |
| POST | `/ui/settings` | 保存整份设置到 `config.json` |
| POST | `/ui/settings/reset` | 表单恢复默认（不写盘） |
| GET | `/ui/settings/prompt` | 默认系统提示词弹层片段 |
| POST | `/ui/accounts/{uid}/disable` `…/enable` `…/cooldown/clear` `…/priority` `…/credits` | 账号动作 |
| POST | `/ui/credits` | 全量刷新积分 |
| GET/POST | `/ui/accounts/new` | 添加账号：Datastar 得到弹层片段，普通请求得到 `AddAccountPage` |
| GET | `/ui/accounts/new/{state}` | 等待页 `LoginWaitPage` |
| GET | `/ui/accounts/new/{state}/status` | 轮询状态：Datastar 得到 patch，普通请求得到 `LoginStatus` 片段 |
| GET | `/ui/assets/franken/` | Franken UI 资源目录 |
| GET | `/ui/static/datastar.js` | 唯一的单文件资源路由（精确匹配，不再有 `/ui/static/` 目录） |

## 渲染约定

- 整页：`XxxPage(d page)` → `@Shell(d.shellData(), body)`。`Shell` 负责 `<html>` 主题类、资源引用、侧栏高亮（`data-view`）与 toast 宿主。
- 片段：只渲染被替换的那一段，用 `sse.mergeFragments(selector, mode, fragment)` 下发；响应头是 `text/event-stream`，没有新增 JSON 管理接口。
- CSRF：动作表单用一个隐藏表单（`#accounts-csrf` / `#settings-csrf`）承载 token，Datastar 用 `@post(url, {contentType: 'form', selector: '#…-csrf'})` 带上；普通 HTML 表单直接写 hidden input。`checkCSRF` 同时接受 urlencoded 与 multipart（Datastar 发送的是 FormData）。
- 降级页：这两个页面服务于"非 Datastar 请求"（例如直接打开 URL、无 JS 的表单提交）。文案与表单字段沿用旧 daisyUI 页面，外壳换成当前 `Shell`；登录等待页的轮询由 Datastar 的 2 秒 interval 完成，htmx 已移除。

## 数据来源与存储

| 界面数据 | 来源 |
|---|---|
| 账号列表、冷却、成功/失败计数、余额 | `pool.Snapshot()` |
| 账号动作 | `pool.Disable/Enable/ClearCooldown/SetPriority/SetCredits` |
| 积分余额 | `upstream.Credits`（`/billing/meter/get-user-resource`） |
| 积分流水 | `internal/store` 的余额采样，相邻采样差即收支；签到成功额外记一条已知奖励 |
| 按模型用量 | 上游响应 `usage`：`upstream.StreamObserved` / `UsageFromResponse` 取一次，`store.RecordUsage` 按「天 × 模型 × 账号」聚合（`usage.json`，保留 30 天，写入 30 秒去抖） |
| 模型目录与倍率 | 每个账号的模型列表取并集，60 秒缓存 |
| 任务执行记录 | 调度器每执行完写一条 run（时间、任务、账号、耗时、结果、积分变化） |
| 设置 | `config.Config` 的内存副本；保存成功后原子写回 `config.json` |

账号优先级（0–100，默认 0）是运行状态，存在 `config.state_file` 的 `accounts.<uid>.priority`，不写进 `auths/*.json`——登录刷新会重写凭据文件。挑选时先按优先级分档，只看最高的、仍有健康账号的那一档；保底积分、最小选取间隔和积分/空闲权重只在档内生效。它只决定下一次挑选，不抢占已经在跑的请求；高优先级账号全部冷却/禁用/熔断时自然回落到下一档。

文件存储：`internal/store` 在 `config.state_file` 所在目录的 `data/` 下维护两个 JSON 数组——

- `samples.json`：每账号最多保留 7 天、2016 个采样点；
- `runs.json`：最多 500 条执行记录。

两个文件都在内存里保留全量、追加时原子重写（同目录临时文件 + `fsync` + `rename`），读请求不落盘。

采样口径：上游只暴露余额与周期额度，没有账单明细。采样器每 5 分钟为每个账号记一次余额（`Options.SampleInterval` 仅供测试覆盖，生产为 5 分钟，启动后立即采一次）。因此流水是**按余额采样推算**的：相邻两点之差计入收入或支出，签到成功时再补一条已知奖励；界面照此标注，不冒充上游账单。两次采样之间的多笔收支会被合并，这是采样口径的固有限制。

## 生成与 CI

- `make generate`：跑 `templ generate`。
- `make check-generated`：`generate` 后 `git diff --exit-code`，用于确认没有"改了 `.templ` 忘了生成"。
- `.gitea/workflows/ci.yml` 的 `generated code is current` 步骤：按 `go.mod` 里的 templ 版本 `go install github.com/a-h/templ/cmd/templ`，再跑 `make check-generated`，任何未生成的差异都会让流水线失败。

## 不做 / 已知缺口

- 图标与下拉全部用 Franken UI 组件：图标是 `<uk-icon icon="…">`（Lucide 图标集，随 `icon.iife.js` 打包），下拉是 `<uk-select>`（自绘 `uk-dropdown` 弹层，弹层背景取 `--popover` 令牌，深浅色都跟主题走）。模板里没有手写 `<svg>`，也没有原生 `<select>`。
- 添加账号第 2 步用 `github.com/skip2/go-qrcode`（纯 Go、无 cgo）把 `authUrl` **原文**编码成 PNG data URI 塞进 `<img src="data:image/png;base64,…">`，与"在浏览器打开"按钮、授权链接并存。
- 登录轮询在服务端跑（每个 state 一个 goroutine，2 秒一次、15 分钟超时）：浏览器只负责刷新展示，关掉弹层不会丢掉已批准的登录。
- 上游没有账单或消费明细接口，积分流水只能是采样推算。
- 签到次数、请求次数没有数据源，概览页显示 `—`。
- 不做多管理员与权限分级（沿用单管理员密码 + 签名会话）。
- 不引入前端构建链，不新增对外管理 HTTP API。
