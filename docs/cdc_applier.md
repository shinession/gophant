# English

## Stream replay: `sync`, the reader, the buffer and the applier

`gophant sync` is stage 3. It consumes the `pgoutput` stream of the replication slot and replays every committed transaction on s3 exactly once. Code: [internal/cdc](../internal/cdc) (decoder, transaction buffer, reader, heartbeat), [internal/applier](../internal/applier) (SQL builder, replay) and [internal/syncer](../internal/syncer) (wiring, reconnects, shutdown).

### Data flow

```text
s1 walsender --pgoutput v1--> Reader --Event--> Applier --one s3 transaction--> s3
                                |  ^                              |
                                |  +------ Progress.Flushed ------+
                                +--> Heartbeat --StandbyStatusUpdate--> s1
```

* **Reader** decodes the messages, keeps the relation map and assembles a transaction between `Begin` and `Commit`. Tables outside the filter are dropped while decoding. A transaction is delivered if its `CommitLSN >= position`; older ones were applied already.
* **Transaction buffer** keeps the changes of a transaction in memory up to `cdc.max_tx_memory_mb`, then moves all of it to a temporary file in `cdc.temp_dir` and appends to the file. Transactions that wait for the applier are limited to about twice that size: a slow s3 slows the reader down.
* **Applier** merges transactions into micro-batches (`cdc.batch_max_txns`, `cdc.batch_max_delay`, at most 20000 changes), builds the statements, sends them with `pgx.Batch` inside one s3 transaction and commits. A transaction that was spilled is applied on its own.
* **Heartbeat** reports `Progress.Flushed` to s1 every `cdc.standby_status_interval` and whenever s1 asks for a reply. It is its own goroutine, so a busy applier never causes a walsender timeout.

### Positions

| Name | Meaning |
|---|---|
| `consistent_lsn` | Returned by the slot creation. The snapshot equals the state of s1 at this point. |
| `applied_lsn` | Stored on s3. **Exclusive end position**: every transaction whose commit record starts before it is applied. It is the `TransactionEndLSN` of the last applied transaction, or the idle position (below). |
| start position | `applied_lsn`, or `consistent_lsn` when it is empty. `START_REPLICATION` begins there. |
| `Flushed` | The position that may be reported to s1. It moves only after the s3 transaction that stored `applied_lsn` has committed. s1 may delete WAL before it. |

**Exactly-once.** The business statements and `UPDATE sync_state SET applied_lsn = ...` are in one s3 transaction. After a crash either both exist or neither; the restart reads `applied_lsn` from s3 and the reader skips what was applied. The update only matches when the stored position is behind the batch; if it matches no row the transaction is rolled back, because the batch would be applied twice. Only after the commit is `Flushed` advanced and reported.

**Idle position.** When nothing is open in the reader, nothing is queued and nothing is in the applier, a keepalive carrying `ServerWALEnd` means that s1 decoded up to there and sent every transaction before it. The reader then hands that position to the applier, which stores it as `applied_lsn`. Without it an idle migration would never reach lag zero, because s1 keeps writing records of its own. While the cutover waits, the heartbeat runs every second.

### How a change is replayed

| Case | Behaviour |
|---|---|
| Session | `session_replication_role = replica` (no triggers, no foreign key checks) and `synchronous_commit = on` (the commit must be durable before the position is reported). |
| `UnchangedTOAST` | A column that arrives as unchanged TOAST (`'u'`) is **never** in the `SET` list, so the value on s3 stays. An update left with nothing to assign is skipped. |
| Generated columns | Never written. s1 does not publish them; s3 computes them. |
| Identity columns | `INSERT` uses `OVERRIDING SYSTEM VALUE` for `GENERATED ALWAYS AS IDENTITY` columns. `UPDATE` never assigns them; a change of the value is detected when the old value is known and fails. |
| Locating a row | By the replica identity columns of the relation message (primary key, identity index, or all columns for `FULL`), from the old tuple if the message has one, otherwise from the new tuple. `NULL` is matched with `IS NULL`. |
| No primary key (`FULL`) | The full old row locates the row, and `WHERE ctid = (SELECT ctid FROM ONLY t WHERE ... LIMIT 1)` makes sure exactly one of several identical rows is changed. For a partitioned root it is `(tableoid, ctid)`. |
| Types without `=` | json, xml and geometric types in the identity are compared as text. |
| Partitions | The publication uses `publish_via_partition_root`, so the root table name arrives and s3 routes the row. No `ONLY` on a partitioned root. |
| `TRUNCATE` | One statement for all tables of the message, with `RESTART IDENTITY` and `CASCADE` as on s1. |
| Results | An INSERT must store 1 row; an UPDATE must find exactly 1 row (otherwise the databases diverged: error); a DELETE that finds no row is a warning, more than 1 is an error. |
| Column added on s1 | Since v0.1.8 the column is added on s3 in the s3 transaction of the batch and the replay goes on (next section). |
| Schema drift | A column that s1 publishes and s3 lacks stops the replay with an error that names it when s3 also has a column that s1 does not publish (a renamed or replaced column), or when the column cannot be added on s3. |

