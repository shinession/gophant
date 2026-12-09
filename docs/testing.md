# English

## Testing

### Unit tests

`go test ./...` needs no database and no Docker. What they cover:

| Package | Covered |
|---|---|
| `internal/config` | defaults, `${NAME}` expansion, unknown keys, validation messages, the table filter, the `databases` section (defaults, include and exclude, validation) |
| `internal/pg` | splitting the password out of a connection string (URL and keyword form), no leak in errors, replacing the database of a connection string (also names that need escaping), which server errors are transient (a lock timeout is) |
| `internal/meta` | the DDL, stage values, start position, the guarded `applied_lsn` statement |
| `internal/catalog` | which column types are safe for binary COPY (arrays, composites, domains, ranges, recursion) |
| `internal/precheck` | the judgement of every rule, the report and its output, the capacity for several slots, a publication that is missing or will be created |
| `internal/schema` | `pg_dump`/`pg_restore` arguments (the password is never an argument), the restore list filters for pre-data and post-data (routines named as pg_dump names them in the table of contents) |
| `internal/devsync` | the plan of every table (order column, the actions on an existing target, resuming or finishing an interrupted copy and when a copy starts over, empty never-synced target tables copied like new ones, tables removed from source), which copies are chunked, the COPY, upsert, prune, block range and duplicate key statements, the DDL diff |
| `internal/snapshot` | the COPY statements, quoting of hostile identifiers, order of the tables, the snapshot name check |
| `internal/cdc` | `pgoutput` messages built byte by byte and decoded, the scope filter, the spill file (order, relation versions, truncates, cleanup), the progress counters |
| `internal/applier` | the SQL builder: ordinary table, unchanged TOAST, composite key, key change, no primary key with `NULL` and duplicates, generated and identity columns, partitioned root, text comparison, truncate, quoting; the plan of a column added on s1 (no default, constant default with `NOT NULL`, default dropped later, volatile default, unreadable value of the old rows, collation, identity and generated, column gone from s1, hostile names), missing and unpublished columns, the drift error |
| `internal/sequence` | the target value: direction, clamping, overflow |
| `internal/verify` | chunk boundaries, range queries, sampling, the report |
| `internal/multidb` | slot names (valid, stable, distinct for names that differ in case or only in characters that are replaced), the configuration derived for a database, the selection of databases, the line writer, the combined precheck report (cluster checks once, merged roles, the scripts, ready / blocked / skipped), the parallelism bounds and the pipeline (a stream does not hold a copy's place, a failure stays with its database), the question before a database is skipped, the summary, the status table |
| `internal/cutover`, `internal/status`, `internal/format`, `internal/cli` | the lag arithmetic, the status output and JSON, number formatting, the command tree, the confirmation prompt, the rules of `--database` and `run` |

### Tests against a scratch server

`internal/applier/addcolumn_pg_test.go` replays hand-built transactions through the real applier. They are skipped unless `GOPHANT_TEST_PG` holds the connection string of a throwaway PostgreSQL 12 or later whose role is a superuser; they create the databases `gophant_it_s1` (playing s1) and `gophant_it_s3` (playing s3) there and drop them at the end. Never point it at a server that holds real data.

```text
GOPHANT_TEST_PG="postgres://postgres@127.0.0.1:55440/postgres?sslmode=disable" go test -count=1 -run TestPG ./internal/applier/
```

Covered (columns added on s1, about 10 s): a column without default, with an UPDATE as the first change; a constant default with `NOT NULL` on a table without primary key, where the UPDATE and DELETE of old rows only find them when the value of the old rows is right; a partitioned root; the order of the batch (a row inserted before the column was added keeps the old-row value, not the later default); a generated column that is not taken for a renamed one; a rename that stops and leaves s3 and `applied_lsn` untouched; no source catalog; a column added on s3 by hand while the applier runs; a lock held on s3 (`55P03`, retryable) and an INSERT later in the batch that waits longer than that timeout; a type found through the `search_path` of s1 only; a default that s3 cannot take (sequence missing).

Mutation check (scratch script, not in the repository): 23 deliberate changes of the new code (feature off, guard removed, no flush, no lock timeout or no reset, missing value ignored or read from the wrong relations, no `search_path`, no savepoint, no fallback, each kind of change bypassing the column check, the source not passed, `55P03` not transient, and more) were each caught by at least one test.

`internal/schema/progress_pg_test.go` (since v0.1.9) runs the real `pg_dump` and `pg_restore`. Besides `GOPHANT_TEST_PG` it needs `GOPHANT_TEST_PG_BIN`, the directory of `pg_dump` and `pg_restore` of the same major version as the server or newer. It creates the databases `gophant_it_src`, `gophant_it_dst1` and `gophant_it_dst2` and drops them at the end.

```text
GOPHANT_TEST_PG="postgres://postgres@127.0.0.1:55440/postgres?sslmode=disable" GOPHANT_TEST_PG_BIN=/usr/pgsql-18/bin go test -count=1 -run TestPG ./internal/schema/
```

Covered (progress log of the dump and the imports, about 5 s, the one-minute interval shortened to 150 ms): a parallel post-data import while another session holds a lock on the table (the progress line shows the running items and the sessions of `pg_restore` waiting for the lock, then building the index); a serial import; an import that skips existing objects (only the missing objects and the INDEX ATTACH entries, which the restore list always keeps, are counted); a failing import whose error carries the error of `pg_restore` without the progress lines. The parser is also tested without a server (`progress_test.go`), with the output of real PostgreSQL 18 runs.

Mutation check (scratch script, not in the repository): of 30 deliberate changes of the new code (no `--verbose`, translated messages, no or wrong `application_name`, items not filtered, missed items, slow-item threshold, errors or foreign lines dropped, progress lines kept, no trimming, serial and parallel parsing swapped, last item not closed, no server part, stop on a server error, commented entries or unfiltered list counted, no total without existing objects, percentages, lock wait, heartbeat not started, and more) 29 were caught. Not caught: the stop function returning without waiting for the progress goroutine; the difference lasts microseconds and cannot be observed without a test hook, so it was checked by reading.

### End-to-end tests

They run the real tool against PostgreSQL 16 (s1) and PostgreSQL 18 (s3) in Docker Compose ([test/e2e](../test/e2e)).

Prerequisites: a running Docker engine with Compose, Go, and the local ports 55416 and 55418 (both bound to 127.0.0.1). The images `postgres:16` and `postgres:18` are pulled on the first run.

```text
make e2e
go test -tags e2e -count=1 -timeout 30m ./test/e2e/...
```

The test builds the `linux/amd64` binary into `bin/`, starts fresh containers and removes them at the end. gophant runs inside the s3 container, which also carries the PostgreSQL 18 `pg_dump` and `pg_restore`. The password is random for every run, or taken from `GOPHANT_E2E_PASSWORD`; `GOPHANT_E2E_KEEP=1` keeps the containers for inspection. The containers can be started by hand with `GOPHANT_E2E_PASSWORD=... docker compose -f test/e2e/docker-compose.yml up -d --wait`. The tests connect with a retry of up to 30 seconds: the health check of the image can pass while the server is still in its initialization phase, and the first connection from the host then ends with `unexpected EOF`.

`TestMigrationEndToEnd` (about one minute):

1. Seeds s1 ([testdata/seed.sql](../test/e2e/testdata/seed.sql)): an identity-always column, a generated column, a composite primary key, a table without primary key and with duplicate rows and json, a partitioned table, an array of a user-defined enum, TOASTed columns and a 300000 row table.
2. `precheck` passes.
3. A workload writes to s1 all the time (inserts, updates, deletes, partition moves, TOAST untouched or changed, rolled back transactions) and keeps writing through the whole test.
4. `snapshot` runs under that load; a second `snapshot` is refused.
5. `sync` loses its connection (`pg_terminate_backend` on the walsender) and reconnects by itself; then the process is killed with `SIGKILL` and started again.
6. The workload stops. A write transaction is left open: the cutover must refuse and the stage must stay `CUTOVER`. After the rollback the cutover completes, the sequences are `last_value + 100`, `sync` stops by itself.
7. A fingerprint of every table (row count and an MD5 of all rows) is equal on s1 and s3.
8. `verify` passes, a deliberately changed row makes it fail, after the repair it passes, `verify --drop-slot` drops the slot and the stage is `DONE`.

`TestSnapshotRecovery` (about twenty seconds): a table on s3 with the name of an index of s1 makes the post-data import fail; after removing it `snapshot` continues without copying any table; `snapshot --restart` without an answer is refused and changes nothing; `snapshot --restart --yes` starts over, including a row written in between, and ends equal to s1.

`TestMultiDatabase` (about one minute), configuration [gophant.e2e.multi.yaml](../test/e2e/gophant.e2e.multi.yaml): s1 has seven databases (`appdb` of the other tests, `Sales-2024`, `crmdb` owned by a role, `broken` with a table without a key, `locked` that the source role may not connect to, and two without a table). The first precheck fails (a role is missing on s3, the source role is no superuser, the publications are missing) and prints the scripts; after the fixes it still blocks `broken` alone. `gophant run --yes` copies and streams the three good databases under a write load: it creates two databases on s3 with the encoding, collation and owner of s1, creates two publications on s1, and names the slots after the databases; `snapshot` skips a complete database. `run` is killed and started again and copies nothing twice. A cutover that leaves `broken` behind is refused, the cutover of the three databases completes, `run` ends by itself with an error because `broken` was skipped, the three databases equal s1 (row counts and hashes), the sequences moved, `verify` passes, `verify --drop-slot` drops the slots and the stage is `DONE`; without `--database`, the databases without a table are skipped and only `broken` fails.

`TestMultiDatabaseStages` (about one minute): the stages one by one for two databases. `snapshot` creates the databases and the publications, a second `snapshot` skips both, `sync` streams both in one process under a write load, `snapshot --restart` fails while `sync` consumes the slot and changes nothing, works after `sync` was stopped with `SIGTERM` (exit code 0), and `sync` ends by itself after the cutover with a summary of both.

### Not covered

Columns added on s1 were run with the real binary against two local PostgreSQL 18 servers (the old v0.1.7 stopped on the column, v0.1.8 resumed from that position, then the cases of [cdc_applier.md](cdc_applier.md) in the multi-database mode, `verify` reporting exactly the tables with a warning); not with PostgreSQL 16 as s1 (this machine has no PostgreSQL 16 `initdb`) and not in the Docker end-to-end tests. TLS connections, other PostgreSQL versions, large data volumes and throughput, a different encoding or collation between s1 and s3, partitioned tables with several levels, `snapshot.skip_ddl = true`, extensions, and tables that use a column type without a binary format. A shutdown, a crash or a rollback of s3 while `sync` runs, and an invalidated slot, were checked by hand only (see section 6 of [operations.md](operations.md)). The multi-database mode ran with at most seven databases; not covered: a database whose locale provider is ICU, an encoding other than UTF8, and a cluster with many more databases. Resuming an interrupted `devsync` (a process killed during the copy and during the index build, a lost connection, rows changed on source between two runs, a source table rewritten in between, `--full`, `--table`, two runs on the same table, `chunk_mb: 0`, an empty never-synced target table) was checked by hand against two local PostgreSQL 18 servers; there is no automated end-to-end test for it. The progress log of `pg_dump` and `pg_restore` (v0.1.9) ran only with the PostgreSQL 18 tools against PostgreSQL 18, not on a large database and not with the real one-minute interval; the race detector could not run on this machine (no cgo).

---

# 中文

## 测试

### 单元测试

`go test ./...` 不需要数据库，也不需要 Docker。覆盖内容：

| Package | 覆盖内容 |
|---|---|
| `internal/config` | 默认值、`${NAME}` 展开、未知配置项、校验信息、表过滤、`databases` 配置段（默认值、include 和 exclude、校验） |
| `internal/pg` | 从连接串中拆出密码（URL 形式和键值形式），错误信息不泄露密码，替换连接串中的库名（包括需要转义的名字），哪些服务器错误属于暂时性错误（锁超时属于） |
| `internal/meta` | DDL、阶段取值、起始位点、带保护的 `applied_lsn` 语句 |
| `internal/catalog` | 哪些列类型可以安全地用二进制 COPY（数组、复合类型、domain、range、递归） |
| `internal/precheck` | 每条规则的判断、报告及其输出、多个槽的容量、缺少或将被创建的 publication |
| `internal/schema` | `pg_dump`/`pg_restore` 参数（密码从不作为参数）、pre-data 和 post-data 的恢复列表过滤（函数按 pg_dump 在目录中的命名方式匹配） |
| `internal/devsync` | 每张表的计划（排序列、开发机已有库时的动作、中断拷贝的续传或收尾以及何时整表重来、为空且从未同步过的目标表按新表拷贝、源库已删除的表）、哪些拷贝分段、COPY / upsert / 裁剪 / 块范围 / 重复主键语句、DDL 差异 |
| `internal/snapshot` | COPY 语句、恶意标识符的引用、表的顺序、快照名检查 |
| `internal/cdc` | 逐字节构造并解码 `pgoutput` 消息、范围过滤、溢写文件（顺序、relation 版本、truncate、清理）、进度计数 |
| `internal/applier` | SQL 构建：普通表、未变更 TOAST、复合主键、改主键、无主键且含 `NULL` 和重复行、生成列和 identity 列、分区根表、文本比较、truncate、引用；s1 新增列的处理计划（无默认值、带 `NOT NULL` 的常量默认值、之后删除的默认值、易变默认值、读不到的旧行值、排序规则、identity 和生成列、s1 上已不存在的列、恶意命名），缺失的列和未发布的列，drift 错误 |
| `internal/sequence` | 目标值：方向、边界限制、溢出 |
| `internal/verify` | 分片边界、区间查询、抽样、报告 |
| `internal/multidb` | 槽名（合法、稳定，大小写不同或只在被替换的字符上不同的名字也互不相同）、为某个库派生的配置、库的选择、行前缀写入器、合并的预检报告（集群检查只显示一次、合并的角色、脚本、ready / blocked / skipped）、并发上限和流水线（流不占用拷贝的名额、失败只留在它自己的库里）、跳过某个库之前的询问、汇总、状态表 |
| `internal/cutover`、`internal/status`、`internal/format`、`internal/cli` | lag 计算、状态输出和 JSON、数字格式、命令树、确认提示、`--database` 和 `run` 的规则 |

### 临时服务器上的测试

`internal/applier/addcolumn_pg_test.go` 通过真实的回放器回放手工构造的事务。只有当 `GOPHANT_TEST_PG` 给出一个用完即弃的 PostgreSQL 12 或更高版本、角色为 superuser 的连接串时才运行，否则跳过；它们在那里创建库 `gophant_it_s1`（充当 s1）和 `gophant_it_s3`（充当 s3），结束时删除。绝不要指向存有真实数据的服务器。

命令见上面英文部分的代码块。

覆盖内容（s1 新增的列，约 10 秒）：不带默认值的列，且第一条变更是 UPDATE；无主键表上带 `NOT NULL` 的常量默认值，只有旧行的值正确时，对旧行的 UPDATE 和 DELETE 才能找到它们；分区根表；批次顺序（列添加之前插入的行保持旧行的值，而不是后来的默认值）；不会被当成改名的生成列；改名会停止，且不改动 s3 和 `applied_lsn`；没有源库 catalog；回放器运行期间在 s3 上手工加的列；s3 上被占用的锁（`55P03`，可重试），以及同一批次中之后一条等待超过该超时的 INSERT；只能通过 s1 的 `search_path` 找到的类型；s3 无法接受的默认值（缺少序列）。

变异检查（临时脚本，不在仓库中）：对新代码的 23 处故意修改（关闭功能、去掉防护、不先发送、没有锁超时或不复位、忽略旧行的值或从错误的关系读取、没有 `search_path`、没有 savepoint、没有回退、每种变更绕过列检查、没有传入源库、`55P03` 不算暂时性错误等）都至少被一个测试发现。

`internal/schema/progress_pg_test.go`（从 v0.1.9 起）运行真实的 `pg_dump` 和 `pg_restore`。除 `GOPHANT_TEST_PG` 外还需要 `GOPHANT_TEST_PG_BIN`，即与服务器主版本相同或更新的 `pg_dump`、`pg_restore` 所在目录。它创建库 `gophant_it_src`、`gophant_it_dst1` 和 `gophant_it_dst2`，结束时删除。

命令见上面英文部分的代码块。

覆盖内容（导出与导入的进度日志，约 5 秒，一分钟的间隔缩短为 150 毫秒）：另一个会话占着表锁时的并行 post-data 导入（进度行显示正在运行的条目，以及 `pg_restore` 的会话先在等锁、然后在建索引）；串行导入；跳过已存在对象的导入（只统计缺失的对象和恢复列表总会保留的 INDEX ATTACH 条目）；失败的导入，其错误信息带有 `pg_restore` 的错误而不带进度行。解析器另有不需要服务器的测试（`progress_test.go`），使用真实 PostgreSQL 18 运行的输出。

变异检查（临时脚本，不在仓库中）：对新代码的 30 处故意修改（去掉 `--verbose`、消息被翻译、没有或错误的 `application_name`、不过滤条目、missed 条目、慢条目阈值、丢掉错误行或非工具行、保留进度行、不截断、串行与并行解析互换、最后一个条目不收尾、没有服务器部分、服务器出错就停止、统计被注释的条目或未过滤的列表、没有已存在对象时没有总数、百分比、等锁、心跳没有启动等）中 29 处被发现。未被发现：停止函数不等进度 goroutine 结束就返回；差别只有几微秒，没有测试钩子无法观察，因此只通过阅读代码检查。

### 端到端测试

它们在 Docker Compose 中用真实工具对 PostgreSQL 16（s1）和 PostgreSQL 18（s3）运行（[test/e2e](../test/e2e)）。

前置条件：运行中的 Docker 引擎（含 Compose）、Go，以及本机端口 55416 和 55418（都只绑定 127.0.0.1）。镜像 `postgres:16` 和 `postgres:18` 在第一次运行时拉取。

命令与英文版相同，见上面的代码块。

测试会把 `linux/amd64` 二进制构建到 `bin/`，启动全新的容器，并在结束时删除。gophant 在 s3 容器内运行，该容器同时带有 PostgreSQL 18 的 `pg_dump` 和 `pg_restore`。每次运行的密码是随机的，也可以用 `GOPHANT_E2E_PASSWORD` 指定；`GOPHANT_E2E_KEEP=1` 会保留容器以便排查。也可以手工启动容器：`GOPHANT_E2E_PASSWORD=... docker compose -f test/e2e/docker-compose.yml up -d --wait`。测试连接时最多重试 30 秒：镜像的健康检查可能在服务器还处于初始化阶段时就通过了，宿主机的第一次连接会因此以 `unexpected EOF` 结束。

`TestMigrationEndToEnd`（约一分钟）：

1. 向 s1 灌入测试数据（[testdata/seed.sql](../test/e2e/testdata/seed.sql)）：identity-always 列、生成列、复合主键、无主键且含重复行和 json 的表、分区表、用户自定义 enum 的数组、TOAST 列、一个 30 万行的表。
2. `precheck` 通过。
3. 一个负载持续向 s1 写入（插入、更新、删除、跨分区移动、TOAST 未变更或已变更、回滚的事务），贯穿整个测试。
4. 在该负载下运行 `snapshot`；第二次 `snapshot` 被拒绝。
5. `sync` 断开连接（对 walsender 执行 `pg_terminate_backend`）并自行重连；然后用 `SIGKILL` 杀掉进程并重新启动。
6. 负载停止。留下一个未提交的写事务：割接必须拒绝，阶段必须保持 `CUTOVER`。回滚之后割接完成，序列为 `last_value + 100`，`sync` 自行停止。
7. 每张表的指纹（行数和所有行的 MD5）在 s1 和 s3 上相等。
8. `verify` 通过；故意改动一行会让它失败；修复后再次通过；`verify --drop-slot` 删除槽，阶段为 `DONE`。

`TestSnapshotRecovery`（约二十秒）：s3 上有一张与 s1 某个索引同名的表，使 post-data 导入失败；删除它之后，`snapshot` 在不拷贝任何表的情况下继续；没有回答的 `snapshot --restart` 被拒绝且不改变任何东西；`snapshot --restart --yes` 从头开始，包括期间写入的一行，最终与 s1 相等。

`TestMultiDatabase`（约一分钟），配置 [gophant.e2e.multi.yaml](../test/e2e/gophant.e2e.multi.yaml)：s1 上有七个库（其他测试用的 `appdb`、`Sales-2024`、由某个角色拥有的 `crmdb`、有一张无主键表的 `broken`、源角色不能连接的 `locked`，以及两个没有表的库）。第一次预检失败（s3 缺少一个角色、源角色不是超级用户、缺少 publication）并打印脚本；修复之后仍然只有 `broken` 被阻塞。`gophant run --yes` 在写入负载下拷贝并流式同步三个正常的库：在 s3 上用 s1 的编码、排序规则和 owner 创建两个库，在 s1 上创建两个 publication，槽以库名命名；`snapshot` 会跳过已完成的库。`run` 被杀掉并再次启动，不会重复拷贝任何东西。会丢下 `broken` 的割接被拒绝，三个库的割接完成，`run` 因为跳过了 `broken` 而带着错误自行结束，三个库与 s1 相等（行数和哈希），序列已移动，`verify` 通过，`verify --drop-slot` 删除槽，阶段为 `DONE`；不带 `--database` 时，没有表的库被跳过，只有 `broken` 失败。

`TestMultiDatabaseStages`（约一分钟）：对两个库逐个阶段地运行。`snapshot` 创建库和 publication，第二次 `snapshot` 跳过两个库，`sync` 在写入负载下用一个进程流式同步两个库，`sync` 正在消费槽时 `snapshot --restart` 失败且不改变任何东西，用 `SIGTERM` 停止 `sync`（退出码 0）之后可以成功，割接之后 `sync` 自行结束并给出两个库的汇总。

### 未覆盖

s1 新增列用真实的可执行文件在两台本地 PostgreSQL 18 上运行过（旧的 v0.1.7 在该列处停止，v0.1.8 从该位点继续，然后在多库模式下跑了 [cdc_applier.md](cdc_applier.md) 中的各种情形，`verify` 恰好报告了带警告的那些表）；没有以 PostgreSQL 16 作为 s1 运行过（这台机器没有 PostgreSQL 16 的 `initdb`），也没有在 Docker 端到端测试中运行。TLS 连接、其他 PostgreSQL 版本、大数据量和吞吐、s1 与 s3 编码或排序规则不同、多级分区表、`snapshot.skip_ddl = true`、扩展，以及使用没有二进制格式的列类型的表。s3 在 `sync` 运行期间关机、崩溃或被回退，以及槽失效，只做过手工检查（见 [operations.md](operations.md) 第 6 节）。多库模式最多用七个库运行过；未覆盖：locale provider 是 ICU 的库、UTF8 以外的编码，以及库多得多的集群。`devsync` 中断后续传（拷贝中和建索引时杀进程、连接断开、两次运行之间源库改动、中间源表被重写、`--full`、`--table`、两个运行拷同一张表、`chunk_mb: 0`、为空且从未同步过的目标表）只在两台本地 PostgreSQL 18 上手工检查过，没有自动化的端到端测试。`pg_dump` 和 `pg_restore` 的进度日志（v0.1.9）只用 PostgreSQL 18 的工具在 PostgreSQL 18 上运行过，没有在大库上、也没有以真实的一分钟间隔运行过；这台机器上无法运行 race detector（没有 cgo）。
