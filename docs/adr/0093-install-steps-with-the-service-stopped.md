# ADR 0093: 单独构建的 server 可以给 install 加停服步骤；带集群运行时的构建用它把 SQLite 主库转成单成员副本库

日期：2026-12-01 · 状态：已接受（补充 [ADR 0070](0070-extension-tiers-and-edition-boundary.md) 的 `cli.Options` 扩展点，用于 [ADR 0080](0080-cluster-engine-behind-a-runtime-seam.md) 的集群运行时；不改变 `InstallHook` 的契约）。2026-12-03 修订提议中：企业版二进制的 `install` 与 `upgrade` 转换 SQLite 单机，已发布的二进制驱动的升级以码拒绝，开源版的 `upgrade` 与控制台上传不变；取代决策 3、决策 7 与「后果」最后一条，修订决策 2 两处，见文末「修订（2026-12-03）」

## 背景

单独构建的 server 经 `cli.Options` 给命令行加东西：模块、追加子命令、安装钩子（`selfinstall.InstallHook`）。安装钩子是主机步骤：`install` 在写服务定义、启动服务之前执行它，`upgrade` 在新版本暂存之后、停服之前执行它。两种情况下，原来的服务都可能还在运行。

带集群运行时（`linux && dqlite`）的构建，单机的主库是单成员副本库（`gpuworks.db.dqlite`）。它遇到已有的 SQLite 主库（`gpuworks.db`）时拒绝启动，不会自己转换（`store/runtime_dqlite.go`）。离线转换函数 `store.ImportRuntimeSQLite` 已经实现：就地转换，留一份一致的数据库备份，并把源文件归档。但没有任何命令或安装步骤调用它，所以一台 SQLite 单机换成带集群运行时的构建后，服务起不来。

转换有一组前提，现有的安装钩子一条也满足不了：

- 服务必须停着：转换要独占数据库，而旧二进制不遵守运行时锁。
- 必须以服务运行时的用户执行：副本库目录的属主必须是运行服务的 uid（`runtime_dqlite.go`），而 `install` 以 root 运行。
- 源库必须是当前结构：较旧的库要先用 SQLite 后端迁移。
- 原来的 `master.key` 必须在：转换不会生成新的密钥。
- 数据目录里不能有没做完的恢复或转换。

这一步只能由新构建自己的二进制来做。`upgrade` 跑的是已安装的旧二进制：

- 它只从升级包里取出名为 `gpuworks` 的成员（`stageUpgradeBinary`）；
- 它自己启动新二进制，在 60 秒内探活，不通就恢复快照。

在这条路上，新构建的代码在探活之前只执行了 `serve`。`serve` 旁边没有数据库辅助程序 `gpuworks-dqlite`，因为旧 `upgrade` 不会放它。即使有，一次超过 60 秒的转换也会被快照恢复盖在半途的目录上。

单成员副本库此前只出现在经 `cluster install` 安装的集群成员上，普通命令行还把数据目录当作装着 SQLite 文件来处理：

- `install`、`upgrade` 与回滚交还属主时，对数据目录整体执行 `chmod -R g+rwX`，并给目录加 setgid（`selfinstall/user.go:104-107`）。可副本库目录只能由属主访问（`store/runtime_options.go:146-147`），所以经 `install` 装好的单成员副本库，服务下一次启动就被拒绝。
- `reset-password`、`migrate`、插件命令与追加子命令只认 `gpuworks.db`，并用 SQLite 打开它。
- `upgrade` 与控制台升级的快照只为 SQLite 设计。

## 决策

1. **停服步骤：`selfinstall.ServiceStoppedStep`，经 `cli.Options.ServiceStoppedSteps` 注册。**

   ```go
   type ServiceStoppedStep interface {
       // Check 只读；pending 表示 Apply 有事要做。
       Check(ctx context.Context, run Runner, layout Layout) (pending bool, err error)
       // Apply 在服务停着时执行。
       Apply(ctx context.Context, run Runner, layout Layout, account ServiceAccount) error
   }
   ```

   - `ServiceAccount` 是服务运行时的用户：名字、uid，以及服务单元 `Group=` 的 gid（进程凭据分支用它；sudo 分支见决策 4）（没有时为用户的主组；root 服务为 0；独立运行时是执行 `install` 的用户）。`Check` 不拿账户：全新安装时服务账户在 `Check` 之后才创建。
   - 各步骤按注册顺序执行。
   - 两个方法都必须幂等，因为 `install` 失败后重跑会重复执行它们。
   - 不注册停服步骤的构建，命令行行为与原来相同。

2. **`install` 中的顺序。** 只适用于注册了停服步骤的构建。

   > 只在注册了停服步骤的构建里：第 4 步的未完成安装的记录现在也由 `upgrade` 写；`install` 取升级锁，并在第 4 步写记录时删掉本安装的控制台升级标记。见文末「修订（2026-12-03）」的 R2、R3（提议中）。

   1. **集群成员。** 注册了停服步骤的构建，`install` 遇到控制面集群成员的数据目录（`selfinstall.ClusterMember`）一律拒绝，不论步骤有没有事要做，什么都不动。成员由集群命令安装和升级。
   2. **`Check`。** 在预检查之后、替换二进制、写 `server.yaml` 或数据之前执行，拒绝时这些都不动。遗留共享根目录的迁移与布局变更记录发生在预检查之前，与原来相同。
   3. **停服并核实。** 只有当某个步骤报告 `pending` 时，`install` 才停服。它先确认快照放得下（快照成员的大小之和不超过 `backups/` 所在文件系统的可用空间），再按已有安装记录的服务方式停掉它的服务。没有安装记录时（数据目录里有库、却没有 `server.yaml`），预检查对监听地址的检查代替停服；带 `--skip-check` 跳过了这项检查时拒绝。停服后核实 `server.yaml` 的监听地址都已释放，与 `upgrade` 的 `checkAddrsReleased` 相同。没有释放时拒绝，并把原来在跑的服务重新启动。
   4. **快照。** 用 `upgrade` 的同一种快照写进 `backups/`，命名为已安装的 release（没有安装记录时为 `unknown`），内容是旧二进制、`gpuworks.db` 及其 `-wal` 与 `-shm`、`master.key`、`server.yaml`。这时还没有任何东西被改动，所以快照就是完整的退路，之后就地迁移旧结构也不怕。

      **退路的记录。** 退路由数据目录里的 `.gpuworks-pending-install.json` 决定，从不按 release 名去猜：开源构建和同一个 tag 的单独构建，报出的 release 名相同。这份记录不是安装的事实，只描述一次还没完成的 install，有四个字段：
      - `snapshot`：那次 install 改动之前拍的快照；
      - `replaced_sha256`：快照里那个二进制（被替换的那个）的 sha256；
      - `installed_sha256`：那次 install 换上的二进制的 sha256；
      - `data`：数据库内容的指纹，即 `gpuworks.db` 与其 `-wal` 的 sha256（没有 `-wal` 等同于空的 `-wal`），以及副本库目录是否存在。停服之后失败时刷新为失败后的样子。不看 `-shm` 和修改时间：步骤的 `Check` 以只读方式打开数据库时会改写 `-shm`、在干净关闭之后新建一个空的 `-wal`，这些都不是数据的变化。`install` 拍快照时本来就要整库读一遍，算 sha256 的代价与之相当（在负载较高的构建机上约 150 MiB/s）。

      停服之后按下表处理。其中「装的是记录里的 install 换上的那个、数据库没变」指：已安装二进制的 sha256 等于 `installed_sha256`，且数据库指纹等于 `data`。

      | 记录 | 快照 | 已安装的二进制与数据库 | 处理 | 记录写成 |
      |---|---|---|---|---|
      | 有 | 在 | 是记录里的 install 换上的那个，数据库没变 | 沿用记录里的快照，不拍 | `installed_sha256` 改为本二进制，`data` 改为现在的 |
      | 有 | 不在 | 是记录里的 install 换上的那个，数据库没变 | 退路是冷备份，不拍（拍下的会是失败的那个构建） | 同上 |
      | 有 | 任意 | 是 `replaced_sha256`（手工恢复过的 A） | 重拍 | 新记录 |
      | 有 | 任意 | 其他（之后又升级换过的 D，或数据库变过） | 重拍 | 新记录 |
      | 没有 | — | 不是本二进制 | 重拍 | 新记录 |
      | 任意 | — | 就是本二进制，且不属于第一行、第二行 | 重拍（保住最新数据），退路是冷备份：这份快照里是本版本的二进制 | 删除记录 |

      新记录是 `{新快照, 快照里的二进制, 本二进制, 现在的数据库}`。重拍之后，把每个步骤的 `Check` 再执行一遍，因为写快照可能用掉了步骤需要的空间。再检查拒绝时，删掉这份快照、把原来在跑的服务重新启动。停服前后的拒绝只说「这次运行什么都没改」；记录表明前一次运行已经换过二进制时，同时说明这一点和退路。

      下面这些事件之后，不再有未完成的 install，删除记录：
      - `install` 完成（服务启动并通过健康检查）；
      - 某次 `install` 的 `Check` 都不再报告有事要做，并且这次 `install` 以健康的服务完成（`Apply` 成功、服务却没起来时，记录里的快照仍是退路）；
      - 命令行 `upgrade` 成功；
      - 控制台升级得到确认。

      没有删掉记录的情况，例如由不认识这份记录的旧二进制执行的升级、安装，或者服务起来了却没通过健康检查，也不会让 `install` 沿用过时的快照：
      - 换过的二进制与 `installed_sha256` 不同；
      - 服务在数据库上运行过，数据库指纹就会变。

      只要有一项对不上，就落到「其他」那一行，照常重拍。
   5. **照常安装。** 替换二进制、写 `server.yaml`、执行安装钩子、写服务定义、交还属主。
   6. **`Apply`，然后启动。** 在服务启动之前，以 `ServiceAccount` 执行 `Apply`。

   停服之后、服务启动之前的任何失败（不只是 `Apply` 的，也包括写配置、安装钩子、服务定义、交还属主），`install` 都不启动服务，立即返回，服务保持停止。错误写明三件事：失败原因、快照路径、用快照恢复的步骤（服务停着，把快照里的 `bin/gpuworks`、`data/*`、`server.yaml` 放回原处，再按转换操作目录里的 `recovery.txt` 处理半途的转换）。`install` 不会自动换回原版本：转换失败时服务停着、数据不动，由操作者决定退回还是改正后重跑。

   没有步骤报告 `pending` 时（例如修复一台已经是副本库的安装），`install` 与原来一样：不停服、不做快照，最后重启服务。