### Columns added on s1 (since v0.1.8)

Logical replication does not carry DDL. After `ALTER TABLE ... ADD COLUMN` on s1, the next change of that table simply arrives with one more column. Up to v0.1.7 this stopped the stream of the database with "schema drift". A legacy client program that adds a column for every new reject code stopped the stream of one database that way on 2026-12-09.

When a change carries a column that the s3 table lacks, the applier ([internal/applier/addcolumn.go](../internal/applier/addcolumn.go)):

1. Reads the table on s3 again. A column that was added on s3 by hand is taken as it is.
2. Refuses when s3 has a column, other than a generated one, that the change does not carry. That looks like a renamed or replaced column (a `DROP COLUMN` plus `ADD COLUMN` on s1 looks the same), which is never guessed. The stream of this database stops with both column lists in the error; rename, add or drop the columns on s3 so that they match s1, then start `sync` again.
3. Sends the statements queued so far, so that rows written before the column was added are stored first.
4. Reads the definition of the column on s1, in a read-only transaction with `search_path = pg_catalog` so that types and defaults come out schema-qualified: the type with its modifier (`format_type`), the collation when it is not the default of the type, `NOT NULL`, the default, identity, generated, and the value that the rows which existed before the column was added read on s1 (`attmissingval`, kept in the table or, for a partitioned root, in its partitions).
5. Runs on s3, with `lock_timeout = 10s`, `ALTER TABLE t ADD COLUMN IF NOT EXISTS c <type> [COLLATE ...] [DEFAULT <value of the old rows>]`, then, each in a savepoint, `SET DEFAULT <default of s1>` (or `DROP DEFAULT` when s1 has none) and `SET NOT NULL`.
6. Reads the table again and builds the statements of the change.

All of this is part of the s3 transaction of the batch: the column, the rows and `applied_lsn` are committed together or not at all. The log has an INFO line `adding a column on s3 that was added on s1` with the statement, and the progress line counts `columns_added`.

| Case on s1 | Result on s3 |
|---|---|
| `ADD COLUMN c integer` without default (what that legacy client does) | The same column. The old rows are `NULL` on both sides. |
| `ADD COLUMN c ... DEFAULT <constant>`, also with `NOT NULL` | The same column, default and `NOT NULL`. The old rows get the value they read on s1, without a rewrite of the s3 table. |
| A volatile default (`now()`, `nextval()`, `serial`) | s1 wrote a value into every old row in a table rewrite, which is not in the WAL. The old rows stay `NULL` on s3. The default is set when s3 can take it (a sequence that s3 lacks cannot), `NOT NULL` is left out while old rows are `NULL`. Warning. |
| An identity or generated column | Added as a plain column. Warning: make it the same on s3 by hand before the cutover. |
| A default or `NOT NULL` that s3 cannot take | The column is added anyway; the part that failed is left out with a warning (savepoint). |
| A renamed column, or a column dropped and another added | The stream of this database stops (step 2). |
| s1 no longer has the column when the change is applied | Added with the type of the change message, without type modifier. Warning. |

Every warning is a WARN line `the added column differs from s1` with the table, the column and the reason. `gophant verify` shows the rows that differ; correct them on s3 before the cutover.

Limits:

