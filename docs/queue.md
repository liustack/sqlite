---
summary: 'How to keep a queue of messages in the database with the queue package: publish with your own write, handle messages with Consume, what happens to a message when its handler fails or the process dies, dead messages, subscriptions, what the queue keeps and for how long, its limits, and how to upgrade from v0.2'
read_when:
  - Sending work to the background (emails, webhooks, calls to another service) without Redis or a broker
  - Starting work only once a write of the program is committed
  - Sending one event to several parts of a program
  - Asked what the queue guarantees, or what happens to a message when the process dies
  - Draining a large backlog faster (Prefetch)
  - Upgrading a program that used the queue of v0.2 (Push, Pop, Ack)
  - Changing queue/, internal/queuehook or the signal in writer.go
audience: users
---

# A queue in the database

English · [简体中文](queue.zh-CN.md)

Package `queue` keeps messages in your database, for work a request should not wait for: sending an email, calling a webhook, calling another service. You publish a message, and the handler you give runs it in the background. When the handler fails, the queue runs it again later. When the process dies, the next one picks the message up. A message that keeps failing is put aside as dead, for you to look at.

A message published is as durable as any commit of your database: a crash or a deploy does not lose it, and a power loss does not either with `synchronous=FULL`, the default. It can be published in the same transaction as your own write, so it is there exactly when your write is. There is no broker to run, and the queue is in the same file as your data, so it is in the same backup and the same [replica](replication.md).

## Use

```go
q, err := queue.New(ctx, db, "emails")
if err != nil {
	return err
}

// In a request:
if err := q.Publish(ctx, []byte("ada@example.com")); err != nil {
	return err
}

// For the life of the program, in a goroutine of its own:
err = q.Consume(ctx, func(ctx context.Context, m *queue.Message) error {
	return send(ctx, string(m.Body)) // nil: handled. An error or a panic: again later
})
```

`db` is a database opened with `sqlite.Open("app.db")`, and `"emails"` is the name of the queue. The package is `github.com/liustack/sqlite/queue`. `New` makes the tables of the queue the first time. `Consume` hands each message to the handler, up to 10 at once, each in a goroutine of its own, until ctx ends.

That is all most programs need. The rest of this page says what happens around it.

## Run Consume with the program

`Consume` blocks until ctx ends. Run it in a goroutine, and wait for it before the program closes the database:

```go
// run handles the messages of q with h until ctx ends, as when the program
// is told to stop (signal.NotifyContext).
func run(ctx context.Context, q *queue.Queue, h func(context.Context, *queue.Message) error) error {
	consumed := make(chan error, 1)
	go func() {
		consumed <- q.Consume(ctx, h)
	}()

	// The rest of the program, such as an HTTP server that publishes,
	// runs in goroutines of its own.

	select {
	case err := <-consumed:
		return err // Consume stopped before ctx ended: stop the program
	case <-ctx.Done():
		return <-consumed // nil once the handlers had their time
	}
}
```