3. **`upgrade` 与控制台升级不执行停服步骤。**

   > 本条由文末「修订（2026-12-03）」的 R1 至 R3 取代（提议中），原文保留。

   - 执行 `upgrade` 的是已安装的二进制，它的步骤属于旧版本。从开源版或旧版发起时它根本没有步骤，所以由它来检查，挡不住需要挡的那些升级。
   - 在 `upgrade` 里转换也不安全。`upgrade` 起不来时恢复的快照只有 SQLite 那一组文件：在 `upgrade` 里转换、随后又回滚，就会在恢复回来的 `gpuworks.db` 旁边留下已经发布的副本库目录，下一次转换拒绝。转换也不该受 60 秒探活时限的约束。
   - 所以需要停服才能做的数据变更只在 `install` 里做。升级到带集群运行时的构建、遇到 SQLite 主库时：新 server 起不来，`upgrade` 照常自动回滚，日志里的拒绝（决策 7）指明要执行的 `install`。

4. **以服务账户执行：`Command.As`。** `selfinstall.Command` 增加 `As *ServiceAccount`，`ExecRunner` 据此以那个 uid 和 gid 运行命令：
   - 当前有效用户是 root：直接设进程凭据，补充组为空；
   - 当前有效用户就是那个账户：原样执行；
   - 否则经 `sudo -u '#<uid>' -- env -i <环境> <命令>` 执行，不带 `-g`：sudo 给账户它自己的主组，并按组数据库设补充组（initgroups）。不论服务账户的主组是不是服务组，允许以该账户运行的 sudoers 规则（包括常见的 `(ALL) ALL`）都允许；带上一个不是主组的 `-g` 会被这类规则拒绝。转换写的副本库文件只有属主可访问，组无关紧要，之后的交还属主会把整棵树交给服务组。

   带 `As` 的命令使用固定的最小环境（`PATH`、`HOME=/`、`LANG=C`），工作目录由调用方给出（转换步骤用数据目录）。经 sudo 时由 `env -i` 清掉 sudo 自己加的变量，所以以 root 直接运行与经 sudo 运行时，子进程看到的环境相同，调用者的 `GPUWORKS_DQLITE_BIN`、`GPUWORKS_MASTER_SECRET` 之类的变量都不会被带进去。

   动数据库的停服步骤用它重新执行已安装的二进制，数据库的工作在那个子进程里完成，新文件生来就属于服务账户。子进程运行的正是马上要提供服务的那个二进制，所以数据库迁移到的结构就是它要用的结构。

5. **副本库目录也算已有数据库。** 数据目录里只有 `gpuworks.db.dqlite`、没有 `gpuworks.db` 时，`install` 同样按已有数据库处理：不询问、也不写初始管理员密码。

6. **交还属主时，副本库只有属主可访问。**
   - `install`、`upgrade` 与回滚交还属主时，仍对数据目录整体做组共享。
   - 之后，对 `gpuworks.db.dqlite` 与转换操作目录（`.gpuworks-sqlite-import-*`，里面有 `master.key` 的副本）执行 `chmod -R go-rwx`，并去掉其中目录的 setgid。
   - 属主照常改为服务账户。

   这一条对所有构建都生效：没有副本库目录的数据目录不受影响。

7. **带集群运行时的构建拒绝 SQLite 主库时，指明解决办法。**

   > 本条由文末「修订（2026-12-03）」的 R4 取代（提议中），原文保留。

   - 拒绝的错误是 `*store.SQLiteConversionRequiredError`，带数据库路径与安装目录。
   - 英文原文：解开这个版本的发布包，用包里的二进制执行 `install --dir <安装目录>`，它会在服务启动前转换数据库；源文件未被改动。
   - 这个错误只进 server 日志与启动失败的输出，所以没有产品码。

8. **转换的判定与执行只有一处，在 `linux && dqlite` 后。** `store.InspectRuntimeSQLite(dataDir)` 只读，给 `Check` 用；`store.ConvertRuntimeSQLite(ctx, dataDir)` 给 `Apply` 用。两者共用同一张判定表，结果都带类型，调用方用 `errors.As` 区分：

   | 数据目录 | 结果 |
   |---|---|
   | 有 `gpuworks.db.maintenance`（上一次转换没做完）或恢复标记 | `*RuntimeConversionInterruptedError`，什么都不动 |
   | `gpuworks.db` 与 `gpuworks.db.dqlite` 都在 | `*RuntimeConversionConflictError`，什么都不动 |
   | 只有 `gpuworks.db.dqlite` | 不需要转换 |
   | 都没有 | 不需要转换（全新安装） |
   | 只有 `gpuworks.db` | 需要转换 |

   需要转换时，`InspectRuntimeSQLite` 先核对会让转换失败的条件。任何一条不满足，就返回 `*RuntimeConversionPreconditionError`，带原因与参数：
   - `master.key` 存在且非空（只靠 `GPUWORKS_MASTER_SECRET` 提供密钥的安装不支持：环境变量传不到转换进程）；
   - 源库的结构版本不高于本构建；
   - 数据目录所在文件系统的空闲空间，至少是 `gpuworks.db` 加 `-wal` 大小的 3 倍。一份是一致备份 `backup.db`；副本库目录最多两份，因为导入的行先写进 Raft 日志，dqlite 之后再为它们做一次快照，两者会同时存在一段时间。源文件靠改名归档，不占额外空间。`install` 的快照不在其内，由决策 2 第 3 步单独核对；`Check` 之后快照占掉的空间若使 `Apply` 里的复核失败，源库没有动过，快照就是退路。

   `ConvertRuntimeSQLite` 以服务账户运行。它先核对数据目录的属主就是自己（`install` 在 `Apply` 之前已把属主交给服务账户；服务账户是 root 或独立运行时不交还，属主不符就以 `ConversionOwner` 拒绝），再在源库缺少本构建认识的任何一个迁移时用 SQLite 后端把它就地迁移到当前结构，最后交给 `ImportRuntimeSQLite`。源库已有全部迁移时不打开它写入，失败时源文件逐字节不变；迁移过的源库以 `install` 的快照为退路。成功时返回操作目录；失败时返回 `*RuntimeConversionError`，带数据库路径与操作目录。

   失败码与文案归注册步骤的构建：命令行没有 locale，核心只给带参数的类型。`RuntimeConversionReason` 的取值是选码用的内部值，不上线；构建把每个取值映射成自己的 UPPER_SNAKE 产品码（ADR 0067）。

## 扩展等级

- 现状：安装期的扩展只有安装钩子，在服务仍在运行时执行。它们编译进同一个二进制、经 `cli.Options` 注册，是单一接缝，即 L1（[ADR 0084](0084-extension-levels-and-table-kind-registry.md) 决策 1）。
- 目标：停服步骤同样是 L1。由核心决定：
  - 它在什么时刻执行；
  - 执行时服务处于什么状态，有没有快照；
  - 以谁的身份运行。

  构建只决定做什么。不开放到 L2、L3，所以不需要逐条回答准则。没有注册停服步骤的构建，行为不变。

## 取舍

