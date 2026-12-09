# English

## Documentation index

Look a module up here before changing or debugging it, and add every new document to this index.

| Document | Describes |
|---|---|
| [gophant.md](gophant.md) | The original design specification (Chinese). The architecture, the five stages, the `gophant_meta` tables and the milestones. |
| [design_deviations.md](design_deviations.md) | Where the implementation differs from, or makes precise, the design specification, and why. Read this first if you compare the code with `gophant.md`. |
| [operations.md](operations.md) | The runbook: prerequisites on s1 and s3, the commands in order, the configuration reference, recovery. |
| [precheck.md](precheck.md) | The `precheck` stage: every rule, its severity, and the lessons learned. |
| [snapshot.md](snapshot.md) | The `snapshot` stage: slot and exported snapshot, schema import, the parallel copy, the progress log of `pg_dump` and `pg_restore` (since v0.1.9), restart and resume. |
| [cdc_applier.md](cdc_applier.md) | The `sync` stage: stream reader, transaction buffer, applier, exactly-once, positions and heartbeat, columns added on s1 (since v0.1.8). |
| [cutover_verify.md](cutover_verify.md) | The `cutover`, `verify` and `status` stages: lag zero, sequences, verification. |
| [multi_database.md](multi_database.md) | The multi-database mode (`databases.auto`, `gophant run`): finding the databases, one configuration and one slot per database, the combined precheck report, what gophant creates, the WAL that s1 keeps. |
| [devsync.md](devsync.md) | Server-to-developer partial sync (`gophant devsync`): read-only schema and size-capped recent data sync, incremental refresh with old-row pruning, DDL-diff table rebuilds, resuming an interrupted run, and coexistence with `s1 -> s3`. |
| [testing.md](testing.md) | Unit tests, the tests against a scratch server (`GOPHANT_TEST_PG`, `GOPHANT_TEST_PG_BIN`) and the Docker Compose end-to-end tests. |

Documents are bilingual: the complete English version comes first, the complete Simplified Chinese version second.

---

# 中文

## 文档索引

修改或排查某个 module 之前先在此查找，新增文档时也要加入本索引。

| 文档 | 内容 |
|---|---|
| [gophant.md](gophant.md) | 原始设计方案（中文）：架构、五个阶段、`gophant_meta` 表和里程碑。 |
| [design_deviations.md](design_deviations.md) | 实现与设计方案不同或更精确的地方及原因。对照 `gophant.md` 阅读代码时请先看这份。 |
| [operations.md](operations.md) | 运行手册：s1、s3 的前置条件、按顺序执行的命令、配置参考、故障恢复。 |
| [precheck.md](precheck.md) | `precheck` 阶段：每条规则、严重级别和经验教训。 |
| [snapshot.md](snapshot.md) | `snapshot` 阶段：复制槽与导出快照、表结构导入、并发拷贝、`pg_dump` 和 `pg_restore` 的进度日志（从 v0.1.9 起）、重启与续跑。 |
| [cdc_applier.md](cdc_applier.md) | `sync` 阶段：流读取、事务缓冲、回放器、exactly-once、位点与心跳、s1 新增的列（从 v0.1.8 起）。 |
| [cutover_verify.md](cutover_verify.md) | `cutover`、`verify`、`status` 阶段：lag 归零、序列、校验。 |
| [multi_database.md](multi_database.md) | 多库模式（`databases.auto`、`gophant run`）：发现数据库、每个库一份配置和一个槽、合并的预检报告、gophant 会创建什么、s1 保留的 WAL。 |
| [devsync.md](devsync.md) | 服务器到开发机同步（`gophant devsync`）：只读同步表结构与限流后的最新数据、大表增量刷新与删旧数据、DDL 变更自动重建、中断后续传以及与 `s1 -> s3` 共存说明。 |
| [testing.md](testing.md) | 单元测试、临时服务器上的测试（`GOPHANT_TEST_PG`、`GOPHANT_TEST_PG_BIN`）和基于 Docker Compose 的端到端测试。 |

文档为双语：先是完整的英文版，再是完整的简体中文版。