* Only `ADD COLUMN` is followed. Other DDL is not: a new table still stops the stream with "does not exist on s3"; a column dropped on s1 stays on s3, new rows get its default or `NULL`, and a later `ADD COLUMN` on that table stops at step 2 until the column is dropped on s3 too. `ALTER COLUMN TYPE`, constraints and indexes are not copied.
* The definition is read when the change is applied, not when it was written. If s1 rewrote the table in between (another `ADD COLUMN` with a volatile default, an identity column, `ALTER COLUMN TYPE`, `VACUUM FULL`, `CLUSTER`), the value of the old rows is gone from the catalog: they stay `NULL` on s3, with a warning. A stream that runs behind, for example after a stop, widens that window.
* `ADD COLUMN` needs an `ACCESS EXCLUSIVE` lock on the s3 table. If a query on s3 holds the table for more than 10 s, the attempt ends with SQLSTATE `55P03` and `sync` tries again from `applied_lsn` after the backoff. Without the timeout every later reader of the table would queue behind the waiting `ALTER`.
* The target role must be allowed to alter the table (owner or superuser).
* A table without primary key (`REPLICA IDENTITY FULL`) locates rows by all columns. When the value of the old rows could not be reproduced (the cases with a warning), an UPDATE or DELETE of such an old row finds nothing and the stream stops with "the two databases have diverged". Correct the column on s3, then start `sync` again.

### Reconnects and shutdown

* `sync` reads its state, checks the slot on s1 (exists, plugin, not invalidated, not ahead of `applied_lsn`) and starts the reader and the applier.
* A transient error (network, server restart, deadlock, a slot still held by a dead connection, a lock that `ADD COLUMN` could not get within its `lock_timeout`) restarts the attempt after a backoff of 1 s growing to 30 s; the backoff starts again after 5 minutes of stable running. Every attempt reads `applied_lsn` from s3, so no state is carried over. A permanent error (a constraint violation, schema drift, a protocol error) ends `sync` with the reason; in the multi-database mode it ends the stream of that database only.
* SIGINT/SIGTERM stops the reader. The applier still commits what was received, the final position is reported to s1, and the process exits with code 0.
* A watcher polls the stage every second: it switches the heartbeat to every second in `CUTOVER`, and stops the stream when the stage is `VERIFY` or `DONE`.

### Lessons learned

* `pglogrepl.SendStandbyStatusUpdate` replaces a flush position of 0 by the write position. Reporting 0 would tell s1 that everything received is durable on s3. The heartbeat never sends before the first real position is known.
* The next commit record can start exactly at the end of the previous one, and the first commit after `consistent_lsn` can start exactly there. Storing end positions and comparing with `>=` is the only form that neither skips nor repeats.
* A keepalive can arrive in the middle of a transaction. The idle position is only used when no transaction is open.
* The stage watcher waited for the stream context, which nobody cancelled when the stream ended with an error: `sync` neither reconnected nor exited. Found by the end-to-end test that terminates the walsender. The reader now cancels the context when it returns.
* Replication connections must set `DateStyle`, `IntervalStyle` and `extra_float_digits` explicitly; `gophant` does, as the built-in subscriber does.
* The value of the old rows of a partitioned table is kept in the partitions, not in the root, which has no storage; and `pg_partition_tree()` returns no rows for an ordinary table. The first test build read the root only (the old rows of a partitioned table got `NULL`), the second the partition tree only (ordinary tables lost the value). The query now reads the table itself and its leaf partitions. Found by the scratch-server tests, not by the unit tests.
* The statements queued in the batch must go to s3 before the `ALTER`: a row inserted before the column was added reads the old-row value on s1, and would get the later default on s3 if its INSERT ran after `SET DEFAULT`.

---

# 中文

## 流回放：`sync`、reader、缓冲和回放器

`gophant sync` 是阶段 3。它消费复制槽的 `pgoutput` 流，把每个已提交事务 exactly-once 地回放到 s3。代码：[internal/cdc](../internal/cdc)（解码器、事务缓冲、reader、心跳）、[internal/applier](../internal/applier)（SQL 构建、回放）、[internal/syncer](../internal/syncer)（组装、重连、关闭）。

### 数据流

数据流图与英文版相同，见上面的代码块。