- **在 `install` 里转换 vs 在 `serve` 启动时转换。** 启动时转换能覆盖由旧二进制发起的 `upgrade`，但那条路上没有数据库辅助程序；而且一次超过 60 秒探活时限的转换，会被快照恢复盖在半途的目录上，不安全。在 `install` 里转换，要求操作者用新包里的二进制执行 `install`：多一条命令，换来没有时限、失败时服务停着、有快照可退。
- **新扩展点 vs 让安装钩子自己停服。** 钩子不知道服务方式（systemd、nohup、launchd），也不知道服务账户。让它停服，就得把核心的服务管理复制一份。由核心停服、核实、做快照、降权，构建只写数据步骤。
- **以服务账户执行 vs 以 root 执行再改属主。** 以 root 转换后再改属主，要知道副本库的全部文件。辅助程序自己决定文件布局，核心不该替它枚举。以服务账户运行，文件生来就对。
- **进程凭据或 `sudo -u` vs `setpriv`。** `setpriv` 在精简系统上可能没有；以 root 运行时，它还会把调用者的整个环境带进子进程。`install` 本来就依赖 root 或 sudo，不另加依赖。
- **自动换回原版本 vs 停住。** 自动换回最省事，但转换失败时的做法已经定为：服务停着、数据不动，输出写明原因与恢复步骤。有了快照，「换回」就是几条有据可查的命令，不必只靠操作前的冷备份。

## 后果

- 注册了停服步骤的构建，`install` 在有事要做时停服。停服时间包括快照与转换，长短取决于数据库的大小。没有事要做时与原来一样。
- 停服后的核实只看监听地址。手工启动在别的地址上、又不遵守运行时锁的旧 server 进程看不到；安装手册要求操作者先停掉所有 server 进程。
- **单成员副本库在普通命令行上还有三处缺口，分成四张工单（GWKS-603 到 GWKS-606），各写一份 ADR。** 在它们解决之前，不能把普通单机的发行构建换成带集群运行时的构建。第一个让单机默认使用副本库的发行版本还必须包含 [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) 与 [ADR 0112](0112-server-unit-kill-mode-mixed.md)（单元改用 `KillMode=mixed`，否则副本库单机每次正常停止都以 `exit 1` 结束）。
  1. **维护命令只按 SQLite 打开数据库**（`reset-password` 是 GWKS-603，其余是 GWKS-604；两张单的修法都建议由 `store` 按构建给出服务后端）。
     - `reset-password` 只认 `gpuworks.db`，所以副本库上无法重置管理员密码（`cli/main.go:455-476`）。
     - `migrate`、插件命令、追加子命令（`cli.Env.OpenMaintenanceStore`）与 `uninstall` 的资源清单都用 SQLite 打开 `gpuworks.db`（`cli/maintenance_store.go:15-16`、`cli/plugin.go:137`、`cli/uninstall.go:104`）。这会在副本库旁边新建一个空的 SQLite 文件，下一次启动因此被拒绝。
  2. **控制台升级的快照没有为副本库设计**（GWKS-605）。它对当前连接执行 `VACUUM INTO`（`store/snapshot.go:30`），恢复时写回 `data/gpuworks.db`（`selfinstall/inservice.go:135-146`）。这条路径从未在副本库上验证过，恢复后还会在副本库旁边多出一个 SQLite 文件。
  3. **`upgrade` 的快照成员只有 SQLite 那一组文件**（GWKS-606；`selfinstall/backup.go:31-39`）。主库是副本库时，升级起不来后的自动回滚不会换回数据库。
- `upgrade` 不替换数据库辅助程序。辅助程序的协议版本（`cluster.HelperProtocolVersion`）不变时没有影响。
- （本条由文末「修订（2026-12-03）」的 R2 取代，提议中，原文保留。）由不认识停服步骤的二进制发起、目标是带集群运行时的构建的 `upgrade`，没有提前检查，失败要等 60 秒探活。另一种做法是在 `upgrade` 里询问暂存的新二进制能否打开这个数据目录，与询问它的版本线、控制台升级协议同一种做法。本 ADR 不做。

## 实施状态

已实施：`ServiceStoppedStep`、`cli.Options.ServiceStoppedSteps`、`install` 中的执行时刻（集群成员拒绝、`Check`、停服核实、快照、`Apply`）、`Command.As`、副本库目录算已有数据库、交还属主时副本库保持只有属主可访问、`SQLiteConversionRequiredError`，以及 `store.InspectRuntimeSQLite` 与 `ConvertRuntimeSQLite`。「后果」里的四张工单不在本 ADR 的实施范围内。

## 修订（2026-12-03）：企业版二进制升级 SQLite 单机时转换；开源版的 `upgrade` 与控制台上传不变

状态：提议中。本节取代决策 3、决策 7，以及「后果」的最后一条；并修订决策 2 两处，两处都只在注册了停服步骤的构建里生效：
- 未完成安装的记录现在也由 `upgrade` 写（R2）；
- 有停服步骤的 `install` 取升级锁，并在写记录时删掉本安装的控制台升级标记（R3）。

### 产品负责人的决定

1. **方案 A（2026-12-03；GWKS-583，企业版 ADR 0039）。**
   - 企业版只发一个包，单机与三成员集群共用，主库只用单成员副本库。
   - 用这个包升级 SQLite 单机时转换。转换与 `install --dir` 相同：先快照，再以服务账户转换；失败时服务停着，留下 `recovery.txt`。
2. **已发布的二进制驱动的升级不必转换（2026-12-03，在 1 之后）。**
   - 这类升级包括：已安装的旧二进制执行的 `upgrade`，以及已发布的 server 上的控制台上传。
   - 它们以码拒绝，码指向新包的 `install --dir`。
3. **`upgrade` 不影响开源版（2026-12-03，在 2 之后）。**
   - 原话：「upgrade 这个不要影响开源版本，只是说他如果是 ee 版本的二进制有这个效果就行」。
   - 所以开源构建的 `upgrade` 与控制台上传和今天完全相同：没有新的探测，没有新的失败方式，也没有新的拒绝。
   - 自动转换只在执行升级的是企业版二进制时发生。

下面的机制是本修订的提议，不是产品负责人的决定。它规定哪些路径转换、在哪一步转换，以及各条路径失败时怎样。

### 背景

按决策 3，只有新包里的二进制执行 `install --dir` 才转换。企业版评审逐条检查了存量 SQLite 单机到达新包的路径。

`upgrade --archive` 与控制台上传都以同样的方式结束：
- 新 server 起不来；
- 自动回滚，仍是 SQLite；
- 原因只写在 server 日志里（决策 7），所以操作者多半看不到应该执行 `install`。

新包里的二进制执行 `upgrade --archive` 时，`reapplyInstallHooks` 先放下 `gpuworks-dqlite`。之后照样起不来、回滚，留下一个用不上的辅助程序。

每条路径上运行的是哪个版本的代码：

| 路径 | 执行升级、掌握退路的程序 | 新版本的代码在什么时候运行 |
|---|---|---|
| 已安装二进制执行 `upgrade`（`--archive`、`--base-url`、在线渠道） | 已安装的二进制：取出 `gpuworks`，停服、快照、换二进制、启动；60 秒内探活不通就恢复快照 | 只有新 server 的 `serve` |
| 新包里的二进制执行 `upgrade` | 新二进制 | 全程 |
| 控制台上传 | 运行中的 server：暂存、快照、换二进制、退出。之后每次启动时执行的 `GuardStart` 是新二进制的 | 新二进制的每次启动，在打开数据库之前 |
| 手工换二进制，再 `systemctl restart` | 没有，也没有快照 | 只有 `serve` |

已发布的代码改不了。所以由它去执行新包的 `install`，或由它提前拒绝，都做不到：在它之后运行的新代码只有新 server 自己。

### 决策

**R0. 新行为都在构建注册的扩展之后，核心只提供中性的接缝。**

本修订新增的行为全部由下面两个开关决定。开源构建一个都没有，所以它的命令行与 server 和今天逐字节相同。
- 开关 1 是 [ADR 0070](0070-extension-tiers-and-edition-boundary.md) 的 `cli.Options` 接缝。
- 开关 2 今天不是 `cli.Options` 接缝，而是 `app.ServingBackend().Replicated()`，由构建标签 `linux && dqlite` 决定；[ADR 0080](0080-cluster-engine-behind-a-runtime-seam.md) 实施之后，改由 `cli.Options` 传入的集群运行时决定。`guardConsoleUpgrade` 在 `app.New` 之前就读它，所以它必须是构建期就确定的值，不能取决于打开了的库。

