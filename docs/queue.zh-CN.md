---
summary: '怎么用 queue 包把消息队列放在数据库里：在事务里推、取出并确认、处理失败或进程死掉时消息会怎样、表里存了什么、有多快，以及它的限制'
read_when:
  - 想把活儿丢到后台去做（发邮件、调 webhook、调别的服务），又不想上 Redis 或消息中间件
  - 被问到队列保证什么，或者进程死掉时消息会怎样
  - 被问到队列有多快，或者怎么让它更快
  - 改 queue/、internal/queuehook 或 writer.go 里的信号
audience: users
translatedFrom: 8181dfe4fed1
---

# 放在数据库里的队列

[English](queue.md) · 简体中文

`queue` 包把消息存在你数据库的一张表里：一个不会丢消息的 channel。一个 goroutine 推一条消息，另一个取出来、处理、确认。一条推进去并且提交了的消息会一直留在数据库里，直到被确认为止。崩溃和发版都不会丢它。`synchronous=FULL`（默认值）时断电也不会丢：这条消息和你数据库里任何一次提交一样牢靠。

它用来做那些不该让请求等着的活儿：发邮件、调 webhook、调别的服务。不用另外跑一个消息中间件，队列和你的数据在同一个文件里，所以也在同一份备份和同一份[副本](replication.zh-CN.md)里。

## 用法

```go
import (
	"database/sql"

	_ "github.com/liustack/sqlite"
	"github.com/liustack/sqlite/queue"
)

db, err := sql.Open("sqlite", "file:app.db?_pragma=journal_mode(wal)")
q, err := queue.New(ctx, db, "emails")

// 在某个请求里：
err = q.Push(ctx, db, []byte("welcome, ada"))

// 在一个和程序同寿命的 goroutine 里：
for {
	m, err := q.Pop(ctx) // 没有消息就等
	if err != nil {
		return // ctx 结束了
	}
	if err := send(m.Body); err != nil {
		m.Retry(ctx, time.Minute, err) // 一分钟后再来
		continue
	}
	m.Ack(ctx) // 处理完了：消息删掉
}
```

