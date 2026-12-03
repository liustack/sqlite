---
summary: '怎样用 replica 包把数据库复制到 S3 协议存储，怎样在新机器上或回到更早的时间把它取回来，机器没了会怎样、存储花多少钱，复制给程序带来的变化，以及它的边界'
read_when:
  - 给数据库配复制，或者恢复数据库
  - 被问到复制器保证什么，或者存储断开时会怎样
  - 被问到机器没了数据会怎样，或者复制在 R2 上花多少钱
  - 坏发布之后回滚，或者把复制中的数据库搬到另一台机器
  - 改 replica 面向用户的行为
translatedFrom: 3e8f337658ec
---

# 复制

[English](replication.md) · 简体中文

`replica` 包把数据库复制一份到 S3 协议存储（AWS S3、Cloudflare R2、MinIO 等），比线上文件晚一秒左右。机器丢了，丢的是几秒的写入，不是整个库。它跑在你的程序里，不用另外部署进程。副本的布局和 Litestream 一样，`litestream restore` 也能把它恢复出来。

## 开始

照常打开数据库，然后在任何东西写它之前调用 `replica.Start`：

```go
db, err := sqlite.Open("app.db")
if err != nil {
	return err
}
defer db.Close()
if err := replica.Start(ctx, db, replica.Store{URL: url}); err != nil {
	return err
}
```

推荐用 `sqlite.Open`。用 `database/sql` 打开的数据库一样能用：

```go
db, err := sql.Open("sqlite", "app.db")
if err != nil {
	return err
}
defer db.Close()
if err := sqlite.OptimizePool(db); err != nil { // 可选：连接池设成 sqlite.Open 那样
	return err
}
if err := replica.Start(ctx, db, replica.Store{URL: url}); err != nil {
	return err
}
```

就这些：比不复制只多一行。库名只出现在打开它的那一行里，`db.Close()` 结束复制。打开数据库后马上调用 `Start`，放在迁移和 `queue.New` 之前：如果本进程的语句在它之前经这个驱动写过这个库文件，`Start` 会报错，这样顺序写错在程序第一次运行时就会暴露。算进去的是进程第一次打开这个文件以来、没在复制时的每一次写入，经任何一个 `*sql.DB`，包括已经关掉的，也包括 `db.Close` 结束复制之后、某个还在用的连接又写的：之后同一进程里再 `Start` 就会报错。DSN 里的 `PRAGMA` 设置，比如 `_pragma=user_version(3)`，不算写入。别的数据库的连接用 `ATTACH` 挂上这个文件、写完又 DETACH 的写入，检查不到。

存储连不上、另一个进程正在复制同一个文件、库不在 WAL 模式（比如用 `_pragma=journal_mode(delete)` 打开的，`sqlite.Open` 和 `sql.Open` 默认用 WAL）、内存库或只读打开的库，`Start` 也会报错。连接器被别的包包过一层（调用追踪类的包会这样做）的 `*sql.DB`，`Start` 也会报错，和 `sqlite.OptimizePool` 一样。

`Start` 返回之前什么都不要写。本进程在它之前写，它会报错。它把副本恢复进新库时持有写锁，每 GB 大约一秒：别的进程这时的写入要等它，等得比自己的 busy timeout 还久就会报 `database is locked`。

`Store.URL` 的格式是 `s3://bucket/path`，每个数据库一个路径。查询参数支持 `endpoint`（默认 `https://s3.<region>.amazonaws.com`）和 `region`（默认取 `AWS_REGION`，没设就用 `us-east-1`）。R2 用 `region=auto`：

```
s3://my-bucket/app.db?endpoint=https://<account>.r2.cloudflarestorage.com&region=auto
```

明文 `http://` 地址在 `localhost`、`127.0.0.1` 和 `::1` 上直接能用，比如你笔记本上的 MinIO。别的主机，比如另一个容器里的 `http://minio:9000`，要设 `Store.AllowHTTP`。`Store.URL` 为空会报错，而不是关掉复制：不想复制就别调用 `replica.Start`。

凭证默认从 `AWS_ACCESS_KEY_ID`、`AWS_SECRET_ACCESS_KEY` 和 `AWS_SESSION_TOKEN` 读取，也可以设 `Store.Credentials`：固定密钥用 `replica.StaticCredentials`，或者自己实现 `CredentialsProvider`（比如把 AWS SDK 的实例角色凭证包一层）。复制器的任何错误、状态和日志里都不会出现密钥或会话令牌。

