# English

## Server-to-Dev Partial Sync (`gophant devsync`)

`gophant devsync` synchronizes databases, schemas and size-capped recent data from a source server (such as `s3`, PostgreSQL 18) to a developer machine with limited disk space. Unlike the migration stages (`snapshot`, `sync`, `cutover`), it uses **no replication slot and no publication** and treats the source server as strictly read-only. Code: [internal/devsync](../internal/devsync) and [internal/cli/devsync.go](../internal/cli/devsync.go).

### How it works

1. **Cluster-wide pre-flight & plan (no writes yet).**
   - Checks source/target versions and `pg_dump` / `pg_restore` usability.
   - Discovers databases when `databases.auto: true` (reusing `multidb`) or uses the single configured database.
   - Excludes `gophant_meta` and `target.meta_schema` automatically on source so an active `s1 -> s3` migration's metadata is never touched or copied.
   - Warns if source `gophant_meta.sync_state` is currently in stage `SNAPSHOT` (indexes on `s3` may still be incomplete).
   - Estimates table size with `pg_class.reltuples`:
     - `< devsync.max_rows` (default `1,000,000`): **full** sync.
     - `>= devsync.max_rows`: **recent** sync (keeps only the latest `max_rows` rows).
   - For every large (`recent`) table, resolves the order column in priority order:
     1. Explicit rule in `devsync.tables` (`"database.schema.table"` takes precedence over `"schema.table"`).
     2. First matching column from `devsync.order_columns` (default `["update_time", "updated_at", "refresh_at", "create_time", "created_at"]`).
     3. Optional single-column integer/bigint identity or serial primary key when `devsync.fallback_identity_pk: true`.
   - Verifies the column has a default B-tree ordering and (when `devsync.require_order_index: true` and `allow_unindexed` is not set) has a valid, non-partial leading B-tree index on source.
   - Prints the complete plan. If any large table fails validation (or any extension is missing on target), every offending table across all databases is listed at once with suggested `devsync.tables` YAML snippets and `devsync` exits with code 1 without modifying target.