这段只是示意，没管 `Retry` 和 `Ack` 的错误。下面的 [worker](#一个-worker) 里有。

`"emails"` 是队列的名字。所有队列共用一张表 `liustack_queue`，第一次用的时候建。要换一张表用 `queue.Table("my_table")`。

## 和你自己的写入一起推

`Push` 接受数据库本身，也接受它的一个事务。在事务里推，事务提交时消息才在，事务回滚了就永远不会有：

```go
tx, err := db.BeginTx(ctx, nil)
if err != nil {
	return err
}
defer tx.Rollback() // Commit 之后它什么都不做
if _, err := tx.ExecContext(ctx, `INSERT INTO users(name) VALUES (?)`, name); err != nil {
	return err
}
if err := q.Push(ctx, tx, []byte(name)); err != nil { // 欢迎邮件
	return err
}
return tx.Commit()
```

任何一步出错事务都会结束，所以不会有用户存进去了却没有欢迎邮件，也不会有邮件发给一个根本没存进去的用户。数据库外面的队列给不了这一点：程序可能死在两次写入之间。

| `Push` 的选项 | 作用 |
| --- | --- |
| `queue.Delay(d)` | 过了 `d` 这条消息才能被取走。 |
| `queue.Key(k)` | 带同一个 key 的消息只有一条进得了队列。第二次用同样的 key 调 `Push` 什么都不做，返回 nil。消息在等、在处理的时候 key 一直占着，`Ack` 之后再占 7 天（之后要等这个队列的某次 `Pop` 把这一行删掉才放开），消息成了死信就一直占着。 |

## 一条消息会经历什么

`Pop` 给出最早的那条可取的消息，没有就等。取到消息的那次 `Pop` 一直拿着它，直到下面某一件事发生：

| 发生了什么 | 这条消息 | 这次尝试算不算数 |
| --- | --- | --- |
| `m.Ack(ctx)` | 处理完了，删掉（带 key 的去掉正文留 7 天）。 | |
| `m.Retry(ctx, delay, cause)` | 过了 `delay` 再被取走。`cause` 写进 `error` 列。 | 算 |
| `m.Release(ctx)` | 马上可以再被取走。给还没处理就要停下的进程用。 | 不算 |
| `m.Fail(ctx, cause)` | 留作死信：不会再发出去。 | |
| `Timeout`（5 分钟）之内上面哪个都没调：处理函数卡住了，或者进程死了 | 被之后的某次 `Pop` 再取走。 | 算 |

一次尝试从消息被取走的那一刻算起：进程在处理函数看到消息之前就死了，这次尝试也用掉了。尝试了 `MaxAttempts` 次（10 次），都没有以 `Ack` 或 `Release` 结束，消息就留作死信。这两个都是 `New` 的选项：`queue.Timeout(d)` 和 `queue.MaxAttempts(n)`。取同一个队列的每个进程都要给一样的值。

由此有三件事要知道。

- **一条消息可能来两次。** 投递是至少一次：处理函数把活儿干完了，进程却死在 `Ack` 之前，这条消息会再发一次。每次的 `m.ID` 都一样，`m.Attempt` 告诉你这是第几次。处理函数要写成跑第二遍也没有坏处。
- **`Timeout` 要设得比处理函数的耗时长，不然就续约。** 过了它，别的 `Pop` 就可以把消息取走，而第一个处理函数可能还在跑。`m.Deadline` 就是那个时刻：把它当作处理函数的截止时间传进去（`context.WithDeadline(ctx, m.Deadline)`）。需要更久的处理函数在那之前调 `m.Extend(ctx, d)`：时限改成从现在起的 `d`，`m.Deadline` 跟着变（用旧的 `m.Deadline` 做出来的 context 仍然在旧的时刻结束）。这次尝试接着算，不会再算一次。没有任何东西会替你自动续约：卡住的处理函数不会再来续，时限一过，别的 `Pop` 就可以把它的消息取走。有了 `Extend`，`Timeout` 可以设短，每次也只续一小段：进程死了以后，它手里的消息等最后一次定下的时限过了就会重新发出去，不用等到处理函数最长可能花的时间。
- **迟到的答复只在不得不拒绝的时候才被拒绝。** 如果消息已经被别的 `Pop` 取走，或者因为最后一次尝试超时被别的 `Pop` 标成了死信，`Ack`、`Retry`、`Fail`、`Release` 和 `Extend` 返回 `queue.ErrExpired`。这两件事都没发生的话，迟到的答复照样算数。

## 一个 worker

下面这个循环就是一个 worker 需要的全部：几个 goroutine，给处理函数一个截止时间，重试一次比一次等得久，停机时把手里的消息还回去。

```go
func work(ctx context.Context, q *queue.Queue, n int, handle func(context.Context, *queue.Message) error) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for range n {
		wg.Go(func() {
			for {
				m, err := q.Pop(ctx)
				if err != nil {
					if ctx.Err() == nil {
						errs <- err // 是数据库出错，不是停机
						stop()
					}
					return
				}
				hctx, cancel := context.WithDeadline(ctx, m.Deadline)
				err = handle(hctx, m)
				cancel()
				// ctx 结束了，答复也要写进去。
				bg := context.WithoutCancel(ctx)
				switch {
				case err == nil:
					err = m.Ack(bg)
				case ctx.Err() != nil:
					err = m.Release(bg) // 在停机：不是这条消息的错
				default:
					err = m.Retry(bg, time.Duration(m.Attempt)*time.Minute, err)
				}
				if err != nil && !errors.Is(err, queue.ErrExpired) {
					errs <- err // 答复没写进去：这条消息还会再来
					stop()
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	return <-errs
}
```

ctx 结束、处理函数都跑完之后，`work` 返回 nil。数据库出错时，它让其他 goroutine 停下，返回这个错误：记下来再启动一次 `work`，或者让程序退出。处理函数可能 panic 的话，外面要包一层 `recover`，不然 panic 会让整个程序退出，这条消息要等到 `Timeout` 才会再来。

## 一次取多条

`Pop` 加 `Ack`，每条消息要写两次。消费者很少却有大量积压的程序，或者处理函数本来就一次处理很多条的（一个请求发 100 个事件，一条 `INSERT` 写 100 行），可以一次写取走一批，再一次写确认一批：

```go
for {
	msgs, err := q.PopN(ctx, 50) // 等到第一条，最多取 50 条
	if err != nil {
		return // ctx 结束了
	}
	if err := sendAll(msgs); err != nil {
		for _, m := range msgs {
			m.Retry(ctx, time.Minute, err)
		}
		continue
	}
	expired, err := q.AckAll(ctx, msgs)
	// expired：这几条已经被别的 Pop 取走，会再处理一遍
}
```

处理一条消息要几毫秒的处理函数用不上它：那时候慢的是处理函数，几个 goroutine 各自 `Pop` 就跟得上。

| 调用 | 做什么 |
| --- | --- |
| `q.PopN(ctx, n)` | 没有可取的消息时和 `Pop` 一样等，然后把可取的里面最早的取走最多 `n` 条（上限 1000），按推进来的先后排。不会为了凑满 `n` 条而等。每一条都和 `Pop` 给的消息一样：`Ack`、`Retry`、`Fail`、`Release`、`Extend` 都可以单独对它用。 |
| `q.AckAll(ctx, msgs)` | 一次写确认这些消息（有的带 key、有的不带时是两次）。返回已经不在手里的那些：被别的 `Pop` 取走了，或者之前已经确认过、还回去过。 |
| `q.ReleaseAll(ctx, msgs)` | 把这些消息还回去，给要停下的进程用。这次尝试不算数。返回已经不在手里的那些。 |
| `q.ExtendAll(ctx, msgs, d)` | 把这些消息的时限改成从现在起的 `d`。返回已经不在手里的那些。 |

取走的消息在确认之前一直留在表里，所以进程死了，这一批不会丢。一批改变的是：一个消费者手里攥着多少条没确认的消息，而别的消费者看不到它们。

- **进程死了，它那一批要陪着等一阵。** 没有人能知道它死了，所以这一批里的每条消息都要等时限过去，而且都用掉了一次尝试。`Timeout` 设短一些，耗时长的活用 `ExtendAll`。
- **一批共用一个时限**，从 `PopN` 那一刻算起。排在最后的那条轮到它的时候，剩下的时间已经少了。处理耗时长的消息之前看一眼 `m.Deadline`，给还没处理的续约。
- **重复来的消息更多。** 进程死在最后那次 `AckAll` 之前的话，它已经处理过的每一条都会再发一次。
- **一条慢消息拖住它那一批。** 别的消费者闲着的时候，同批的其他消息也只能在内存里排在它后面等。
- **这一批在内存里。** `n` 限的是条数，不是字节数：正文大就少取几条。

所以：

- 处理函数要写成跑第二遍也没有坏处。`Pop` 也有这个要求，一批让这种事更常发生。
- `n` 按处理函数马上能开工多少条来定，10 到 100，不是越大越好。
- 重跑一条消息代价高的话，每处理完一条就 `Ack` 一条。这时只有取走是一次写。
- 一批是一件完整的活的话，干完了 `AckAll`，失败了对每条消息 `Retry`。
- 进程要停的时候，对还没处理的调 `ReleaseAll`。
- 不能做两遍的事（扣款、发出去收不回的消息）不要放在一批里跑。

**用掉过一次尝试的消息单独来。** 一批里只有从没被取走过的消息，或者每次取走后都用 `Release` 还回来的。时限过了的，或者用 `Retry` 还回来的，从那以后每次都单独发出去，`PopN` 也一样。所以一批里如果有一条消息每次处理都让进程崩溃，或者让整批失败，同批的其他消息只会陪它回来一次，各自单独来，不会跟着它一起变成死信。代价是速度：进程带着 100 条消息死掉以后，或者一批 100 条用 `Retry` 还回去以后，这 100 条是一条一条取走的，和 `Pop` 一样慢。另外 `MaxAttempts(1)` 时这一次就是唯一的一次：进程一死，它那一批的每条消息都成了死信，所以这时候不要成批取。

## 多个进程

同一台机器上打开这个数据库的所有进程，都可以往同一个队列推和取：一个 web 服务加一个 worker，或者发版时同时在跑的新旧两个版本。一条消息不会同时交给其中两个。

一个在等的 `Pop`，本进程推的消息马上拿到，别的进程推的一秒之内拿到。

## 这张表

这张表你可以随便读。每条消息是一行：

| 列 | 存的是什么 |
| --- | --- |
| `id` | 消息的编号，在这张表里不会再用第二次。 |
| `queue` | 队列的名字。 |
| `body` | 推进来的内容。 |
| `state` | 0 可取，1 已取走，2 已完成（为了 key 留着），3 死信。 |
| `run_at` | 1970 年以来的毫秒数：可取的消息什么时候能取，已取走的什么时候能被再取，已完成的什么时候删掉。 |
| `attempt` | 发出去过几次。 |
| `token` | 取走消息的那次 `Pop` 给它的一个数。只有知道这个数的才能确认这条消息。 |
| `error` | 最近一次 `Retry` 或 `Fail` 给的原因。最后一次尝试超时的话是 `queue: not confirmed in time`。 |
| `created_at`、`ended_at` | 什么时候推进来的，什么时候变成已完成或死信的。 |

```sql
-- 有多少在等，有多少是死信
SELECT queue, state, count(*) FROM liustack_queue GROUP BY queue, state;

-- 死信和它们的原因
SELECT id, attempt, error, datetime(ended_at/1000, 'unixepoch') FROM liustack_queue WHERE state = 3;

-- 让一条死信再试一次（在等的 Pop 一秒之内会发现它）
UPDATE liustack_queue SET state = 0, attempt = 0, run_at = 0, error = NULL, ended_at = NULL WHERE id = ? AND state = 3;
```

**它怎么保持不变大。** 确认过的消息直接删掉。带 key 的去掉正文留 7 天，之后由某次 `Pop` 删掉。死信永远不会自动删：它们就是要有人去看的东西。看过了自己删（`DELETE FROM liustack_queue WHERE state = 3 AND ended_at < ?`）。

不是死信的消息，不要去写它的 `state`、`token` 和 `run_at` 列。表名是占用的：如果已经有一张同名但列不一样的表，`New` 会失败。

## 有多快

linux/amd64 上每秒的消息数（就是[基准测试](benchmarks.zh-CN.md)用的那台机器：AMD EPYC 7B13 的 4 个核，WAL 文件不再变长以后，磁盘上一次提交的刷盘大约 0.4 ms），正文 100 字节，WAL 模式，每个 goroutine 不停地循环。`synchronous=FULL` 是默认值，这时 `Push` 返回时消息已经在盘上。三次里取中间那次：

| | `FULL`，1 个 goroutine | `FULL`，16 个 | `FULL`，64 个 | `NORMAL`，1 个 | `NORMAL`，16 个 | `NORMAL`，64 个 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `Push` | 1,845 | 13,065 | 41,585 | 13,011 | 63,487 | 113,680 |
| `Push`，一个事务里 1000 条 | 87,058 | | | 96,519 | | |
| `Pop` 加 `Ack` | 909 | 7,041 | 20,019 | 8,164 | 26,527 | 42,137 |
| `PopN` 加 `AckAll`，一次 10 条 | 7,672 | 31,418 | 48,841 | 26,882 | 55,328 | 63,748 |
| `PopN` 加 `AckAll`，一次 100 条 | 40,997 | 98,504 | 110,181 | 82,070 | 124,411 | 123,103 |
| 一边推一边取，两边各有这么多 goroutine | 610 | 5,630 | 16,088 | 4,958 | 20,918 | 31,334 |

这些数字说明了什么：

- **goroutine 越多，消息越多。** 一个 goroutine 每次写入都要自己付一次刷盘。很多 goroutine 可以分摊：驱动把它们的写入合在一起提交（[合并提交](group-commit.zh-CN.md)）。所以用几个 goroutine 去取，推就在请求所在的地方推。
- **取走并确认一条消息是两次写加一次读**，推一条是一次写。所以取比推慢。
- **一批不管有多少条，都是两次写加一次读。** 所以一个 goroutine 一次取 100 条，取到的消息是用 `Pop` 的 45 倍，64 个 goroutine 时是五倍多。一批的代价见[一次取多条](#一次取多条)。
- **让连接开着。** 不另外设置的话，`database/sql` 只留 2 个空闲连接，goroutine 比这多的时候，它会不停地关连接再开连接。`db.SetMaxIdleConns(n)`，`n` 不小于用数据库的 goroutine 数，在 Apple M4 上让 64 个 goroutine 取消息快到了 2.6 倍。
- **远在队列成为瓶颈之前，瓶颈是你的处理函数。** 这些循环拿到消息什么都不做。一个发邮件的处理函数要花几毫秒。

`go test -bench . ./queue` 可以在你的机器上跑这些测试（另一种设置用 `QUEUE_BENCH_SYNC=normal`）。

同样的循环在同一台机器上对 RabbitMQ、BullMQ 和 honker 跑出来的数字，以及它们各自有多安全，见 [queue-compared.zh-CN.md](queue-compared.zh-CN.md)。

## 限制

- **只在一台机器上。** 队列是一个 SQLite 文件里的一张表。别的机器上的程序够不着它。
- **不能一条发给多方。** 一条消息只给一次 `Pop`。要把一个事件发给几种处理方，就给每一种各建一个队列，各推一条。
- **顺序是大致的，不是严格的。** 消息按先来先出。同时有几个 `Pop`，或者有重试的时候，两条消息谁先处理都有可能。
- **没有定时计划。** `Delay` 只是推迟一条消息。没有东西会每小时推一条：那是你程序里一个调 `Push` 的定时器，如果有两个进程在跑它，用这个小时做 `Key`。
- **没有优先级。** 用两个队列，给紧急的那个多开几个 goroutine 去取。
- **死信要你自己管。** 消息成了死信不会有人通知你。在你监控程序的地方数一数它们（上面第一条查询）。