| 开关 | 谁有 | 决定什么 |
|---|---|---|
| 1. 运行中的构建注册了停服步骤（`cli.Options.ServiceStoppedSteps`，与决策 1 是同一个） | 企业版 | `upgrade` 的步骤探测与编排（R2）、`service-stopped-steps` 子命令（R2）、副本库目标的协议门（R6）、`install` 的升级锁（R3）。删除控制台标记与记「被取代」另有条件：只在第 4 步，也就是步骤报告 `pending` 时（R2、R3） |
| 2. 运行中的构建打不开 SQLite 主库（服务后端是副本库，同 [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) 决策 1） | 企业版（`linux && dqlite`） | 控制台升级后第一次启动的退回（R3） |

另加一个中性的接缝：`cli.Options.ErrorCodes func(error) error`，构建的错误码映射。
- 核心在三个地方经它输出错误：
  - `serve` 启动失败写的日志；
  - 写进安装历史的 `Error`；
  - `upgrade`、`install` 与维护命令的输出。
- 核心本身只给带类型的错误（R7），不新增产品码。
- 没有映射时（开源），错误原样输出，与今天相同。
- **映射的契约。**
  - 只按类型判断（`errors.As`），不得解析错误文本（[ADR 0067](0067-runtime-outcomes-as-codes.md) 决策 7）。
  - 给码时用 `messages.WrapProductError` 包住原错误，使 `errors.As` 仍能找到原类型、`codeText` 能读出码；不认识的错误原样返回。
  - 只加码，不改变错误是否失败与退出码。
- **怎样传到写历史的地方。** 安装历史的 `Error` 由 `selfinstall`（`GuardStart`、`upgrade`、`install`）写，而 `selfinstall` 是叶子包，不依赖 `cli`。所以 `cli` 把映射作为参数传给 `selfinstall`（`GuardStart` 的参数与 `Installer` 的一个字段），`selfinstall` 只看到一个 `func(error) error`。

**R1. 只在企业版二进制掌握退路的路径上转换。**

| 路径 | 做法 | 见 |
|---|---|---|
| 企业版二进制执行的 `install` 与 `upgrade` | 停服后转换 | 决策 2、R2 |
| 开源版二进制执行的 `upgrade`，目标不论是什么 | 与今天相同。目标是企业版包时：新 server 在改动任何东西之前拒绝，旧 `upgrade` 照常回滚 | R4 |
| 已发布的企业版 SQLite 二进制执行的 `upgrade` | 同上一行 | R4 |
| 控制台上传，在已发布的 server 上 | 开源版有版本类型检查时，以 `SERVER_EDITION_MISMATCH` 拒绝（不变）；否则新的企业版二进制第一次启动时以码拒绝，并立即退回 | R3 |
| 手工换上企业版二进制 | 每次启动都以码拒绝 | R4 |

开源版换企业版用企业版包的 `install --dir`，与企业版 ADR 0039 决策 3 相同。也可以用企业版包里的二进制执行 `upgrade --archive`：那时执行升级的是企业版二进制。

已安装的开源版二进制执行 `upgrade --archive <企业版包> --allow-edition-change`，行为与今天相同：
- 它本来就会提示 ``afterwards run `<安装目录>/gpuworks install --dir …` ``（`checkEdition`，`selfinstall/edition.go`）。这句提示指向已安装的二进制，回滚之后那里又是开源版，照做不会转换。按产品负责人的决定 3，开源的这句提示不改；正确的出路是新 server 日志里的那一条：解开这个版本的包，执行包里的 `install --dir`（R4）。企业版手册照这个写；
- 新 server 拒绝 SQLite，60 秒后回滚。

在旧 `upgrade` 的 60 秒探活里转换不安全，原因与原取舍相同：
- 转换的时长随库的大小与磁盘速度变化；
- 超过 60 秒，旧 `upgrade` 就停掉进行中的转换，再把只有 SQLite 文件的快照恢复到半途的目录上。

**R2. 企业版二进制的 `upgrade` 执行目标版本的停服步骤（取代决策 3）。**

只在运行中的构建注册了停服步骤时生效；开源构建的 `upgrade` 不暂存辅助程序，不探测，也不写记录。

步骤属于暂存的新版本，不属于执行 `upgrade` 的二进制。这一点在执行者与目标版本不同时要紧：例如用新企业版包的二进制装一个开源版或旧企业版的包，自己的步骤会转换一个目标打不开的库。所以 `upgrade` 向暂存的二进制询问，做法与它已经在问的 `edition` 相同。

- **只有注册了停服步骤的构建才有子命令 `service-stopped-steps`。** 开源构建里它与今天一样是未知子命令。
  - `version`：输出 `{"protocol":1}`。这是只有企业版构建才回答的信号，不改动核心的控制台升级协议。
  - `check --dir <安装目录>`：执行各步骤的 `Check`。布局从 `--dir` 下的 `server.yaml` 读出完整的 `Layout`，与 `readInstallation` 相同。
  - `apply --dir … --user <名字> --uid <uid> --gid <gid>`：以执行它的身份运行，各步骤的 `Apply` 经 `Command.As` 降到参数给出的服务账户（决策 4 的三个分支）。
  - 输出一行 JSON：
    - 可以继续：`{"pending":true}`、`{"pending":false}` 或 `{"done":true}`；
    - 拒绝：`{"code":"…","params":{…},"message":"…"}`。
  - 退出码：0 为回答，1 为拒绝，2 为不认识的用法。
- **探测。** `upgrade` 先问暂存二进制的 `service-stopped-steps version`：
  - **回答了版本**：
    - 执行者只接受自己认识的协议号（本修订为 1）。目标回答别的号时，以 `*selfinstall.StagedStepsError`（`Release`、`Detail`）拒绝，什么都不改，文案指向目标包的 `install --dir`：两边对 `check` 与 `apply` 那一行 JSON 的理解可能不同。
    - 回答是 JSON 但 `protocol` 不是一个整数，按「回答不了」处理，同样以 `StagedStepsError` 拒绝。
    - 协议号相同时，目标必须回答 `check`。崩溃、输出不完整都算回答不了，以 `StagedStepsError` 拒绝，什么都不改。
  - **不回答**（stdout 里没有一行 JSON：开源版、本修订之前的企业版，或 `version` 本身失败、超时）：目标没有步骤，与今天相同。探测与版本查询用同一个超时。`version` 只打印一个常量，几乎不会失败；万一失败，也只是落到今天的结果：新 server 拒绝、60 秒后回滚。
  - 以后改动这一行 JSON 的格式，就提高协议号；新执行者可以同时认识旧号，旧执行者遇到新号会拒绝，不会按自己的理解去解析。
  - **控制台升级协议 `ConsoleUpgradeProtocol` 不变**，控制台上传的两道门（SQLite ≥1，副本库 ≥2）也不变。
- **辅助文件随二进制一起暂存。** 归档里有 `gpuworks-dqlite` 时，`upgrade` 在暂存时把它与 `gpuworks` 一起取出，放在暂存的二进制旁边，校验方式与二进制相同。
  - 这样 `check` 能找到它；`apply` 之前，它与二进制一起就位（第 5 步）。
  - 步骤的契约：`Check` 与 `Apply` 只能假设二进制旁边有这两个文件。
  - **只在有步骤时就位，这是有意的。** 暂存版本没有回答 `pending` 时，取出的辅助程序随暂存目录删掉，已安装的辅助程序不变，与今天相同。
  - 若要总是就位，就要修订 [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) 决策 2，把辅助程序加进快照成员，否则回滚会留下旧二进制配新辅助程序；本修订不做。
  - 0108 不归档辅助程序的理由是「`upgrade` 不替换它」，这条理由现在只对没有步骤的升级成立。有步骤的路上，旧版本是 SQLite 构建，不用辅助程序：按 R6 用快照退回后，新的辅助程序留在旧二进制旁边，不会被启动。
  - 提高辅助程序协议（`cluster.HelperProtocolVersion`）的版本，仍要用新包的 `install` 装。

只有暂存版本回答 `pending` 时，顺序才改变：
1. 集群成员照常拒绝（`refuseClusterMember`），什么都不动。
2. 暂存、核对版本类型之后，执行暂存二进制的 `check`。拒绝时什么都没改：输出步骤的码与原文，服务不动。
3. 钩子、交还属主、停服、核实监听地址、写快照，都与今天相同；快照的成员按 [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md)。
   - 快照之后再执行一次 `check`：写快照可能用掉了转换要的空间。
   - 这时拒绝，就删掉快照、启动原服务（同决策 2 第 4 步）。
4. 写未完成安装的记录 `.gpuworks-pending-install.json`，内容按决策 2 第 4 步：快照、被替换的二进制、换上的二进制、数据库指纹。同时删掉本安装的控制台升级标记：标记里的快照不再是退路。
   - **删标记只在这一步，前面任何一步拒绝时都不动它。** 快照之后的再次检查拒绝时，会把原来在跑的服务重新启动。那可能正是一次还没确认的控制台升级的新版本，它要靠标记计数与回滚。
   - **删标记之前先看它。** 标记的 `to` 等于已安装的版本，说明那是一次还没确认的控制台升级，它的 `backup` 才是最后一个正常版本的快照。这时：
     - 在安装历史里记一条失败的升级，原因是「被 `upgrade` 取代」（`install` 是「被 `install` 取代」），带上标记里的 `backup`；
     - 输出里写一句「更早的退路：<backup>」。

     不新增数据结构。