2. **Initial sync on a fresh target database.**
   - Creates the target database when missing and `databases.create_target: true` (omitting `OWNER` when `devsync.no_owner: true`).
   - Dumps the schema (`pg_dump --schema-only --format=custom --no-owner --no-privileges --exclude-schema=gophant_meta`).
   - Restores `pre-data`, streams all tables concurrently (`devsync.workers`) with binary `COPY` (automatic text fallback for non-portable types; small tables in full, large tables `ORDER BY <order_col> DESC LIMIT <max_rows>`), restores `post-data`, records table state and source watermarks in `<target.meta_schema>.devsync_tables`, and synchronizes sequences.
   - A table copied in full into a new, rebuilt or empty never-synced target table is copied in chunks of `devsync.chunk_mb` megabytes, so an interrupted run can be resumed (see [Resuming an interrupted run](#resuming-an-interrupted-run)).

3. **Subsequent syncs on an existing target database (incremental + DDL diff).**
   - **Dropped tables**: when `devsync.drop_removed_tables: true`, tables recorded in `devsync_tables` that no longer exist on source are dropped on target (`DROP TABLE ... CASCADE`). Local developer-created tables not recorded in `devsync_tables` are never dropped.
   - **Structural DDL changes**: columns (names, order, types, nullability, defaults, generated, identity, collation), persistence, partitioning, or constraints (PK, UNIQUE, CHECK, EXCLUSION) are compared via PostgreSQL catalogs. Any changed table is rebuilt (`DROP TABLE ... CASCADE`, restore table `pre-data`, copy data, restore `post-data` and any dependent views).
   - **Index / trigger-only changes**: non-constraint indexes and triggers that changed on an otherwise unchanged table are dropped and recreated in place without re-copying the table's rows.
   - **Non-table objects**: missing schemas/extensions/types/views/matviews/routines are restored from the schema dump; new enum values are added with `ALTER TYPE ... ADD VALUE IF NOT EXISTS`; views, materialized views and functions/procedures whose definitions changed are refreshed.
   - **Small tables (`< max_rows`)**: refreshed cleanly in one atomic transaction (`TRUNCATE ONLY` + streaming `COPY`), overwriting any local developer edits with zero table bloat.
   - **Large tables (`>= max_rows`)**:
     - When structure is unchanged, PK exists, `order_column` is unchanged, a source watermark is recorded and `--full` is not set: probes source for `newWatermark` and counts rows with `order_column >= oldWatermark` (capped at `max_rows + 1`).
     - If backlog `>= max_rows` (or target estimated rows `> 2 * max_rows`), automatically falls back to transactional `TRUNCATE ONLY` + `COPY` latest `max_rows` to avoid giant merges and reclaim disk space.
     - Otherwise, streams the delta into a transaction-scoped `TEMP` staging table, merges via `INSERT ... ON CONFLICT (<pk>) DO UPDATE` (using `OVERRIDING SYSTEM VALUE` for `GENERATED ALWAYS AS IDENTITY` and `DO NOTHING` when all copyable columns are PK), prunes rows older than the `max_rows`-th newest row (breaking timestamp ties deterministically by PK), updates `devsync_tables` in the same transaction, and runs non-blocking `VACUUM` so dead tuple space is reused.
   - **Sequences**: synchronized after data sync when `devsync.sync_sequences: true`.

### Resuming an interrupted run

A run that stops part-way (the process is killed, the computer sleeps, the network or a server goes away) is continued by running the same command again. Nothing has to be cleaned up first.

- **What is resumable.** A table that is copied in full (every table below `devsync.max_rows`, and every table with `full: true`) into a new or rebuilt target table, or into an existing target table that is empty and has no record in `devsync_tables`. Such an empty table is typically one that an interrupted run of an older version created but did not fill; the plan lists it as `truncate+copy` with the reason "the target table is empty and was never synced". (A target table that lacks a primary key or another constraint of the source table is rebuilt anyway, and therefore also copied in chunks.) The copy is split into chunks of `devsync.chunk_mb` megabytes of the source table (default 256) by physical position: `ctid` ranges read with a TID range scan, so the source table is read exactly once and a table without a primary key resumes as well. The size-capped copy of a large table (`ORDER BY ... LIMIT max_rows`) and the refresh of a table that already holds data (`TRUNCATE` + `COPY`) stay in one transaction: an interrupted refresh leaves the old rows in place and is repeated as a whole.
- **Progress.** Every chunk commits on target together with its row in `<target.meta_schema>.devsync_progress` (source block reached, rows copied), so the progress always describes exactly the rows the target table holds. An interrupted run loses at most the chunk in flight. A whole-database run registers all its chunked tables before the first row moves, so tables it never reached are also continued instead of being dropped and created again.
- **What the next run does.** The plan shows `resume` (continue at the first block not copied yet) or `finish` (all rows are there, only indexes and constraints are missing; no row is copied again) for such tables. Indexes, constraints and triggers are created once all rows are in, and then the progress rows are removed. An automatic retry after a lost connection inside the same run continues the same way, and every chunk committed before the failure gives the table its retries back.
- **One snapshot per run.** All chunks of one run are read in one `REPEATABLE READ READ ONLY` transaction, as before. Rows copied by different runs come from different snapshots. A row updated on source between two runs can therefore be on target twice (the old version copied by the first run, the new version by a later one). Before the copy of a resumed table is marked complete, every primary key that occurs more than once is removed and its current row is copied again from source. This check reads the whole target table once (a few minutes for a table of about 100 million rows) and runs only for tables whose copy was actually resumed.
- **When a table starts over.** The copy of a table starts again from its first block when the source structure differs from the one the copy began with, the target table was dropped and created again (another OID), the target table no longer holds the rows already copied, or the source table was rewritten in between (`VACUUM FULL`, `CLUSTER`, `TRUNCATE`: new file node, new row positions). `--full` gives up all progress and copies the selected tables again from the start.
- **Two runs at once.** Each chunk only commits if the progress row is still where the run found it. A second `devsync` copying the same table stops with "the copy progress was changed by another devsync run" and leaves no rows behind.
- **Sessions of a killed run.** Every devsync session asks the server for TCP keepalive (`tcp_keepalives_idle = 60`, `tcp_keepalives_interval = 10`). When gophant is killed or its computer sleeps or loses the network, the server ends the orphaned session, and releases its locks and its source snapshot, within about three minutes instead of the operating system default of two hours. A new run started before then waits for those locks.
- `devsync.chunk_mb: 0` copies a new table in one transaction again (no resume inside the table); a copy that is already in progress is then finished in one go.

### Progress log (since v0.1.9)

The schema dump and the pre-data and post-data imports log a line every minute: what is done, what is running, and what the sessions of `pg_restore` are doing on the target (building an index and how far, or waiting for a lock). See [snapshot.md](snapshot.md), "Progress of the schema dump and the imports".

### Coexistence with an active `s1 -> s3` migration

- All source connections set `default_transaction_read_only = on` and use `application_name = gophant-devsync`.
- Every table read uses its own short `REPEATABLE READ READ ONLY` transaction on source, immediately releasing its `ACCESS SHARE` lock when that table finishes. Normal `INSERT`/`UPDATE`/`DELETE` replay on `s3` is never blocked by reads; only a `TRUNCATE` replayed on the exact same table waits briefly for that table's `COPY`.
- Keep `databases.parallel: 1` and `devsync.workers: 2` (the defaults), avoid running during `s1 -> s3`'s initial `SNAPSHOT` stage, and optionally set `devsync.source_statement_timeout` to bound source queries.

### Commands

```text
gophant devsync -c devsync.yaml                     # sync single DB or all discovered DBs
gophant devsync -c devsync.yaml -d appdb            # limit to selected DB(s) (databases.auto: true)
gophant devsync -c devsync.yaml --dry-run           # validate & print plan without modifying target
gophant devsync -c devsync.yaml --full              # force full reload (ignore incremental watermarks and resume progress)
gophant devsync -c devsync.yaml --table public.foo  # sync only specific schema.table(s), repeatable
```

See [configs/devsync.example.yaml](../configs/devsync.example.yaml) for the complete annotated configuration template.

### Configuration reference

| Key | Default | Meaning |
|---|---|---|
| `devsync.max_rows` | `1000000` | Estimated row threshold (`pg_class.reltuples`) and retention row limit for large tables. |
| `devsync.order_columns` | `["update_time", "updated_at", "refresh_at", "create_time", "created_at"]` | Candidate column names matched in order when no per-table rule is configured. |
| `devsync.fallback_identity_pk` | `false` | Fall back to a single-column integer/bigint identity or serial PK when no candidate column matches. |
| `devsync.require_order_index` | `true` | Require a valid non-partial leading B-tree index on the chosen order column unless overridden per table. |
| `devsync.tables` | `{}` | Per-table overrides keyed by `"database.schema.table"` or `"schema.table"` (`order_column`, `allow_unindexed`, `max_rows`, `full`). |
| `devsync.workers` | `2` | Concurrent table workers per database. |
| `devsync.no_owner` | `true` | Pass `--no-owner` to `pg_dump`/`pg_restore` and omit `OWNER` on `CREATE DATABASE`. |
| `devsync.no_privileges` | `true` | Pass `--no-privileges` to `pg_dump`/`pg_restore`. |
| `devsync.sync_sequences` | `true` | Synchronize sequences from source after data sync. |
| `devsync.sequence_offset` | `100` | Safety offset added to source sequence values. |
| `devsync.drop_removed_tables` | `true` | Drop target tables previously tracked by `devsync` that no longer exist on source. |
| `devsync.vacuum_after_prune` | `true` | Run non-blocking `VACUUM` after pruning old rows of a large table. |
| `devsync.source_statement_timeout` | `"0"` | Optional `statement_timeout` on source read connections (`"0"` disables it). |
| `devsync.chunk_mb` | `256` | Megabytes of source table data copied and committed at a time when a table is copied in full into a new or rebuilt target table, or into an empty target table without a `devsync_tables` record; an interrupted run resumes after the last committed chunk. `0` copies such a table in one transaction. |

### Known limitations

- Large-table incremental sync is based on `order_column >= watermark`: physical `DELETE`s on source and local developer edits to older rows that were not updated on source are not detected until `--full` is run.
- Foreign keys pointing from an unpruned table to pruned older rows of a large table are not relaxed automatically (recreate or omit them if foreign keys are introduced on capped tables).
- Cross-table consistency on source is per-table (no global exported snapshot, intentionally avoiding a replication slot on source).
- A resumed table combines the snapshots of several runs. Rows changed on source while the run was interrupted are handled as follows: an updated row that ended up twice is replaced by its current version (see above), but a row deleted on source from the part that was already copied stays on target, a row updated on source whose new version stays in that part keeps its old values on target, and a row inserted into, or moved by an update into, that part is missing. The tables of a typical insert-mostly database are hardly affected; a later refresh run copies such a table exactly.

---

# 中文

## 服务器到开发机同步（`gophant devsync`）

`gophant devsync` 将源服务器（如 `s3`，PostgreSQL 18）的数据库、表结构和限流后的最新数据同步到硬盘空间有限的开发机。与迁移阶段（`snapshot`、`sync`、`cutover`）不同，它**不建复制槽、不建 publication**，对源服务器严格只读。代码位于 [internal/devsync](../internal/devsync) 和 [internal/cli/devsync.go](../internal/cli/devsync.go)。

### 工作方式

1. **全库预检与计划（写入前执行）。**
   - 检查源库/目标库 PostgreSQL 版本及 `pg_dump` / `pg_restore` 可用性。
   - `databases.auto: true` 时自动发现源库（复用 `multidb`），否则同步配置中的单个数据库。
   - 自动排除源库上的 `gophant_meta` 和 `target.meta_schema`，不会触碰或拷贝正在运行的 `s1 -> s3` 迁移元数据。
   - 只读检查源库 `gophant_meta.sync_state`，若发现其正处于 `SNAPSHOT` 阶段会发出警告（此时 `s3` 上索引可能尚未建完）。
   - 使用 `pg_class.reltuples` 估算表行数：
     - `< devsync.max_rows`（默认 `1,000,000`）：**全量**同步（`full`）。
     - `>= devsync.max_rows`：**最近数据**同步（`recent`，只保留最新 `max_rows` 行）。
   - 对每张大表按优先级解析排序列：
     1. `devsync.tables` 显式配置（`"database.schema.table"` 优先于 `"schema.table"`）。
     2. 按顺序匹配 `devsync.order_columns`（默认 `["update_time", "updated_at", "refresh_at", "create_time", "created_at"]`）。
     3. 当 `devsync.fallback_identity_pk: true` 时，回退匹配单列整数/bigint 自增或 identity 主键。
   - 校验该列具备默认 B-tree 排序能力，且在 `devsync.require_order_index: true`（未设置 `allow_unindexed`）时在源库有有效的非部分前导 B-tree 索引。
   - 打印完整执行计划。只要任意库存在未通过校验的大表（或目标库缺少扩展），会一次性列出所有问题表及可直接参考的 `devsync.tables` YAML 片段，并以退出码 1 终止，**不改动开发机**。

2. **开发机空库 / 新建库的首次同步。**
   - 目标库不存在且 `databases.create_target: true` 时自动建库（`devsync.no_owner: true` 时不指定 `OWNER`）。
   - 导出表结构（`pg_dump --schema-only --format=custom --no-owner --no-privileges --exclude-schema=gophant_meta`）。
   - 恢复 `pre-data`，按 `devsync.workers` 并发流式二进制 `COPY`（不可移植类型自动回退文本；小表全量，大表 `ORDER BY <order_col> DESC LIMIT <max_rows>`），再恢复 `post-data`，在开发机的 `<target.meta_schema>.devsync_tables` 记录每张表状态与源库水位线，最后同步序列。
   - 全量拷入新建、重建或为空且从未同步过的目标表时，按 `devsync.chunk_mb` MB 分段拷贝，运行中断后可以续传（见[中断后续传](#中断后续传)）。

3. **开发机已有库的后续同步（增量刷新 + DDL Diff）。**
   - **源库已删的表**：`devsync.drop_removed_tables: true` 时，自动删除开发机上 `devsync_tables` 已记录但源库已不存在的表（`DROP TABLE ... CASCADE`）。开发者自己在开发机新建、未登记在 `devsync_tables` 中的本地表绝不会被删。
   - **表结构变更**：通过系统目录对比列定义（列名、顺序、类型、非空、默认值、生成列、自增列、排序规则）、持久化属性、分区定义和约束（PK、UNIQUE、CHECK、EXCLUSION）。发生结构变更的表直接重建（`DROP TABLE ... CASCADE`、恢复 `pre-data`、重新拉取数据、恢复 `post-data` 及级联受影响的视图）。
   - **仅索引 / 触发器变更**：表结构未变、仅非约束索引或触发器有变化时，就地删除并重建差异索引/触发器，无需重拉数据。
   - **非表对象**：自动补齐缺失的 schema/扩展/自定义类型/视图/物化视图/函数；对已有枚举类型的新增枚举值执行 `ALTER TYPE ... ADD VALUE IF NOT EXISTS`；刷新定义变更的视图、物化视图和函数/存储过程。
   - **小表（`< max_rows`）**：单事务内 `TRUNCATE ONLY` + 流式 `COPY` 全量刷新，干净覆盖本地调试修改且无表膨胀。
   - **大表（`>= max_rows`）**：
     - 结构未变、有主键、排序列未变、已有水位线且未传 `--full` 时：先在源库探测 `newWatermark` 并统计 `order_column >= oldWatermark` 的增量行数（上限 `max_rows + 1`）。
     - 若增量 `>= max_rows`（落后过多）或开发机表估算行数 `> 2 * max_rows`，自动回退为单事务 `TRUNCATE ONLY` + `COPY` 最新 `max_rows` 行以回收空间并避免超大合并。
     - 否则流式 `COPY` 增量到事务级 `TEMP` 暂存表，通过 `INSERT ... ON CONFLICT (<pk>) DO UPDATE` 合并（对 `GENERATED ALWAYS AS IDENTITY` 自动加 `OVERRIDING SYSTEM VALUE`，全列为主键时使用 `DO NOTHING`），按 `(order_column DESC, pk DESC)` 截断删除超出 `max_rows` 的更早数据，同事务更新 `devsync_tables`，提交后执行非阻塞 `VACUUM` 复用磁盘空间。
   - **序列同步**：`devsync.sync_sequences: true` 时在数据同步后自动同步所有序列。

### 中断后续传

运行中途停止（进程被杀、电脑休眠、网络或服务器断开）后，再执行同一条命令即可接着做，不需要先清理任何东西。

- **哪些能续传。** 全量拷贝的表（所有低于 `devsync.max_rows` 的表，以及配置了 `full: true` 的表），拷入新建或重建的目标表，或拷入已存在、为空且在 `devsync_tables` 中没有记录的目标表。这种空表通常是旧版本中断的运行建好了但没来得及拷数据的表；计划里显示为 `truncate+copy`，原因是 "the target table is empty and was never synced"。（目标表缺少源表的主键或其他约束时，本来就会重建，所以也是分段拷贝。）拷贝按物理位置分段，每段是源表的 `devsync.chunk_mb` MB 数据（默认 256）：用 TID range scan 读取 `ctid` 范围，所以源表只读一遍，没有主键的表也能续传。大表限流拷贝（`ORDER BY ... LIMIT max_rows`）和已有数据的表的刷新（`TRUNCATE` + `COPY`）仍在一个事务里：刷新中断时旧数据保持原样，下次整表重做。
- **进度。** 每一段在开发机上和它在 `<target.meta_schema>.devsync_progress` 中的进度行（拷到的源表块号、已拷行数）在同一个事务里提交，所以进度总是准确对应目标表里的行。中断最多丢掉正在拷的那一段。整库运行会在拷第一行之前登记所有分段拷贝的表，所以还没轮到的表下次也是接着做，而不是先删表再重建。
- **下次运行做什么。** 计划里这类表显示为 `resume`（从第一个未拷的块继续）或 `finish`（行已全部拷完，只差索引和约束，不再拷任何行）。所有行拷完后建索引、约束和触发器，然后删除进度行。同一次运行中断线后的自动重试也按同样方式继续；失败前已提交过分段的表，重试次数重新计算。
- **每次运行一个快照。** 同一次运行的所有分段仍在一个 `REPEATABLE READ READ ONLY` 事务里读取，和以前一样。不同次运行拷的行来自不同的快照。两次运行之间源库更新过的行可能在开发机上出现两次（第一次运行拷了旧版本，后一次运行拷了新版本）。续传过的表在标记为完成之前，会删除所有重复出现的主键，再从源库重拷这些主键的当前行。这个检查会把目标表完整读一遍（约 1 亿行的表需要几分钟），只对确实续传过的表执行。
- **何时整表重来。** 以下情况该表从第一个块重新拷：源表结构和开始拷贝时不同；目标表被删除后重建过（OID 不同）；目标表里已经没有之前拷过的行；源表在中间被重写过（`VACUUM FULL`、`CLUSTER`、`TRUNCATE`：文件号变了，行的位置也变了）。`--full` 放弃所有进度，所选的表全部从头拷。
- **两个运行同时进行。** 每一段只有在进度行仍停在本次运行读到的位置时才会提交。第二个拷同一张表的 `devsync` 会报 "the copy progress was changed by another devsync run" 并停止，不会留下多余的行。
- **被杀掉的运行留下的会话。** 每个 devsync 会话都要求服务器做 TCP keepalive（`tcp_keepalives_idle = 60`、`tcp_keepalives_interval = 10`）。gophant 被杀、电脑休眠或断网后，服务器会在约三分钟内结束这个孤立会话，释放它的锁和源库快照，而不是等到操作系统默认的两小时。在此之前启动的新运行会等待这些锁释放。
- `devsync.chunk_mb: 0` 表示新表重新整表一个事务拷贝（表内不能续传）；已经在进行中的拷贝则一次拷完剩下的部分。

### 进度日志（从 v0.1.9 起）

表结构导出以及 pre-data、post-data 导入每分钟记录一行：已完成多少、正在做什么，以及 `pg_restore` 的会话在目标库上正在做什么（在建索引及进度，或在等锁）。见 [snapshot.md](snapshot.md) 中"表结构导出与导入的进度"一节。

### 与正在运行的 `s1 -> s3` 同步共存

- 所有源库连接都会强制设置 `default_transaction_read_only = on` 并标记 `application_name = gophant-devsync`。
- 每张表读取使用独立的 `REPEATABLE READ READ ONLY` 短事务，单表读完立刻释放 `ACCESS SHARE` 锁。`s3` 上正常的 `INSERT`/`UPDATE`/`DELETE` 回放不会被读阻塞；只有当 `s1 -> s3` 回放同一张表的 `TRUNCATE` 时才会短暂等待该表 `COPY` 结束。
- 建议保持默认保守并发（`databases.parallel: 1`、`devsync.workers: 2`），避开 `s1 -> s3` 的初始 `SNAPSHOT` 阶段，必要时可配置 `devsync.source_statement_timeout` 限制源库单条查询时长。

### 常用命令

命令与英文版相同，见上方代码块。完整带注释的配置模板见 [configs/devsync.example.yaml](../configs/devsync.example.yaml)。

### 配置参考

| 配置项 | 默认值 | 含义 |
|---|---|---|
| `devsync.max_rows` | `1000000` | 大表估算行数阈值（`pg_class.reltuples`）及大表保留的最新行数上限。 |
| `devsync.order_columns` | `["update_time", "updated_at", "refresh_at", "create_time", "created_at"]` | 未按表显式指定时按顺序匹配的候选排序列名。 |
| `devsync.fallback_identity_pk` | `false` | 候选列名均未命中时，是否回退匹配单列整数/bigint 自增或 identity 主键。 |
| `devsync.require_order_index` | `true` | 是否要求大表排序列在源库有有效的非部分前导 B-tree 索引（除非按表允许）。 |
| `devsync.tables` | `{}` | 按表覆盖规则，键为 `"database.schema.table"` 或 `"schema.table"`（支持 `order_column`、`allow_unindexed`、`max_rows`、`full`）。 |
| `devsync.workers` | `2` | 单库内并发同步表的 worker 数量。 |
| `devsync.no_owner` | `true` | 向 `pg_dump`/`pg_restore` 传 `--no-owner`，建库时省略 `OWNER`。 |
| `devsync.no_privileges` | `true` | 向 `pg_dump`/`pg_restore` 传 `--no-privileges`。 |
| `devsync.sync_sequences` | `true` | 数据同步后自动同步序列。 |
| `devsync.sequence_offset` | `100` | 序列同步的安全偏移量。 |
| `devsync.drop_removed_tables` | `true` | 自动删除开发机上曾由 `devsync` 同步但源库已删的表。 |
| `devsync.vacuum_after_prune` | `true` | 大表删除旧数据后执行非阻塞 `VACUUM` 复用空间。 |
| `devsync.source_statement_timeout` | `"0"` | 源库只读连接的可选 `statement_timeout`（`"0"` 表示不限制）。 |
| `devsync.chunk_mb` | `256` | 全量拷入新建或重建的目标表，或拷入为空且在 `devsync_tables` 中没有记录的目标表时，每次拷贝并提交的源表数据量（MB）；运行中断后从最后提交的一段之后续传。`0` 表示整表一个事务。 |

### 已知限制

- 大表增量同步基于 `order_column >= 水位线`：源库对大表历史行的物理 `DELETE`，以及开发机本地修改过但源库未更新的旧行，在普通增量同步中不会覆盖，如需完全对齐请使用 `--full`。
- 若未来引入外键且未裁剪表引用了大表被裁掉的更早行，需自行处理或放宽外键校验。
- 源库读取按单表事务一致（不建复制槽、不开跨表全局快照，以确保对源库零侵入）。
- 续传过的表由多次运行的快照拼成。运行中断期间源库改动的行这样处理：更新后出现两次的行会被替换成当前版本（见上文）；但源库在已拷部分删除的行仍留在开发机上，更新后新版本仍在已拷部分的行在开发机上保持旧值，插入到已拷部分或因更新被移到已拷部分的行会缺失。以插入为主的数据库基本不受影响；之后的一次刷新运行会把这类表拷得完全一致。
