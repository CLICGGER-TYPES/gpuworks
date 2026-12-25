# 插件协议与线上格式（gwx/1）

插件包清单、发布者证书、信任更新、吊销列表、包索引、签名信封、`gwx/1` 的握手、健康与错误消息，以及插件推送的表，线上格式都定义在独立的 Go 模块 `pkg/extapi`（模块路径 `gpuworks.ai/gpuworks/pkg/extapi`）里。它只依赖标准库，插件只依赖它，不依赖 server。

这些格式已经冻结，本页逐个说明。server 按本页校验、安装与移除插件包，导入信任更新与吊销列表（`gpuworks plugin` 子命令，见 [CLI 参考](cli.md)）；插件宿主拉起并监管插件进程，接收并执行推送表，本页写到的合并、宽限与时间线语义由它执行。插件宿主的现状与尚未实现的部分见[扩展点](../dev/extensions.md#可安装扩展)，设计与取舍见 [ADR 0071](../adr/0071-installable-extensions.md)。

格式以黄金文件语料 `pkg/extapi/testdata/golden/` 为准。本页的每个 JSON 示例都与语料里的一个文件逐字节相同，页面源文件里示例上方的注释写明是哪个文件，`pkg/extapi` 的测试（`TestReferencePageExamplesAreGoldenFiles`）逐个比对，所以示例都是规范 JSON（单行、键已排序）。

## 通用规则

- **严格解码。** 读者只按自己认识的版本解码一个对象，遇到该版本没有定义的字段即拒绝（`PLUGIN_WIRE_UNKNOWN_FIELD`）。键区分大小写；重复的键、JSON 值之后的多余数据、类型不对的值、非法 UTF-8、不成对的 UTF-16 代理项转义（如单独的 `\ud800`）都拒绝（`PLUGIN_WIRE_MALFORMED`）。
- **`display` 是唯一宽松的部分。** 清单、证书、吊销条目、可用性行与横幅可以带一个 `display` 对象：任意 JSON 对象，编码后至多 8 KiB，原样保留以便转交。它只用于显示，从不改变核心执行的结果，旧的读者可以丢弃它。
- **数字、时间与字节。** 数字都是整数，绝对值不超过 2^53−1；时间是 RFC 3339 的 UTC 整秒（`2026-01-02T03:04:05Z`），同一时刻的其他写法都拒绝；字节串是带填充的标准 base64。
- **集合排序。** 作为集合的列表（角色、权限、码、文件、根密钥 id、命名空间等）必须按字节排序且不重复，所以一个集合只有一种编码。
- **码与参数。** `code` 是 [ADR 0067](../adr/0067-runtime-outcomes-as-codes.md) 的 UPPER_SNAKE 码；`params` 至多 16 个，键是 lower_snake，值是至多 512 字节的字符串、整数或布尔。

### 版本与兼容

| 对象 | 版本从哪里来 | 当前版本 | 读到更高版本时 |
|---|---|---|---|
| 包清单 | `schema` | 2 | `PLUGIN_MANIFEST_TOO_NEW`，参数带清单的 `min_core_hint` |
| 发布者证书、信任更新、吊销列表 | `format` | 1 | `PLUGIN_SCHEMA_TOO_NEW` |
| 信封、握手、健康、错误、推送与确认 | 协议主版本 | 1 | 握手时 `PLUGIN_PROTOCOL_UNSUPPORTED` |
| 推送表的行 | 推送的 `schema`，即协商好的能力版本 `table.<kind>@<n>` | 1 | `PLUGIN_SCHEMA_TOO_NEW` |

- 协议主版本 1 冻结：信封、握手、错误与推送信封的形状不再变化。
- 能力（`routes`、`table.availability` 等）各自带版本；在主版本 1 内发布过的能力版本永不移除。
- 任何改变核心执行结果的字段都只能作为对象的新版本出现，旧读者因此拒绝它，而不是悄悄丢掉一条限制。Go 里新版本可以是同一个类型上的新字段：解码时先看版本号，旧版本的对象带上新版本的字段，照旧版本读者的做法拒绝（未知字段，或枚举之外的值）。
- 已发布的黄金文件永不修改或删除（见[黄金文件](#黄金文件)）。

## 规范 JSON 与摘要

签名的载荷和推送状态的摘要都用同一种字节形式，所以一个签名或摘要只对应一份文档。规范 JSON 是 UTF-8 JSON，并且：

- 没有多余的空白；
- 对象成员按键的 UTF-8 字节排序，没有重复键；
- 只有整数，十进制书写，没有正号、前导零、小数或指数，零不带负号；
- 字符串只在 JSON 要求时转义：`\"`、`\\`，控制字符 U+0008、U+0009、U+000A、U+000C、U+000D 写成 `\b`、`\t`、`\n`、`\f`、`\r`，其余低于 U+0020 的控制字符写成小写十六进制的 `\u00xx`，其他字符都写成 UTF-8 字节本身。

摘要写作 `sha256:<小写十六进制>`，是规范字节的 SHA-256。

## 签名信封

签名的文档以信封传递：载荷字节与对它的签名放在同一个文件里，读者不会把一份文档与它另一个版本的签名配在一起。`manifest.sig`、`publisher.crt` 里的每张证书与信任更新都是信封。它与 server 发布通道的信封形状相同。

<!-- golden: envelope/v1/valid/two_signatures.json -->
```json
{"payload":"eyJjcmVhdGVkIjoiMjAyNi0xMS0xN1QwMDowMDowMFoiLCJmaWxlcyI6W3siZXhlYyI6dHJ1ZSwicGF0aCI6ImJpbi9saW51eF9hbWQ2NC9hY21lLWJhY2t1cCIsInNoYTI1NiI6IjUxYTFmMDVhZjg1ZTM0MmUzYzg0OWI0N2QzODcwODY0NzYyODJkNWY1MGRjMjQwYzE5MjE2ZDZlZGZiMWViNWEiLCJzaXplIjo0MDk2fV0sImlkIjoiYWNtZV9iYWNrdXAiLCJwcm90b2NvbCI6eyJtYXgiOjEsIm1pbiI6MX0sInB1Ymxpc2hlciI6ImFjbWUiLCJzY2hlbWEiOjEsInZlcnNpb24iOiIxLjAuMCJ9","signatures":[{"keyid":"acme-2026a","sig":"EREREREREREREREREREREREREREREREREREREREREREREREREREREREREREREREREREREREREREREREREREREQ=="},{"keyid":"acme-hsm-1","sig":"MEQiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIg=="}]}
```

| 字段 | 规则 |
|---|---|
| `payload` | 签名的字节原样（base64），必须是规范 JSON，至多 4 MiB；编码后的信封至多 6 MiB，`publisher.crt` 至多 24 MiB，超出的在解析之前即拒绝（`PLUGIN_WIRE_MALFORMED`，规则 `range`） |
| `signatures` | 1–8 个 `{keyid, sig}`；同一信封里 `keyid` 不重复；`sig` 为 1–512 字节 |

示例里的签名是填充字节，只演示形状。

算法属于受信任的密钥，不属于签名：读者用自己信任的、该 key id 下那把密钥的算法验证，签名无法选择更弱的算法。

| `alg` | 公钥 | 签名 |
|---|---|---|
| `ed25519` | 32 字节 Ed25519 公钥 | 对载荷的 64 字节纯 Ed25519 签名（RFC 8032） |
| `ecdsa-p256-sha256` | 未压缩 SEC 1 格式的 P-256 点（65 字节，`0x04‖X‖Y`） | 对载荷 SHA-256 的 ASN.1 DER 签名，即硬件密钥与云端密钥服务返回的形式；必须是最短的 DER 编码、其后没有多余字节，且 `s` ≤ n/2（low-S），否则不通过，所以一个签名只有一种编码；`Seal` 会把签名方返回的高 `s` 换成 n−s |

key id 符合 `^[a-z0-9][a-z0-9._-]{1,63}$`，永远只指一把密钥，从不复用。项目根密钥的 key id 以 `gwroot-` 开头（如 `gwroot-1`、`gwroot-2`），证书里密钥的 key id 以 `<publisher>-` 开头（且不以 `gwroot-` 开头），`gwroot` 不能用作发布者名，所以根密钥与发布者密钥、两个发布者的密钥永远不会同名。验证规则：

- 读者不认识的 key id 的签名被跳过，所以签名方可以先用新旧两把密钥一起签，再让读者改为信任新密钥。
- 受信任密钥的签名验证失败时，整个信封失败（`PLUGIN_SIGNATURE_INVALID`）：key id 只指一把密钥，失败只能是篡改或损坏，不可能是轮换。
- 至少要有一个受信任的签名通过，否则为 `PLUGIN_SIGNATURE_UNTRUSTED`；载荷不是规范 JSON 时为 `PLUGIN_WIRE_NOT_CANONICAL`。

## 包清单

`manifest.json` 是包的清单，按规范 JSON 存放，它的字节就是 `manifest.sig` 的载荷。`publisher.crt` 是 1–4 个证书信封组成的 JSON 数组，发布者轮换密钥时可以同时带新旧两张证书。

<!-- golden: manifest/v1/valid/minimal.json -->
```json
{"created":"2026-11-17T00:00:00Z","files":[{"exec":true,"path":"bin/linux_amd64/acme-backup","sha256":"51a1f05af85e342e3c849b47d387086476282d5f50dc240c19216d6edfb1eb5a","size":4096}],"id":"acme_backup","protocol":{"max":1,"min":1},"publisher":"acme","schema":1,"version":"1.0.0"}
```

用到全部字段的例子是语料里的 `manifest/v1/valid/full.json`。schema 2 与 schema 1 相同，只多了路由的 `scope` 与访问级别 `role`，例子是 `manifest/v2/valid/tenant_routes.json`；schema 1 的清单带其中任何一个都被拒绝，与只认 schema 1 的 server 一样。

| 字段 | 规则 |
|---|---|
| `schema` | 1 或 2 |
| `id` | 包 id，`^[a-z][a-z0-9_]{1,31}$`；也是路由段 `/api/v1/x/<id>/` 与目录名。必须属于 `publisher`：第三方的 id 以 `<发布者>_` 开头，项目发布者的 id 不含 `_` 或以 `gpuworks_` 开头，所以项目的 id 永远不会与第三方的相同；可用哪些前缀由证书授予 |
| `publisher` | `^[a-z][a-z0-9]{1,15}$`（不含下划线，`<发布者>_` 因而能无歧义地切开包 id；`gwroot` 留给根密钥，不能用）；必须等于签名证书的主体 |
| `version` | 语义化版本，不带前导 `v` |
| `min_core_hint` | 可选，至多 32 字节，只用于提示需要哪个 server 版本；兼容与否由 `requires` 决定 |
| `created` | 必须落在签名证书的签发窗口内 |
| `protocol` | 包支持的 `gwx` 主版本范围 `{min, max}` |
| `requires` | 包离不开的能力 → 需要的最低版本；server 缺任何一项即判定不兼容并说明是哪项 |
| `uses` | 可选能力 → 包能用的最高版本，运行时向下协商；同一能力不能同时出现在 `requires` 里 |
| `roles` | 包声明的特权角色，已排序；证书授予了才生效 |
| `permissions` | 管理员批准的权限 `<动词>:<对象>`，已排序；动词只有 `crypto`、`events`、`http`、`metrics`、`node`、`notify`、`push`、`read`、`svc`，对象来自每个动词的封闭词汇，见[权限](#权限) |
| `features` | 声明的功能键 `{key, presentation, gate}`：`presentation` 为 `promote`（显示为锁定）或 `conceal`（隐藏）；`gate` 为 `none`（总是完整）、`self`（本包作答）或 `authority`（只由命名空间的权威作答） |
| `routes` | 包的 HTTP 路由，见下表 |
| `ui` | 控制台界面包：`mode` 为 `module`（同源 ES 模块，需证书授予）或 `iframe`；`entry` 是 `ui/` 下的成员；`sdk` 是控制台 SDK 主版本范围；`nav` 是菜单项 |
| `node` | 节点部分：`app` 是 `node/` 下的应用描述，`images` 是 `node/images/` 下供离线站点用的镜像包 |
| `runtime` | 服务端部分：`lifecycle` 为 `resident`（随 server 启动）或 `on_demand`（用时启动、空闲停止；server 的策略不许它持有 `push:` 权限或声明功能，见 [server 的安装策略](#server-的安装策略)）；`mem_mib`、`cpu_milli`、`max_concurrency`（≤1024）为 0 时取默认；`devices` 是 `/dev` 下的设备节点，已排序 |
| `storage` | 数据目录：`kind` 为 `sqlite` 或 `files`；`ha` 为 `shipped` 或 `leader_local`（可重建的缓存）：`shipped` 声明数据要随 server 数据库复制，这一点尚未实现，今天单机上数据目录只在本机；控制面集群暂不支持插件，成员上的安装与升级以 `PLUGIN_CLUSTER_UNSUPPORTED` 拒绝（[ADR 0071](../adr/0071-installable-extensions.md) 的修订（2026-12-09）、[ADR 0120](../adr/0120-member-local-data-in-a-cluster.md) 的修订（2026-12-09））；`state_version` 是本构建写的数据格式版本（≥1）；`cold_copy_safe` 表示插件停止时可以直接复制 |
| `settings` | 管理员为包配置的值，见[设置](#设置) |
| `host_setup` | 封闭词汇里的主机步骤，从不是脚本；目前只有 `usb_device`（`vendor_id`、`product_id` 各 4 位小写十六进制） |
| `codes` | 包可能产生的全部码，已排序；每个码在包的 locale 里有 en/zh 文案 |
| `files` | 除 `manifest.json`、`manifest.sig`、`publisher.crt` 外的每个成员，按路径排序：`{path, size, sha256, exec}`；路径是相对路径，每段以字母、数字或下划线开头（没有 `.`、`..` 与隐藏文件），至多 512 字节 |

清单的一个部分存在时，`requires` 必须列出对应的能力，这样不支持它的 server 按能力拒绝，而不是误处理：

| 部分 | 必须 `requires` |
|---|---|
| `routes` 非空 | `routes` |
| `ui` | `ui.bundle` |
| `node` | `node.app` |
| `host_setup` 非空 | `host.setup` |
| `settings` 非空 | `host.config` |

路由挂在 `/api/v1/x/<id><pattern>`：

| 字段 | 规则 |
|---|---|
| `method` | `GET`、`POST`、`PUT`、`PATCH` 或 `DELETE`；`method` 加 `pattern` 不重复 |
| `pattern` | 以 `/` 开头，只由字面段（小写字母、数字、`_`、`.`、`-`）与不带正则的参数 `{name}` 组成；单独的 `/` 是包的根。拒绝正则参数（如 `{id:[0-9]+}`）、空段、`.` 与 `..` 段、百分号转义和同名的两个参数；同一 `method` 下只差参数名的两个 `pattern`（如 `/jobs/{id}` 与 `/jobs/{name}`）匹配同样的路径，算作重复。这样 server 与插件自己的路由器对同一路径的匹配不会不同 |
| `action` | `<包 id>.<动词>`，授权时用的动作名 |
| `access` | `admin`（管理员，会话或平台 token）、`admin_session`（仅管理员会话）、`member`（任何登录用户或平台 token）、`public`（不认证）；schema 2 另有 `role`（任何登录用户或平台 token，读 token 只能读，其中持有被授予了这条路由 `action` 的角色的，以及平台管理员；还没有包授予角色，所以只有平台管理员能调用，其余调用方在功能门控之后回 403 `ACTION_NOT_ALLOWED`，[ADR 0081](../adr/0081-role-gated-plugin-routes.md) 决策 1，ADR 0101 决策 7），不能设 `html` |
| `scope` | schema 2，可选：`platform`（缺省）或 `tenant`。平台范围的路由只对默认租户的账号开放；租户范围的路由对每个租户的账号开放，级别照旧，插件只给调用方自己租户的数据（主体的 `tenant_id`）。`public` 路由不能设。调用方缺的只是范围时回 403 `ACTION_NOT_ALLOWED`，在功能门控之后，所以隐藏的功能仍先回 404（ADR 0101 决策 7） |
| `feature` / `ungated` | 二者恰好设一个；`feature` 必须是本清单声明的键 |
| `write_when_read_only` | 功能只读时仍放行这个非 GET 写入（只做删除或放宽的写）；要求有 `feature` |
| `max_body` | 请求体上限，0 为 1 MiB，最大 1 GiB；超过 1 MiB 需要权限 `http:uploads` |
| `timeout_s` | 请求时限（秒），0 为 60 秒，最大 600；流式路由限定的是等待响应首字节的时间 |
| `stream` / `websocket` | 流式响应 / WebSocket 升级（仅 GET，且不与 `stream` 同时）；`websocket` 还要求 `requires` 或 `uses` 列出 `routes.websocket`：只提供 `routes` 的 server 上，`requires` 时不提供则不兼容；只在 `uses` 时包照常安装，但该路由不被服务 |
| `html` | 允许返回 `text/html`；只有 `public`、`admin` 与 `admin_session` 路由可以设 |
| `ai_readable` | AI 助手与 MCP 可读，仅 GET |
| `cookies` / `rate` | 仅 `public` 路由：允许设置 cookie（单点登录回调）/ 按客户端地址的令牌桶 `{per_minute, burst}`，各 1–100000 |

### 权限

每个权限对应提供它的能力。清单持有一个权限，就必须在 `requires` 或 `uses` 里列出它的能力：server 不提供某个 `requires` 的能力时按不兼容拒绝（`PLUGIN_INCOMPATIBLE`），只在 `uses` 里的能力不提供时包照常安装，但得不到这项服务。词汇之外的对象（拼错的读取面、未知的表种类或事件主题）是无效清单（`PLUGIN_WIRE_INVALID`，`rule` 为 `enum`），缺能力是 `relation`，`field` 都指向那个权限。风险等级由 server 给出，随 [`GET /api/v1/plugins`](api.md) 下发，控制台只负责显示。

| 权限 | 能力 | 风险 |
|---|---|---|
| `read:features` | `host.features` | `low` |
| `read:fleet` | `host.fleet` | `elevated` |
| `read:node_clocks` | `host.node_clocks` | `low` |
| `read:host_identity` | `host.host_identity` | `high` |
| `read:directory` | `host.directory` | `high` |
| `read:usage` | `host.usage` | `elevated` |
| `read:audit` | `host.audit` | `high` |
| `read:attestations` | `host.attestations` | `elevated` |
| `read:node_identity` | `host.node_identity` | `high` |
| `read:node_inventory` | `host.nodes` | `elevated` |
| `push:availability` | `table.availability` | `high` |
| `push:fleet_capacity` | `table.fleet_capacity` | `high` |
| `push:node_holds` | `table.node_holds` | `high` |
| `push:banners` | `table.banners` | `low` |
| `push:attestations` | `table.attestations` | `low` |
| `push:allowances`、`push:insert_caps`、`push:roles.core_actions` | `table.<种类>` | `high` |
| `push:prices` | `table.prices` | `elevated` |
| `events:node_fleet` | `host.fleet` | `elevated` |
| `http:routes` | `routes` | `low` |
| `http:public` | `routes` | `elevated` |
| `http:uploads` | `routes` | `low` |
| `node:workloads`、`node:jobs` | `node.app` | `high` |
| `notify:raise` | `host.notify` | `low` |
| `metrics:expose` | `metrics.expose` | `low` |
| `crypto:derive_key` | `host.derive_key` | `elevated` |

- `push:` 的对象是本模块定义的表种类，或为特权表保留的种类 `allowances`、`insert_caps`、`prices`、`roles.core_actions`（还没有表 schema，证书授予才能推）。`fleet_capacity` 与这些保留种类都需要证书授予。
- `events:` 只有 `node_fleet`：舰队读取的变更流，所以与 `read:fleet` 同属 `host.fleet`。`svc:` 目前没有对象。新的对象只随新的能力加入。
- server 不认识的权限一律按 `high` 显示。

### 设置

`settings` 是管理员为包配置的值的声明，至多 64 项，需要 `host.config`。server 存值前按声明校验，再交给插件。

| 字段 | 规则 |
|---|---|
| `key` | lower_snake，清单内不重复 |
| `type` | `string`、`integer`、`boolean` 或 `enum` |
| `label_key` | 标签的 locale 键 |
| `required` | 配置里必须有这一项 |
| `secret` | 仅 `string`：server 加密保存，从不回显，只交给这个插件 |
| `values` | 仅 `enum`，且必填：允许的值，lower_snake，已排序，至多 64 个 |
| `min` / `max` | 仅 `integer`：闭区间上下限，缺省不限；`max` 不小于 `min` |
| `max_length` | 仅 `string`：字节上限，0 为 4096，最大 65536 |

### server 的安装策略

清单之外，server 在能力检查之后、站点策略之前还执行自己的策略。安装时与每次重新校验时都执行，所以已安装的包在重新校验时同样会被拒绝：

- 有路由的包必须持有 `http:routes`，`public` 路由还要 `http:public`；缺了回 `PLUGIN_POLICY_REFUSED`，`rule` 是缺的权限，`value` 是路由（如 `routes.0`）。
- `on_demand` 的包大部分时间不在运行，所以不能持有 `push:` 权限，也不能声明功能（它作答的键在它停止时无人作答）；违反时回 `PLUGIN_STATE_ON_DEMAND`，参数 `id` 加 `permission` 或 `feature`。
- 只有 Linux 能执行主机步骤：其他平台上声明了 `host_setup` 的包回 `PLUGIN_HOST_SETUP_UNSUPPORTED`，参数 `id`。

### 主机配置（`host.setup@1`）

server 总是提供 `host.setup@1`，但只有 Linux 能执行它，其他平台上安装以 `PLUGIN_HOST_SETUP_UNSUPPORTED` 拒绝：清单的 `host_setup` 只是声明，不是脚本，由 root 运行 `gpuworks plugin host-setup`（或 `gpuworks install`、`upgrade`）按下面的规则渲染。`usb_device` 步骤的含义：

| 产物 | 规则 |
|---|---|
| udev 规则 | 每包一个文件；每个步骤两行，按 `vendor_id`、`product_id` 匹配，分别命中设备的 `usb_device` 节点（libusb 用的 `/dev/bus/usb/<总线>/<设备>`）与它的 hidraw 节点，只设 `GROUP="gpuworks-usb"`、`MODE="0660"`；不写 `SYMLINK`、`RUN`、`OWNER` |
| 已应用记录 | root 所有的文件，内容是步骤的摘要：`{"host_setup":[{"type","vendor_id","product_id"}...]}` 的规范 JSON 的 SHA-256，列表按类型、厂商、产品排序并去重，所以步骤的顺序不影响它；升级不改步骤就不需要再执行 root 步骤 |
| 沙箱 | 记录与当前步骤一致时，插件的 Landlock 规则另授 `/dev` 下设备节点的读写与 ioctl（也可列目录），并只读 `/sys/bus/usb`、`/sys/class/hidraw`、`/sys/devices`、`/run/udev/data` 以发现设备 |

记录缺失、不一致或可能被服务账号写过（不属 root、组或其他用户可写）时，插件不启动，状态 `needs_host_setup`，原因 `PLUGIN_HOST_SETUP_REQUIRED`，参数 `id` 与 `command`（要执行的命令）。设备之间的边界是节点的文件权限：沙箱授予的是目录，因为设备插上之后才出现、名字事先不知道。所以插件能打开 `/dev` 下服务账号本来就能打开的每个节点，不只是匹配的 USB 设备。

## 发布者证书

证书是发布者的签名密钥及其授权，作为信封的载荷传递，由项目根密钥签名（主机运维方信任的发布者按运维方的配置）。签发者是验证通过的签名的 key id，载荷里没有签发者字段。项目发布者的证书、授予无前缀命名空间或 `ui_module` 的证书，必须有项目根密钥的签名通过；只由主机运维方配置的签发者签名时为 `PLUGIN_SIGNATURE_UNTRUSTED`，参数 `field` 指出是哪项授权。

<!-- golden: publisher_cert/v1/valid/authority.json -->
```json
{"alg":"ed25519","format":1,"grants":{"authority_id":"acme_quota","feature_ns":["acme"],"id_prefixes":["acme_"],"min_isolation":"landlock","roles":["availability_authority","clock_authority"],"tables":["fleet_capacity"]},"keyid":"acme-2026a","not_after":"2027-02-01T00:00:00Z","not_before":"2026-11-17T00:00:00Z","public_key":"1+5QRW1qr6d5EuAxQt77BRh28RH6+gBNDvAKPKdkHV4=","publisher":"acme","serial":17}
```

| 字段 | 规则 |
|---|---|
| `format` | 1 |
| `serial` | 在同一信任锚为该发布者签发的证书里唯一（无论由锚的哪把密钥签名）；项目根密钥是一个锚，主机运维方配置的每个签发者各是一个锚，自己决定发布者名与序号，所以锚 + `publisher` + `serial` 指一张证书；≥1 |
| `publisher` | 主体，用这把密钥签的清单必须写同一个名字 |
| `keyid` / `alg` / `public_key` | 发布者的签名密钥，规则同[签名信封](#签名信封)；`keyid` 以 `<publisher>-` 开头，且不以 `gwroot-` 开头 |
| `not_before` / `not_after` | 签发窗口；`not_after` 必须晚于 `not_before`。`created` 落在窗口内的包在 `not_after` 之后仍然有效，已安装的包不会过期 |
| `grants.id_prefixes` | 必填：这把密钥可签的包 id，已排序，每项符合包 id 文法。以 `_` 结尾的一项覆盖以它开头的所有 id，其他项只覆盖这一个 id。每项都属于主体，规则同清单的 `id`（第三方以 `<publisher>_` 开头；项目发布者不含 `_` 或以 `gpuworks_` 开头），所以证书永远覆盖不到别的发布者的 id（`acme_` 不覆盖 `acmebank_pay`，项目证书不能写 `acme_`） |
| `grants.feature_ns` | 包可以在其中声明功能键的命名空间，已排序：只能是发布者自己的名字，项目发布者另可有 `""`（无前缀命名空间） |
| `grants.authority_id` | 唯一能对 `feature_ns` 里 `gate: authority` 的键作答的包 id；要求有 `feature_ns`，且被 `id_prefixes` 覆盖 |
| `grants.roles` / `grants.tables` | 包可以声明的特权角色 / 可以推送的特权表，已排序 |
| `grants.ui_module` | 包可以提供同源的控制台模块 |
| `grants.min_isolation` | 必填：`landlock`（只在 Landlock 能约束它的主机上运行）或 `none` |

项目发布者名为 `gpuworks`，它自己的包用无前缀的功能键和不带发布者前缀的 id：

<!-- golden: publisher_cert/v1/valid/project.json -->
```json
{"alg":"ed25519","format":1,"grants":{"authority_id":"quota","feature_ns":["","gpuworks"],"id_prefixes":["quota","sso"],"min_isolation":"landlock","roles":["availability_authority","clock_authority"],"tables":["fleet_capacity"]},"keyid":"gpuworks-2026a","not_after":"2027-02-01T00:00:00Z","not_before":"2026-11-17T00:00:00Z","public_key":"0RZF/KSeB5I5emmRFX7vHLklBOUA2A8ot0mLncySqxs=","publisher":"gpuworks","serial":1}
```

## 信任更新与吊销列表

信任更新由读者当前信任的至少一把项目根密钥签名，可以离线导入。读者记住已应用的最高 `serial`，拒绝更低或相等的，所以旧的更新无法重放。

<!-- golden: trust_update/v1/valid/rotate.json -->
```json
{"add_roots":[{"alg":"ed25519","keyid":"gwroot-3","public_key":"eC0hm7/hzMkrq452w7FbsvdumRZzFEroSPiJYIFGCqs="},{"alg":"ecdsa-p256-sha256","keyid":"gwroot-4","public_key":"BMX+c4VTtfKGKA3l0EjO3d6IXwcBTVbSabaijGatYQCn+OSfRFHDO2UzUlWZu07cpYIEmdreHZH0eYnGPrSojuY="}],"created":"2026-12-01T00:00:00Z","floors":[{"id":"acme_backup","min_version":"1.1.0"},{"id":"acme_quota","min_version":"2.0.3"}],"format":1,"retire_roots":["gwroot-1"],"revoke":[{"keyid":"acme-2025a","publisher":"acme"},{"cert_serial":9,"publisher":"acme"}],"serial":3}
```

| 字段 | 规则 |
|---|---|
| `format` / `serial` / `created` | 1 / 递增的序号 / 签发时间 |
| `add_roots` | 从此信任的根公钥，按 key id 排序，每个 key id 以 `gwroot-` 开头；不能同时出现在 `retire_roots` |
| `retire_roots` | 不再信任的根 key id，已排序，每个以 `gwroot-` 开头 |
| `revoke` | 吊销条目，见下文；至多 4096 条 |
| `floors` | 抬高包可安装的最低版本 `{id, min_version}`，按 id 排序；最低版本只升不降 |

四个列表至少有一个非空。每条吊销都写明 `publisher` 来限定范围，再用 `cert_serial`、`keyid`、`manifest` 中至多一个缩小范围；同一列表里不重复：

| 选择方式 | 吊销什么 |
|---|---|
| `publisher` | 该发布者的全部证书 |
| `publisher` + `cert_serial` | 一张证书 |
| `publisher` + `keyid` | 该发布者的一把密钥，在所有认证它的证书里；key id 以 `<publisher>-` 开头 |
| `publisher` + `manifest` | 该发布者的一个包构建，按清单摘要，只作用于清单写着该发布者的包；只有这种条目可以带 `replacement`（应改装的版本） |

按清单摘要而不是包文件的哈希吊销，重新压缩 tar 也逃不掉。

发布者名、key id 与序号都由认证该发布者的锚分配，所以按 `publisher`、`cert_serial`、`keyid` 的条目只作用于与所在列表同一个锚的证书：根密钥签名的信任更新或吊销列表（不写 `publisher`）只作用于项目根签发的证书；发布者自己的吊销列表只作用于该发布者在认证了签名密钥的那个锚下的证书。主机运维方签发的证书由运维方在自己的配置里撤销。按 `manifest` 的条目按内容指一个构建，在任何锚下都生效。

吊销列表是累积的：读者按签发者记住最高的 `serial`。项目根签发的列表不写 `publisher`；发布者也可以就自己的证书、密钥与包构建签发列表，此时写上自己的名字，每条条目都必须写同一个发布者，所以一个发布者的列表永远吊销不了别人的密钥或包构建。`revoked` 不能为空。

<!-- golden: crl/v1/valid/root.json -->
```json
{"created":"2026-12-01T00:00:00Z","format":1,"revoked":[{"cert_serial":9,"publisher":"acme"},{"keyid":"acme-2025a","publisher":"acme"}],"serial":12}
```

## 包索引

包索引（`plugins/index.json`）是一个发布者可安装的包构建清单，作为信封的载荷传递，由该发布者经证书认证的密钥签名，与发布者的 `publisher.crt` 放在一起，可以离线导入。每个构建写明它需要的能力，所以 server 不用下载就能决定自己能运行哪个版本：对每个包给出它能满足 `requires` 的最新版本，比它新、它运行不了的版本带 `PLUGIN_NEEDS_NEWER_CORE`（参数 `min_core_hint`）列出。读者按发布者记住已应用的最高 `serial`，拒绝更低或相等的。

<!-- golden: index/v1/valid/minimal.json -->
```json
{"created":"2026-12-01T00:00:00Z","format":1,"packages":[{"files":[{"path":"acme_backup_1.0.0.gwpkg","sha256":"63a5bce3a60970c25511673e2619ae3b92035a85548c97ff5b479598e3d18de3","size":8203411}],"id":"acme_backup","manifest":"sha256:b7fcf4401d9ce4bf107ece16db8c71123ef334473ab62dbced6283cd0f4a002f","protocol":{"max":1,"min":1},"version":"1.0.0"}],"publisher":"acme","serial":1}
```

用到全部字段的例子是语料里的 `index/v1/valid/catalog.json`。

| 字段 | 规则 |
|---|---|
| `format` / `serial` / `created` | 1 / 递增的序号 / 发布时间 |
| `publisher` | 发布者名；签名密钥的证书必须是这个发布者的 |
| `packages` | 至多 4096 个构建，按 `id` 排序、同一 `id` 按版本先后排序，每个构建只出现一次 |
| `packages[].id` / `version` | 包 id（属于 `publisher`，规则同清单）/ 语义化版本 |
| `packages[].manifest` | 该构建 `manifest.json` 的摘要；下载得到的包必须正好带这份清单 |
| `packages[].min_core_hint` / `protocol` / `requires` | 与清单里的相同，用于下载前的判定 |
| `packages[].files` | 1–16 个下载 `{platform, path, size, sha256}`，按 `platform` 排序且不重复：`platform` 为 `<os>_<arch>`，不写表示包含所有平台的完整包；`path` 相对于索引所在位置，以 `.gwpkg` 结尾；`size` ≥1 |
| `packages[].display` | 只用于显示 |
| `revoked` | 可选，吊销条目，每条都写该发布者，作用同该发布者自己的吊销列表 |
| `floors` | 可选，只能抬高该发布者自己的包的最低版本，按 id 排序 |

## gwx/1 传输与握手

按 ADR 0071，插件是 server 的子进程，经两对继承的 socketpair 各跑一条明文 HTTP/2：插件在一条上为 server 提供服务，在另一条上调用宿主接口。以下常量随主版本 1 冻结在 `pkg/extapi` 里：

| 名称 | 值 | 作用 |
|---|---|---|
| 环境变量 `GWX_PROTOCOL` | 主版本 | 插件进程环境里的协议主版本 |
| 环境变量 `GWX_SERVE_FD` / `GWX_HOST_FD` | fd 编号 | 插件在其上提供服务 / 调用宿主接口的描述符 |
| `POST /gwx/v1/initialize` | 握手 | server 对插件的第一次调用 |
| `/gwx/v1/shutdown` | 停止 | 请插件退出 |
| `GET /gwx/v1/health` | 健康 | server 的周期探测 |
| `PUT /host/v1/state/{kind}` | 推送 | 插件推送一种表的整表 |
| `GET /host/v1/health` | 宿主健康 | 插件探测宿主接口，应答是健康对象 |
| `POST /host/v1/node-identity` | 节点身份 | 插件读取指定节点加盐的硬件身份，见[节点读取](#节点读取) |
| `GET /host/v1/nodes` | 节点清单 | 插件按加入顺序分页读取节点清单 |
| `GET /host/v1/state/{kind}` | 自有状态 | 插件读回 server 为它保存的一种表（见[宿主接口的时钟、就绪、自有状态与派生密钥](#宿主接口的时钟就绪自有状态与派生密钥)） |
| `POST /host/v1/state/ready` | 就绪 | 插件告知已启动完毕 |
| `GET /host/v1/meta` | 元信息 | server 版本、启动 id 与时钟 |
| `POST /host/v1/clock/correct` | 时钟校正 | 持有 `clock_authority` 的包校正 extclock |
| `POST /host/v1/derive-key` | 派生密钥 | 绑定到本包与标签的密钥 |
| `POST /host/v1/host-identity` | 主机身份 | 插件读取管理 server 所在机器加盐的身份，见[主机身份](#主机身份) |
| 请求头 `Gwx-Deadline-Ms` | Unix 毫秒 | 调用的截止时间 |
| 响应头 `Gwx-Product-Error` | — | 标明插件路由的响应体是一个错误对象 |
| `/r/<路径>` | 路由 | 对插件某条路由的请求（[路由请求](#路由请求与主体)） |
| 请求头 `Gwx-Principal`、`Gwx-Principal-Mac`、`Gwx-Feature-Access` | — | 谁在调用路由，以及路由所声明特性的访问级别 |

握手请求：

<!-- golden: handshake_request/v1/valid/first_start.json -->
```json
{"clock":{"extclock":"2026-12-01T00:00:00Z","wall":"2026-12-01T00:00:00Z"},"core":{"arch":"amd64","ha_role":"leader","install_id":"inst_7f3a9c2e41b8","offer":{"host.events":{"max":1,"min":1},"host.fleet":{"max":1,"min":1},"routes":{"max":1,"min":1},"table.attestations":{"max":1,"min":1},"table.availability":{"max":1,"min":1},"table.banners":{"max":1,"min":1},"table.fleet_capacity":{"max":1,"min":1},"table.node_holds":{"max":1,"min":1}},"os":"linux","version":"v26.12.0"},"plugin":{"id":"acme_quota","permissions_granted":["http:routes","push:banners","read:fleet"],"version":"2.0.4"},"principal_key":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=","protocol":{"max":1,"min":1}}
```

| 字段 | 规则 |
|---|---|
| `protocol` | server 支持的主版本范围；不含 1 时为 `PLUGIN_PROTOCOL_UNSUPPORTED` |
| `core` | `version`、`install_id`、`os`、`arch`、`ha_role`（`leader` 或 `single`，插件只在主节点运行），以及 `offer`：server 提供的每种能力 → 版本范围，不能为空 |
| `plugin` | 管理员批准的内容：`id`、`version`、`permissions_granted`、`roles_granted`、`authority_namespaces`（本包作为权威的命名空间，`""` 为无前缀命名空间），列表都已排序 |
| `held` | server 为本包保存的每种表 `{kind, schema, generation, digest}`，`kind` 不重复；插件可以跳过摘要相同的推送 |
| `clock` | `wall` 墙钟与 `extclock`（时间线遵循的、不会倒退的时钟） |
| `principal_key` | 每次拉起新生成的 32 字节密钥，用来认证被代理路由上的主体请求头 |

插件的应答：

<!-- golden: handshake_response/v1/valid/initialized.json -->
```json
{"id":"acme_quota","manifest_sha256":"sha256:69a8fc5cf9fa0174e3dfe74b1c9c1f5f4f64710afa362419883f19c6b42ee422","protocol":1,"services":["backup","support"],"use":{"host.fleet":1,"table.attestations":1,"table.availability":1,"table.banners":1,"table.fleet_capacity":1},"version":"2.0.4"}
```

`protocol` 是插件从 server 的范围里选的主版本（目前只能是 1）；`manifest_sha256` 是插件构建时所带清单的摘要，server 据此拒绝不属于该包的可执行文件；`use` 是每种要用的能力 → 选定的版本，必须落在 server 的 `offer` 里；`services` 是插件提供的可选服务，已排序。

## 路由请求与主体

插件的路由挂在 `/api/v1/x/<id><pattern>`；server 认证、匹配并检查完请求后，把它转发到 serve 连接上的 `/r<路径>`（例如 `/api/v1/x/acme_backup/jobs` 到 `/r/jobs`）。转发前先剥掉客户端发来的 `Gwx-*` 请求头，再设三个请求头，插件据此知道是谁在调用、server 匹配的是哪条路由：

| 请求头 | 内容 |
|---|---|
| `Gwx-Principal` | 主体：规范 JSON，用不带填充的 base64url 编码 |
| `Gwx-Principal-Mac` | `base64url(HMAC-SHA256(principal_key, <Gwx-Principal 的值> + "\n" + <Gwx-Feature-Access 的值>))`，不带填充；特性访问级别与主体一起被签名 |
| `Gwx-Feature-Access` | 所匹配路由声明的每个特性此刻的访问级别；不受特性限制的路由发空值 |

`principal_key` 是握手请求里每次拉起新生成的密钥，所以插件重启后，上一次拉起时签的请求头不再通过校验；server 为接住调用的那个进程签名，`on_demand` 插件被这次调用拉起时也一样。

server 提供 `routes@1`，不提供 `routes.websocket`。转发的请求：路径是 server 匹配时用的同一个规范字符串（含 `.`、`..`、空段、反斜杠或转义的 `/`、反斜杠、`.`、`%` 的请求在匹配前就以 400 拒绝；其他转义原样保留），带原请求的方法、查询串与请求体；客户端的 `Gwx-*`、`X-Gpuworks-*`、`Authorization`、逐跳头与 `Cookie` 都被去掉（`cookies` 路由只留不是核心名字、也不以 `__Host-` 开头的 cookie），另设 `traceparent`，不是流式的路由还设 `Gwx-Deadline-Ms`。插件的应答：

- 只有声明了 `html` 的路由能返回 `text/html` 或 `application/xhtml+xml`，否则 server 回 502 `PLUGIN_ROUTE_RESPONSE_INVALID`；每个应答都被加上 `Content-Security-Policy: sandbox; default-src 'none'` 与 `X-Content-Type-Options: nosniff`。
- 只有 `public` 且声明 `cookies` 的路由能设 cookie：路径一律改为 `/api/v1/x/<id>/`，与核心 cookie 同名或以 `__Host-`、`__Secure-` 开头的被丢弃。
- 带 `Gwx-Product-Error` 的应答体必须是 4xx 或 5xx 状态下的 gwx/1 错误对象，server 把码与参数传给客户端。
- 头只按白名单传出，`Location` 只在仍指向本包前缀之下时保留。

各步骤的顺序、状态码与流式路由的超时见[扩展点](../dev/extensions.md#插件路由)。

主体：

<!-- golden: principal/v1/valid/admin_session.json -->
```json
{"exp":"2026-12-01T00:01:05Z","kind":"session","local_admin":true,"platform_admin":true,"request_id":"gw-01/9f2c4e7a-000042","roles":["admin"],"route":"/reports/{period}","route_action":"acme_reports.read","user_id":1,"username":"admin"}
```

| 字段 | 规则 |
|---|---|
| `kind` | `session`（控制台登录会话）、`token`（平台令牌，代表其用户）或 `public`（`public` 路由，没有用户） |
| `user_id` / `username` | 用户；`public` 不带，其余必填 |
| `platform_admin` | 用户是平台管理员 |
| `local_admin` | 应急本地管理员；只有以会话登录的平台管理员才可能为真 |
| `roles` | 用户的角色，已排序，至少一个；当前只有核心角色一个 |
| `scope_projects` | 可选：用户能读的数据所限的项目，已排序；为空表示不限 |
| `api_key_id` | 平台令牌的 id；`kind` 为 `token` 时必填，其余不带 |
| `tenant_id` | 用户所在的租户；server 只发给清单 schema 2 及以上的包，那时除 `public` 外都带，`public` 不带。schema 1 的包收到的主体不带它，与以前逐字节相同：它的路由都是平台范围，只有默认租户的账号能到达。租户范围的路由只给这个租户的数据（[ADR 0101](../adr/0101-action-authorization.md) 决策 7）。server 不会给 schema 2 的包发出非 `public` 而没有租户的主体；插件读到缺少 `tenant_id` 的这种主体，应当拒绝，不能当作「不按租户过滤」 |
| `request_id` | server 的请求 id，用来关联日志，至多 128 字节 |
| `route_action` | server 匹配到的路由的 `action`（`<包 id>.<动词>`） |
| `route` | server 匹配到的路由在清单里的 `pattern` |
| `exp` | 过期时间：路由的 `timeout_s`（默认 60）加 5 秒，向上取整到秒；流式路由的 `timeout_s` 限定的是首字节，规则相同 |

`Gwx-Feature-Access` 的文法是 `<特性键>=<级别>` 用 `,` 连接、按键排序、不含空格，级别为 `full`、`read_only` 或 `locked`（`hidden` 的特性的路由回 404，不会到达插件）；只列路由声明的键，只有这一种写法。

以握手黄金文件里的 `principal_key`（字节 0 到 31）签上面的主体、`Gwx-Feature-Access` 为 `acme.reports=read_only` 时，三个请求头是（`principal/v1/signed/` 下的向量与黄金文件一同冻结）：

<!-- golden: principal/v1/signed/admin_session.txt -->
```text
Gwx-Feature-Access: acme.reports=read_only
Gwx-Principal: eyJleHAiOiIyMDI2LTEyLTAxVDAwOjAxOjA1WiIsImtpbmQiOiJzZXNzaW9uIiwibG9jYWxfYWRtaW4iOnRydWUsInBsYXRmb3JtX2FkbWluIjp0cnVlLCJyZXF1ZXN0X2lkIjoiZ3ctMDEvOWYyYzRlN2EtMDAwMDQyIiwicm9sZXMiOlsiYWRtaW4iXSwicm91dGUiOiIvcmVwb3J0cy97cGVyaW9kfSIsInJvdXRlX2FjdGlvbiI6ImFjbWVfcmVwb3J0cy5yZWFkIiwidXNlcl9pZCI6MSwidXNlcm5hbWUiOiJhZG1pbiJ9
Gwx-Principal-Mac: P6RhOXLT3lxJuvyWlcXPsyKVm5hEWHTalujCg6k7XYw
```

`extapi.VerifyPrincipal(key, 主体, MAC, 特性访问, now)` 先以常数时间比较 MAC，通过后才解码：严格解码，要求规范 JSON、拒绝未知字段，再校验上表的规则；`exp` 早于 `now`，或晚于 `now` 加最长路由超时（600 + 5 秒）时拒绝。缺请求头、MAC 不符、过期分别是 `ErrPrincipalMissing`、`ErrPrincipalMAC`、`ErrPrincipalExpired`（过远是 `ErrPrincipalTooLong`），格式错误是带码的 `*extapi.Error`。

插件用 SDK 时在注册路由处包一层 `pluginsdk.RequirePrincipal(action, h)`：

```go
mux.Handle("POST /r/jobs", pluginsdk.RequirePrincipal("acme_backup.jobs_create", createJob))
```

它用本次拉起的密钥校验三个请求头，并要求 `route_action` 等于插件自己的路由器匹配到的路由的 `action`。server 与插件的路由器把同一路径匹配到不同路由时，请求因此被拒绝，而不会套用另一条路由的访问级别与特性检查。不通过时回 403 与带 `Gwx-Product-Error` 的错误对象（`reason` 为 `permission_denied`，`object` 为 `principal`；码为 `PLUGIN_WIRE_*`；MAC 不符与 server 匹配的路由不同都是 `PLUGIN_WIRE_INVALID`，`rule` 为 `relation`，`field` 分别为 `_root` 与 `route_action`），处理函数不会被调用。处理函数用 `pluginsdk.PrincipalFrom(r)` 与 `pluginsdk.FeatureAccessFrom(r)` 读校验过的调用方。`plugintest` 用固定密钥（`Harness.PrincipalKey`）签名：`Harness.Principal(action, route)` 给出一个管理员会话的主体，`Harness.Sign(req, p, access)` 像 server 一样设好三个请求头。

## 健康与错误

健康探测的应答：`status` 为 `ok` 或 `degraded`；`degraded` 必须带 `code` 说明原因，`params` 只能随 `code` 出现。

<!-- golden: health/v1/valid/degraded.json -->
```json
{"code":"ACME_QUOTA_STORE_LOCKED","params":{"path":"data/quota.db","retries":3},"status":"degraded"}
```

双向的每个 `gwx/1` 错误，以及插件路由返回的产品错误，都是同一个对象：

<!-- golden: error/v1/valid/busy.json -->
```json
{"code":"PLUGIN_BUSY","message":"the plugin is busy","reason":"busy","retry_after_ms":500}
```

| 字段 | 规则 |
|---|---|
| `code` / `params` | ADR 0067 的码与参数 |
| `message` | 必填的英文 fallback，至多 2048 字节 |
| `reason` | 与码无关的处理分类，主版本 1 内封闭：`invalid_argument`、`permission_denied`、`not_found`、`failed_precondition`、`conflict`、`busy`、`unavailable`、`unsupported`、`cancelled`、`deadline_exceeded`、`internal` |
| `retry_after_ms` | 建议的重试间隔，0–86400000，只用于 `busy` 与 `unavailable` |

错误响应的 HTTP 状态由 `reason` 决定（`extapi.StatusForReason`）：`invalid_argument` 400、`permission_denied` 403、`not_found` 404、`conflict` 409、`failed_precondition` 412、`busy` 429、`cancelled` 499、`unsupported` 501、`unavailable` 503、`deadline_exceeded` 504、`internal` 500。读者以响应体为准，状态只让通用的 HTTP 客户端分清成败与能否重试。server 把插件路由的错误按这个状态原样转给客户端，`unavailable` 的 503 也是：它是插件声明请求没有运行（见[扩展](../dev/extensions.md)）。

插件在握手时发现 server 的 `offer` 里没有它离不开的能力（或版本不在它支持的范围内），以 `PLUGIN_CAPABILITY_MISSING` 拒绝 `initialize`：

<!-- golden: error/v1/valid/capability_missing.json -->
```json
{"code":"PLUGIN_CAPABILITY_MISSING","message":"the server offers no version of table.availability from 2 to 2","params":{"capability":"table.availability","max":2,"min":2},"reason":"unsupported"}
```

## 推送与确认

插件把一种表的整表推给 server。所有者是这条连接绑定的包，推送里没有任何指明所有者的字段。整个推送编码后至多 16 MiB。

<!-- golden: state_push/v1/valid/empty_table.json -->
```json
{"body":{},"generation":1,"kind":"node_holds","schema":1}
```

| 字段 | 规则 |
|---|---|
| `kind` | 表的种类，与路径段相同 |
| `schema` | `body` 中行的版本，即插件协商的 `table.<kind>@<schema>` |
| `generation` | 按所有者与种类严格递增，≥1 |
| `base` | 只用于定义了补丁形式的种类；主版本 1 的种类都没有，所以必须缺省 |
| `body` | JSON 对象，按 `kind` 与 `schema` 严格解码 |

server 的确认要么表示已应用（`applied_at` 与 `digest`），要么表示提交之前被同一所有者同一种类更新的推送取代（`superseded_by`，大于 `generation`），二者恰好其一：

<!-- golden: state_ack/v1/valid/applied.json -->
```json
{"applied_at":"2026-12-01T00:00:00Z","digest":"sha256:b4267ce93cbba4e415504feb895f662dcced5d7aa406f27e8447c8fd5f0d48c8","generation":42,"kind":"availability"}
```

<!-- golden: state_ack/v1/valid/superseded.json -->
```json
{"generation":42,"kind":"availability","superseded_by":43}
```

每种表属于一个类别，决定 server 如何合并多个所有者的行：

| 类别 | 种类 | 合并 |
|---|---|---|
| 限制（Restrict） | `fleet_capacity`、`node_holds` | 任何获准的所有者都能推，按交集合并（上限取最紧的；`keep` 取并集，只决定保留顺序，从不放宽上限），所有者掉线时不失效 |
| 授权（Grant） | `availability` | 只来自命名空间的权威（`gate: self` 的键来自声明它的包），所有者掉线超过宽限后收紧 |
| 显示（Display） | `banners` | 只显示，从不参与执行 |
| 不透明（Opaque） | `attestations` | 只存储与转交，从不解释 |

## 节点读取

插件经宿主接口读取节点身份与节点清单，读的是核心的钉住读（一次至多 500 个节点），从不扫描整个集群。每个读取都要求管理员批准的权限与握手协商好的能力：

| 端点 | 权限 | 能力 |
|---|---|---|
| `POST /host/v1/node-identity` | `read:node_identity` | `host.node_identity@1` |
| `GET /host/v1/nodes?cursor=&limit=` | `read:node_inventory` | `host.nodes@1` |

读取不是推送，所以 `on_demand` 的包也可以读。

### 节点身份

请求体给出盐与节点 id。用 POST 是为了让盐永远不出现在 URL 里：

<!-- golden: node_identity_request/v1/valid/two_nodes.json -->
```json
{"node_ids":[3,7],"salt":"acme-quota-2026"}
```

- `salt`：1–219 字节。server 以「`pkg`、零字节、包 id、零字节、盐」为 HMAC 密钥，所以两个包用同一个盐得到互不相关的摘要，同一个包在任何 server 上得到相同的摘要；包 id 至多 32 字节，密钥因此不超过 256 字节。
- `node_ids`：server 的节点 id，1–500 个，不重复。

应答列出仍存在的指定节点，按 id 升序；不存在的节点（从未有过或已删除）不出现，调用方比对 id：

<!-- golden: node_identity_answer/v1/valid/partial.json -->
```json
{"nodes":[{"cards":[{"h":"1b9e4d0a77c2f310","tail":"e7f8"},{"h":"c0a9e81f2b3d4e56","tail":"5555"}],"cards_without_serial":0,"host":{"h":"5f0c8e2a9d413b77","tail":"3432"},"node_id":3},{"cards":[],"cards_without_serial":8,"node_id":7}]}
```

- `host` 是机器的系统 UUID，agent 还没上报时缺省；同一台机器上的多个逻辑节点共用它。
- `cards` 是本节点可用且带硬件序列号的卡，按 `h` 排序；标识是按槽位或序号编出来的卡只计入 `cards_without_serial`。
- 每一项的 `h` 是对原始值做 HMAC-SHA256 的前 16 个十六进制字符；`tail` 是原始值的最后 4 个字符，不加盐，供人到机器上核对，原始值不足 8 个字符时缺省。原始序列号从不离开 server。

### 节点清单

`GET /host/v1/nodes` 返回一页节点，按 id（加入顺序）升序。第一页不带 `cursor`，之后原样传上一页的 `next`；`next` 缺省表示已是最后一页。`limit` 为 1–500，缺省为 500。节点 id 不复用，所以翻页之间加入或删除的节点不会让其余节点移位或重复。

<!-- golden: nodes_page/v1/valid/first_page.json -->
```json
{"next":"7","nodes":[{"cards":[{"index":0,"model":"NVIDIA H800","serial":true},{"index":1,"model":"NVIDIA H800","serial":true}],"enrolled_at":"2026-11-02T08:15:00Z","host_reported":true,"id":3,"name":"gpu-a01","uuid":"6f1d2c3b-8a9e-4b7c-9d0e-1f2a3b4c5d6e"},{"cards":[{"index":0,"model":"Ascend 910B","serial":false}],"enrolled_at":"2026-11-05T10:00:00Z","host_reported":false,"id":7,"name":"npu-b02","uuid":"0b9c8d7e-6f5a-4b3c-2d1e-0f9a8b7c6d5e"}]}
```

每个节点给出 id、`uuid`、`name`（运维起的名字，否则主机名，至多 255 字节）、`enrolled_at`、`host_reported`（机器 UUID 是否已上报），以及本节点可用的卡 `{index, model, serial}`：`index` 是厂商 CLI 的设备序号（CLI 不列出时为 -1），`serial` 只说明这张卡有没有序列号、从而是否出现在节点身份里，不含序列号本身。

### 限速与拒绝

宿主接口对每个插件每秒 20 次、突发 100 次；节点清单另有每秒 2 页、突发 4 页的桶，超出时回 429 `PLUGIN_HOST_RATE_LIMITED`（`limit` 为 2，带 `retry_after_ms`）。按控制台一页显示的节点读取，不要在每个事件里把整个集群翻一遍。

| 码 | 状态 | 含义 | 参数 |
|---|---|---|---|
| `PLUGIN_HOST_NOT_PERMITTED` | 403 | 管理员没有批准该读取的权限 | `id`、`permission` |
| `PLUGIN_CAPABILITY_NOT_OFFERED` | 412 | 插件握手时没有协商该能力 | `id`、`capability`、`version` |
| `PLUGIN_HOST_ARGUMENT_INVALID` | 400 | 盐、节点 id 列表、`cursor` 或 `limit` 越界或不合文法，在读取之前拒绝；被拒的清单查询不消耗页数 | `id`、`field` |
| `REQUEST_TOO_LARGE` | 413 | 节点身份的请求体超过 32 KiB，在解码之前拒绝 | `max_bytes` |
| `PLUGIN_HOST_ROUTE_UNKNOWN` | 404 / 501 | 该 server 不提供读取，或方法不对 | `method`、`path` |

请求体不是该对象（JSON 无效、未知字段）时保留线上格式的码，如 `PLUGIN_WIRE_UNKNOWN_FIELD`。

## 宿主接口的时钟、就绪、自有状态与派生密钥

这些调用都在宿主接口一侧（fd 4），调用者是这条连接在握手时绑定的包，请求里没有任何身份字段：

| 调用 | 需要 | 应答 |
|---|---|---|
| `GET /host/v1/meta` | 能力 `host.clock` | `host_meta` |
| `POST /host/v1/clock/correct` | 能力 `host.clock` 与角色 `clock_authority` | `clock_corrected` |
| `POST /host/v1/state/ready` | 基础协议，不需要能力 | 204，无响应体 |
| `GET /host/v1/state/{kind}` | 能力 `host.state_read` | `pushed_state` |
| `POST /host/v1/derive-key` | 权限 `crypto:derive_key` 与能力 `host.derive_key` | `derived_key` |

握手没有协商所需能力时回 412 `PLUGIN_CAPABILITY_NOT_OFFERED`（`id`、`capability`、`version`）；缺角色回 403 `PLUGIN_ROLE_REQUIRED`（`id`、`role`）；缺权限回 403 `PLUGIN_HOST_NOT_PERMITTED`（`id`、`permission`）；参数违反规则回 400 `PLUGIN_HOST_ARGUMENT_INVALID`（`id`、`field`）；请求体超过 4 KiB 回 413 `REQUEST_TOO_LARGE`（`max_bytes`）。

元信息：`version` 是 server 版本（同握手），`boot_id` 每次 server 启动都变；`wall` 是墙钟，`extclock` 是时间线遵循的单调时钟，`hwm` 是 server 最近保存的高水位，还没保存过时缺省。

<!-- golden: host_meta/v1/valid/stored.json -->
```json
{"boot_id":"5b0c9e7a41d24f3c8e6a0b1d2c3f4e5a","extclock":"2027-03-01T00:00:00Z","hwm":"2027-03-01T00:00:00Z","version":"v26.12.0","wall":"2027-01-15T00:00:00Z"}
```

时钟校正：`to` 是插件已验证过的时间（例如发布者签名的校正码），`reason` 是 1–256 字节、写进审计日志的说明。一次校正最多把 extclock 前后移动 366 天，超出时回 400 `PLUGIN_CLOCK_CORRECTION_TOO_LARGE`（`max_days`）。步骤不被消耗，所以往回校正会让 `to` 之后的步骤重新未生效；server 记审计日志并显示管理员横幅。

<!-- golden: clock_correction/v1/valid/vendor_code.json -->
```json
{"reason":"acme correction code 7F3A-22C1","to":"2027-01-15T00:00:00Z"}
```

应答是校正前后实际生效的 extclock：extclock 从不落后于墙钟，所以 `to` 早于墙钟时，应答与审计里的 `to` 是墙钟。

<!-- golden: clock_corrected/v1/valid/back.json -->
```json
{"from":"2027-03-01T00:00:00Z","to":"2027-01-15T00:00:00Z"}
```

就绪：每段掉线的授权在宽限之后还有 2 分钟启动延长。插件进程调用 `POST /host/v1/state/ready` 之后，这个进程之后的掉线不再有启动延长，宽限一过即收紧。同一进程再调用、`on_demand` 插件调用，或已被替换的进程调用都什么也不改变；它从不改变持久化的掉线起点，所以不能续期宽限。新进程可能在 server 把它计为在线之前就调用就绪，这次调用只对它自己之后的掉线生效，不缩短上一个进程那段掉线的启动延长。server 重启时这个标记不保留，启动延长按持久化的起点重新计算，不会叠加。

自有状态：`GET /host/v1/state/{kind}` 回 server 为调用者自己保存、已提交的那一种表，供重启后的插件核对；读的是内存，从不返回其他包的行。`body` 是 server 保存的整表（规范 JSON；server 不保存的 `display` 内容不在其中），`digest` 是推送时那张表的摘要，与握手里 `held` 的相同，`pushed_at` 是推送被接受时的 extclock。没有保存时只有 `kind`：

<!-- golden: pushed_state/v1/valid/held.json -->
```json
{"body":{"nodes":{"9":{"code":"ACME_QUARANTINE"}}},"digest":"sha256:9d48b3877a0b899cd055d9b094a38a3499e96cdad91bbb965c227098d95b9053","generation":4,"kind":"node_holds","pushed_at":"2026-12-01T00:00:00Z","schema":1}
```

<!-- golden: pushed_state/v1/valid/not_held.json -->
```json
{"kind":"banners"}
```

派生密钥：`label` 为 1–64 个 `[a-z0-9._-]`，`length` 为 16–64 字节。

<!-- golden: key_request/v1/valid/challenge.json -->
```json
{"label":"usb.challenge","length":32}
```

<!-- golden: derived_key/v1/valid/thirty_two.json -->
```json
{"key":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="}
```

密钥是对 server 的 `master.key` 做 HKDF-SHA256（无盐），`info` 为 `"gpuworks plugin key"`、一个零字节、包 id、一个零字节、标签，取 `length` 字节。同一包同一标签在主密钥不变期间得到同一个密钥；不同的包或标签得到无关的密钥；插件看不到主密钥本身。

## 主机身份

`POST /host/v1/host-identity` 返回管理 server 所在机器加盐的身份，需要 `read:host_identity` 权限与 `host.host_identity@1` 能力；`on_demand` 的包也可以读。请求体只有盐，规则与密钥绑定同[节点身份](#节点身份)（1–219 字节，绑定到包 id），所以同一个包用同一个盐在两种读取里得到同一套摘要：

<!-- golden: host_identity_request/v1/valid/salt.json -->
```json
{"salt":"acme-quota-2026"}
```

应答的每一项都是 `{h, tail}`，读不到的项缺省（固件占位值、容器里、根文件系统没有 UUID 时），什么都读不到时是 `{}`：

<!-- golden: host_identity_answer/v1/valid/linux_server.json -->
```json
{"board_serial":{"h":"9e1c0b7a4d2f6e83","tail":"BC9X"},"machine_id":{"h":"03b5d7f91a2c4e68","tail":"cdef"},"root_fs_uuid":{"h":"7a1f3c5e9b0d2486","tail":"0a2b"},"system_uuid":{"h":"5f0c8e2a9d413b77","tail":"3432"}}
```

- `system_uuid`：固件的系统 UUID（Linux 的 SMBIOS `product_uuid`，macOS 的 `IOPlatformUUID`），按节点 `host` 的同一种类做摘要，所以同一个盐下它等于运行在 server 这台机器上的节点的 `host`。
- `board_serial`：主板序列号（macOS 为整机序列号）。
- `machine_id`：`/etc/machine-id`。
- `root_fs_uuid`：挂在 `/` 上的块设备的文件系统 UUID。

`h` 与 `tail` 的含义同节点身份。Linux 上内核只让 root 读系统 UUID 与主板序列号，而 server 以服务账户运行：systemd 每次启动 server 之前以 root 用 `install` 把这两个文件复制进这个单元自己的 `/run/gpuworks/host-identity.<单元>/`（服务组可读、只有 root 能改，server 启动时读一次，见[控制面安装布局](install-layout.md#systemd-单元)），server 只用副本补自己读不到的这两项，自己读到的值永远优先，`machine_id` 与 `root_fs_uuid` 只来自直接读取。拒绝与[节点读取](#限速与拒绝)相同；请求体超过 4 KiB 时回 413 `REQUEST_TOO_LARGE`（`max_bytes` 为 4096）。

## 推送表

行里的 `notice` 是一个码加参数，码必须列在推送方清单的 `codes` 里。时间线由步骤组成：只有第一步可以省略 `at`（从推送起生效），之后的 `at` 严格递增，每条时间线 1–64 步；server 按自己的时钟执行步骤，插件掉线时同样生效。

### `table.availability@1`

推送方作为权威（或以 `gate: self` 声明）的每个功能键的可用性时间线。

<!-- golden: availability/v1/valid/authority.json -->
```json
{"down_grace_s":3600,"rows":[{"down_access":"read_only","feature":"acme.backup","steps":[{"access":"full","limits":[{"dim":"concurrent_jobs","max":4},{"dim":"gpus","unlimited":true}]},{"access":"full","at":"2027-01-01T00:00:00Z","link":"/x/acme_quota/renew","notice":{"code":"ACME_QUOTA_GRACE","params":{"days":30}}},{"access":"read_only","at":"2027-02-01T00:00:00Z","link":"https://acme.example/renew","notice":{"code":"FEATURE_EXPIRED"}}]},{"display":{"plan":"pro"},"down_access":"locked","feature":"acme.reports","steps":[{"access":"locked","notice":{"code":"ACME_NOT_PURCHASED"}}]}]}
```

- `down_grace_s`：所有者掉线后各行保持推送值的秒数；0 取 server 默认，否则在 60–86400 之间，站点只能调低。
- `rows`：至多 4096 行，`feature` 不重复；`down_access` 为 `read_only` 或 `locked`，是超过宽限后收紧到的上限。
- 步骤：`access` 为 `full`、`read_only`、`locked` 或 `hidden`；可选的 `notice`；`link` 为 https 地址或控制台路径（至多 2048 字节）；`limits` 至多 16 个、按 `dim` 排序，每个恰好设 `max` 与 `unlimited` 之一。

### `table.fleet_capacity@1`

集群容量上限：server 在节点加入时拒绝超限的加入，并把超限的节点保持在调度之外。推送方给上限，可选地给出优先保留的节点，选哪些节点仍由 server 决定。

<!-- golden: fleet_capacity/v1/valid/authority.json -->
```json
{"hold":{"code":"ACME_OVER_CAPACITY"},"refuse_card":{"code":"ACME_CARD_LIMIT","params":{"max":64}},"refuse_node":{"code":"ACME_NODE_LIMIT","params":{"max":8}},"select":"enrollment_order","steps":[{"max_cards":64,"max_nodes_with_cards":8},{"at":"2027-02-01T00:00:00Z","max_cards":16,"max_nodes_with_cards":2}]}
```

`select` 目前只有 `enrollment_order`（按加入顺序保留节点，满了以后保持其余节点）；`refuse_node`、`refuse_card` 是超限加入被拒时的说明，`hold` 是被保持节点上显示的原因；每一步的 `max_nodes_with_cards`、`max_cards` 缺省即不限。

`keep` 可选，列出超限时优先保留在调度中的节点：

<!-- golden: fleet_capacity/v1/valid/keep.json -->
```json
{"hold":{"code":"ACME_OVER_CAPACITY"},"keep":[3,7,12],"refuse_card":{"code":"ACME_CARD_LIMIT","params":{"max":64}},"refuse_node":{"code":"ACME_NODE_LIMIT","params":{"max":8}},"select":"enrollment_order","steps":[{"max_cards":64,"max_nodes_with_cards":8}]}
```

- `keep` 是 server 的节点 id（JSON 整数，≥1），严格递增、不重复，至多 10000 个；缺省或为空即不指定，按加入顺序选择。
- 选择顺序：`keep` 里存在且有卡的节点（按 id 升序）在前，其余计入的节点按加入顺序在后；规则不变——两个上限都还容得下就保留，第一个容不下的节点及其后所有计入的节点都被保持。所以 `keep` 比上限多不算错，多出的被保持；不指向任何节点的 id 不匹配任何节点（同 `node_holds`）。
- 多个所有者的 `keep` 取并集（上限仍取最紧的）。
- 插件应只列它从集群读到的节点：先列入、后加入的节点在下一次选择之前和其他新节点一样判定，选择之后才排到前面，可能让一个更早的节点转为保持。

### `table.node_holds@1`

推送方保持在调度之外的节点（维护、隔离）及各自的原因。保持从不停止运行中的工作；指向不存在节点的行会保留，但不匹配任何节点。

<!-- golden: node_holds/v1/valid/maintenance.json -->
```json
{"nodes":{"12":{"code":"ACME_MAINTENANCE","params":{"ticket":"OPS-118"}},"9":{"code":"ACME_QUARANTINE"}}}
```

`nodes` 的键是 server 的十进制节点 id（从不复用），至多 10000 个。

### `table.banners@1`

控制台每页顶部的横幅，至多 16 条。

<!-- golden: banners/v1/valid/authority.json -->
```json
{"banners":[{"audience":"admin","id":"grace","steps":[{"link":"/x/acme_quota","notice":{"code":"ACME_QUOTA_GRACE","params":{"days":30}},"severity":"warning"},{"at":"2027-02-01T00:00:00Z","hidden":true}]},{"audience":"all","display":{"icon":"key"},"id":"usb_key_missing","steps":[{"at":"2026-12-01T00:00:00Z","notice":{"code":"ACME_USB_KEY_MISSING"},"severity":"danger"}]}]}
```

`id` 由所有者自定，不重复；`audience` 为 `admin` 或 `all`；每一步要么 `hidden: true`（此时不带其他字段），要么带 `severity`（`info`、`warning`、`danger`）与 `notice`，可选 `link`。

插件推送的横幅暂不支持确认键（控制台清单的 `banners[].ack_key`，见[扩展点](../dev/extensions.md#控制台叠加)），在控制台里都不能确认；需要时以 `table.banners@2` 加入。

### `table.attestations@1`

server 存储并转交给同一发布者其他包的不透明声明，server 从不解释。

<!-- golden: attestations/v1/valid/authority.json -->
```json
{"attestations":[{"blob":"c3RhdGVtZW50LTE=","feature":"acme.backup","format":"acme.grant-statement.v1","name":"grant_backup"},{"blob":"c3RhdGVtZW50LTI=","feature":"acme.reports","format":"acme.grant-statement.v1","name":"grant_reports"},{"blob":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8gISIjJCUmJygpKissLS4vMDEyMzQ1Njc4OTo7PD0+P0BBQkNERUZHSElKS0xNTk9QUVJTVFVWV1hZWltcXV5fYGFiY2RlZmdoaWprbG1ub3BxcnN0dXZ3eHl6e3x9fn+AgYKDhIWGh4iJiouMjY6PkJGSk5SVlpeYmZqbnJ2en6ChoqOkpaanqKmqq6ytrq+wsbKztLW2t7i5uru8vb6/wMHCw8TFxsfIycrLzM3Oz9DR0tPU1dbX2Nna29zd3t/g4eLj5OXm5+jp6uvs7e7v8PHy8/T19vf4+fr7/P3+/w==","format":"acme.binding.v1","name":"install_binding"}]}
```

至多 1024 条；`name` 不重复；`feature` 可选；`format` 告诉读者如何验证 `blob`；`blob` 非空，至多 64 KiB。

## 错误码

解码、校验与验证的每一种失败都是带稳定码与参数的错误，英文消息只是 fallback；控制台带全部码的 en/zh 文案。

| 码 | 含义 | 参数 |
|---|---|---|
| `PLUGIN_WIRE_MALFORMED` | 不是期望形状的一个 JSON 值 | `object`、`field`、`rule` |
| `PLUGIN_WIRE_UNKNOWN_FIELD` | 该版本未定义的字段 | `object`、`field` |
| `PLUGIN_WIRE_INVALID` | 字段违反对象的规则 | `object`、`field`、`rule` |
| `PLUGIN_WIRE_NOT_CANONICAL` | 签名的载荷不是规范 JSON | `object` |
| `PLUGIN_SCHEMA_TOO_NEW` | 对象的版本比本构建认识的新 | `object`、`version`、`known` |
| `PLUGIN_MANIFEST_TOO_NEW` | 清单的 schema 比本构建认识的新 | `version`、`known`、`min_core_hint` |
| `PLUGIN_PROTOCOL_UNSUPPORTED` | 对方的协议范围不含本构建的主版本 | `min`、`max`、`supported` |
| `PLUGIN_SIGNATURE_UNTRUSTED` | 没有受信任密钥的签名 | `object` |
| `PLUGIN_SIGNATURE_INVALID` | 受信任密钥的签名验证失败 | `object`、`keyid` |
| `PLUGIN_STATE_REJECTED` | 推送表的行违反该种类的规则 | `kind`、`field`、`rule`、`row` |
| `PLUGIN_STATE_TOO_LARGE` | 推送表超过该种类的大小上限 | `kind`、`field`、`max` |
| `PLUGIN_STATE_TOO_NEW` | 持久化状态的版本标记比本构建认识的新 | `marker`、`version`、`known`、`needs`、`count` |
| `PLUGIN_CAPABILITY_MISSING` | 插件拒绝握手：server 没有提供它离不开的能力在它支持范围内的版本 | `capability`、`min`、`max` |
| `PLUGIN_HOST_SETUP_REQUIRED` | 包的主机步骤还没由 root 在本机应用（或应用的是别的步骤），服务端部分不启动 | `id`、`command` |
| `PLUGIN_HOST_SETUP_UNSUPPORTED` | 本平台不能执行主机步骤，包没有安装 | `id` |

`rule` 取值：`required`（缺失或为空）、`grammar`（不符合文法）、`range`（数值或长度越界）、`enum`（不在封闭集合内）、`duplicate`、`order`（应排序的列表未排序）、`exclusive`（设了互斥的字段）、`relation`（与同一对象的另一字段矛盾）、`syntax`、`type`、`number`（非整数或越出安全范围）、`trailing`。`field` 是点分路径，列表元素用下标，例如 `routes.0.feature`。

`PLUGIN_STATE_TOO_NEW` 由 `extapi.CheckMarkers` 给出：比较持久化的版本标记（名字、版本、写入它的构建版本：核心标记是 server 版本，插件数据标记是插件构建版本）与本构建能读的最高版本，`needs` 是这些标记的写入者里最新的版本，即应改为运行的版本。核心自己的标记不在已知表里时视为更新的版本；插件数据的标记（`plugin.<id>.data`，版本是写入它的构建的 `storage.state_version`）只与调用方为已安装的包列出的版本比较，没列出的包的数据不阻止核心启动。

## 黄金文件

`pkg/extapi/testdata/golden/<种类>/v<N>/` 是冻结的线上语料，每个版本一个目录：

- `valid/` 下的每个文件都能解码、通过校验，并重新编码成相同的字节；
- `invalid/<码>/` 下的每个文件都恰好以该码失败；文件名 `<字段>--<规则>[--说明].json` 同时给出失败的字段与规则，`_root` 表示对象本身；
- 一个黄金文件写的是它那个版本的读者怎么做；之后的读者继续接受它接受过的，继续拒绝它拒绝过的。所以每个文件都由它那个版本的读者和之后的每个读者各读一遍：有效的文件仍逐字节往返，无效的文件仍以同样的码在同样的字段失败；
- 唯一的例外是 `*_TOO_NEW` 的文件，它的版本后来的读者读得懂，于是在内容上失败：这样的文件逐个列在测试的表里（`goldenLaterReadings`），写明那个读者给出的确切码与字段，例如 `manifest/v1/invalid/PLUGIN_MANIFEST_TOO_NEW/schema2.json` 在 schema 2 的读者那里是 `policies` 处的 `PLUGIN_WIRE_UNKNOWN_FIELD`；表里多余的条目同样让测试失败。早先版本的读者读到后来版本的有效文件，以版本拒绝；
- `principal/v1/signed/<名字>.txt` 是 `valid/<名字>.json` 在字节 0 到 31 这把密钥下签出的三个请求头，`SignPrincipal` 必须逐字节给出同样的值；
- `testdata/golden/SHA256SUMS` 只能追加：已发布的黄金文件永不修改或删除，`make check-architecture` 与基线比对强制这一点；对象的新版本放进自己的 `v2/` 目录。

在仓库根目录用 `make test-extapi` 跑这个模块的格式检查、vet 与测试，`make test` 包含它。
