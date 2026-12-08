---
summary: '怎么用 watcher 包把一张表每个提交了的改动交给你的代码：一个改动里有什么、保证什么、选项、多个进程、Stop 和 List、死掉的改动、要留意什么，以及代价'
read_when:
  - 想让搜索索引、缓存或别的服务跟一张表保持一致
  - 想在一张表每次插入、更新、删除之后跑代码，不管是谁写的
  - 被问到改动会不会丢、会不会来两次、会不会乱序
  - 迁移重建了或改名了一张被监视的表，或者 OnError 收到了 ErrChangesLost
  - 改 watcher/ 或 internal/queuewatch
audience: users
translatedFrom: 48d64ef3715f
---

# 监视一张表的改动

[English](watcher.md) · 简体中文

`watcher` 包把一张表每个提交了的改动交给你程序里的一个函数：每一行的插入、更新、删除，不管是谁写的。用它让搜索索引、缓存或别的服务跟这张表保持一致，不用去找、去改每一处写这张表的代码，进程死了也不丢一次写入。

想把改动推给浏览器、让索引或缓存跟上，或者在状态变化时发邮件，见[让变化实时显示](realtime.zh-CN.md)。

改动由触发器写下，和这一行在同一条语句里。所以改动在不在，和这次写入完全一致：提交了，改动就在。写入没提交，就没有改动。改动在数据库里等着，直到你的处理函数处理完，没有进程在处理的时候也一样等着。

## 用法

```go
w, err := watcher.New(ctx, db, "orders")
if err != nil {
	return err
}

// 在程序的整个生命周期里，放在单独的 goroutine 里跑：
err = w.Run(ctx, func(ctx context.Context, c *watcher.Change) error {
	return reindex(ctx, c) // nil：处理完了。返回错误或 panic：过一会儿再来
}, watcher.OnError(func(err error) { slog.Error("watch orders", "err", err) }))
```

`db` 是用 `sqlite.Open("app.db")` 打开的数据库，`"orders"` 是其中一张表。包是 `github.com/liustack/sqlite/watcher`。

