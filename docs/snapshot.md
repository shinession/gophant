# English

## Snapshot

`gophant snapshot` runs stages 1b and 2: it imports the table definitions, creates the replication slot with an exported snapshot, copies every table in parallel and imports indexes and constraints. Code: [internal/snapshot](../internal/snapshot) and [internal/schema](../internal/schema).

### Flow

1. Read the migration state from s3 and decide: fresh start, `--restart`, or continue a finished copy whose post-data import failed. An unfinished or finished snapshot without `--restart` is refused.
2. Run the precheck; any FAIL stops here. The multi-database mode ([multi_database.md](multi_database.md)) has already checked all databases together and starts the stage with `Options.SkipPrecheck`, so this step is left out for them.
3. Create the meta schema and the state row; read the plan from s1 (tables, columns, column types).
4. `pg_dump --schema-only --format=custom` into a temporary archive, then `pg_restore --section=pre-data` in one transaction. A `CREATE SCHEMA` of a schema that s3 already has is removed from the restore list (the archive of `--schema=public` contains `CREATE SCHEMA public`). Skipped with `snapshot.skip_ddl`.
5. Register every table in `table_progress` as `PENDING`.
6. Create the slot: `CREATE_REPLICATION_SLOT <slot> LOGICAL pgoutput EXPORT_SNAPSHOT` on a fresh replication connection. The result is `consistent_lsn` and the snapshot name; both are stored (stage `SNAPSHOT`). The command can wait for running transactions to finish and logs that every 30 seconds.
7. The workers copy the tables, largest first. For each table: on s1 `BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY; SET TRANSACTION SNAPSHOT '<name>'`, on s3 `BEGIN` with `session_replication_role = replica`, then `COPY ... TO STDOUT` is piped through `io.Pipe` into `COPY ... FROM STDIN`, without touching the disk. The s3 transaction commits only when the whole table arrived. Generated columns are left out of the column list.
8. When all tables are `DONE`, the slot connection is closed (the snapshot is released) and `pg_restore --section=post-data` runs with `snapshot.workers` jobs.
9. The stage becomes `CDC_STREAM`.

### The exported snapshot

* The snapshot is the state of s1 at `consistent_lsn`. Rows copied under it plus the WAL stream from `consistent_lsn` reproduce s1 without gap or overlap.
* It lives only while the replication connection that created it stays open **and idle**. Any command sent on it ends the snapshot. The connection is therefore kept untouched until the copy is over, and every table, and every retry of a table, imports the same snapshot name.
* Consequence: the snapshot does not survive the process. A crash or a failed table cannot be repaired table by table. `snapshot --restart` starts over.
* A long transaction on s1 holds back `VACUUM` for the whole copy, as for any consistent copy.

### Choices that matter

* **Copy unit.** Every ordinary table is copied, including each leaf partition, directly into the partition of the same name; a partitioned parent has no rows and is skipped. Tables owned by an extension are skipped (`CREATE EXTENSION` creates their rows on s3).
* **Binary or text.** `FORMAT BINARY` is used unless a column type is not portable between two databases: an array of a user-defined type and a composite type with user-defined fields carry type OIDs that differ between s1 and s3, and a type may have no binary I/O. Such tables use `FORMAT TEXT`. Plain enums are fine in binary.
* **Retries.** A table is tried three times for transient errors (connection loss, deadlock, shutdown). A retry truncates the table first: the previous attempt may have committed although the client saw an error, and without primary keys on s3 yet a second load would duplicate the rows silently.
* **Failure.** The first failure cancels the other workers. The failed table is `FAILED` with the error in `table_progress`, the others that were running go back to `PENDING`.
* **Progress.** The row counter of a running table is read from `pg_stat_progress_copy` of the s3 backend every 2 seconds, so `gophant status` shows it without any cost on the data path.

### Progress of the schema dump and the imports (since v0.1.9)

`pg_dump` and `pg_restore` can run for a long time without writing anything: the post-data import builds every index and constraint of the database and can take hours on a large one. Since v0.1.9 gophant logs what is going on while they run.