* **Reader** 解码消息，维护 relation 映射，并在 `Begin` 与 `Commit` 之间组装事务。过滤范围之外的表在解码时就丢弃。事务在 `CommitLSN >= position` 时才投递，更早的已经回放过。
* **事务缓冲** 把一个事务的变更保存在内存中，最多 `cdc.max_tx_memory_mb`，超出后把全部内容移到 `cdc.temp_dir` 下的临时文件并继续追加。等待回放器的事务总量被限制在该大小的约两倍：s3 变慢时，reader 随之变慢。
* **回放器** 把事务合并成微批（`cdc.batch_max_txns`、`cdc.batch_max_delay`，最多 20000 条变更），构建语句，用 `pgx.Batch` 在一个 s3 事务内发送并提交。溢写到磁盘的事务单独回放。
* **心跳** 每隔 `cdc.standby_status_interval`，以及 s1 要求回复时，把 `Progress.Flushed` 汇报给 s1。它是独立的 goroutine，回放器再忙也不会造成 walsender 超时。

### 位点

| 名称 | 含义 |
|---|---|
| `consistent_lsn` | 建槽时返回。快照等于 s1 在这一点的状态。 |
| `applied_lsn` | 保存在 s3。**排他的结束位置**：提交记录起点在它之前的事务都已回放。它是最后一个已回放事务的 `TransactionEndLSN`，或者是空闲位点（见下）。 |
| 起始位点 | `applied_lsn`，为空时用 `consistent_lsn`。`START_REPLICATION` 从这里开始。 |
| `Flushed` | 可以汇报给 s1 的位点。它只在保存了 `applied_lsn` 的 s3 事务提交之后才前进。s1 可以删除它之前的 WAL。 |

**Exactly-once。** 业务语句和 `UPDATE sync_state SET applied_lsn = ...` 在同一个 s3 事务里。崩溃后两者要么都在，要么都不在；重启时从 s3 读取 `applied_lsn`，reader 跳过已回放的部分。该更新只在已存储位点落后于该批次时才会命中；如果没有命中任何行，事务会回滚，因为这一批会被回放两次。只有提交之后，`Flushed` 才会前进并被汇报。

**空闲位点。** 当 reader 中没有打开的事务、队列里没有排队的、回放器里也没有在途的，携带 `ServerWALEnd` 的 keepalive 就表示 s1 已解码到该处，并已发送它之前的所有事务。此时 reader 把该位点交给回放器，回放器将其保存为 `applied_lsn`。没有它，空闲的迁移永远无法让 lag 归零，因为 s1 会不断写自己的记录。割接等待期间，心跳每秒运行一次。

### 变更如何回放

| 情形 | 行为 |
|---|---|
| 会话 | `session_replication_role = replica`（不触发触发器、不做外键检查）和 `synchronous_commit = on`（汇报位点之前，提交必须已经持久化）。 |
| `UnchangedTOAST` | 以未变更 TOAST（`'u'`）到达的列**绝不**出现在 `SET` 列表里，s3 上的值因此保留。没有任何可赋值内容的 update 会被跳过。 |
| 生成列 | 从不写入。s1 不发布它们；s3 自己计算。 |
| identity 列 | 对 `GENERATED ALWAYS AS IDENTITY` 列，`INSERT` 使用 `OVERRIDING SYSTEM VALUE`。`UPDATE` 从不为它赋值；已知旧值时，如果值发生变化会被检测到并报错。 |
| 定位行 | 使用 relation 消息中的 replica identity 列（主键、identity 索引，`FULL` 时为所有列）；消息有旧元组时取自旧元组，否则取自新元组。`NULL` 用 `IS NULL` 匹配。 |
| 无主键（`FULL`） | 用完整的旧行定位，并用 `WHERE ctid = (SELECT ctid FROM ONLY t WHERE ... LIMIT 1)` 保证多条完全相同的行中只改一条。分区根表使用 `(tableoid, ctid)`。 |
| 没有 `=` 的类型 | identity 中的 json、xml 和几何类型按文本比较。 |
| 分区表 | publication 使用 `publish_via_partition_root`，到达的是根表名，由 s3 路由到分区。分区根表不使用 `ONLY`。 |
| `TRUNCATE` | 消息中所有表合并成一条语句，`RESTART IDENTITY` 和 `CASCADE` 与 s1 一致。 |
| 结果检查 | INSERT 必须存入 1 行；UPDATE 必须恰好找到 1 行（否则两个库已分叉：报错）；DELETE 找不到行只是警告，超过 1 行是错误。 |
| s1 新增的列 | 从 v0.1.8 起，该列会在本批次的 s3 事务内加到 s3 上，回放继续（见下一节）。 |
| Schema drift | s1 发布了而 s3 没有的列，如果 s3 同时还有 s1 不发布的列（被改名或被替换的列），或者该列无法加到 s3 上，回放会带着列名报错并停止。 |

