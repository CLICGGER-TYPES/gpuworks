# 审计事件的存储与哈希链

保留审计事件的构建把每条事件存成主库 `audit_events` 表的一行，各行连成一条哈希链（[ADR 0104](../adr/0104-audit-events.md)）。本页是这张表、链的编码与校验规则的准确说明，供在外部重算哈希的工具使用。

只有编译进启用审计的模块的构建才有这张表（[扩展点](../dev/extensions.md)）；其他构建没有它，也拒绝打开有它的数据库（`AUDIT_REQUIRED`）。副本库还不支持审计事件。目前还没有写入审计事件的功能、读取它的接口或定时的修剪。

## 每行的内容

没有的事实存为 NULL，不存空字符串。文本在写入前清洗：无效的 UTF-8 与控制字符换成 U+FFFD，名字、标识与地址超过上限的部分按整字符截去。上限按字节计。

| 列 | 类型与上限 | 内容 |
|---|---|---|
| `id` | 整数 | 在链上的位置：上一行的 `id` 加一，第一行是 1 |
| `at` | 整数 | 事情发生的时间，UTC Unix 毫秒 |
| `tenant_id` | 整数 | 对象所在的租户；平台数据是默认租户 |
| `actor_kind` | 文本 | `session`、`platform_token`、`api_key`、`system`、`extension`、`enrollment_token`、`cluster_member` 之一 |
| `actor_user_id` | 整数，可空 | 操作者的用户 id，只有前三种操作者有 |
| `actor_name` | 文本，255 | 当时的用户名，或系统来源、扩展、集群的名字 |
| `on_behalf_of` | 文本，64，可空 | 代用户发出请求的一方 |
| `action` | 文本，128 | 动作，如 `deployments.delete` |
| `object_kind`、`object_id`、`object_name` | 文本，128、128、255，可空 | 对象的种类、稳定标识与当时的名字 |
| `result` | 文本 | `ok`、`refused` 或 `failed` |
| `code` | 文本，64，可空 | 产品错误码，`result` 不是 `ok` 时必有 |
| `retention_days_before`、`retention_days_after` | 整数，可空 | 改动前后的保留天数，只有 `audit.retention_set` 有 |
| `request_id` | 文本，128，可空 | 请求 id |
| `client_addr`、`peer_addr` | 文本，64，可空 | 客户端地址；经可信代理转发时另记代理的地址 |
| `credential_ref` | 文本，64，可空 | 所用凭据的引用，不含秘密 |
| `anchor_hash` | 32 字节，可空 | 修剪删掉的最后一行的 `hash`，只有修剪锚点有 |
| `hash_version` | 整数 | 本行所用的编码版本，目前是 1 |
| `prev_hash`、`hash` | 各 32 字节 | 上一行的哈希与本行的哈希 |

## 哈希与编码

`hash = SHA-256(prev_hash ‖ enc(row))`。第一行的 `prev_hash` 是 32 个零字节，之后每行的 `prev_hash` 是上一行的 `hash`。整台安装只有一条链，各租户的行按写入次序连在一起。

`enc(row)` 是规范编码。版本 1 依次写出：

1. 一个字节的版本号 `0x01`；
2. `id`、`at`、`tenant_id`；
3. `actor_kind`、`actor_user_id`、`actor_name`、`on_behalf_of`；
4. `action`、`object_kind`、`object_id`、`object_name`；
5. `result`、`code`；
6. `retention_days_before`、`retention_days_after`；
7. `request_id`、`client_addr`、`peer_addr`、`credential_ref`；
8. `anchor_hash`。

各类值的写法：

- **整数**：8 字节，大端，二进制补码。
- **文本**：4 字节大端的字节长度，然后是库里存的 UTF-8 字节，不做 Unicode 规范化。
- **`anchor_hash`**：32 个原始字节。
- **可空的列**：先写一个字节，NULL 写 `0x00` 且后面没有内容，有值写 `0x01` 再写值。因此 NULL 与空字符串的编码不同。

`hash_version`、`prev_hash` 与 `hash` 三列不在编码里。版本 1 发布后不再改变；增加列要用新的版本号，已有的行仍按自己的版本校验。

## 校验规则

从 `id` 最小的一行起按 `id` 递增逐行检查：

- **起点**：第一行的 `id` 是 1 时，`prev_hash` 必须是 32 个零字节。大于 1 时，默认租户里必须有一行修剪锚点（`action` 是 `audit.trim` 或 `audit.trim_size`，`object_kind` 是 `audit_event`，`object_id` 是第一行的 `id` 减一），第一行的 `prev_hash` 必须等于它的 `anchor_hash`。
- **之后每行**：`id` 必须是上一行加一，`prev_hash` 必须等于上一行的 `hash`，重算的哈希必须等于存的 `hash`。

不符的行是断点。一处断点不会让后面的行都算作断点：检查从这一行存着的 `hash` 接着往下，所以分开的两处改动各报各的。Store 的 `VerifyAuditChain` 按这些规则检查：

- 每次最多检查 100,000 行，列出断点的 `id`；满 1000 个断点就停下。下一次调用从上次停下的行继续。
- 继续时会重读停下的那一行，它不见了或哈希变了，也算断点。
- 页中出现断点时重读一次，两次都有才报告。
- 两次读取之间，修剪删掉了还没检查的行时，从新的起点继续，并给出未经检查就被删掉的行数。
- 结果带有最早一行的时间，以及起点锚点的时间、动作和那次修剪之后剩下的行数，用来和设定的保留天数对照。

没有启用审计时它返回 `AUDIT_NOT_ENABLED`；事件存在没有哈希链的存储里时返回 `AUDIT_STORAGE_UNSUPPORTED`。

## 修剪

修剪只从最早的一端删除，按 `id` 递增，每个事务最多 200 行，遇到第一条未过期的行就停下。它后面即使有 `at` 更早的行（写入时系统时钟回拨过），也要等它过期后才删。链上的最后一行从不删除。

`at` 比当前时间晚一小时以上的行是时钟超前时写下的。它后面有过期的行时，它随那些行一起删除；没有时保留。

每批在同一个事务里追加一行锚点：操作者是 `system` 的 `retention`，动作是 `audit.trim`，对象是删掉的最后一行，`anchor_hash` 是那一行的 `hash`。删除之前先按上面的规则重算这一批。对不上时照样删除，但锚点的 `result` 是 `failed`，`code` 是 `AUDIT_CHAIN_BROKEN`，校验会单独列出这样的锚点。

## 哈希链发现不了什么

链能发现没有重算哈希的改动：中间的行被修改、删除或调换次序。链不带密钥，下面三种情况只看这张表发现不了：

- **删掉最新的若干行**：链尾后面没有可以对照的行。
- **改动后把后面整条链重算一遍**：能写数据库的人做得到。
- **删掉最早的若干行，再补一行伪造的锚点**：校验信任锚点。

前两种要靠存在数据库之外的链头（某次校验得到的最后一行的 `id` 与 `hash`）发现：以后的校验里，这个 `id` 的 `hash` 应当不变。第三种只有存在数据库之外的事件副本能发现。恢复备份之后，链也会回到备份时的链头，之后的 `id` 会重复使用。