5. 换上二进制与辅助程序，属主规则与 `installStagedBinary` 相同。然后交还属主，执行已安装二进制的 `apply`。
6. 启动服务，在 60 秒内探活。转换在启动之前做完，所以探活时限只覆盖启动。

**失败。** 规则与 `install` 相同：步骤改动数据之前失败，原版本照常运行；改动之后失败，不自动退回。
- **第 2、3 步拒绝**：什么都没改，原服务照常运行。
- **第 4 步之后的任何失败**（`apply` 失败、启动或探活失败）：
  - **刷新记录。** 先像 `install` 停服之后失败时那样，刷新记录里的数据库指纹（`refreshRecordData`，`install.go` 的 `leftStopped` 分支）。之后操作者执行 `install --dir`，沿用的仍是这份快照，而不是重拍、把退路换成冷备份。
  - **不恢复快照。** 快照里没有副本库，恢复它会把 `gpuworks.db` 放回副本库旁边，下一次转换以 `CONFLICT` 拒绝，转换之后的写入也会丢。
  - **服务停着。** 探活失败时，起不来的服务由服务管理器重拉。
  - **输出。** 错误是 `*selfinstall.UpgradeHeldError`（`Release`、`Backup`），步骤给的码原样包在里面（`messages.WrapProductError`）。文案写明快照路径，以及「改正原因后，执行这个包的 `install --dir`」。不提示重跑 `upgrade`：二进制已经换上，`upgrade` 会报「已是该版本」。
  - **历史。** 安装历史记一条失败、未回滚的升级。
- **`apply` 期间的中断。** 转换可能持续很久，目标是终端断开不会中断它：
  - **进程组与信号。**
    - `apply` 子进程在自己的进程组里运行，进程组号就是它的 pid，终端的 SIGINT、SIGHUP 到不了它。它的步骤经 `Command.As` 启动的命令（转换子进程，以及转换子进程启动的 `gpuworks-dqlite`）留在这个进程组里，不再另开一组。
    - `upgrade` 在 `apply` 返回之前忽略 SIGINT、SIGTERM 与 SIGHUP，收到几次都一样；`apply` 返回之后交还原来的处理，照常报告结果。忽略的做法是接住后丢弃，不设成 SIG_IGN：SIG_IGN 会经 exec 传给 `apply` 及其子进程，它们就收不到下面中止用的 SIGTERM。
    - 写记录之后的步骤（换上二进制、`apply`、启动、探活、写历史、刷新记录）用一个不随这些信号取消的 context：`apply` 期间按过的 Ctrl-C 不会让之后的启动失败。
    - `install` 的 `Apply` 同样这样做：在 `Apply` 返回之前忽略这三个信号，之后的启动、探活与刷新记录用不取消的 context。`install` 的步骤在 install 进程内执行，没有中间那层；步骤经 `Command.As` 启动的每条命令各在自己的进程组里（进程组号是该命令的 pid）。
    - 经 sudo 分支时用 `sudo -n`：命令不在终端的前台进程组里，sudo 问不了密码，要问时直接失败，而不是停在后台。`install` 与 `upgrade` 在停服之前先执行一次 `sudo -n true`，要密码时就拒绝，什么都不改。
  - **日志与输出。**
    - 步骤命令的标准错误接到一个单独的日志文件 `logs/service-stopped-steps-<时间>.log`，与服务日志分开。
    - 核心以 root 打开它时，在创建时就设成服务账户所有（同 [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) 决策 7 对恢复文件的做法），所以 `logs/` 里不会留下属 root 的文件。中间那层自己不写文件。
    - 标准输出只承载最后那一行 JSON，在转换做完之后才写。父进程没了、管道断了，转换途中写日志也不会撞上断掉的管道。
  - **挡不住的情况。** 整个 cgroup 被结束时，上面这些都没有用：
    - 主机关机；
    - `loginctl terminate-session`；
    - `KillUserProcesses=yes` 的发行版；
    - 经 `systemd-run` 或另一个单元执行 `upgrade`。

    这些都会对整个 scope 或单元先发 SIGTERM、再发 SIGKILL。手册建议在 tmux 或 nohup 里执行。
  - **中止转换**：发 SIGTERM 给对应的进程组。
    - `upgrade`：`apply` 进程（`gpuworks service-stopped-steps apply`）的进程组，`kill -TERM -<apply 的 pid>`。进程组里的进程都会直接收到它：转换子进程留在这个进程组里，它启动的 `gpuworks-dqlite` 也是；辅助程序另有 `Pdeathsig`，父进程一死就结束。`apply` 自己的 context 随之取消，它拒绝并退出 1，`upgrade` 报 `UpgradeHeldError`、刷新记录。
    - `install`：正在执行的那条步骤命令（例如 `gpuworks convert-sqlite`）的进程组，`kill -TERM -<该命令的 pid>`。`Apply` 返回错误，`install` 让服务停着、刷新记录，给出快照与恢复步骤。
    - 只有经 sudo 分支、且 sudo 启用了 `use_pty` 时，命令才在另一个会话里，这时要靠 `service-stopped-steps apply` 转发：它的取消用 `cmd.Cancel` 发 SIGTERM，不用 `exec.CommandContext` 默认的 SIGKILL。
    - 不设 `WaitDelay`：转发之后一直等子进程退出。关闭数据库、同步目录的时间随库的大小变化，给不出一个对所有库都对的时限；不想等的操作者自己发 SIGKILL。
    - 两种结果相同：转换在取消检查点或被杀处停下，保留 `.maintenance`，之后按 `recovery.txt` 处理。企业版手册写明这条路。
  - **`systemctl stop gpuworks` 在转换期间不起作用。** 服务在 `apply` 之前已经停了，转换在执行 `upgrade` 的会话里，不在服务单元的 cgroup 里。有人在转换期间 `systemctl start`，新二进制拿不到导入持有的运行时锁，退出，之后按 3 秒的间隔重拉，无害。
  - **中断之后的三种结果。**
    - 已转换：照常。
    - 导入中途停下：留下 `.maintenance`，按 `recovery.txt` 处理。
    - 导入之前的 SQLite 迁移中途停下：没有标记，源库已部分迁移。下一次 `install --dir` 重新计算缺的迁移，从断点接着迁移，然后导入。
- **`upgrade --check` 不变。** 它在暂存之前返回，不下载、不解开归档，所以不报告会不会转换。真正执行时，转换的检查在第 2 步，拒绝之前什么都没改。

所以，用企业版包里的二进制执行 `upgrade --archive` 会转换。留下辅助程序的问题也随之消失：拒绝发生在钩子之前。

**R3. 控制台上传不转换。**

- **在已发布的 server 上上传**（今天的开源版与企业版 SQLite 单机）。
  - 有版本类型检查的开源版，以 `SERVER_EDITION_MISMATCH` 拒绝企业版包（不变）。
  - 否则旧 server 照原样暂存、拍在线快照、换二进制、退出。之后的事由新二进制做。
  - **退回的条件。** 新二进制的 `GuardStart` 在计入启动之后、打开数据库之前判定，四项都满足时退回：
    - 有本版本的升级标记；
    - 本构建打不开 SQLite 主库；
    - 配置里的主库路径（`cfg.DBPath`，与 `store` 打开时判断的是同一个文件）上有 SQLite 库；
    - 不是集群成员。

    第二项只有企业版构建满足，所以这一段对开源构建不起作用：开源构建的 `GuardStart` 与今天相同。
  - **立即退回，不等满三次启动。**
    1. 只恢复快照里的 `master.key` 与 `server.yaml`，再写安装历史，最后写二进制。
    2. **数据库一律不碰**：主库与它的 `-wal`、`-shm` 都留在原处。退回不走 `restoreFiles`，也不调用 `discardDatabaseLog`，后者会删掉 `-wal` 与 `-shm`：
       - 旧 server 经服务管理器停止时，可能在 `TimeoutStopSec` 之后被 SIGKILL，没做检查点，已提交的事务可能还只在 `-wal` 里；
       - 这个构建从未打开过这个库，它比快照里暂存时的在线拷贝更新，恢复那份会丢掉暂存之后的写入。
    3. 安装历史写在二进制之前，记一条已回滚的失败升级。`Error` 是经构建的错误码映射（R0）的拒绝原文：码、安装目录、`install --dir`。在写历史与写二进制之间被打断时，下一次启动再退回一次，历史里可能多一条重复记录。
    4. 日志写同一条。
    5. 删掉标记，进程退出，由服务管理器启动旧版本。
  - **退回本身失败**（快照被删、写不进去）：保留标记，写日志，退出，不打开库。服务管理器拉起的下一次启动再试。
  - **旧控制台只能显示「已回滚」**，显示不了 `install --dir`：
    - 回答问询的是旧 server，`RollbackResult` 只返回阶段，接口不读历史里的 `Error`；
    - 原因与出路只在 server 日志和安装历史里；
    - 企业版手册的排错表为此加一行：控制台上传后显示「已回滚」、主库仍是 SQLite 时，执行新包的 `install --dir`。