### s1 新增的列（从 v0.1.8 起）

逻辑复制不传送 DDL。s1 执行 `ALTER TABLE ... ADD COLUMN` 之后，这张表的下一条变更只是多带了一列。到 v0.1.7 为止，这会让该库的流以"schema drift"停止。一个旧的客户端程序每出现一个新的不良代码就加一列，2026-12-09 有一个库的流因此停止。

当一条变更带有 s3 表中没有的列时，回放器（[internal/applier/addcolumn.go](../internal/applier/addcolumn.go)）：

1. 重新读取 s3 上的这张表。在 s3 上手工加好的列按原样使用。
2. 如果 s3 有一列（生成列除外）不在这条变更里，则拒绝。这看起来像是被改名或被替换的列（s1 上 `DROP COLUMN` 加 `ADD COLUMN` 看起来一样），这种情况绝不猜测。该库的流停止，错误中列出两边的列；在 s3 上改名、添加或删除列使其与 s1 一致，然后重新启动 `sync`。
3. 先发送已排队的语句，使列添加之前写入的行先存入。
4. 在只读事务中、以 `search_path = pg_catalog` 从 s1 读取该列的定义，使类型和默认值都带 schema 限定：带修饰符的类型（`format_type`）、与类型默认值不同时的排序规则、`NOT NULL`、默认值、identity、生成列，以及该列添加之前已存在的行在 s1 上读到的值（`attmissingval`，保存在表中，分区根表则保存在各分区中）。
5. 在 s3 上以 `lock_timeout = 10s` 执行 `ALTER TABLE t ADD COLUMN IF NOT EXISTS c <type> [COLLATE ...] [DEFAULT <旧行的值>]`，然后各自在一个 savepoint 中执行 `SET DEFAULT <s1 的默认值>`（s1 没有默认值时为 `DROP DEFAULT`）和 `SET NOT NULL`。
6. 重新读取这张表，构建该变更的语句。

以上全部属于本批次的 s3 事务：列、行和 `applied_lsn` 一起提交，或者都不提交。日志中有一条 INFO `adding a column on s3 that was added on s1`，带有执行的语句；进度行统计 `columns_added`。

| s1 上的情形 | s3 上的结果 |
|---|---|
| 不带默认值的 `ADD COLUMN c integer`（该旧客户端的做法） | 相同的列。旧行两边都是 `NULL`。 |
| `ADD COLUMN c ... DEFAULT <常量>`，也包括带 `NOT NULL` | 相同的列、默认值和 `NOT NULL`。旧行得到它们在 s1 上读到的值，s3 表不需要重写。 |
| 易变默认值（`now()`、`nextval()`、`serial`） | s1 在重写表时给每个旧行写入了值，这不在 WAL 中。旧行在 s3 上保持 `NULL`。s3 能接受时设置默认值（s3 没有的序列就不能），旧行为 `NULL` 时不设 `NOT NULL`。警告。 |
| identity 列或生成列 | 作为普通列添加。警告：割接前在 s3 上手工改成一样。 |
| s3 无法接受的默认值或 `NOT NULL` | 列照样添加；失败的部分被跳过并给出警告（savepoint）。 |
| 被改名的列，或删除一列再加另一列 | 该库的流停止（第 2 步）。 |
| 回放该变更时 s1 已没有这一列 | 按变更消息中的类型添加，没有类型修饰符。警告。 |

每条警告都是一条 WARN `the added column differs from s1`，带有表、列和原因。`gophant verify` 会显示不一致的行；割接前在 s3 上改正。