* `pg_restore` runs with `--verbose`. gophant reads its output line by line and follows which items (indexes, constraints, foreign keys, triggers) started and which finished. The number of post-data items to import is read from the archive (`pg_restore --list`, after the existing objects have been left out); the start line `importing post-data on s3` shows it as `items`.
* Every minute an INFO line `<step> still running` is logged (`schema dump`, `pre-data import`, `post-data import`) with:
  * `elapsed`, and for the imports `done` (items finished) and, for the post-data import, `total`;
  * `running`: the items being imported and for how long, e.g. `INDEX orders_created_idx (12m40s)`;
  * `server`: what the sessions of `pg_restore` are doing on the target, read over a separate connection from `pg_stat_activity` and `pg_stat_progress_create_index`. For example `pid 4711 (12m40s): CREATE INDEX ... - building index: scanning table 63%`, or `... - waiting for a lock (relation)` when another session holds a lock on the table. The sessions are found by their `application_name`: `gophant_pg_restore` (set through `PGAPPNAME`), or the name that the target connection string sets (then every active gophant session with that name is shown, not only those of `pg_restore`). If this query fails, the line is logged without `server` and the failure only goes to the DEBUG log.
* An item that ran for a minute or more is logged at INFO when it finishes (`<step>: item finished` with `item`, `took`, `done`, `total`); quicker items are logged at DEBUG.
* At the end: `<step> finished` with `duration` and, for the imports, `items`.
* The schema dump reports only `elapsed`. The pre-data import counts the objects it created, without a total.
* `pg_restore` runs with `LC_MESSAGES=C`, so its messages are not translated. The progress lines of `--verbose` are not kept: an error message and the DEBUG `tool output` still show only the errors, warnings and details of the tool.

This applies to `snapshot` and to `devsync`, also in the multi-database mode (every line carries `db`). Example (shortened):

```text
level=INFO msg="importing post-data on s3" db=appdb tool=/usr/pgsql-18/bin/pg_restore jobs=2 skip_existing=false items=10
level=INFO msg="post-data import still running" db=appdb elapsed=1m0s done=0 total=10 running="INDEX big_grp_idx (59s); INDEX big_note_idx (59s)" server="pid 34708 (59s): CREATE INDEX big_grp_idx ON public.big USING btree (grp); - building index: scanning table 41%; pid 37948 (59s): CREATE INDEX big_note_idx ON public.big USING btree (note); - waiting for a lock (relation)"
level=INFO msg="post-data import: item finished" db=appdb item="INDEX big_grp_idx" took=1m25s done=1 total=10
level=INFO msg="post-data import finished" db=appdb duration=3m2s items=10
```

### Restart and resume

| Situation | Command | Effect |
|---|---|---|
| The copy failed or the process died | `snapshot --restart` | Asks for confirmation (`--yes`), drops the slot, truncates the tables of `table_progress`, resets the state. If every table is still on s3 the pre-data import is skipped. Post-data objects that exist are kept. |
| The copy finished, post-data failed | `snapshot` | Dumps the schema again (the DDL is frozen) and creates only the post-data objects that are missing. No table is copied again. |
| The snapshot is complete | `snapshot --restart` | Same as the first row; the migration starts over. |

Existing post-data objects are skipped by removing their entries from the `pg_restore` list (indexes, constraints, foreign keys, triggers). Dropping and recreating does not work: an inherited primary key of a partition cannot be dropped on its own.

### Lessons learned

* `pg_restore --exit-on-error` of the pre-data section failed with `schema "public" already exists` because the archive of an explicit `--schema=public` contains `CREATE SCHEMA public`. The restore list (`pg_restore --list`, then `--use-list`) is the supported way to leave one entry out.
* `pg_restore --clean --if-exists` failed with `cannot drop inherited constraint "<partition>_pkey"` on a partitioned table. Skipping what exists is the robust way to repeat post-data.
* `pg_dump` and `pg_restore` receive the connection string without password and the password in `PGPASSWORD`, so it never appears in the process list or in an error message.
* Up to v0.1.8 the post-data import wrote nothing between its start line and its end, which on a large database meant hours of silence (`pg_restore` without `--verbose` reports nothing while it works). The progress log above is the answer.
* A table written during the copy is not a problem: its changes after `consistent_lsn` come through the WAL stream. This is covered by the end-to-end test, which writes to s1 during the snapshot.

---

# 中文

## Snapshot