- **在新版本上上传：不加换二进制之前的检查。**
  - 带本修订的企业版发行构建（方案 A 之后只发 `dqlite,nosqlite3` 的构建）打不开 SQLite，所以它运行时主库一定是副本库，停服步骤对它不会有事要做，换二进制之前没有可查的。
  - 两类例外：方案 A（GWKS-583）之前的企业版 SQLite 包装出的 server（普通升级包不带标签），以及企业版不带标签的开发构建（没有步骤）。它们上传新包时，都由新二进制第一次启动的退回接住：判定在新二进制里，与谁上传无关。
  - 开源构建按决策 3 不变：它照今天的版本类型检查拒绝企业版包。
  - 所以控制台路径不新增 409，核心的 `docs/reference/api.md` 不变。
- **操作者之后执行新包的 `install --dir`，不会撞上旧的回滚规则。**
  - 有停服步骤的 `install` 与 R2 第 4 步一样：在决策 2 第 4 步写记录时删掉本安装的控制台升级标记，并照 R2 第 4 步记下被取代的未确认升级。
  - 不删标记的话：转换成功之后，主库已不是 SQLite，退回条件不成立，`GuardStart` 落回老规则。次数已超过上限，它就会把 SQLite 快照与旧二进制恢复到副本库旁边。
  - **升级锁。** 注册了停服步骤的 `install` 在 `Check` 之前取升级锁 `lockUpgrade`，持有到健康检查结束，与 `upgrade`、控制台暂存、`uninstall` 相同，避免与它们交错。
  - **删标记与记「被取代」** 只在第 4 步，也就是步骤报告 `pending`、写记录的时候。没有事要做的 `install` 不动标记。
  - 两条都只在企业版里（开关 1）。开源构建的 `install` 不变。

**R4. 不转换的启动以码拒绝（取代决策 7）。**

- 没有可以转换的路径时，企业版 `serve` 遇到 SQLite 主库，仍在打开数据库处拒绝，什么都不改。这包括：
  - 开源版或已发布的企业版二进制执行的 `upgrade`：退路在它手里，60 秒后由它恢复快照；
  - 手工换二进制：没有快照，也没有人掌握退路。
- **错误。** 仍是核心 `store` 的 `*store.SQLiteConversionRequiredError`（`Database`、`InstallDir`）。企业版的错误码映射把它映射成企业版的码（例如 `DATABASE_CONVERSION_REQUIRED`），出现在 server 日志、安装历史与维护命令的输出里。
- **文案。** 先写对所有状态都成立的出路：解开这个版本的包，执行包里的 `gpuworks install --dir <安装目录>`。`upgrade --archive <包> --dir <安装目录>` 作为等价写法放在后面。最后说明源库未被改动。不写「从控制台上传」：在已发布的 server 上，那条路不转换。这个类型只在 `linux && dqlite` 后出现，开源构建不会遇到它。
- **维护命令**遇到它时同样经映射带码。[ADR 0107](0107-maintenance-commands-open-the-served-backend.md) 说维护命令的拒绝「没有码」，那是指核心不定义码；按本修订，构建可以经映射给它们加码，映射是构建自己的。
- **旧 `upgrade`** 自己只输出「升级失败并已回滚」，并指向日志文件；日志里的码就是出路。

**R5. 操作目录什么时候可以删。**

转换成功、新版本确认运行之后，操作目录里的 `original.db` 与 `backup.db`，和 `backups/` 里转换前的快照是同样的退路：退回去都会丢掉转换之后的写入。

- `ImportRuntimeSQLite` 写的 `recovery.txt` 按阶段写：
  - 激活之前：照今天的说明，不要删；
  - 激活之后：新版本确认运行之后可以删；转换前的快照在 `backups/` 里；目录大约占两份库的空间。
- 不自动删除，也不在控制台提示，手册的空间一节写明。

**R6. 回到转换之前的 SQLite 版本。**

- **退回只能用快照或冷备份。** 步骤：
  1. 停服；
  2. 把 `backups/` 里转换前的那份快照放回（旧二进制、`gpuworks.db`、`master.key`、`server.yaml`）；
  3. 把 `gpuworks.db.dqlite` 与操作目录移开；
  4. 启动。

  转换之后写入的数据不在快照里，退回后就没有了。
- **副本库上的 `upgrade` 要求目标版本的控制台升级协议 ≥2。** 控制台已经有同样的要求（[ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) 决策 5）。
  - **何时生效。** 这道门在 R0 的第一个开关之后，只在注册了停服步骤的构建里生效。开源构建的 `upgrade` 没有它：开源安装的主库从来不是副本库；即使有人手工把开源二进制放到副本库旁边，它的 `upgrade` 也与今天相同。
  - **为什么是 2。** 协议 2 从 `7ebc88b3b`（ADR 0108，2026-12-02）开始，含义是这个版本的快照与恢复带上副本库。协议 <2 的目标，`upgrade` 起不来时，自动回滚换不回副本库。
  - **它还挡住更坏的情况。** `42fdb6e73`（2026-11-21）之前的构建不拒绝副本库，会新建一个空库并通过探活，结果是「升级成功」，面对的却是一个空平台。这些构建都回答协议 <2，或不认识这个子命令。
  - **一并被挡住的另外两类**，都无害或少见：
    - `42fdb6e73` 到 `7ebc88b3b` 之间的 SQLite 构建：本来就拒绝副本库；
    - 协议 1 的、带集群运行时的旧企业版构建：本是合法的目标，单机上很少见，改用它自己的 `install`。
  - **拒绝。** 错误是 `*selfinstall.ReplicaTargetError`（`Release`、`Protocol`、`Required`），什么都没改。文案写真实的条件：
    - 目标版本的升级快照不带副本库，回滚保不住它；
    - 较早的构建还会在空库上启动。

    然后指向快照退路。
  - 协议 2 的 SQLite 构建遇到副本库会拒绝启动，回滚有 0108 的副本库快照，所以这种情况是安全的。
- **新代码挡不住三种做法**，`42fdb6e73` 之前的构建在这三种情况下都会新建空库：
  - 执行旧包自己的 `install --dir`；
  - 用旧包里的二进制执行 `upgrade --archive`：它的快照不带副本库（ADR 0108 之前，GWKS-606）；
  - 手工换回旧二进制。

  企业版手册写明只用快照退回，也写明撞上之后怎样恢复：停服，删掉新建的 `gpuworks.db`、`-wal`、`-shm`，副本库原样还在。
- **不加磁盘上的标记**去挡这些旧二进制。
  - 要挡住不认识标记的旧二进制，只能在 `gpuworks.db` 的位置放一个占位物，例如同名目录。那样，新代码里每条打开库、快照、恢复、卸载的路径都要认识它。
  - 剩下的三种做法都是误用，后果可以无损恢复。

**R7. 开源版不变；集群成员照常拒绝；构建标签。**

- **开源版。** 开源构建既不注册停服步骤，也不以副本库为服务后端，所以：
  - `upgrade` 不暂存辅助程序，不探测暂存的二进制（暂存二进制只收到今天的版本查询与 `edition`），不写记录，没有副本库的协议门；
  - 控制台上传的暂存与今天相同（版本查询、`console-upgrade-protocol`、`edition`），协议门不变；
  - `GuardStart` 没有退回分支；
  - `install` 不取升级锁，也不删控制台标记；
  - `service-stopped-steps` 是未知子命令；
  - 没有错误码映射，错误原样输出；
  - 不新增任何产品码与 HTTP 错误。
- **集群成员。** `upgrade` 照常以 `ErrClusterMember` 拒绝，控制台照常以 `cluster_member` 拒绝，R3 的退回条件也排除成员。
- **构建标签。**
  - 接缝本身（子命令的分派、`upgrade` 与 `install` 的编排、`GuardStart` 的判定、错误码映射）不带构建标签，由开关决定是否生效。
  - 转换的判定与执行仍在 `linux && dqlite` 后（决策 8）。
  - 没有嵌入文件，所以不带标签的构建与测试不需要辅助程序。

### 每条路径的结果