限制：

* 只跟随 `ADD COLUMN`。其他 DDL 不跟随：新表仍会让流以"does not exist on s3"停止；s1 上删除的列留在 s3 上，新行得到它的默认值或 `NULL`，之后这张表再 `ADD COLUMN` 会在第 2 步停止，直到在 s3 上也删除该列。`ALTER COLUMN TYPE`、约束和索引不会复制。
* 定义是在回放该变更时读取的，而不是在写入时。如果 s1 在这期间重写了表（另一个带易变默认值的 `ADD COLUMN`、identity 列、`ALTER COLUMN TYPE`、`VACUUM FULL`、`CLUSTER`），旧行的值已从系统表中消失：它们在 s3 上保持 `NULL`，并给出警告。流落后时（例如停止过之后），这个窗口会变大。
* `ADD COLUMN` 需要 s3 表上的 `ACCESS EXCLUSIVE` 锁。如果 s3 上有查询占用这张表超过 10 秒，这次尝试以 SQLSTATE `55P03` 结束，`sync` 退避后从 `applied_lsn` 重试。没有这个超时，该表之后的每个读取都会排在等待中的 `ALTER` 后面。
* 目标角色必须有权修改这张表（owner 或 superuser）。
* 没有主键的表（`REPLICA IDENTITY FULL`）用所有列定位行。旧行的值无法复现时（带警告的情形），对这种旧行的 UPDATE 或 DELETE 找不到行，流会以"the two databases have diverged"停止。在 s3 上改正该列，然后重新启动 `sync`。

### 重连与关闭

* `sync` 读取状态，检查 s1 上的槽（存在、插件、未失效、不超前于 `applied_lsn`），然后启动 reader 和回放器。
* 暂时性错误（网络、服务器重启、死锁、槽仍被已死的连接占用、`ADD COLUMN` 在其 `lock_timeout` 内拿不到锁）会在退避后重新开始一次尝试，退避从 1 秒增长到 30 秒，稳定运行 5 分钟后重新从头计算。每次尝试都从 s3 读取 `applied_lsn`，不携带任何状态。永久性错误（约束冲突、schema drift、协议错误）会让 `sync` 带着原因结束；多库模式下只结束该库的流。
* SIGINT/SIGTERM 停止 reader。回放器仍会提交已经收到的内容，最终位点汇报给 s1，进程以退出码 0 结束。
* 一个观察协程每秒轮询阶段：在 `CUTOVER` 时把心跳切换为每秒一次，在阶段为 `VERIFY` 或 `DONE` 时停止流。

### 经验教训

* `pglogrepl.SendStandbyStatusUpdate` 会把为 0 的 flush 位点替换成 write 位点。汇报 0 等于告诉 s1 已收到的一切都已在 s3 上持久化。心跳在知道第一个真实位点之前从不发送。
* 下一个提交记录可能恰好从上一个的结束位置开始，`consistent_lsn` 之后的第一个提交也可能恰好从那里开始。保存结束位置并用 `>=` 比较，是既不漏也不重的唯一形式。
* keepalive 可能在事务中途到达。只有在没有打开的事务时才使用空闲位点。
* 阶段观察协程等待的是流的 context，而流因错误结束时没有人取消它：`sync` 既不重连也不退出。这是终止 walsender 的端到端测试发现的。现在 reader 返回时会取消该 context。
* 复制连接必须显式设置 `DateStyle`、`IntervalStyle` 和 `extra_float_digits`；`gophant` 与内置订阅端一样这样做。
* 分区表旧行的值保存在各分区中，而不在没有存储的根表中；而 `pg_partition_tree()` 对普通表不返回任何行。第一个测试版本只读根表（分区表的旧行得到 `NULL`），第二个只读分区树（普通表丢失了该值）。现在的查询同时读取表本身和它的叶子分区。这是临时服务器上的测试发现的，单元测试发现不了。
* 批次中已排队的语句必须在 `ALTER` 之前发往 s3：列添加之前插入的行在 s1 上读到的是旧行的值，如果它的 INSERT 在 `SET DEFAULT` 之后执行，在 s3 上就会得到后来的默认值。