`Start` 可能要改的选项：

| 选项 | 默认 | 作用 |
| --- | --- | --- |
| `replica.SyncInterval(d)` | 1s | 多久把已提交的变更复制进暂存目录一次。越长上传越少，机器没了丢的写入也越多 |
| `replica.Retention(d)` | 24h | 恢复至少能回到多久以前。每隔 `Retention` 或每天上传一次整库快照，取更频繁的那个 |
| `replica.StagingLimit(n)` | 1 GiB | 已暂存但没上传的变更超过这个大小时停下暂存（比如存储断开时） |
| `replica.Logger(l)` | `slog.Default()` | 接收复制自己做的事（一次恢复、一份整库）和后台工作的错误 |

## 新机器

新机器上跑同样这几行。`sqlite.Open` 会建出一个空库，`Start` 发现库是空的、副本里有数据，就在返回之前把副本的最新状态恢复进这个库，做恢复会做的每一项核对（见[下文](#恢复)）。日志里多一行：

```
level=INFO msg="replica: restored the database" db=/srv/app.db url=s3://my-bucket/app.db txid=0000000000000722 took=4.1s
```

「空」指库里没有数据：连同 WAL 里的内容一起看，`sqlite_schema` 里什么都没有（没有表、索引、视图或触发器），除第一页外没有别的页。`user_version` 和 `application_id` 不算，所以 DSN 可以设它们，每个连接打开时都设也行：恢复出的库用副本里的值。用副本替换它不会丢任何东西。SQLite 会让恢复出的库带上新库的 schema 版本和修改计数，所以它的第一页和副本的不同：`Start` 把这一页作为副本的下一个状态上传，而不是整个库。URL 的路径写错了会指向一个空副本，`Start` 分不清这和第一次启动，会在那里开一个新副本：看一眼日志里那行的 URL。桶、endpoint 或凭证写错都会报错。

迁移在每台机器上都放在 `Start` 返回之后跑：先跑的迁移会在新库里建表，`Start` 就没法再把副本恢复进来，只能报 `replica.ErrDiverged`。另一个进程跑的迁移也一样，比如服务启动前先跑的一条命令：它也要同样打开数据库并先调用 `replica.Start`，再迁移、再关掉，或者等服务的 `Start` 返回之后再跑。

如果副本的页大小和新库不同（比如 8192 字节对默认的 4096），恢复出的库用新库自己的页大小，并作为副本的下一个状态整库上传，日志里有一条警告。想保留 8192，打开数据库时加 `_pragma=page_size(8192)`。

## 对你的程序有什么变化

- **写入从不等 S3。** 提交先复制进数据库旁边的暂存目录（`app.db-replica/`），再在后台上传。存储慢了或断了，写入既不变慢也不会失败。
- **数据库保持 WAL 模式，检查点由复制器来做。** 复制运行期间，`PRAGMA wal_checkpoint`、设置 `wal_autocheckpoint`、WAL 以外的 `journal_mode` 和 `locking_mode=EXCLUSIVE` 都会报错，`Start` 之前就打开的连接和之前准备好的语句也一样。WAL 每增长 4000 帧（4 KiB 页约 16 MB），复制器做一次检查点。WAL 超过 `_wal_limit`（默认 64 MiB）后，检查点最多等读者 100 ms，好让 WAL 从头开始，和驱动对没开复制的数据库做的一样（[architecture.zh-CN.md](architecture.zh-CN.md#wal-长度的上限)）。读事务还在用的帧会留着，所以一个永远不结束的读会让 WAL 变长。做快照和整库拷贝时复制器会像别的读者一样把整个库读一遍，这期间的写入会让 WAL 变长。在库大或磁盘慢时，增长量会超过 4000 帧。
- **只跟踪本进程里这个驱动的写入。** 如果别的进程（比如 sqlite3 命令行或别的程序）写了文件还做了检查点，复制器会发现自己漏掉了变化，暂存一份整库，并记进日志。数据不会丢，但整个文件得重新上传一次。
- **WAL 或数据库同步失败要传一份整库。** 两种失败都会停掉 WAL，复制器只知道它停了。WAL 同步失败时，从 WAL 截掉的写入可能已经上传。数据库同步失败时什么都没截。不管哪种，WAL 恢复后复制器都会暂存一份整库，并记进日志（[architecture.zh-CN.md](architecture.zh-CN.md#wal-或数据库同步失败时)）。
- **同一时刻只有一个进程能复制同一个数据库文件，**一个进程里每个文件也只能 `Start` 一次。第一个还在跑时，第二个会失败。
- **复制中的文件不能被 ATTACH。** 无论是从别的数据库的连接还是这个文件自己的连接，对它执行 `ATTACH` 都会失败，因为通过 `ATTACH` 写入会绕过复制器。反过来，有连接 ATTACH 着这个文件时，`Start` 会失败。
- **磁盘：**暂存目录放着没上传的变更和最近一份整库。要为 `StagingLimit`、最大的事务、一份快照和最大一次合并留出空间。等待上传的数据超过 `StagingLimit` 后暂存才停下，所以最后那次暂存（比如一个大事务）可能会超出上限。快照和合并也会临时用这个目录。一份快照需要一份整库大小。合并会先把全部输入文件（最多 256 个）下载下来，再在旁边写合并结果，所以一个每分钟都改写大部分页的数据库，每小时合并时可能需要多份整库的空间。新机器上的恢复在进行时还要多一份整库的空间。
- **CPU：**复制每次提交，会在写入方这边多花一点。数字见[基准测试](benchmarks.zh-CN.md#复制)。

## 副本落后多少

存储正常、没有积压时，副本通常比最后一次提交晚 `SyncInterval` 加一次上传。文件一个一个上传，合并或快照运行时也会暂停，所以在存储断开之后，或者存储离得远时，副本会落后更多。

如果某次写入必须先落到存储才能继续，调用 `replica.Sync`：它没有报错地返回时，调用之前提交的内容都已经在存储里了。它返回的 `Point` 指的就是这个状态，以后恢复可以回到它：

```go
p, err := replica.Sync(ctx, db)
```

`Point` 有 `TXID` 和 `Time`。TXID 给副本里的文件编号，方式和 Litestream 一样：每复制进暂存目录一次就占一个 TXID，装着上一次复制之后的全部提交。恢复点落在文件边界上，不是逐次提交。

## 健康

`replica.Status` 返回一个 `replica.State`，说明数据库的复制到了哪里：副本里最新的状态，还没进副本的最早那次提交等了多久，等着上传的字节数，以及是什么让副本落后。健康检查这样写：

```go
s, err := replica.Status(db)
if err != nil || s.Err != nil || s.Lag > time.Minute {
	w.WriteHeader(http.StatusServiceUnavailable)
}
```

没有东西拖住副本时 `s.Err` 是 nil。否则它是最近一次上传的错误，暂存停下时是匹配 `replica.ErrStagingFull` 的错误，上传彻底停下时是匹配 `replica.ErrConflict` 的错误。`sqlite.Stats()` 在 `Replica` 里给出同样的数字，适合整页的状态页（[stats.zh-CN.md](stats.zh-CN.md)）。

## 关停

`db.Close()` 结束复制：它把剩下的暂存起来、做检查点、上传，总共最多 10 秒。先停止接请求，让最后的写入都进来：

```go
srv.Shutdown(ctx) // 先停止接请求
db.Close()        // 复制跟着结束，上传剩下的
```

来不及上传的留在暂存目录，`db.Close` 的错误会写明还剩多少字节，下次 `Start` 先传它们。如果暂存曾因 `StagingLimit` 停下，`db.Close` 先上传已暂存的文件，再把之后提交的内容作为整库暂存，并在这同样的 10 秒内上传。如果存储仍然连不上，错误匹配 `replica.ErrStagingFull`，下次 `Start` 再暂存并上传这份整库。`db.Close` 时还在用的连接照常能用：它们之后提交的内容留在本地库里，下次 `Start` 会复制它们。

关掉同一个文件的另一个 `*sql.DB` 不会结束复制：只有交给 `Start` 的那个会。

## 机器没了的时候

坏单块盘，有 VPS 底下的 RAID 或多副本云盘兜着。副本防的是更少见的情况：整台机器连同它的盘一起没了。新机器可以从副本恢复，拿回直到大约最后一秒的每一次提交。最后那一秒里如果有提交，就是还没来得及上传的那些。

用 `TestLostOnKill` 实测（[bench/README.md](../bench/README.md)）：一个进程用默认设置复制到 Cloudflare R2，同时多个 goroutine 插入行，然后发 SIGKILL 让上传立刻停住，和机器突然没了一样。之后在同一台机器上恢复副本，和进程已确认的每条写入对比。环境：Apple M4，家里的网络连 R2，每次杀之前写 10 秒：

| 每秒写入 | 杀的次数 | 已确认但不在副本里的写 | 副本里最新一条写在杀之前多久 | 恢复 |
| --: | --: | --: | --: | --: |
| 100 | 5 | 84 到 94，有一次 290 | 0.86 到 0.95 秒，有一次 2.9 秒 | 4.0 到 5.6 秒 |
| 1,000 | 5 | 867 到 951 | 0.87 到 0.95 秒 | 6.7 到 7.3 秒 |

那一次丢得多，是因为有一次上传比较慢。一秒窗口成立的前提是上传跟得上写入：每秒 1,000 行小数据时，WAL 每秒只长约 0.1 MB。64 个 goroutine 全速写（每秒 25 万到 33 万行，30 到 40 MB/s）时，家里的网络跟不上，SIGKILL 时还积压着 300 到 390 MB，那 10 秒的写入几乎全丢。VPS 到存储的带宽比家里的网络大，但存储仍然要接得住数据库的写入速度。

作为对比，托管 Postgres 的默认配置：

- **Amazon RDS 单可用区**每 5 分钟上传一次事务日志，所以实例没了通常最多丢 5 分钟的写入。恢复要手动触发，耗时约 10 分钟到几小时（[AWS](https://aws.amazon.com/blogs/database/amazon-rds-under-the-hood-single-az-instance-recovery)）。
- **Supabase** 每天备份一次，除非另付钱开时间点恢复，那时最坏丢 2 分钟（[Supabase](https://supabase.com/docs/guides/platform/backups)）。
- **同步备机**（RDS 多可用区）需要多一台实例且提交更慢，复制退回异步或者等待被中途打断时仍然会丢提交（[MySQL](https://dev.mysql.com/doc/refman/8.4/en/replication-semisync.html)、[PostgreSQL](https://postgresql.org/message-id/FDE157D7-3F35-450D-B927-7EC2F82DB1D6%40amazon.com)）。

某次写入连这种情况也不能丢时，回复请求之前调用 `replica.Sync`：它没有报错地返回时，这次写入已经在存储里了。

### 在 R2 上花多少钱

有写入时，数据库大约每秒上传一个文件，空闲时一个也不传，另外每分钟和每小时各合并一次。R2 把每次上传算作一次 A 类操作：每月免费 100 万次，超出后每百万次 4.5 美元，下载免费（[R2 价格](https://developers.cloudflare.com/r2/pricing)）。一个 30 天里每秒都有写入的库约上传 260 万次，花约 7 美元。写入时间累计不到约 11 天的库都在免费额度内。`replica.SyncInterval(3 * time.Second)` 也能让任何库留在免费额度内，窗口随之变成约 3 秒。

## 存储断开时

写入照常进行，变更在暂存目录里累积。遇到临时错误（无响应、5xx、429）的请求会在一两秒内最多重试两次，存储偶尔断连接或短暂回 503 不会让任务失败。之后整项任务会拉长间隔重试，每次失败后等得更久，最长间隔一分钟，每次失败都记进日志。

已暂存的变更超过 `StagingLimit` 后，暂存停下，日志里有一条匹配 `replica.ErrStagingFull` 的错误，`Status` 里也能看到。检查点照做，所以 WAL 不会因为存储断开而变长。等存储恢复、暂存文件传完，复制器会上传一份整库，然后从它接着暂存。暂存停下期间写入的变更没有各自独立的恢复点。如果存储断开期间机器也丢了，没传上去的变更就跟着丢了：存储连不上时，任何设计都保不住它们。

## 坏发布之后回滚

要把数据库带回坏发布或出错的迁移之前的样子，在程序停着时做（写成一个一次性命令，或者程序的一个开关）：

1. 停掉程序。它的 `db.Close` 会把最后的写入传上去。
2. 把库挪开，它会原样留着，再恢复你要的状态：

```go
for _, s := range []string{"", "-wal", "-shm", "-replica"} {
	os.Rename("app.db"+s, "app.db.before"+s) // 不存在的文件直接跳过
}
p, err := replica.Restore(ctx, "app.db", store, replica.At(t))
```

3. 照常启动程序。`Start` 发现这是恢复出来的库，把它作为副本的下一个状态上传一次，并记进日志。之后副本从恢复的状态接着走，之后的那些状态仍留在副本的历史里。

`replica.At(t)` 选 `t` 之前那一刻的状态。`Sync` 返回的 `Point` 可以精确选中一个：`replica.AtTXID(p.TXID)`。旧库还有任何东西留在原处时，`Restore` 会报错，并列出还在的文件。旧库的东西一样不丢：副本还没有的写入（停下时没传完的）都在 `app.db.before` 里。想撤销这次回滚，用回滚之前的时间再走一遍这三步，或者把 `app.db.before*` 挪回来，再调用一次 `replica.Replace`（见[下文](#手工放进来的库)）。

第 3 步只在恢复之后没人写过副本时才会接管副本。如果另一台机器写过（程序没有处处都停掉），`Start` 报 `replica.ErrDiverged`，什么也不传。

## 换机器

先停掉旧机器上的程序：它的 `db.Close` 会把最后的写入传完。然后在没有这个库的新机器上启动程序：`Start` 会把副本恢复进来，和[新机器](#新机器)一样。

如果新程序起来时旧程序还在跑，两边中的一个下次上传时会被拒绝，并以 `replica.ErrConflict` 停止上传（见[边界](#一个副本只能有一个复制器)）。它的写入留在它本地的库里。

## 确认备份能恢复

从没恢复过的备份，不知道算不算备份。`replica.Verify` 把副本恢复到一个临时文件，做恢复会做的每一项核对，然后删掉它：

```go
p, err := replica.Verify(ctx, store)
```

它只读副本，所以可以在任何地方、任何时候、程序照常运行时跑。它要在 `os.TempDir()` 里有一份整库的空间。时不时跑一次，放在单独的任务里。

## 恢复

`replica.Restore(ctx, "app.db", store)` 从副本重建数据库，之后接着从它复制：最新的状态，或者 `replica.At`、`replica.AtTXID` 选的状态。它下载最新的合适快照以及它之后的每个文件，核对每个文件自身的校验和、应用后数据库的校验和，以及当前文件正好接在上一个文件结尾时应用前数据库的校验和。接着它对结果跑 `PRAGMA integrity_check`，全部通过后才把数据库放到位。它从不覆盖已有的数据库，在已有的 WAL、日志或暂存目录旁边也不写。在程序停着时跑它。

下一次 `Start` 从恢复出的库接着走：恢复到最新状态后什么都不用传，恢复到更早的状态后做[第 3 步](#坏发布之后回滚)那次上传。

`replica.RestoreFile(ctx, "copy.db", store)` 做一份拷贝，拿来查看或交给别人，核对和 `Restore` 一样。它从不覆盖文件，旁边也不留任何东西。更早状态的拷贝永远不会接管副本：对它调用 `Start` 会报 `replica.ErrDiverged`。

## 手工放进来的库

数据库和副本走岔了时，`Start` 报 `replica.ErrDiverged`，错误里写明两边各在哪里，以及接下来的两条路。这发生在新机器上有东西在 `Start` 之前写了库（迁移、测试、别的进程），库被手工导入、修复或拷进来之后，或者另一台机器写过副本时。

多数时候你要的数据在副本里。那就停掉程序，把库、它的 `-wal` 和 `-replica` 目录挪开，再启动，并且在任何东西写库之前调用 `Start`，迁移也算，别的进程跑的迁移也算：`Start` 会把副本恢复回来。

只有确定要以本地这个库为准、丢掉副本里在它之后的内容时，才用 `replica.Replace` 代替 `replica.Start` 调用一次：

```go
err := replica.Replace(ctx, db, store)
```

它把整个库作为副本最新的状态上传。副本里之前的状态在 `Retention` 之内还能恢复，过了就没了。副本本来就能导出这个库时，`Replace` 就是 `Start`，所以留在代码里的 `Replace` 不会再多传什么。本地库一张表都没有、而副本里的库不止一页时，`Replace` 会拒绝：这多半是误建了一个新库。

## 几个库

每个文件一次 `Start`，各用自己的路径：这里 `urlOf` 给出路径，比如 `events.db` 对应 `s3://my-bucket/events.db`。

```go
for _, name := range []string{"app.db", "events.db"} {
	db, err := sqlite.Open(name)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := replica.Start(ctx, db, replica.Store{URL: urlOf(name)}); err != nil {
		return err
	}
}
```

每个复制器有自己的 goroutine、暂存目录和存储连接。机器没了之后，每个文件各自恢复，所以几个文件之间可能差最多一秒。

## 边界

### 一个副本只能有一个复制器

一个副本只能有一个进程往里写。

- **同一台机器上，按单个数据库文件强制保证。** 同一个文件上的第二个 `Start` 会报错。它挡不住两个不同的文件（比如数据库的一份拷贝）复制到同一个 URL。
- **跨机器要靠你的程序保证。** S3 没法把写入限制在租约持有方，所以没有哪个复制器能在 S3 上保证这一点，包括 Litestream。
- **复制器能发现的。** 每个文件只在键还不存在时才上传，所以同一段历史出来的第二个复制器第一次上传就会被拒绝，并以 `replica.ErrConflict` 停下。上传前如果已经 5 分钟没核对过，复制器还会核对副本是不是还停在它离开的位置。这两项加起来，能在正常运行时和其中一方连不上存储之后发现第二个复制器。
- **可能漏掉的。** 某些竞争会漏过这些检查，比如新机器接管时旧机器还在跑，而新机器恰好在不巧的时刻合并并删掉了旧机器要撞上的文件。这时副本里可能混进两段历史。恢复会核对每个校验和，所以不会拼出一个混合的库，但可能报错，也可能恢复成旧机器的历史。
- **把数据库搬到另一台机器时：**先停掉旧程序，再启动新的（见[上文](#换机器)）。

`Start` 会检查存储是否拒绝向同一个键做第二次写入（`If-None-Match`）。如果不拒绝，`Start` 会报 `replica.ErrNoConditionalWrites`，除非用选项 `replica.SingleWriter()` 表明你的程序保证只有一个进程在复制。

### 按时间恢复

`At` 按文件头里的时间选文件，时间来自暂存它的那台机器的时钟。恢复会核对每一层里第一个被跳过的文件，之后的文件直接信它的时间，和 `litestream restore` 一样。如果那台机器的时钟往回拨过，按时间恢复可能得到比要的时间稍早或稍晚的状态。按 TXID 恢复和恢复到最新状态不看时间。

### 没有做的

- 没有客户端加密：加了 `litestream restore` 就读不了。数据走 HTTPS，静态加密用存储桶自己的。
- 没有只读副本，不支持别的存储类型，没有命令行工具。
- 复制是异步的：提交在到达存储之前就返回了。

## 存储里有什么

`s3://bucket/path` 的副本把 LTX 文件存在 `path/` 下：第 0 层每复制进暂存一次存一个文件，第 1 层每分钟合并一次新的第 0 层文件，第 2 层每小时合并一次第 1 层文件，第 9 层放快照。第 0 层文件在被第 1 层收进去 30 分钟后删除。从那以后，那个第 1 层文件里面的单个 TXID 不能再恢复。恢复到这个范围内的某个时间，得到的是那个时间之前最后一个文件结尾时的状态：通常最多早一分钟，存储断开之后会更多，因为一次合并会把断开期间暂存的全部收进去。副本保留早于 `Retention` 截止点的最新那份快照以及它之后的所有快照，删掉更早的快照和只有它们用得到的文件。

空闲的数据库在这些工作做完后不再发请求。有写入的数据库每个 `SyncInterval` 上传一个文件，WAL 每增长 4000 帧再传一个，每次调用 `Sync` 也传一个，外加合并。

`litestream restore` v0.5.18 在副本还能恢复的每个点上都能恢复出完全一样的数据库，按 TXID 恢复和按两边都接受的时间恢复都一样。测试会核对这一点（[testing.md](testing.md#the-s3-client-and-the-replica)，英文）。

## 存储

复制器在 MinIO 上测试过。AWS S3 和 Cloudflare R2 支持它要的条件写入。任何讲 S3 API、用 SigV4 签名，且 PUT 和分片上传完成请求都支持 `If-None-Match: *` 的存储都一样能用。不支持条件写入的存储，传 `replica.SingleWriter()`，自己保证只有一个进程在复制。