`gophant snapshot` 执行阶段 1b 和 2：导入表结构，用导出快照创建复制槽，并发拷贝每张表，导入索引和约束。代码在 [internal/snapshot](../internal/snapshot) 和 [internal/schema](../internal/schema)。

### 流程

1. 从 s3 读取迁移状态并决定：全新开始、`--restart`，或继续一个已拷贝完成但 post-data 导入失败的快照。没有 `--restart` 时，未完成或已完成的快照会被拒绝。
2. 运行 precheck；有 FAIL 就在这里停止。多库模式（[multi_database.md](multi_database.md)）已经把所有库放在一起检查过，并用 `Options.SkipPrecheck` 启动该阶段，所以对这些库会跳过这一步。
3. 创建 meta schema 和状态行；从 s1 读取计划（表、列、列类型）。
4. `pg_dump --schema-only --format=custom` 导出到临时归档，再用 `pg_restore --section=pre-data` 在一个事务中恢复。s3 已有的 schema 的 `CREATE SCHEMA` 会从恢复列表中去掉（显式 `--schema=public` 的归档包含 `CREATE SCHEMA public`）。设置 `snapshot.skip_ddl` 时跳过。
5. 把每张表登记到 `table_progress`，状态为 `PENDING`。
6. 创建槽：在新的复制连接上执行 `CREATE_REPLICATION_SLOT <slot> LOGICAL pgoutput EXPORT_SNAPSHOT`。结果是 `consistent_lsn` 和快照名，两者都会保存（阶段 `SNAPSHOT`）。该命令可能要等运行中的事务结束，等待期间每 30 秒记录一次日志。
7. worker 按从大到小的顺序拷贝表。对每张表：在 s1 上 `BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY; SET TRANSACTION SNAPSHOT '<name>'`，在 s3 上 `BEGIN`（会话为 `session_replication_role = replica`），然后 `COPY ... TO STDOUT` 经 `io.Pipe` 直接喂给 `COPY ... FROM STDIN`，不落盘。只有整张表都到达，s3 事务才提交。生成列不在列清单里。
8. 所有表都是 `DONE` 之后，关闭槽连接（释放快照），并以 `snapshot.workers` 个 job 运行 `pg_restore --section=post-data`。
9. 阶段变为 `CDC_STREAM`。

### 导出的快照

* 快照就是 s1 在 `consistent_lsn` 时的状态。在它之下拷贝的行，加上从 `consistent_lsn` 开始的 WAL 流，能不丢不重地还原 s1。
* 它只在创建它的复制连接保持打开**并且空闲**期间有效。在该连接上发送任何命令都会结束快照。因此在拷贝结束前该连接保持不动，每张表、每次表重试都导入同一个快照名。
* 结果：快照活不过进程。崩溃或某张表失败时无法按表修复，只能 `snapshot --restart` 重来。
* s1 上的长事务会在整个拷贝期间阻止 `VACUUM`，任何一致性拷贝都是如此。

### 重要的选择

* **拷贝单位。** 每个普通表都会拷贝，包括每个叶子分区，直接拷到同名分区；分区父表没有行，被跳过。属于扩展的表被跳过（它们的行由 `CREATE EXTENSION` 在 s3 上创建）。
* **二进制或文本。** 使用 `FORMAT BINARY`，除非某列类型在两个数据库之间不可移植：用户自定义类型的数组、含用户自定义字段的复合类型带有的类型 OID 在 s1 和 s3 上不同，有的类型还没有二进制 I/O。这样的表使用 `FORMAT TEXT`。普通 enum 用二进制没问题。
* **重试。** 遇到暂时性错误（断连、死锁、服务器关闭）时，一张表最多尝试三次。重试会先清空该表：上一次尝试可能已经提交，只是客户端看到了错误；而 s3 此时还没有主键，第二次加载会悄悄产生重复行。
* **失败。** 第一次失败会取消其他 worker。失败的表在 `table_progress` 中是 `FAILED` 并带有错误信息，其他正在运行的表回到 `PENDING`。
* **进度。** 运行中的表的行计数每 2 秒从 s3 后端的 `pg_stat_progress_copy` 读取，所以 `gophant status` 能显示它，而数据通路上没有任何开销。

### 表结构导出与导入的进度（从 v0.1.9 起）

