# ADR 0107: serve 之外打开主库的命令都按本构建的服务后端打开；副本库同一时刻只属于一个进程，数据库进程只以属主运行

日期：2026-12-02 · 状态：提议中，2026-12-02 已实施（GWKS-603、GWKS-604；落实 [ADR 0093](0093-install-steps-with-the-service-stopped.md)「后果」第 1 条；与 [ADR 0080](0080-cluster-engine-behind-a-runtime-seam.md) 的方向一致）。

- 2026-12-03（GWKS-653）：`support-bundle` 也按服务后端打开主库。
- 2026-12-12（GWKS-1056）：SQLite 主库的清单快照碰上写入时在上限内重试，`server.database` 的每种 `unknown` 都带码和参数，见决策之后的 2026-12-12 修订。

## 背景

带集群运行时（`linux && dqlite`）的构建，单机主库是单成员副本库 `gpuworks.db.dqlite`，没有 `gpuworks.db`。`serve` 按构建选后端，`serve` 之外打开主库的命令（`reset-password`、`migrate`、`plugin` 各子命令与主机步骤钩子、追加子命令、`uninstall` 的资源清单、`support-bundle`）全部按 SQLite 处理：在副本库上要么报库不存在，要么在副本库旁新建空 SQLite 库（下一次启动因此被拒绝），要么把读不到当作通过（`plugin compat`）。

副本库与 SQLite 文件有三点不同，决定了这些命令该怎么改：

- **同一时刻只属于一个进程。** 打开副本库要启动数据库进程 `gpuworks-dqlite` 并持有运行时租约（`<db>.runtime.lock`），`serve` 运行期间一直持有。SQLite 允许维护命令在运行中的 server 旁边打开同一个文件，副本库不允许。
- **数据库进程写的文件只给属主访问。** 副本库目录只有属主可访问（ADR 0093 决策 6）。以别的账户（包括 root）运行数据库进程会留下属主读不了的文件，所以 `store` 在属主不是当前有效用户时拒绝打开。
- **集群成员不是单机。** 加入中的成员、已登记的种子成员与多成员集群的成员由集群命令维护，不能当单成员打开。

## 决策

1. **服务后端由 `app` 给出，命令行只经一处取用。** `app.ServingBackend()` 是本构建服务后端的唯一来源，`serve` 与维护命令都用它，不会选到不同的后端。`cli` 里所有维护路径只经一个未导出的方法取后端；ADR 0080 把后端改成经 `cli.Options` 传入时只改这一处。不放在 `store`（`store` 不在编译期选后端），`cli` 不加构建标签。

2. **维护命令只有一个打开入口：`store.OpenMaintenance`，按服务后端打开。** `migrate`、`reset-password`、`plugin` 与 `Env.OpenMaintenanceStore` 都经它。SQLite 与原来相同。副本库按以下顺序：
   1. **租约前只读判定，什么都不创建。** 没有数据目录或没有 `gpuworks.db.dqlite` 时拒绝（`NoDatabaseError`）：维护命令从不新建副本库，`migrate` 也不，库由 `serve` 第一次启动时建。有 `gpuworks.db` 时与 `serve` 一样拒绝（`SQLiteConversionRequiredError`）。属主不是当前有效用户、当前用户也不是 root 时拒绝（`DatabaseOwnerError`）。
   2. **取运行时租约**，不创建数据目录；被占时拒绝（`DatabaseInUseError`）。
   3. **租约下复查**第 1 步，并拒绝没做完的加入、维护与恢复，以及多成员或带传输身份的目录（`ClusterMemberDatabaseError`）。
   4. **打开**：数据库进程以副本库属主运行（决策 4），执行核心迁移、默认数据与扩展迁移，与 `serve` 启动时相同；不做启动时的业务写入。

   **只读的两处**（`plugin compat` 的版本标记、`uninstall` 的资源清单）同样按后端打开、经过第 1 到 3 步，不迁移、不检查结构版本（`compat` 正是要用旧二进制读较新的库）。副本库上的「只读」指不写业务数据：数据库进程本身会写 Raft 的任期与投票记录，成为 leader 时还可能追加日志条目。

   **`store.OpenWith` 自己拒绝在副本库旁新建 SQLite 文件**（目标文件不存在、`<path>.dqlite` 存在时返回 `ReplicatedDatabaseError`，什么都不创建）。这一条对所有 SQLite 打开者生效，不只维护命令。