| 路径 | 结果 | 操作者看到什么 |
|---|---|---|
| 开源版二进制执行 `upgrade`，任何目标、任何参数 | 与今天相同（R7） | 与今天相同 |
| 其中：已安装的开源版执行 `upgrade --archive <企业版包> --allow-edition-change` | 不转换。新 server 在改动任何东西之前拒绝，60 秒后回滚，仍是 SQLite（与今天相同） | `checkEdition` 照旧提示执行已安装二进制的 `install --dir`（回滚后它是开源版，照做不会转换，这句不改）；旧 `upgrade` 显示「升级失败并已回滚」并指向日志；新 server 的日志里有企业版的码，以及「解开这个版本的包，执行包里的 `install --dir`」，这是正确的出路 |
| 用旧企业版 SQLite 包装好的单机，用已安装二进制执行 `upgrade --archive` | 同上一行 | 同上一行 |
| 企业版包里的二进制执行 `install --dir`（覆盖开源版或旧企业版 SQLite） | 转换（不变） | 拒绝时是步骤的码，服务不动；失败时服务停着，给出快照与 `recovery.txt` |
| 企业版包里的二进制执行 `upgrade --archive <包> --dir <安装目录>` | **转换**（R2） | 拒绝时是步骤的码，服务不动；失败或转换后起不来时是 `UpgradeHeldError`（企业版映射成自己的码），附步骤的码，服务停着，给出快照与「执行 `install --dir`」 |
| 企业版二进制执行 `upgrade`，目标是开源版或本修订之前的企业版 | 目标不回答 `version`，没有步骤，与今天相同 | 与今天相同 |
| 控制台上传，有版本类型检查的开源版 | 拒绝，什么都不改（不变） | 409 `SERVER_EDITION_MISMATCH` |
| 控制台上传，早于版本类型检查的开源版，或企业版 SQLite | 不转换。新的企业版二进制第一次启动就退回，数据库与 `-wal`、`-shm` 不动（R3） | 控制台显示「已回滚」，不显示原因；日志与安装历史里有码与 `install --dir`；企业版手册的排错表有这一行 |
| 控制台上传，在副本库上运行的企业版 server | 与 ADR 0108 相同，不转换（没有要转换的） | 与今天相同 |
| 在线渠道 `gpuworks upgrade` | 企业版渠道开放之前拒绝（GWKS-612，不变）；开放之后，看由哪个二进制执行，同 `--archive` 的对应行 | — |
| `--base-url` | 同 `--archive` 的对应行 | 同对应行 |
| 企业版二进制在未转换的库上执行 `migrate`、`reset-password` 或插件命令 | 拒绝，什么都不改 | 企业版的码与 `install --dir` |
| 手工换上企业版二进制，再 `systemctl restart` | 不转换，每次启动都拒绝，库没被动过；`Restart=always` 每 3 秒重启一次 | journal 里有企业版的码与 `install --dir`；执行包里的 `install --dir` 即可恢复，同样会转换 |
| 转换后，放回了转换前的备份，却没有移开副本库 | 拒绝（不变） | `DATABASE_CONVERSION_CONFLICT`（企业版的码） |
| 集群成员的数据目录 | 拒绝（不变） | — |
| 转换后，企业版二进制执行 `upgrade --archive`，目标协议 <2 | 拒绝，什么都不改（R6） | `ReplicaTargetError`，指向快照退路 |
| 转换后，企业版二进制执行 `upgrade --archive`，目标是协议 ≥2 的 SQLite 包 | 旧版本拒绝副本库，自动回滚到新版本与副本库（0108） | 「升级失败并已回滚」 |
| 转换后，从控制台上传旧 SQLite 包 | 协议 <2 时拒绝（不变）；协议 ≥2 时同上一行，由 `GuardStart` 退回 | `SERVER_UPGRADE_CONSOLE_PROTOCOL_TOO_OLD`，或「已回滚」 |
| 转换后，执行旧包的 `install`、旧包二进制的 `upgrade`，或手工换回旧二进制 | 新代码管不到。`42fdb6e73` 之后的构建拒绝启动，之前的构建新建空库（R6） | 手册写明不要这样做，以及怎样恢复 |

### 错误类型与产品码

**核心不新增产品码。** 核心只给带类型的错误，调用方用 `errors.As` 区分，与决策 8、[ADR 0107](0107-maintenance-commands-open-the-served-backend.md) 的做法相同。四个类型都只在企业版的路径上出现：

| 类型 | 字段 | 什么时候 |
|---|---|---|
| `*store.SQLiteConversionRequiredError`（已有） | `Database`、`InstallDir` | 不在可以转换的路径上遇到 SQLite 主库（R3、R4）；只在 `linux && dqlite` 后 |
| `*selfinstall.UpgradeHeldError` | `Release`、`Backup`，包着步骤的错误 | `upgrade` 执行步骤之后失败，服务停着、不自动回滚（R2） |
| `*selfinstall.StagedStepsError` | `Release`、`Detail` | 回答了 `version` 的目标回答不了 `check` 或 `apply`（R2） |
| `*selfinstall.ReplicaTargetError` | `Release`、`Protocol`、`Required` | 主库是副本库，`upgrade` 的目标协议 <2（R6） |

- **码。** 企业版的错误码映射（R0）把这四个类型映射成企业版自己的码，例如 `DATABASE_CONVERSION_REQUIRED`、`SERVER_UPGRADE_HELD`、`SERVER_UPGRADE_TARGET_CHECK_FAILED`、`SERVER_UPGRADE_TARGET_LACKS_REPLICA_SNAPSHOT`。码与 en、zh 文案写在企业版里。
- **与已有企业版码的关系。** 企业版已有的 `DATABASE_CONVERSION_*` 不重名；它们是步骤的码，核心经 `service-stopped-steps` 那一行 JSON 原样转交，不识别文字。决策 8 不变。
- **控制台路径不新增 HTTP 错误。** 核心的 `docs/reference/api.md` 不变。

### 构建与步骤的契约

开源只规定核心依赖的部分：
- 注册了停服步骤的构建，`service-stopped-steps version|check|apply` 按 R2 回答；
- 步骤的 `Check` 与 `Apply` 只能假设二进制旁边有 `upgrade` 暂存的 `gpuworks` 与 `gpuworks-dqlite`；
- 错误码映射只按类型判断（`errors.As`），不解析文本；用 `messages.WrapProductError` 包住原错误，不改变错误的类型、是否失败与退出码。
- 两个契约都在 `internal/testenv/extmodule` 里对假模块有契约测试（[ADR 0070](0070-extension-tiers-and-edition-boundary.md) 决策 11）。

企业版实现上的改动记在企业版 ADR 0039 的修订里，不写在这里。

### 文档

随实施一起改。`docs/` 只写现状，这里只列要改的地方：
- **`docs/dev/extensions.md`**（扩展开发者文档）：
  - `ServiceStoppedSteps` 现在也让 `upgrade` 询问目标版本的步骤；
  - `service-stopped-steps` 子命令与它的一行 JSON；
  - `ErrorCodes` 映射；
  - 不注册时一切不变。
- **`docs/reference/install-layout.md`「探活与备份」**：按「注册了停服步骤的构建」写，开源用户看到的行为不变：
  - 那类构建的 `upgrade` 顺序；
  - `GuardStart` 的立即退回；
  - `install` 的升级锁与标记。
- **不改** `docs/reference/api.md`、`docs/reference/cli.md` 的开源命令说明，以及 `docs/how-to/troubleshooting.md`：开源构建不出现这些错误。
- **企业版**的安装手册、CLI 参考与错误码随企业版 ADR 0039 的修订一起改。

### 测试

- **开源构建与今天逐字节相同。** 不注册停服步骤、不带映射的 `Installer` 与 server，用记录命令的假运行器（经生产包装）：
  - `upgrade --archive`（目标是开源包，或带 `gpuworks-dqlite` 的企业版包，加不加 `--allow-edition-change`）与控制台暂存：
    - 对暂存二进制只有今天的那几次调用（版本查询、`edition`，控制台加 `console-upgrade-protocol`），没有 `service-stopped-steps`；
    - 不取出辅助程序；
    - 不写记录；
    - 输出、安装历史、快照成员与今天的黄金值相同。
  - 数据目录里有副本库时，`upgrade` 没有协议门。
  - `GuardStart` 在 SQLite 上与今天相同。
  - `install` 不取升级锁。
  - `service-stopped-steps` 是未知子命令。