`pg_dump` 和 `pg_restore` 可能运行很久而不输出任何内容：post-data 导入要建库里所有的索引和约束，大库上可能要几个小时。从 v0.1.9 起，gophant 在它们运行期间记录正在发生的事情。

* `pg_restore` 带 `--verbose` 运行。gophant 逐行读取它的输出，跟踪哪些条目（索引、约束、外键、触发器）开始了、哪些完成了。要导入的 post-data 条目数从归档中读取（`pg_restore --list`，已去掉已存在的对象）；开始的那行 `importing post-data on s3` 用 `items` 显示该数目。
* 每分钟记录一行 INFO `<step> still running`（`schema dump`、`pre-data import`、`post-data import`），包含：
  * `elapsed`，导入时还有 `done`（已完成的条目），post-data 导入还有 `total`；
  * `running`：正在导入的条目及已用时间，例如 `INDEX orders_created_idx (12m40s)`；
  * `server`：`pg_restore` 的会话在目标库上正在做什么，通过一个单独的连接从 `pg_stat_activity` 和 `pg_stat_progress_create_index` 读取。例如 `pid 4711 (12m40s): CREATE INDEX ... - building index: scanning table 63%`；另一个会话占着该表的锁时显示 `... - waiting for a lock (relation)`。这些会话按 `application_name` 查找：`gophant_pg_restore`（通过 `PGAPPNAME` 设置），或目标连接串里设置的名字（此时目标库上所有使用该名字的活动 gophant 会话都会显示，不只是 `pg_restore` 的）。这个查询失败时，该行照常记录，只是没有 `server`，失败原因只写到 DEBUG 日志。
* 运行了一分钟或更久的条目，完成时记录一行 INFO（`<step>: item finished`，带 `item`、`took`、`done`、`total`）；更快的条目记录在 DEBUG。
* 结束时：`<step> finished`，带 `duration`，导入时还有 `items`。
* 表结构导出只报告 `elapsed`。pre-data 导入统计已创建的对象数，没有总数。
* `pg_restore` 以 `LC_MESSAGES=C` 运行，所以它的消息不会被翻译。`--verbose` 的进度行不保留：错误信息和 DEBUG 的 `tool output` 仍然只显示该工具的错误、警告和详情。

适用于 `snapshot` 和 `devsync`，多库模式下也一样（每行都带 `db`）。示例（已缩短）见上面英文部分的代码块。

### 重启与续跑

| 情况 | 命令 | 效果 |
|---|---|---|
| 拷贝失败或进程死亡 | `snapshot --restart` | 请求确认（`--yes`），删除槽，清空 `table_progress` 中的表，重置状态。如果所有表仍在 s3 上，则跳过 pre-data 导入。已存在的 post-data 对象保留。 |
| 拷贝完成，post-data 失败 | `snapshot` | 再次导出表结构（DDL 已冻结），只创建缺失的 post-data 对象。不会再拷贝任何表。 |
| 快照已完成 | `snapshot --restart` | 与第一行相同；迁移从头开始。 |

已存在的 post-data 对象通过从 `pg_restore` 列表里去掉它们的条目来跳过（索引、约束、外键、触发器）。先删后建行不通：分区继承来的主键无法单独删除。

### 经验教训

* pre-data 的 `pg_restore --exit-on-error` 因为 `schema "public" already exists` 失败，原因是显式 `--schema=public` 的归档包含 `CREATE SCHEMA public`。用恢复列表（`pg_restore --list`，再 `--use-list`）是去掉某个条目的受支持方式。
* `pg_restore --clean --if-exists` 在分区表上因 `cannot drop inherited constraint "<partition>_pkey"` 失败。跳过已存在的对象才是重复 post-data 的稳妥方式。
* `pg_dump` 和 `pg_restore` 收到的是不含密码的连接串，密码放在 `PGPASSWORD`，所以它不会出现在进程列表或错误信息里。
* 到 v0.1.8 为止，post-data 导入在开始那行和结束之间什么都不写，大库上意味着几个小时没有任何输出（不带 `--verbose` 的 `pg_restore` 工作时不报告任何内容）。上面的进度日志就是为此而加。
* 拷贝期间被写入的表不是问题：`consistent_lsn` 之后的变更会通过 WAL 流到达。端到端测试会在快照期间向 s1 写入，覆盖了这一点。