3. **成员只有一种判定，在 `server.lock` 下做。**
   - 判定沿用 `install` 已在用的 `selfinstall.ClusterMember`：已登记、加入中、多成员都算成员，一律由集群命令维护，包括只有一个成员的已登记种子。
   - 副本库路径的顺序：决策 2 第 1 步的只读判定 → 取 `server.lock` → 判定成员 → 决策 2 取租约。没有副本库的目录在第 1 步就被拒绝，连 `server.lock` 都不出现。集群命令不都取 `server.lock`，挡住成员目录的那一道是决策 2 第 3 步在租约下的复查。
   - **锁文件不是通往别的文件的路。** `server.lock` 与租约文件以不跟随符号链接的方式打开，必须是只有一个名字的普通文件，否则拒绝；root 只把自己刚建、属于 root 的锁文件交给数据目录的属主，已属于别的账户的文件一律不再 chown。
   - 顺序与 `serve` 相同：先 `server.lock`，后租约；维护命令执行期间重启的 `serve` 等 `server.lock`（最多 10 秒），不因租约立即失败。两把锁都随 store 关闭释放。

4. **数据库进程只以副本库的属主运行：root 执行时，只给数据库进程降权。**
   - 当前是 root、副本库属主不是 root 时，数据库进程以副本库目录的属主与属组启动，补充组为空；`gpuworks` 进程自己仍是 root。
   - **放宽与降权是同一个值。** 只有维护入口与两个只读入口在租约下算出「以 uid X、gid Y 运行数据库进程」并显式传下去，属主检查只对这一次打开接受「当前是 root、数据库进程以属主运行」。`serve`、集群命令与其余调用者不传它，严格属主检查对它们不变，数据库进程的凭据为空。
   - **降权的目标在租约下取，不跟随符号链接。** uid 与 gid 取自对规范路径 `<db>.dqlite` 的 `Lstat`；是符号链接或不是目录时拒绝。传给数据库进程的也是这个规范路径。它的属主必须与数据目录的属主相同，否则拒绝。所以只有数据目录本身属于 root 时数据库进程才以 root 运行：数据目录的属主不能把 `.dqlite` 换成别的账户的目录，借 root 以那个身份启动数据库进程。
   - **降权后的数据库进程只拿固定的最小环境**（`PATH`、`HOME=/`、`LANG=C` 与角色记录开关 `GPUWORKS_RAFT_RECORDS=1`），不继承调用者环境（同一 uid 能读进程的环境，root shell 里导出的密钥不能这样交给服务账户）；不降权时环境不变。
   - 降权只涉及数据库进程：`gpuworks` 进程在单成员、无传输身份的副本库目录里自己不写文件。
   - 所以 `sudo gpuworks reset-password`、`migrate`、各 `plugin` 子命令、`uninstall`、`host-setup` 与追加子命令都在一个进程里完成，参数、工作目录与环境变量（`SUDO_USER`、`GPUWORKS_DATA_DIR`）不变；`clock reset`、`pstate clear` 仍要求 root 并记 `SUDO_USER`；`host-setup` 仍在 root 进程里校验清单。
   - 既不是属主也不是 root 时以 `DatabaseOwnerError` 拒绝，文字说明用 `sudo` 或属主账户执行；不自动经 `sudo` 提权。数据库进程以属主启动失败时，拒绝文字点名数据库进程路径并指出要用已安装的二进制执行。
   - SQLite 不变：不降权，按文件自己的权限成败。

5. **服务运行时，打开副本库的命令一律拒绝。**
   - 包括 SQLite 下可以在运行中的 server 旁执行的只读命令（`plugin list`、`verify`、`state`、`compat`、`host-setup`）。
   - 拒绝来自决策 3 的 `server.lock`（已有的「server 在运行，先停服」；锁文件里没有存活的 pid 时，点名锁文件）；拿到 `server.lock` 后租约仍被占时返回 `DatabaseInUseError`。是否「在运行」以租约为准，事先的检查只用来选措辞。
   - 例外是 `install` 与 `upgrade` 里的主机步骤钩子（它在服务还在跑时执行）：有包声明主机步骤、副本库读不了时完全跳过应用（不做 prune），保留已应用的主机配置，打印一行告警，让操作员停服后执行 `plugin host-setup`：拒绝会让整个 `install` 或 `upgrade` 失败，按空集应用并 prune 又会删掉全部主机配置。
   - 不经运行中的服务代办。SQLite 不变。

