---
summary: 'How to keep a queue of messages in the database with the queue package: push in a transaction, pop and confirm, what happens to a message when its handler fails or the process dies, what the table holds, how fast it is, and its limits'
read_when:
  - Sending work to the background (emails, webhooks, calls to another service) without Redis or a broker
  - Asked what the queue guarantees, or what happens to a message when the process dies
  - Asked how fast the queue is, or how to make it faster
  - Changing queue/, internal/queuehook or the signal in writer.go
audience: users
---

# A queue in the database

English · [简体中文](queue.zh-CN.md)

Package `queue` keeps messages in a table of your database: a channel that does not lose what was sent. One goroutine pushes a message, another pops it, handles it and confirms it. A message that was pushed and committed stays in the database until it is confirmed. A crash or a deploy does not lose it. A power loss does not either with `synchronous=FULL`, the default: the message is as durable as any commit of your database.

It is for work a request should not wait for: sending an email, calling a webhook, calling another service. There is no broker to run, and the queue is in the same file as your data, so it is in the same backup and the same [replica](replication.md).

## Use

```go
import (
	"database/sql"

	_ "github.com/liustack/sqlite"
	"github.com/liustack/sqlite/queue"
)

db, err := sql.Open("sqlite", "file:app.db?_pragma=journal_mode(wal)")
q, err := queue.New(ctx, db, "emails")

// Somewhere in a request:
err = q.Push(ctx, db, []byte("welcome, ada"))

// In a goroutine that runs for the life of the program:
for {
	m, err := q.Pop(ctx) // waits for a message
	if err != nil {
		return // ctx is done
	}
	if err := send(m.Body); err != nil {
		m.Retry(ctx, time.Minute, err) // again in a minute
		continue
	}
	m.Ack(ctx) // handled: the message is gone
}
```