When ctx ends, `Consume` takes no new message, gives the handlers time to finish ([When the program stops](#when-the-program-stops)) and returns nil. Once it returned, it writes nothing, so the program may close the database.

`Consume` returns an error at once when its options are wrong, or when it names a subscription the queue does not have. Once it runs, it returns an error only when it cannot go on:

- **The database failed for a minute.** A full disk, say: every statement failed for a minute with no success. Shorter failures it waits out, trying again.
- **The database was closed** before ctx ended.
- **Every worker is stuck.** Each one is held by a handler that ran past `MaxRun` and did not return within 30 seconds after its context was cancelled.
- **Its subscription is gone.** `Unsubscribe` removed it, also when it was declared again since. Or, for a `Consume` of the default subscription, the queue got named subscriptions, and the error is the one a `Consume` of it started then gets. Either way `Consume` stops as it does when ctx ends, then returns the error.

After one of the first three, stop the program, and let what runs it (systemd, Docker, Kubernetes) start it again. A stuck handler's goroutine ends only with the process.

## Publish with your own write

`PublishTx` publishes in a transaction of yours. The message is there once the transaction commits, and never if it is rolled back:

```go
// signUp saves a user and the welcome email to send, both or neither.
func signUp(ctx context.Context, db *sql.DB, q *queue.Queue, email string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() // does nothing after Commit
	if _, err := tx.ExecContext(ctx, `INSERT INTO users(email) VALUES (?)`, email); err != nil {
		return err
	}
	if err := q.PublishTx(ctx, tx, []byte(email)); err != nil {
		return err
	}
	return tx.Commit()
}
```

There is no user without a welcome email, and no email for a user that was never saved. A queue outside the database cannot give this: the program can die between the two writes.

**Inside a transaction, use `PublishTx`, not `Publish`.** `Publish` writes on another connection, outside the transaction, so it waits for the transaction to end while the transaction waits for it. It gives up after the busy timeout of the database (5 seconds unless the DSN sets `busy_timeout`), with an error that says to use `PublishTx`.

Outside a transaction, `Publish` is the one to use: the driver commits it together with the writes of other goroutines ([group commit](group-commit.md)). When it returns nil, the message is committed.

## Options of Publish

| Option | What it does |
| --- | --- |
| `queue.Delay(d)` | The message is not handed out until `d` has passed. |
| `queue.At(t)` | The message is not handed out until `t`. A time that has passed means now. |
| `queue.Dedup(key)` | Only one message with this key gets into the queue. A `Publish` with a key the queue has does nothing and returns nil. The queue has the key from the time the message is published until 24 hours after no subscription has it to handle: it was handled, or deleted while dead, or its subscription was removed. |

```go
// A reminder in a day, one for each order however often the request comes:
err = q.Publish(ctx, []byte(orderID), queue.Delay(24*time.Hour), queue.Dedup("remind "+orderID))
```

To run a message that died again, requeue it ([Dead messages](#dead-messages)). Publishing it again with its key does nothing while the queue has the key.

A body is at most 1 MiB, and `Publish` fails at once on a larger one. Keep large data in a table of your own, written in the transaction you publish with `PublishTx`, and put the ID of its row in the message.

## What happens to a message

`Consume` hands out the messages that are due, oldest first. While a handler runs, its message is held for it: no other `Consume`, in this process or another, takes it. What the handler returns decides what comes next:

| The handler | The message | Does the take count |
| --- | --- | --- |
| returns nil | is handled. It is deleted (one with a key is kept for its key, without its body). | |
| returns an error, or panics | comes again after a wait. The error is kept, with the stack of a panic. | yes |
| returns `queue.RetryIn(d)` | comes again after `d`. For a handler that cannot do its work yet, as when a service asks it to wait. | no |
| returns `queue.NoRetry(err)` | is dead now, with `err` as its error. For a message that can never work, as one that does not parse. | |
| runs past `MaxRun` (30 minutes) | its context is cancelled. What it returns then counts as above, but `RetryIn` counts as a failure. Once the hold ends, within 30 seconds, the message can be taken again. | yes |
| never finishes: the process died or was killed | comes again once its hold ends, within 30 seconds. With [`Prefetch`](#prefetch), so do those whose result it had not yet written, and the messages it took ahead, up to `n` milliseconds later. | yes |

**The waits.** After take number n failed, the message waits n⁴ seconds, 10% less to 10% more, and at most 24 hours: a second after the first take, 16 seconds after the second, 10 minutes after the fifth, 2.8 hours after the tenth, and 24 hours from the 18th on. **After 20 takes that did not handle it, the message is dead.** Its 19 waits add up to about 5.8 days, so an outage of a few days does not kill the messages that wait for it.

**Each take counts**, also when the process dies before the handler returns: a message that crashes the process each time it is handled stops coming after 20 takes. `m.Attempt` is the number of this take, 1 the first time. A take given back by `RetryIn` or at shutdown does not count, nor that of a message taken ahead with [`Prefetch`](#prefetch) and given back unhandled. That give-back is one write, tried once: if it fails, as while the database fails, the message comes again once its hold ends, the take counted. So it is when the write lands only after the hold ended, as when the disk is slow to sync or the write waits long for the write lock, and another Consume took the message by then: the take counts, the late write changes nothing, and that Consume handles the message as usual. `m.Error` is the error of the take before, `""` the first time.

**A message may be handled more than once.** What the handler writes and the queue's record that the message is handled are not one transaction. When the process dies after the handler did its work and before the queue wrote it down, the message comes again. It also comes again when the queue could not write the result for a minute, and when a handler went on after its context ended (below). Write the handler so that a second run does no harm: `m.ID` is the same each time the message comes to its subscription, so use it as the key of what the handler writes, or as the idempotency key of the service it calls. Only one thing gives a message a new ID: a queue that gets its first named subscriptions ([Subscriptions](#subscriptions)).

A handler that gives each of these results:

```go
// notify posts the webhook of m.
func notify(ctx context.Context, m *queue.Message) error {
	var hook struct{ URL, Body string }
	if err := json.Unmarshal(m.Body, &hook); err != nil {
		return queue.NoRetry(err) // never parses: dead now
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, hook.URL, strings.NewReader(hook.Body))
	if err != nil {
		return queue.NoRetry(err)
	}
	req.Header.Set("Idempotency-Key", strconv.FormatInt(m.ID, 10)) // the same each time m comes
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err // again after a wait
	}
	resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return queue.RetryIn(time.Minute) // asked to wait: this take does not count
	case resp.StatusCode >= 500:
		return errors.New(resp.Status) // again after a wait
	case resp.StatusCode >= 400:
		return queue.NoRetry(errors.New(resp.Status)) // the same request fails the same way
	}
	return nil
}
```

**The handler's context** ends:

- at `MaxRun`, and when the program stops.
- within 10 seconds once its message is no longer held for it: the message went to the subscriptions the queue got, its subscription was removed with `Unsubscribe`, or it was deleted with `Delete`. What the handler returns then is not written, and the `Logger` gets a record that says so.
- 10 seconds before its hold ends, when the hold could not be renewed by then, as while the database fails or another transaction holds the write lock. A renewal that fails is tried again at once, then less and less often, so a transaction of your program that holds the write lock for less than 10 seconds does not end it. A longer one may, and one of 20 seconds or more does.

Each time, the context ends at least 10 seconds before the hold does, and another handler takes the message only once the hold has ended. So as long as handlers stop when their context ends, no message is run by two handlers at once: give the handler's context to everything it calls.

## Options of Consume

| Option | What it does | If not given |
| --- | --- | --- |
| `queue.Workers(n)` | How many messages are handled at once, each in a goroutine of its own. Without `Prefetch`, `Consume` takes a message only when a worker is free, so it holds at most `n`. | 10 |
| `queue.Prefetch(n)` | How many messages `Consume` may hold beyond those its workers run: taken ahead, or handled with the result not yet written. At most 1000. See [Prefetch](#prefetch). | 0 |
| `queue.MaxAttempts(n)` | How many times a message may be taken before it is dead. | 20 |
| `queue.MaxRun(d)` | How long a handler may run before its context is cancelled. | 30 minutes |
| `queue.Logger(l)` | A `*slog.Logger` that gets a record for each failure of a handler, each panic, each message that dies, and each result not written because its message was no longer held for the handler. | no records: the last error of a message is kept in the table |
| `queue.Sub(name)` | The [subscription](#subscriptions) to handle. | the default one |
| `queue.Dead()` | Hands out the [dead messages](#dead-messages) instead of the live ones. | |

Give every `Consume` of one subscription the same `MaxAttempts`.

## Prefetch

By default a worker takes its next message only once the result of its last one is on the disk, and `Consume` takes a message only for a worker that is free. So between two messages a worker waits for two commits, and each commit waits for a sync of the disk. When the handler takes no time, a backlog drains at the speed of the disk.

`queue.Prefetch(n)` lets `Consume` hold up to `n` messages more than its workers run, 1000 at most: messages taken ahead, which wait for a worker in the order they came due, and messages whose handler returned and whose result is not yet written, together. A worker then goes on to its next message while the result of its last one is written, and finds that message already taken. The messages taken ahead hold at most 16 MiB of bodies, and their holds are renewed like those of the messages handled. So that they keep their order, the hold of each ends a millisecond after that of the one before it: the first hold of a message taken ahead lasts up to `n` milliseconds more than 30 seconds, never less.

Messages a second to drain a backlog whose handler does nothing (`BenchmarkConsume` in `queue/`), on the machine of the [comparison](queue-compared.md): a Google Cloud VM with 4 cores, where a sync of the disk takes 0.37 ms. Each is the middle of 10 runs, taken in turns:

| Workers | Without `Prefetch` | `Prefetch(10)` | `Prefetch(100)` | `Prefetch(1000)` |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 849 | 3,500 | 13,100 | 20,396 |
| 16 | 6,017 | 9,096 | 23,338 | 32,781 |
| 64 | 18,414 | 19,808 | 28,947 | 33,935 |

What it costs:

- **More messages come again after a crash.** When the process dies, the messages taken ahead and those whose result was not yet written come again once their hold ends, within 30 seconds (those taken ahead up to `n` milliseconds more), as the message of a handler that ran does. Each of them counts as a take. Those whose handler had returned run a second time. So up to `n` more messages come again than without `Prefetch`, and up to `n` more run twice.
- **Other processes cannot help.** While messages wait in one process, idle workers of another process cannot take them.
- **A slow handler holds others up.** Messages taken ahead wait behind the handlers that run.
- **A message that crashes the process takes more down with it.** Each crash counts a take of every message the process held, also of those taken ahead, which never ran. With a message that crashes the process each time it is handled, those taken with it can come back with it each time, and after 20 crashes up to `n` more die with it than without `Prefetch`.

[`Stats`](#stats) counts these messages in `Held`. A message deleted with `Delete`, removed with its subscription or handed to the subscriptions the queue got while it waits ahead can still go to a handler, up to the next renewal of the holds, within 10 seconds. The context of that handler then ends, and what it returns is not written, as for a handler that runs when its message goes ([What happens to a message](#what-happens-to-a-message)).

Use it to drain a large backlog when handlers take well under a millisecond. `Prefetch(100)` is a good start. The gain is largest with few workers: with one, `Prefetch(10)` already drains 4 times as fast, while with 64 it gains little below 100. 1000, the most, gains more still, at the price of up to 1000 messages that come again after a crash. When handlers take milliseconds, the commits are a small part of their time, and more `Workers` do more.

## When the program stops

When ctx ends, `Consume` takes no new message and gives the handlers that run up to 8 seconds to return (Docker kills a container 10 seconds after it asks it to stop). What a handler returns in that time counts as at any other time. Then `Consume` cancels their contexts, and gives them one second more:

- A handler that then returns an error gives its message back at once, and one that returns `RetryIn(d)` after `d`. Neither counts as a take: the handler was stopped, the message did not fail.
- `NoRetry` and a panic count as at any other time, and nil handles the message.
- A handler that does not return keeps its message held until the hold ends, up to 30 seconds, so that no other handler runs it at the same time. Its goroutine stays until it returns.

With `Prefetch`, the messages taken ahead go back at once as ctx ends, with one write, the take not counted. If that write fails, `Consume` returns its error, and they come again once their hold ends, the take counted. The results being written count as handlers that run: `Consume` waits for them in the same 8 seconds and the second after.

Then `Consume` returns nil. Once it returned, it writes nothing to the database: what a late handler returns is not written, and its message comes again, the take counted. So the program may close the database as soon as `Consume` returned.

`Consume` does not cut short a statement of its own that runs as ctx ends: the driver may commit it together with the writes of other goroutines, and those would be rolled back with it. A statement that still waits for the write lock as ctx ends does not run, and `Consume` does not wait for it. What a take that ran as ctx ended took goes back at once, the take not counted. If that write fails, `Consume` returns its error, and those messages come again once their hold ends, the take counted. And a Go function of the program that a statement of the queue calls (SQLite's clock, when the program replaced it with `sqlite.WithFunction`) keeps `Consume` waiting for as long as it runs.

## Dead messages

A message is dead when it was taken `MaxAttempts` times and not handled, when its handler returned `NoRetry`, or when it was due for 7 days and no `Consume` took it. A dead message is not handed out again. It is kept with why it died, for 30 days, or until you requeue or delete it.

```go
// requeueAll gives every dead message of q back to be handled again, a page
// at a time: once the bug that killed them is fixed, say.
func requeueAll(ctx context.Context, q *queue.Queue) (int, error) {
	var total int
	var after int64
	for {
		dead, err := q.Dead(ctx, 100, queue.After(after))
		if err != nil || len(dead) == 0 {
			return total, err
		}
		ids := make([]int64, len(dead))
		for i, m := range dead {
			ids[i] = m.ID
		}
		n, err := q.Requeue(ctx, ids...)
		total += n
		if err != nil {
			return total, err
		}
		after = dead[len(dead)-1].ID
	}
}
```

| Call | What it does |
| --- | --- |
| `q.Dead(ctx, n, opts...)` | Lists up to `n` dead messages by ID, each with its `Body`, `Attempt` (how many times it was taken before it died), `Error` (why it died), `PublishedAt` and `DeadAt`. `queue.After(id)` lists the page after a message, and `queue.Sub(name)` the dead messages of a named subscription. |
| `q.Requeue(ctx, ids...)` | Gives dead messages back, to be handled now as if just published: their takes count from 0 again and their error is cleared. It skips an ID that is not a dead message of the queue, and a dead message that a `Consume` with `Dead()` holds, until the hold ends. |
| `q.Delete(ctx, ids...)` | Deletes dead messages. One with a key keeps it for 24 hours more. It skips an ID that is not a dead message of the queue. It also deletes a dead message that a `Consume` with `Dead()` holds: the context of that handler ends, and what it returns is not written. One that such a `Consume` took ahead with `Prefetch` can still go to a handler up to the next renewal ([Prefetch](#prefetch)). |

`Requeue` and `Delete` take the IDs of any subscription of the queue, 1,000 at a time with one write each, and return how many messages they changed, also when one of the writes fails.

**Handling dead messages with a program.** `Consume` with `queue.Dead()` hands the dead messages of a subscription to a handler, as the others hand out the live ones:

```go
// Keep each dead message in a table of the program, where people look at
// them, and let the queue delete it.
err = q.Consume(ctx, func(ctx context.Context, m *queue.Message) error {
	_, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO failed_emails(id, body, error, died_at) VALUES (?, ?, ?, ?)`,
		m.ID, m.Body, m.Error, m.DeadAt)
	return err
}, queue.Dead())
```

- When the handler returns nil, the dead message is deleted. One with a key keeps it for 24 hours.
- When the handler fails, the message comes again after the same waits, its takes counted from 0 again: `m.Attempt` counts the takes since it died.
- `m.Error` is why the message died, and `m.DeadAt` when, each time. The handler's own failures do not change the error kept: they go to the `Logger`, if one is given.
- A dead message taken `MaxAttempts` times this way and not handled, or whose handler returned `NoRetry`, is given up. `Dead` still lists it and `Stats` still counts it, no `Consume` hands it out again, and it is still deleted 30 days after it died. `Requeue` brings it back.

Nothing tells you that a message died unless you look: give `Consume` a `Logger`, which writes a record at level Error for each message that dies, or check `Stats`.

## Subscriptions

A queue with named subscriptions gives each message to each of them, and each handles it on its own: one event, several kinds of work.

```go
q, err := queue.New(ctx, db, "orders", queue.Subscriptions("receipt", "stock"))
if err != nil {
	return err
}
errs := make(chan error, 2)
go func() { errs <- q.Consume(ctx, sendReceipt, queue.Sub("receipt")) }()
go func() { errs <- q.Consume(ctx, updateStock, queue.Sub("stock")) }()

// Each order goes to both: a receipt is sent, and the stock is updated.
err = q.Publish(ctx, order)
```

- Subscriptions are declared in `New`, and kept in the database until `Unsubscribe`. A process that only publishes need not declare them. A queue has at most 64.
- A message goes to the subscriptions the queue has when it is published. A subscription declared later gets only what is published after it, and what the first declaration has not handed over yet: declare all the subscriptions of a queue in one `New`.
- Each subscription has its own copy of a message, with an ID of its own, its own takes, its own retries and its own death. Each copy keeps the body, so each subscription adds the space of the messages again.
- `Consume` and `Dead` need `queue.Sub(name)` once the queue has named subscriptions, and fail without it with the list of them. `Stats` gives each subscription.
- A `Dedup` key counts for the whole queue: it is kept until no subscription has the message to handle.

**The first declaration.** A queue starts with one default subscription, the one `Consume` handles without `Sub`. The first time a queue gets named subscriptions, the messages of the default subscription that are not handled yet go to each of them, the dead ones too, each copy with a new ID. So what a process published before the one that declares the subscriptions started is not left behind. `New` hands them over a batch at a time, so that other writes go on in between, and returns once it is done. A `New` that stops before, as when its ctx ends, leaves the rest to the next `New` or round of cleanup. From then on the default subscription gets no message, and a `Consume` of it that runs takes none and returns the error a `Consume` of it started then gets. A message that a handler of the default subscription holds goes once its hold ends, and the context of that handler ends before: the message may be handled twice, under two IDs, but not by two handlers at once as long as handlers stop when their context ends.

**Unsubscribe.** `q.Unsubscribe(ctx, name)` removes a subscription and its messages, the dead ones too. A message with a key keeps it for 24 hours. A message published from then on does not go to the subscription. A `Consume` of it that runs returns an error the next time it looks for messages, also when the subscription was declared again by then, and one started from then on fails. The contexts of its handlers end within 10 seconds, and what they return is not written. Once a queue has no named subscription left, its messages go to the default subscription again.

- It removes the messages a batch at a time, so that other writes go on in between. When it stops before the end, as when ctx ends, the subscription is still there with the messages not removed yet: run `Unsubscribe` again to finish.
- While messages are published faster than it removes them, it goes on until ctx ends.
- It returns nil for a name the queue does not have, so a program can run it each time it starts.
- A subscription removed and declared again while it runs, as by another process, is left alone: the new one is not its to remove.

A subscription that nobody handles any more does not grow the table without end: its messages die after 7 days, and are deleted 30 days later. Remove it with `Unsubscribe` all the same.

## Stats

```go
// check fails when a message has waited more than 10 minutes to be taken,
// or some died: for a health check, or an alert.
func check(ctx context.Context, q *queue.Queue) error {
	stats, err := q.Stats(ctx)
	if err != nil {
		return err
	}
	for _, s := range stats {
		switch {
		case s.OldestWait > 10*time.Minute:
			return fmt.Errorf("queue: subscription %q: a message has waited %v", s.Sub, s.OldestWait)
		case s.Dead > 0:
			return fmt.Errorf("queue: subscription %q: %d dead messages", s.Sub, s.Dead)
		}
	}
	return nil
}
```

`Stats` gives, for each subscription (`Sub` is `""` for the default one):

| Field | What it counts |
| --- | --- |
| `Waiting` | Messages that may be taken now, those whose hold ended too. |
| `Delayed` | Messages due later: published with `Delay` or `At`, given back with `RetryIn`, or waiting after their handler failed. |
| `Held` | Messages held for a `Consume`: those its handlers run and, with `Prefetch`, those it took ahead and those whose result it has not yet written. |
| `Dead` | Dead messages, those given up too. |
| `OldestWait` | How long the message that came due first has waited to be taken. When it grows, no `Consume` handles the subscription, or not as fast as messages come. |

It reads all the subscriptions at one moment. It reads an entry of an index for each message of the queue, so with a large backlog it takes longer: call it each minute, not on each request.

Each round of cleanup (below) counts them too, and `sqlite.Stats()` gives what the last round counted, with no query of its own, for each queue whose `*sql.DB` has a connection to the file now, once for a queue that two of them opened ([stats.md](stats.md)).

## What the queue keeps, and for how long

| What | How long it is kept |
| --- | --- |
| A message handled, without a key | It is deleted at once. |
| A message handled, with a key | Its key, without the body, for 24 hours. |
| A message due that no `Consume` takes | 7 days. Then it is dead, with the error `queue: due for 7 days and not taken: ...`. |
| A dead message | 30 days from when it died, and at most the newest 10,000 of each subscription: past that, the oldest are deleted first. One with a key keeps it for 24 hours more. |

A process cleans up each queue it uses at most once a minute, in a goroutine of its own. Each write of the cleanup changes at most 1,000 rows, so other writes go on in between. `Consume` runs a round as it starts, unless one started in the last minute, then one each minute, and waits for its round before it returns. `New`, `Publish` and `PublishTx` start a round once the process has used the queue for a minute, and do not wait for it: a program that only publishes cleans up too. When the program closes the database, a round that `Publish` started stops, but it may still finish the statement it runs after `db.Close` returns. A round that fails stops, and the next one tries again.

SQLite uses the pages of deleted rows again, so the file stops growing once the queue stops growing. It does not shrink by itself.

## A job on a schedule

The queue has no schedule of its own. A ticker in the program does it, and `Dedup` makes it one message however many processes run it:

```go
// publishEvery publishes a message to q once in each period of the clock,
// such as each hour, from every process that runs it. It looks 60 times
// a period. The body is when the period started.
func publishEvery(ctx context.Context, q *queue.Queue, name string, period time.Duration) {
	tick := time.NewTicker(period / 60)
	defer tick.Stop()
	for {
		start := time.Now().UTC().Truncate(period).Format(time.RFC3339Nano)
		err := q.Publish(ctx, []byte(start), queue.Dedup(name+" "+start))
		if err != nil && ctx.Err() == nil {
			log.Printf("%s at %s: %v", name, start, err) // the next tick tries again
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
```

Start it with `go publishEvery(ctx, q, "report", time.Hour)`. Each tick names the period it falls in, so every tick of a period, in every process, gives the same key: the first `Publish` of the period lets the message in, and the others do nothing. A process that starts in the middle of a period publishes for it, unless another one already did. The key is kept until 24 hours after the message is handled, so this works for periods of up to a day. For a longer one, keep when the job last ran in a table of your own.

## Several processes

All the processes on one machine that open the database can publish and consume the same queue: a web server and a worker, or the old and the new version of a program during a deploy. No message is held for two of them at once. A `Consume` that waits gets a message published by its own process at once, and one published by another process within a second.

## The tables

The queue keeps its messages in the table `_liustack_queue` and its subscriptions in `_liustack_queue_subs`, which `New` makes on first use. All the queues of a database share them. `queue.Table("jobs")` gives other names, here `jobs` and `jobs_subs`. A name has letters, digits and underscores, and does not start with a digit. `New` fails when a table of that name with other columns is already there.

Read the tables if you like, but change them only through the queue: `Stats`, `Dead`, `Requeue`, `Delete` and `Unsubscribe` do what a program needs. Do not put triggers on them: a trigger that fails a statement of the queue can leave rows changed that the queue counts as not changed, and one that waits keeps the queue waiting.

## How fast

- **`Publish` is one write,** which the driver commits together with the writes of other goroutines ([group commit](group-commit.md)). So more goroutines that publish get more messages a second, and each still returns only once its message is committed.
- **`PublishTx` is one statement of your transaction,** which commits with it.
- **A message handled costs about two writes:** one that takes it, with as many others as there are free workers, and one that writes its result. While handlers run, one write every 10 seconds keeps all the messages of a process held.
- **A backlog drains at the speed of the disk** when the handlers take no time: a worker waits for two commits between messages. [`Prefetch`](#prefetch) takes that wait away, at a price after a crash.
- **Open the database with `sqlite.Open`,** which keeps its connections open. `database/sql` on its own keeps 2 idle connections, and with more goroutines than that it closes and opens connections all the time. For a `*sql.DB` that something else opened, `sqlite.OptimizePool(db)` does the same.
- **Your handler is the limit long before the queue is.** A handler that sends an email takes milliseconds: when handlers wait on the network, give `Consume` more `Workers`.

The queue beside RabbitMQ, BullMQ and honker, on the same machine, and how safe each of them is: [queue-compared.md](queue-compared.md).

## Limits

- **One machine.** The queue is in a SQLite file. Programs on other machines cannot reach it.
- **At least once.** A message may be handled twice ([above](#what-happens-to-a-message)).
- **Order is close, not exact.** Messages come out oldest first. With several workers or several processes, and after a retry, two messages can be handled in either order.
- **No schedule of its own.** See [A job on a schedule](#a-job-on-a-schedule).
- **No priorities.** Use two queues, and give the urgent one more `Workers`.
- **A body is at most 1 MiB, and a queue has at most 64 subscriptions,** each with its own copy of each body.
- **Holds follow the clock of the machine.** When the clock jumps ahead, a hold can end early and its message be handled twice. When it jumps back, messages come later.
- **A handler that ignores its context** keeps its worker and its goroutine until it returns.

## Upgrading from v0.2

The API of v0.2 is gone, so a program that used it does not compile with v0.3. What to use instead:

| v0.2 | v0.3 |
| --- | --- |
| `q.Push(ctx, db, body)` | `q.Publish(ctx, body)` |
| `q.Push(ctx, tx, body)` | `q.PublishTx(ctx, tx, body)` |
| `queue.Key(k)` | `queue.Dedup(k)`. The key is kept 24 hours after the message is handled, not 7 days. |
| `PushOption` | `PublishOption`. `queue.Delay` stays, and `queue.At` is new. |
| `q.Pop`, `q.PopN` and the loop around them | `q.Consume(ctx, handler)` |
| `m.Ack`, `q.AckAll` | The handler returns nil. |
| `m.Retry(ctx, delay, err)` | The handler returns `err`, and the queue chooses the wait. `queue.RetryIn(d)` waits `d` and does not count the take. |
| `m.Fail(ctx, err)` | The handler returns `queue.NoRetry(err)`. |
| `m.Release`, `q.ReleaseAll` | Nothing: at shutdown `Consume` gives back the messages of the handlers it stopped. |
| `m.Extend`, `q.ExtendAll`, `queue.Timeout`, `m.Deadline` | Nothing: `Consume` keeps a message held while its handler runs. `queue.MaxRun` limits how long a handler runs, and its context ends then. |
| `queue.MaxAttempts(n)`, an option of `New` | `queue.MaxAttempts(n)`, an option of `Consume`. It is 20 if not given, not 10. |
| `queue.ErrExpired` | Nothing: the queue writes a result only while it holds the message. |
| `queue.Execer` | `PublishTx` takes a `*sql.Tx`. |
| `queue.MaxBatch` | Nothing: `Consume` takes up to `Workers` messages at once. |
| `queue.DefaultTable` (`liustack_queue`) | The tables are now `_liustack_queue` and `_liustack_queue_subs`. |
| SQL on the table for dead messages | `q.Dead`, `q.Requeue`, `q.Delete` and `q.Stats`. Dead messages are now deleted after 30 days. |

**The messages move by themselves.** v0.2 kept its messages in `liustack_queue` when it was given no `Table`. `New` of a queue given no `Table` moves the messages of the queue from there, and each round of cleanup moves those that v0.2 processes left since:

- A message that waits, or whose time limit passed, waits here, with when it is due, its key and its takes.
- A message confirmed keeps its key as long as v0.2 would have: 7 days from its `Ack`.
- A dead message stays dead, its 30 days counted from the move.
- A message that a v0.2 process holds moves once that process confirms it or its time limit passes, so that its `Ack` still finds it.

A message moved to the default subscription keeps the ID v0.2 gave it, so work keyed by `m.ID` is not done again under a new ID. The IDs of the new table start 2³² past the last one v0.2 gave, so no ID of v0.3 is one that v0.2 gave. A queue with named subscriptions gives each of them a copy with an ID of its own, its takes counted from 0, as the first declaration does.

**During the deploy,** v0.2 and v0.3 processes can run at once. What v0.2 pushes then moves too. A key still lets one message into the queue, whichever version pushes or publishes it: `New` puts triggers on `liustack_queue`, which check each key that v0.2 writes against the new table.

**After it.** `liustack_queue` is left in place. Once no v0.2 process runs and it has no rows, drop it (`DROP TABLE liustack_queue`), and its triggers go with it. While they are there, do not drop `_liustack_queue`: the triggers write to it, so each write of v0.2 that adds or deletes a message would fail. Going back to v0.2 once its table was dropped, or on a database that v0.3 made, is not supported: v0.2 would start from nothing, giving IDs from 1 again and knowing none of the keys the queue has.

**A program that gave v0.2 a `Table`.** The messages of that table do not move: let v0.2 handle them before the upgrade. `New` fails when `Table` names a table of v0.2: give another name, or none.