- **注册了停服步骤的构建（假步骤）。**
  - **探测。** 暂存二进制用假程序，按真实格式回答 `version` 与 `check`。覆盖：
    - 不回答 `version`（视为没有步骤）；
    - 回答了 `version` 之后 `check` 崩溃、没有 JSON、JSON 不完整（`StagedStepsError`，什么都没改）；
    - 回答 `{"protocol":2}`（不认识的号）、`{"protocol":"1"}`（不是整数）：`StagedStepsError`，什么都没改，`check` 不被调用；
    - `pending` 真与假；
    - 拒绝码原样转交。
  - **顺序与失败后的状态。** 断言 `upgrade` 的顺序，以及每一步失败后的服务状态、快照、记录与输出。
  - **记录刷新。** `apply` 在迁移之后失败，记录的 `data` 刷新；接着执行 `install --dir`，沿用的是原来的快照。启动或探活失败时也一样。
  - **控制台标记。** 停服前、核实地址、快照后再次检查这几处拒绝时，标记逐字节不变。标记的 `to` 等于已安装版本时，历史里多一条「被取代」的记录，带上它的 `backup`。
  - **升级锁。** 另一个进程持有升级锁时，`install` 拒绝，什么都不改。
  - **信号。**
    - `apply` 期间送 SIGINT、SIGHUP：`upgrade` 等 `apply` 返回后报告，子进程不被中断。
    - 向进程组发 SIGTERM：子进程收到的是 SIGTERM，保留 `.maintenance`。
    - 父进程被杀、管道断开之后，子进程照样做完。
    - 日志文件属服务账户。
  - **辅助程序。** 暂存时取出辅助程序，校验失败时拒绝。
  - **协议门（R6）。** 副本库上，协议 1 的目标被拒绝，什么都没改；协议 2 的目标照常。
  - **错误码映射。** 映射施加在日志、历史与输出上，不改变退出码；映射后的错误经 `errors.As` 仍能找到原类型，`codeText` 读出的是映射的码。
  - **契约测试**放在 `internal/testenv/extmodule`（[ADR 0070](0070-extension-tiers-and-edition-boundary.md) 决策 11）：假模块注册停服步骤与错误码映射，断言子命令的三种回答、协议号比较与映射的包装；不注册时与社区版逐字节相同。
- **以副本库为服务后端的构建：`GuardStart` 的退回。**
  - **数据库不碰。** 数据目录里先放一个含未检查点事务的非空 `-wal`（写入后不做检查点、直接结束写入进程）。退回之后，`gpuworks.db`、`-wal`、`-shm` 三个文件逐字节不变。
  - **顺序。** 历史写在二进制之前；在两者之间注入崩溃，再次启动再退回一次，结果相同。
  - **历史条目。** `Error` 带码与安装目录，旧版本的 `ConfirmedRollback` 识别它。
  - **退回失败。** 标记保留，库不被打开。
  - **主库路径。** 主库路径不在数据目录下（`cfg.DBPath`）时同样判定。
  - **不退回的情况。** 集群成员、主库路径上没有 SQLite 库。
  - **之后的 `install`。** 标记已超过次数时执行 `install --dir`，转换成功后的启动不恢复快照。
- **带标签、真实辅助程序、`GPUWORKS_TEST_STRICT=1`。** `recovery.txt` 激活后的内容。
- **真机或 L4，在 systemd 上，结果写进 PR。**
  - 从旧企业版 SQLite 包经控制台上传新包：退回，日志与历史里有码。
  - 已安装的开源版二进制执行 `upgrade --archive <企业版包> --allow-edition-change`：与今天相同。
  - 企业版包的 `upgrade --archive`，用一个转换超过 60 秒的大库；转换中途断开 SSH，转换照样做完。
  - 转换后退回到上一个 SQLite 企业版包。

### 取舍

- **新行为放在企业版注册的接缝之后 vs 核心对所有构建生效。**
  - 上一稿让带这套核心的开源版也能经 `upgrade` 或控制台换成企业版。为此：
    - 核心要升控制台升级协议，每次升级都探测暂存的二进制；
    - 核心要新增四个产品码，以及控制台上传的 409。
  - 产品负责人要求开源版的 `upgrade` 不受影响，所以这些都移到开关之后。
  - 开源版换企业版用企业版包的 `install --dir`（企业版 ADR 0039 决策 3），或企业版包里的二进制执行 `upgrade`。
- **企业版才回答的 `version` vs 升控制台升级协议。** 升协议会让开源构建也回答一个新的版本号，控制台的两道门也要一起推理。`version` 只存在于注册了步骤的构建里，开源构建什么都不用变。
- **构建的错误码映射 vs 核心定义码。** 这四个错误都只出现在企业版的路径上（企业版二进制的编排，或 `linux && dqlite` 后的代码）。核心定义它们的码，就是开源版携带自己永远不会返回的码与文案。映射让码归构建，核心只给类型，与决策 8 一致。
- **控制台在换二进制之前检查 vs 不检查。** 运行中的企业版 server 都在副本库上，没有可查的；开源 server 按负责人的决定不变。这项检查在所有构建上都没有要处理的情况，所以不做。
- **已发布的二进制驱动的升级：拒绝 vs 在新版本里转换。**
  - 在旧 `upgrade` 的 60 秒里转换，或在控制台上传后新版本第一次启动时转换，都试图覆盖这些路径。后者在本修订的早期稿里写过，它需要：
    - 刷新控制台快照；
    - 给 `GuardStart` 一张按文件判定的表，和一个只能手工解除的「停住」状态；
    - 企业版 server 嵌入辅助程序。
  - 产品负责人决定这些路径不必转换。拒绝是确定的：什么都没动，码指明出路。
- **控制台：第一次启动就退回 vs 等满三次启动。** 本构建打不开 SQLite，数据库从未被打开，等满三次启动只是多 12 秒、多三条同样的日志。立即退回、不恢复数据库，暂存之后的写入也不会丢。
- **询问暂存的二进制 vs 只用执行 `upgrade` 那个二进制自己的步骤。** 执行者与目标可能不同。例如用新企业版包的二进制装开源包，它自己的步骤会转换一个目标打不开的库。代价是一个隐藏子命令和一行 JSON。
- **暂存时取出辅助程序 vs 嵌入 server。** `upgrade` 手里就有归档，取出它只要几行代码。嵌入则要让每次带标签的编译都先拿到辅助程序，还要按架构嵌入，并多出约 8 MiB。
- **`apply` 期间不响应终端中断 vs 随取消中止。** 随 Ctrl-C 或终端断开中止，会把一次本可以做完的转换变成要按 `recovery.txt` 手工处理的半途状态。代价是 Ctrl-C 要等转换做完。确实要中止时，向进程组发 SIGTERM，结果与随取消中止相同。
- **不加磁盘标记**：理由见 R6。

### 后果

- **开源构建的命令行与 server 不变。** 唯一的差别在代码里：接缝在，但没有注册。
- **停服时长。** 企业版命令行升级需要转换时，服务停着的时间包括快照与转换，长短取决于库的大小。
- **空间。** 转换时同时存在三样东西：快照、操作目录（`backup.db` 与 `original.db`）、副本库（最多两份）。`Check` 与快照检查各自核对。
- **已发布的二进制的 `upgrade` 与控制台上传，仍会失败并回滚。** 在已发布的 server 上，控制台显示不了原因。发布说明写「解开新包，用包里的二进制执行 `install --dir`（或 `upgrade --archive`）」，不写「执行 `gpuworks upgrade` 即切换」，也不写「从控制台上传即切换」。
- **未完成安装的记录**在企业版里由 `install` 与 `upgrade` 两处写，删除它的时刻不变。两者都在写记录时删掉本安装的控制台升级标记；取代一次没确认的控制台升级时，留下一条带 `backup` 的历史。

### 实施状态

核心部分已实施（GWKS-693）：
- R0：`cli.Options.ErrorCodes`，经它输出 `serve`、`install`、`upgrade`、维护命令与追加子命令的失败日志、安装历史的 `Error`（`selfinstall.Installer.WithErrorCodes`、`selfinstall.StartPolicy.ErrorCodes`）与 `service-stopped-steps` 的拒绝。
- R2：`service-stopped-steps version|check|apply` 的分派与一行 JSON（`selfinstall.StepsAnswer`，只在注册了停服步骤的构建里），`upgrade` 的探测、辅助程序的暂存与校验、快照后再检查、记录、`apply` 的进程组与信号、`UpgradeHeldError`、`StagedStepsError`；`install` 的 `Apply` 同样忽略终端信号。另加三处本节没写的防护：快照写完后回读核对（能完整解开，含二进制与 `master.key`，`gpuworks.db` 与盘上同样大小）；暂存二进制的回答限时、只留输出末尾 1 MiB；经 sudo 的步骤命令用 `sudo -n`，停服前先核对。
- R3：`selfinstall.GuardStartFor` 的立即退回（`StartPolicy.RefuseSQLite`，只由服务后端是副本库的构建给出），`install` 与 `upgrade` 写记录时删掉控制台升级标记并记「被取代」，`install` 的升级锁。
- R4 的文案，R5 的 `recovery.txt`，R6 的 `ReplicaTargetError`。
- R7：开源构建的 `upgrade` 与控制台暂存由 `testdata/community/*.golden`（接缝之前的代码录下的命令、输出、历史与快照成员）守住。

企业版部分（注册转换步骤与错误码映射、码与 en/zh 文案、手册）见企业版 ADR 0039 的修订。真机与 L4 的验证（「测试」最后一组）未做。