6. **`uninstall` 的资源清单读服务后端。**
   - SQLite：不变。
   - 副本库：在 root 进程里按决策 4 打开，查询与 SQLite 相同的白名单。数据库进程的启动另给 1 分钟，查询仍是 10 秒。
   - 服务在跑时 `server.database` 为 `unknown`，出路是先停服，或明确带 `--keep-resources`；`uninstall` 不为了读清单自己停服（`--dry-run` 承诺不停服务）。不带集群运行时的构建遇到副本库目录时同样是 `unknown`，说明要用已安装的二进制执行。
   - `uninstallcheck.Item` 带可选的 `code`，`--json` 的脚本不靠解析文字区分原因。取值在 `messages` 声明、带 en/zh 文案（只在 server 侧产生，不放 `proto`）：
     - `UNINSTALL_DATABASE_IN_USE`：服务在跑；
     - `UNINSTALL_DATABASE_NEEDS_CLUSTER_RUNTIME`：这个构建打不开副本库；
     - `UNINSTALL_DATABASE_NOT_READ`：其他读不了的情况，原因写在 `details` 里。

7. **维护命令的拒绝不新增产品码；清单的三个原因码按 ADR 0067 在 `messages` 声明，并补 en/zh 文案。** 维护命令的拒绝只进命令行输出与日志，命令行没有 locale（同 ADR 0093 决策 7），所以核心只给带类型的错误：`NoDatabaseError`、`DatabaseOwnerError`、`DatabaseInUseError`、`ClusterMemberDatabaseError`、`ReplicatedDatabaseError`，加上已有的 `SQLiteConversionRequiredError`；调用方用 `errors.As` 区分，追加子命令需要码时映射成自己的码（ADR 0067）。决策 6 的清单码不同：`uninstall --json` 是脚本读取的检查结果，这些码在 `messages` 声明，带 en/zh 文案，写进命令行参考。

8. **`plugin compat` 不再把读不到当作通过。** 按服务后端读版本标记；社区构建遇到副本库目录时以 `ReplicatedDatabaseError` 拒绝。本 ADR 之前的旧二进制仍会报「兼容」，所以在副本库上降级前，`compat` 要用含本 ADR 的版本执行（命令行参考写明）。

9. **安装匹配按数据目录。** 维护命令认作某个安装、套用它的权限策略，按 `--db` 所在的数据目录匹配，不看 `gpuworks.db` 这个文件在不在。

## 修订（2026-12-12）：SQLite 主库的清单在上限内重试，读不出来时同样带码

决策 6 写的「SQLite：不变」沿用了当时的实现：清单读一份私有副本，复制后再读一遍比对，不一致就放弃；所有失败折成一条不带 `code` 的 `unknown`。单机 server 还在运行时，这一次比对之间落进一次写入（心跳、checkpoint）就会让 `uninstall --purge` 被拒，重跑又能过（GWKS-1056）；用户和脚本也分不清是库在变、有回滚日志、超出上限还是文件读不了，这与决策 6 自己说的「`--json` 的脚本不该靠解析文字区分」和 ADR 0067 决策 1 不符。