This sketch leaves the errors of `Retry` and `Ack` out. The [worker](#a-worker) below has them.

`"emails"` is the name of the queue. All queues share one table, `liustack_queue`, made on first use. `queue.Table("my_table")` gives another table.

## Push with your own write

`Push` takes the database, or a transaction of it. In a transaction the message is there when the transaction commits, and never if it is rolled back:

```go
tx, err := db.BeginTx(ctx, nil)
if err != nil {
	return err
}
defer tx.Rollback() // does nothing after Commit
if _, err := tx.ExecContext(ctx, `INSERT INTO users(name) VALUES (?)`, name); err != nil {
	return err
}
if err := q.Push(ctx, tx, []byte(name)); err != nil { // the welcome email
	return err
}
return tx.Commit()
```

Each error ends the transaction, so there is no user without a welcome email and no email for a user that was never saved. A queue outside the database cannot give this: the program can die between the two writes.

| Option of `Push` | What it does |
| --- | --- |
| `queue.Delay(d)` | The message is not taken until `d` has passed. |
| `queue.Key(k)` | Only one message with this key gets into the queue. A second `Push` with the same key does nothing and returns nil. The key stays taken while the message waits or is handled, for 7 days after its `Ack` (and then until a `Pop` of the queue deletes the row), and for as long as it is kept as dead. |

## What happens to a message

`Pop` gives the oldest message that is ready, and waits when there is none. The `Pop` that returned a message holds it until one of these:

| What happens | The message | Does the attempt count |
| --- | --- | --- |
| `m.Ack(ctx)` | is handled. It is deleted (one with a key is kept 7 days without its body). | |
| `m.Retry(ctx, delay, cause)` | is taken again after `delay`. `cause` is written to the column `error`. | yes |
| `m.Release(ctx)` | is taken again at once. For a process that stops before it handled the message. | no |
| `m.Fail(ctx, cause)` | is kept as dead: it is not handed out again. | |
| None of them within `Timeout` (5 minutes): the handler hangs, or the process died | is taken again by a later `Pop`. | yes |

An attempt counts from the moment the message is taken: if the process dies before the handler sees it, that attempt is spent. After `MaxAttempts` attempts (10) that did not end in `Ack` or `Release`, the message is kept as dead. Both are options of `New`: `queue.Timeout(d)` and `queue.MaxAttempts(n)`. Give every process that pops one queue the same.

Three things follow.

- **A message can come twice.** Delivery is at least once: when a handler finished its work and the process died before `Ack`, the message is handed out again. `m.ID` is the same each time, and `m.Attempt` says which time it is. Write the handler so that a second run does no harm.
- **Set `Timeout` longer than the handler takes, or extend it.** Past it another `Pop` may take the message while the first handler still runs. `m.Deadline` is that moment: give it to the handler as its deadline (`context.WithDeadline(ctx, m.Deadline)`). A handler that needs longer calls `m.Extend(ctx, d)` before then: the limit moves to `d` from now, and `m.Deadline` with it (a context made from the old one still ends at the old one). The attempt goes on and is not counted again. Nothing extends a message by itself: a handler that hangs stops asking, and another `Pop` may take its message once the limit has passed. With `Extend`, `Timeout` can be short and each extension small: the messages of a process that died are handed out again once the limit they last had has passed, not after the longest a handler may take.
- **An answer that comes too late is refused only when it must be.** `Ack`, `Retry`, `Fail`, `Release` and `Extend` return `queue.ErrExpired` when another `Pop` has taken the message since, or has made it dead because its last attempt ran out of time. If neither happened, a late answer still counts.

## A worker

The loop below is all a worker needs: a few goroutines, a deadline for the handler, a retry that waits longer each time, and a shutdown that gives back what it holds.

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
						errs <- err // the database, not the shutdown
						stop()
					}
					return
				}
				hctx, cancel := context.WithDeadline(ctx, m.Deadline)
				err = handle(hctx, m)
				cancel()
				// The answer is written also when ctx has ended.
				bg := context.WithoutCancel(ctx)
				switch {
				case err == nil:
					err = m.Ack(bg)
				case ctx.Err() != nil:
					err = m.Release(bg) // shutting down: not the message's fault
				default:
					err = m.Retry(bg, time.Duration(m.Attempt)*time.Minute, err)
				}
				if err != nil && !errors.Is(err, queue.ErrExpired) {
					errs <- err // the answer was not written: the message comes again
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

`work` returns nil once ctx is done and the handlers have ended. When the database gives an error it stops the other goroutines and returns that error: log it and start `work` again, or stop the program. A handler that can panic needs a `recover` around it, or the panic ends the program and the message waits for its `Timeout`.

## Many messages at once

`Pop` and `Ack` are two writes for each message. A program with few consumers and a large backlog, or a handler that works on many messages in one call (one request that sends 100 events, one `INSERT` of 100 rows), can take and confirm a batch with one write each:

```go
for {
	msgs, err := q.PopN(ctx, 50) // waits for the first, takes up to 50
	if err != nil {
		return // ctx is done
	}
	if err := sendAll(msgs); err != nil {
		for _, m := range msgs {
			m.Retry(ctx, time.Minute, err)
		}
		continue
	}
	expired, err := q.AckAll(ctx, msgs)
	// expired: another Pop took these since, and handles them again
}
```

A handler that takes milliseconds for a message does not need this: the handler is then the limit, and `Pop` in a few goroutines keeps up with it.

| Call | What it does |
| --- | --- |
| `q.PopN(ctx, n)` | Waits like `Pop` when no message is ready, then takes up to `n` of those that are (at most 1000), the oldest, in the order they were pushed in. It does not wait for `n`. Each is a message as `Pop` gives it: `Ack`, `Retry`, `Fail`, `Release` and `Extend` work on each alone. |
| `q.AckAll(ctx, msgs)` | Confirms the messages with one write (two when some have a key and some have none). Returns those no longer held: another `Pop` took them, or they were confirmed or given back before. |
| `q.ReleaseAll(ctx, msgs)` | Gives the messages back, for a process that stops. The attempt does not count. Returns those no longer held. |
| `q.ExtendAll(ctx, msgs, d)` | Moves the time limit of the messages to `d` from now. Returns those no longer held. |

A message taken stays in the table until it is confirmed, so a batch is not lost when the process dies. What a batch changes is how many messages one consumer holds unconfirmed, where no other consumer sees them:

- **A process that dies takes its batch with it for a while.** Nobody can know it died, so each message of the batch waits for the time limit, and has spent an attempt. Use a short `Timeout`, and `ExtendAll` for the work that takes longer.
- **One time limit for the batch**, from the moment of the `PopN`. The last message of a batch has less of it left when its turn comes. Look at `m.Deadline` before a message that takes long, and extend the ones still to do.
- **More messages come twice.** When the process dies before the `AckAll` at the end, every message it had already handled is handed out again.
- **One slow message holds up its batch.** The others wait in memory behind it while other consumers are idle.
- **The batch is in memory.** `n` limits the count of messages and not their bytes: with large bodies take fewer.

So:

- Write the handler so that a second run does no harm. `Pop` asks the same, and a batch makes it happen more often.
- Choose `n` by how many messages the handlers start on at once, 10 to 100, and not as large as it goes.
- When running a message again is costly, `Ack` each as it is done. Only the taking is then one write.
- When the batch is one piece of work, `AckAll` once it is done, and `Retry` each message when it failed.
- When the process stops, `ReleaseAll` what it has not handled.
- Do not run what cannot be done twice (a charge, a message that cannot be taken back) from a batch.

**A message that has spent an attempt comes alone.** A batch holds only messages that were never taken, or were given back with `Release` each time. One whose time limit passed, or that was given back with `Retry`, is handed out by itself from then on, by `PopN` too. So when one message of a batch kills the process each time it is handled, or makes the whole batch fail, the others of that batch come back with it once, each alone, and are not made dead with it. The price is speed: after a process died with 100 messages, or a batch of 100 was given back with `Retry`, those 100 are taken one by one, as slowly as with `Pop`. And with `MaxAttempts(1)` that one time is the only one: a process that dies makes every message of its batch dead, so do not take batches with it.

## Several processes

All processes on one machine that open the database can push and pop the same queue: a web server and a worker, or the old and the new version of a program during a deploy. No message is handed to two of them at once.

A `Pop` that waits gets a message pushed by its own process at once, and one pushed by another process within a second.

## The table

The table is yours to read. Each message is a row:

| Column | What it holds |
| --- | --- |
| `id` | The number of the message, never used again in this table. |
| `queue` | The name of the queue. |
| `body` | What was pushed. |
| `state` | 0 ready, 1 taken, 2 done (kept for its key), 3 dead. |
| `run_at` | In milliseconds since 1970: when a ready message may be taken, when a taken one may be taken again, when a done one is deleted. |
| `attempt` | How many times it was handed out. |
| `token` | A number the `Pop` that takes the message gives it. Only the one that knows it can confirm the message. |
| `error` | The cause given to the last `Retry` or `Fail`, or `queue: not confirmed in time` when the last attempt ran out of time. |
| `created_at`, `ended_at` | When it was pushed, and when it became done or dead. |

```sql
-- How much waits, and how much is dead
SELECT queue, state, count(*) FROM liustack_queue GROUP BY queue, state;

-- The dead ones and why
SELECT id, attempt, error, datetime(ended_at/1000, 'unixepoch') FROM liustack_queue WHERE state = 3;

-- Try a dead one again (a Pop that waits finds it within a second)
UPDATE liustack_queue SET state = 0, attempt = 0, run_at = 0, error = NULL, ended_at = NULL WHERE id = ? AND state = 3;
```

**How it stays small.** A confirmed message is deleted. One with a key is kept 7 days without its body, and then deleted by a `Pop`. Dead messages are never deleted: they are what somebody has to look at. Delete them yourself when you have (`DELETE FROM liustack_queue WHERE state = 3 AND ended_at < ?`).

Do not write the columns `state`, `token` or `run_at` of a message that is not dead. The table name is taken: `New` fails when a table of that name with other columns is already there.

## How fast

Messages a second on linux/amd64 (the machine of the [benchmarks](benchmarks.md): 4 cores of an AMD EPYC 7B13, and a disk where the sync of a commit takes about 0.4 ms once the WAL file has stopped growing), with bodies of 100 bytes, WAL mode, each goroutine in a loop with no pause. With `synchronous=FULL`, the default, a message is on the disk when `Push` returns. The middle of three runs:

| | `FULL`, 1 goroutine | `FULL`, 16 | `FULL`, 64 | `NORMAL`, 1 | `NORMAL`, 16 | `NORMAL`, 64 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `Push` | 1,845 | 13,065 | 41,585 | 13,011 | 63,487 | 113,680 |
| `Push`, 1000 in a transaction | 87,058 | | | 96,519 | | |
| `Pop` and `Ack` | 909 | 7,041 | 20,019 | 8,164 | 26,527 | 42,137 |
| `PopN` and `AckAll`, 10 at a time | 7,672 | 31,418 | 48,841 | 26,882 | 55,328 | 63,748 |
| `PopN` and `AckAll`, 100 at a time | 40,997 | 98,504 | 110,181 | 82,070 | 124,411 | 123,103 |
| Pushing and popping at once, each side with that many goroutines | 610 | 5,630 | 16,088 | 4,958 | 20,918 | 31,334 |

What the numbers say:

- **More goroutines, more messages.** One goroutine pays for a sync of the disk with each write. Many goroutines share it: the driver commits their writes together ([group commit](group-commit.md)). So pop in several goroutines, and push from wherever the requests are.
- **A message taken and confirmed is two writes and a read**, a message pushed is one write. That is why popping is slower than pushing.
- **A batch is two writes and a read however many messages it holds.** So one goroutine with batches of 100 takes 45 times as many messages as with `Pop`, and 64 goroutines over five times as many. What a batch costs is in [Many messages at once](#many-messages-at-once).
- **Keep connections open.** `database/sql` keeps 2 idle connections unless told otherwise, and with more goroutines than that it closes and opens connections all the time. `db.SetMaxIdleConns(n)` with `n` at least the number of goroutines that use the database made popping with 64 goroutines 2.6 times as fast on an Apple M4.
- **Your handler is the limit long before the queue is.** These loops do nothing with a message. A handler that sends an email takes milliseconds.

`go test -bench . ./queue` runs them on your machine (`QUEUE_BENCH_SYNC=normal` for the other setting).

The same loops against RabbitMQ, BullMQ and honker, on the same machine, and how safe each of them is: [queue-compared.md](queue-compared.md).

## Limits

- **One machine.** The queue is a table of a SQLite file. Programs on other machines cannot reach it.
- **No fan-out.** One message goes to one `Pop`. To send one event to several kinds of handlers, push one message to a queue for each.
- **Order is close, not exact.** Messages come out oldest first. With several `Pop`s at once, and after a retry, two messages can be handled in either order.
- **No schedule.** `Delay` delays one message. Nothing pushes a message every hour: that is a timer in your program that calls `Push`, with a `Key` for the hour if two processes run it.
- **No priorities.** Use two queues, and pop the urgent one in more goroutines.
- **Dead messages need you.** Nothing tells you one is dead. Count them (the first query above) where you watch the program.