`New` 给表装上触发器，装好了才返回：它返回之后提交的每次写入都有改动。从这时起，这张表一直被监视到 `Stop`，程序重启也一样。`Run` 把改动交给你的处理函数，最多同时 10 个，直到 ctx 结束。它返回的情形和 `queue.Consume` 一样（[让 Consume 跟着程序跑](queue.zh-CN.md#让-consume-跟着程序跑)），另外表不再被监视时也会返回（见下文）。

## 一个改动里有什么

```go
type Change struct {
	ID      int64           // 同一个改动每次来都一样：用它保证只处理一次
	Op      watcher.Op      // watcher.Insert、Update 或 Delete
	New     json.RawMessage // INSERT 或 UPDATE 之后的行，DELETE 时为 nil
	Old     json.RawMessage // UPDATE 或 DELETE 之前的行，INSERT 时为 nil
	At      time.Time       // 这一行写入的时间，精确到毫秒
	Attempt int             // 第一次是 1
	Error   string          // 上一次尝试的错误
}
```

`New` 和 `Old` 是 JSON 对象，带着主键的列，比如 `{"id":42}`，再加上你用 `Columns` 加的列。多数处理函数会按主键把这一行重新读一遍，按它现在的样子来做。

值和 SQLite 里存的一样，只有两种 JSON 装不下：BLOB 写成 `{"$blob":"<hex>"}`，无穷大的 REAL 写成 `{"$real":"inf"}` 或 `{"$real":"-inf"}`。`watcher.Values(c.New)` 把一行解成 `map[string]any`，值是 `int64`、`float64`、`string`、`[]byte` 和 `nil`。要解到结构体里，这类列用 `watcher.Blob` 和 `watcher.Real`：

```go
var row struct {
	ID    int64
	Photo watcher.Blob // 用 []byte 字段的话会要 base64
	Score watcher.Real // 用 float64 字段的话会拒绝 {"$real":"inf"}
}
err := json.Unmarshal(c.New, &row)
```

## 保证什么

- **提交了的写入一定有改动，没提交的写入一定没有。** 触发器在写这一行的同一条语句里写下改动，SQLite 把两者一起提交、一起回滚：事务回滚、语句失败、`ROLLBACK TO`、崩溃、掉电，两样都不会留下。
- **谁写的都算：** 本进程、驱动的别的进程，还有别的程序，比如 `sqlite3` 命令行。
- **至少一次。** 一个改动可能来两次，比如处理函数做完了活，进程却死了。用 `c.ID` 保证活只做一次。
- **不保证顺序。** 有多个 worker、多个进程，加上重试，两个改动可能按任意顺序来，同一行的两个改动也一样。按主键重新读这一行，或者比较 `At`。
- **表在被监视期间，什么都不会悄悄丢掉。** 没有 `Run` 在跑，改动就一直等。只有死掉的改动会走，在它死掉 30 天后（[死掉的改动](#死掉的改动)）。

## New 的选项

```go
w, err := watcher.New(ctx, db, "orders",
	watcher.On(watcher.Insert, watcher.Update), // 只要这几种写入，不写就是三种都要
	watcher.UpdateOf("status"),                 // UPDATE 设了 status 才算
	watcher.When("NEW.total > 0"),              // 这条 SQL 成立才算
	watcher.Columns("status", "total"),         // 主键之外还带上这些列
)
```

- **`When`** 就是触发器的 `WHEN`：可以用 `NEW`（INSERT 和 UPDATE 里）和 `OLD`（UPDATE 和 DELETE 里）。里面用了 `NEW`，就用 `On` 把 DELETE 去掉。它不能多用你程序里的东西：交给驱动的函数、排序规则、虚拟表模块都不行（`sqlite.WithFunction`、`WithAggregate`、`WithWindow`、`WithCollation`、`WithModule`）。别的程序写这张表时（比如 `sqlite3` 命令行）没有这些，它的写入会失败。表本身已经在用的（生成列、CHECK、索引、你自己的触发器里用到的）可以用：那样的程序本来就得有它们。`When` 写错了，`New` 报错，什么也不改。
- **`New` 的选项和表现在的一样时，什么都不写。** 选项不一样，它在一个事务里换掉触发器，最后一次 `New` 说了算。所有进程都用同样的选项，出自同一份代码。
- **表**必须是 main 库里的表，并且声明了主键。rowid 不算主键：`VACUUM` 可能改掉它，改动就指到别的行上去了。视图、虚拟表和临时表都会被拒绝。

## Run 的选项

| 选项 | 作用 |
| --- | --- |
| `watcher.Workers(n)` | 同时处理几个改动，每个在自己的 goroutine 里。不写是 10。 |
| `watcher.MaxAttempts(n)` | 一个改动最多来几次，之后就死掉。不写是 20。 |
| `watcher.MaxRun(d)` | 处理函数最多跑多久，到时取消它的 context。不写是 30 分钟。 |
| `watcher.OnError(f)` | 收到 `Run` 遇到后继续跑的错误，还有 `ErrChangesLost`。 |

处理函数的返回值和队列里一样（[一条消息会经历什么](queue.zh-CN.md#一条消息会经历什么)）：`nil` 表示处理完了。返回错误或 panic，n⁴ 秒后再来，最多等 24 小时。`watcher.RetryIn(d)` 过 d 再来，不计次数。`watcher.NoRetry(err)` 让改动立刻死掉。

`Run` 启动时检查一次表的触发器，之后每分钟一次。它在这些时候返回：

- ctx 结束、处理函数用完了收尾时间之后，返回 `ctx.Err()`。
- 任何进程里的 `Stop` 停止监视这张表之后，返回 `watcher.ErrStopped`。
- 表不在了，或者可能改了名，返回错误。
- 程序关掉了数据库，返回 `database/sql` 的错误。

## 多个进程

同一台机器上任意多个进程都可以对同一张表跑 `Run`，比如部署时新旧两份服务器。每个改动同一时刻只交给其中一个。它们分着处理这些改动，所以一张表只该有一个处理逻辑：两个程序各自用不同的处理函数对这张表跑 `Run`，会互相分走改动。要把一个改动送到两个地方，在同一个处理函数里两件事都做。想把改动推给自己的浏览器的进程，用这种方式拿不到全部改动，见[限制](realtime.zh-CN.md#限制)。

## Stop，以及找出忘掉的表

```go
err := watcher.Stop(ctx, db, "orders")
```

`Stop` 在一个事务里删掉表的触发器，这样它之后提交的写入就没有改动了，同时把表标成正在停止。然后删掉还没处理的改动，死掉的也删，最后删表的记录。它是永久的：在它之前就开始跑的 `Run`，不管在哪个进程，一分钟内返回 `watcher.ErrStopped`，不会把触发器建回来，哪怕这期间又有 `New` 重新监视了这张表。`Stop` 中途停下（比如 ctx 结束或进程挂了），表就一直处在正在停止的状态：`List` 能看到它，它的 `Run` 返回 `watcher.ErrStopped`，再调一次 `Stop` 或者对这张表 `New`，会把剩下的删完。没在被监视的表，它不碰。

被监视的表会一直攒着改动，直到处理函数处理掉。删掉了监视这张表的代码却忘了 `Stop`，改动就越攒越多。`watcher.List(ctx, db)` 列出每张被监视的表和它的积压，`watcher.Stats(ctx, db, "orders")` 给出其中一张：

| 字段 | 含义 |
| --- | --- |
| `Table`、`Since` | 表名，以及自上次 `Stop` 以来它第一次被监视的时间。 |
| `Waiting`、`Delayed` | 现在就能交出去的改动，以及在等重试的改动。 |
| `Held` | 处理函数正在处理的改动。 |
| `Dead` | 死掉的改动。 |
| `Expired` | 自表第一次被监视以来，死掉 30 天后被删掉的改动有多少。 |
| `MissedAt` | 发现触发器没了的时间（[什么时候会丢改动](#什么时候会丢改动)），直到某个带 `OnError` 的 `Run` 报告过它。没有就是零值。 |
| `Stopping` | `Stop` 删了触发器，但还没把改动删完。再调一次 `Stop` 或者 `New` 就能收尾。 |
| `OldestWait` | 等得最久的那个改动等了多久。它一直变大，说明没有 `Run` 跟得上。 |

## 死掉的改动

处理函数失败了 `MaxAttempts` 次，或者返回了 `NoRetry`，这个改动就死掉了。它不再交给处理函数，保留 30 天：

```go
dead, err := watcher.Dead(ctx, db, "orders", 100)           // 按 ID 列出前 100 个
more, err := watcher.Dead(ctx, db, "orders", 100, watcher.After(dead[99].ID))
n, err := watcher.Requeue(ctx, db, "orders", dead[0].ID)    // 修好处理函数之后
n, err = watcher.DeleteDead(ctx, db, "orders", dead[1].ID)  // 不要了：删的是改动，不是表里的行
```

死掉的改动到期后被删掉，并记进 `Stats().Expired`，正在跑的 `Run` 会把一个是 `watcher.ErrChangesLost` 的错误交给 `OnError`。和队列不同，被监视的表会留着每个死掉的改动直到到期，也从不因为没有 `Run` 来取就让改动死掉。

## 什么时候会丢改动

有两种情况会让这个包丢改动，两种都会经 `OnError` 告诉你，错误是 `watcher.ErrChangesLost`。遇到了就从表里把你要保持一致的东西重建一遍。

- **触发器没了。** SQLite 的 `ALTER TABLE` 做不了的迁移，会建一张新表，把行拷过去，删掉旧表，再把新表改名。删表会连带删掉它的触发器，之后的写入就没有改动了。表的记录还说它在被监视：下一次 `Run` 检查，或者程序重新启动时的 `New`，会把触发器建回来。记录里会一直留着发现触发器没了的时间，直到某个带 `OnError` 的 `Run` 报告过它，所以就算是 `New` 建回来的，或者进程先挂了，这件事也不会漏掉。在那之前 `Stats().MissedAt` 能看到它。
- **死掉的改动到期了**，在它死掉 30 天后。

用 `ALTER TABLE ... RENAME TO` 改名的表会把触发器一起带走，这些触发器会继续用旧名字写它的改动。这个包会删掉它们：对旧名字的 `New` 和 `Run` 返回一个错误，说这张表可能改了名。用新名字 `New` 来监视它，再对旧名字 `Stop`，把旧名字剩下的东西删掉。

## 要留意的地方

- **`REPLACE` 只产生一个 Insert。** `REPLACE` 和 `INSERT OR REPLACE` 撞上已有的行（撞主键、撞任何唯一约束或唯一索引都一样），会删掉旧行再插入新行，但 SQLite 不为这次删除触发 DELETE 触发器。所以只有一个 Insert，没有 Update，被删的那一行也没有 Delete。处理 Insert 时当作「这一行现在是这样」。用了 `On(watcher.Update)` 或 `UpdateOf` 的，这种写入一个改动都收不到：改用 `INSERT ... ON CONFLICT DO UPDATE`，它会产生 Update。
- **`New` 是这条语句刚写完时这一行的样子**，同一个事务里后面的语句或你自己的触发器可能还会改它。一个在每次 UPDATE 后设置 `updated_at` 的触发器会再产生一个改动，第一个改动里的 `updated_at` 还是旧的。按主键重新读这一行，并用 `UpdateOf` 把这类列排除掉。
- **处理函数自己写这张表，会给自己产生改动。** 用 `UpdateOf` 或 `When` 把它们排除掉，否则处理函数会处理它自己写的东西。
- **一次写很多行，就有同样多的改动。** 一条 `UPDATE` 改一百万行，就在它的事务里写一百万个改动。用 `UpdateOf` 和 `When` 缩小范围。
- **超过 2^53 的整数**解到 `float64` 或 `any` 里会丢掉位数。解到 `int64` 里，或者用 `watcher.Values`，或者用 `json.Decoder.UseNumber`。
- **不是合法 UTF-8 的 TEXT**，坏掉的字节会变成 U+FFFD，Go 的 JSON 就是这么解的。
- **BLOB 写成 hex 长度翻倍。** 用 `sqlite.WithLimit` 限制了 `LENGTH` 时，一个大 BLOB 可能让改动太长，这次写入也就失败了。
- **写这张表的别的程序需要 SQLite 3.38 或更新的版本**，因为要用 `json_object`。更老的版本写这张表会失败。
- **整库替换**，比如从副本恢复或者用备份 API，不为替换进来的行产生改动。
- **和复制一起用时**，在 `replica.Start` 之后再调 `New`，因为 `replica.Start` 要求在它之前数据库没被写过。

## 这些表

改动是一个名为 `watcher:<表名小写>` 的队列里的消息，存在队列的表 `_liustack_queue` 里（[这两张表](queue.zh-CN.md#这两张表)）。`queue.New` 拒绝以 `watcher:` 开头的名字。每张被监视的表的记录是 `_liustack_watch` 里的一行。触发器的名字是 `_liustack_watch_<表名的 hex>_ins`、`_upd` 和 `_del`。想看可以读，但只通过这个包去改。

## 代价

每个改动是在 `_liustack_queue` 里多写一行，带着它的三个索引，和这次写入在同一个事务里：一条语句写了被监视的表多少行，就再多写多少行。每个改动在处理函数处理完之前都存在数据库里，大小约是它带的那些列。

写一张被监视的表，和别的写入一样会被[合并提交](group-commit.zh-CN.md)合并。在 Apple M4 上，64 个 goroutine 每次调用插入一行，没被监视的表每秒约 62 万行，被监视的表约 22 万行，因为每一行还要写它的改动。在同一个进程里，写入提交后约 0.2 毫秒处理函数就拿到改动（中位数，50 次写入里最长 0.6 毫秒）。