1. **比对不一致时重新复制。** 最多 5 次，两次之间等 0.2 秒起、逐次加倍（合计 3 秒），全部在清单原有的 10 秒上限之内；到了上限就停，不等完。每次都不一致才判 `unknown`。其他失败（回滚日志、超出大小上限、读不了文件）不重试：等也不会变。副本库的读法不变。
2. **`server.database` 的 `unknown` 都带码**，原因写进 `details`，文案要用的数值（次数、上限）放进检查项新增的 `params`，不写死在 en/zh 文案里；文本输出把码写在检查项 id 后面：
   - `UNINSTALL_DATABASE_CHANGING`：每次复制都碰上写入（`attempts`）；
   - `UNINSTALL_DATABASE_ROLLBACK_JOURNAL`：库旁有回滚日志；
   - `UNINSTALL_DATABASE_TOO_LARGE`：主库文件本身超过快照的大小上限（`size_mib`、`limit_mib`），停服不会变小，建议是另行列出资源后带 `--keep-resources`；
   - `UNINSTALL_DATABASE_WAL_TOO_LARGE`：WAL 超过上限（同样的参数），建议是先停服；
   - `UNINSTALL_DATABASE_SNAPSHOT_TIMEOUT`：没能在允许的时间内完成（`seconds`，清单自己的上限，或调用方更短的期限）；
   - `UNINSTALL_DATABASE_NOT_READ`：其余读不了的情况。这个码原先只用于副本库，现在两种后端共用，文案不再写「副本库」；
   - `UNINSTALL_DATABASE_NOT_INSPECTED`、`UNINSTALL_DATABASE_NO_OBSERVATIONS`：卸载没有读主库的途径，或读了却没有返回任何检查项（原先这两种也不带码）。
   决策 6 列的三个码、决策 7 说的「清单的三个原因码」随之是这十个；每个码带哪些参数由 `messages.UninstallDatabaseCodes` 列出，覆盖测试检查文案只插这些参数、并且都用上。
3. 一份变化中的库仍然绝不当作清单：重试之后读到的是最后一次复制、且比对一致的那份。`uninstall` 仍不为了读清单而停服。

## 扩展等级

不新增扩展点。`Env.OpenMaintenanceStore` 是已有的 L1 接口（ADR 0084 决策 1），签名不变，只是按服务后端打开，并多了决策 2 的几种带类型的拒绝。构建会用 `errors.As` 匹配的导出名（`app.ServingBackend`、`store.OpenMaintenance` 与决策 7 的错误类型）由一个面测试钉住。

## 取舍

- **服务运行时拒绝 vs 经服务代办。** 代办要一条本机特权通道，而 `reset-password` 恰恰用在没有凭据的时候。代价：副本库上改密码、迁移、装插件、看插件状态都要短暂停服（秒级）。用户 2026-12-02 选择拒绝。
- **只给数据库进程降权 vs 以属主重新执行整条命令。** 用户 2026-12-02 要求 `sudo gpuworks reset-password` 这类命令在副本库单机上直接可用，做法由实现选择。重新执行整条命令要处理参数与路径解析、密码传递、退出码透传，会丢掉 `SUDO_USER`，本身需要 root 的命令还得另起一个跨权限边界的读取子命令。降权只需确认 `gpuworks` 进程不在副本库目录里写文件，以及降权后父进程退出时数据库进程仍被结束；已在真实数据库进程上验证。
- **`migrate` 在空目录上新建副本库 vs 拒绝。** 新建等于替 `serve` 做第一次启动的事；`migrate` 的用途是升级已有的库。SQLite 下新建空库的行为保留。
- **在 `store` 给出服务后端 vs 在 `app`。** 见决策 1。
- **清单原因用码 vs 只写文字。** `--json` 是脚本读的面，只靠文字区分就逼着脚本去解析文字。

## 后果

- 副本库单机上，`reset-password`、`migrate`、`plugin` 各子命令、追加子命令都要求 server 停着，并以 root（`sudo`）或副本库属主执行；`uninstall` 要么先停服，要么带 `--keep-resources`。
- 用不在安装目录里的二进制对副本库执行这些命令时，旁边没有数据库进程而失败；要用已安装的二进制。
- 以 root 执行插件命令时，`<data>/plugins/` 下新文件的属主与后端无关，本 ADR 不改。
- `store.OpenWith` 对所有调用者都拒绝在副本库旁新建 SQLite 文件，社区构建遇到副本库目录时同样拒绝。
- `support-bundle` 不在本 ADR 内（已由 GWKS-653 处理，见状态行）。体验环境在带集群运行时的构建里先用 SQLite 建库、随后被 `serve` 拒绝，本 ADR 不改变它（另开工单）。
- ADR 0093「后果」第 1 条列出的缺口（维护命令只按 SQLite 打开数据库）由本 ADR 关闭；第 2、3 条（两种升级快照）由 [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) 处理。
