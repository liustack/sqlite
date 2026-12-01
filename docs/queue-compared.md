---
summary: 'How the queue of this driver compares with RabbitMQ, BullMQ and honker on one machine: how safe each setting is, messages a second at the same safety, what each one promises, where each is the better choice, and how the numbers were taken'
read_when:
  - Choosing between a queue in the database and a broker such as RabbitMQ or a queue in Redis such as BullMQ
  - Asked how the queue compares with RabbitMQ, BullMQ, honker or another queue
  - Changing the queue in a way that could move these numbers, or publishing them again
audience: users
---

# The queue beside RabbitMQ, BullMQ and honker

English · [简体中文](queue-compared.zh-CN.md)

Background work has to go somewhere: into a broker, into Redis, or into a table of the database you already have. This page puts the [queue](queue.md) of this driver beside RabbitMQ, the broker many teams reach for first, [BullMQ](https://github.com/taskforcesh/bullmq), the queue many Node programs keep in Redis, and [honker](https://github.com/russellromney/honker), which also keeps its queue in SQLite. All four ran on one machine. It says how safe each one is at each setting, gives the messages a second, and says where each is the better choice.

## In short

- **With every message on the disk before the call returns, this queue pushes two to three times as many messages a second, one at a time, as a RabbitMQ quorum queue or BullMQ.** It takes about as many as RabbitMQ, and with 64 goroutines a little over twice as many as BullMQ.
- **BullMQ as it is usually run is the least safe of the four.** With the Redis setting its guide recommends, a crash of Redis can lose jobs it already accepted. This queue and honker lose nothing when a program crashes, at any setting, and neither does a RabbitMQ quorum queue. See [the next section](#how-safe-each-setting-is).
- **Taking 100 messages at a time empties a backlog over five times as fast, in RabbitMQ and here.** RabbitMQ's documentation says to run consumers that way. In v0.2 that was `PopN` with `AckAll`, and each confirmation was still on the disk when the call returned. Since v0.3 a `Consume` takes as many messages as it has free workers with one write. The numbers below are those of v0.2. See [below](#rabbitmq-the-way-it-is-usually-run).
- **RabbitMQ and BullMQ serve programs on many machines.** This queue is a table in one file on one machine.
- **A queue in the database commits a message together with your own write.** This queue and honker do that. A broker and Redis cannot.
- **honker does not get faster with more goroutines**: each of its writes pays for a commit of its own. With 64 goroutines, at honker's own setting, this queue pushed 10 times as many messages a second and took 40 times as many.

## How safe each setting is

Speed means little before this is settled. The settings measured on this page fall into four levels:

| Level | What can be lost | Who is on it |
| --- | --- | --- |
| 1. On the disk before the call returns | Nothing that was answered, also when the power goes | This queue as it comes (`synchronous=FULL`). RabbitMQ with a quorum queue and confirms. BullMQ when Redis runs with `appendfsync always` |
| 2. Handed to the operating system before the call returns | Nothing when the program crashes. The latest commits when the power goes | This queue with `synchronous=NORMAL`. honker, which has no other setting |
| 3. Written to the disk once a second | About the last second when the power goes. And up to two seconds when Redis itself crashes while the disk is busy: Redis then answers before it has written anything to the file | BullMQ when Redis runs with `appendfsync everysec`, which is what [BullMQ's guide](https://docs.bullmq.io/guide/going-to-production) recommends |
| 4. Snapshots only | Everything since the last snapshot, which can be minutes, when Redis crashes or the power goes | BullMQ on Redis as it is released |

**BullMQ needs to be read with care.** In the first table below it runs at level 1, a setting Redis itself calls very slow and few run it with. At the setting its own guide recommends it is on level 3, one level below this queue and honker at their fastest: with `NORMAL` they lose nothing when a program crashes, and Redis with `everysec` can. And as Redis is released, without its append-only file, it is on level 4. So compare BullMQ's level 1 numbers with the level 1 numbers of the others, and read its faster numbers as what they are: faster because less is promised.

Redis says this itself: with `always` there is [one write and one sync before the replies are sent](https://redis.io/docs/latest/operate/oss_and_stack/management/persistence/), and with `everysec` you may lose a second of data. The two seconds are in its source: while a sync of the file is still running, Redis holds back the write for up to two seconds and goes on answering.

## What was measured

Four loops, the same for all four:

| Loop | What a goroutine does |
| --- | --- |
| Push | sends one message and waits until it is accepted, again and again |
| Push 1000 at once | sends 1000 messages and then waits once: one transaction, 1000 publishes and then their confirms, or one bulk call |
| Take and confirm | takes one message and confirms it, from a queue filled before the clock starts |
| Both at once | that many goroutines push while as many take and confirm |

Messages are 100 bytes. Each loop ran for 3 seconds, three times, with 1, 16 and 64 goroutines, and the tables give the middle run in messages a second. The four ran one after the other within 45 minutes, on a machine that did nothing else.

The machine is the one of the [benchmarks](benchmarks.md): a Google Cloud VM with 4 cores of an AMD EPYC 7B13 and ext4 on a persistent disk. On that disk a sync of a file that keeps its length takes 0.37 ms with `fdatasync` and 1.1 ms with `fsync`. When the file grew, either takes 1.2 ms. Clients and servers shared the 4 cores.

| | Version | How it ran |
| --- | --- | --- |
| This queue | commit 18f48a4 | WAL, one `*sql.DB` |
| RabbitMQ | 4.4.1 on Erlang 27.3.4.20 | one node with the settings it is released with, [amqp091-go](https://github.com/rabbitmq/amqp091-go) 1.17.0, a connection for each producer and each consumer. Publishes are mandatory: the broker would send back a message that reaches no queue |
| BullMQ | 6.7.10 with ioredis 6.1.0, on Redis 8.12.0 and Node 26.13.1 | one Redis with its append-only file on and its snapshots off, and otherwise the settings it is released with. One Node process: one `Queue` that every loop adds to, and one `Worker` whose concurrency is the number of goroutines of the others. Finished jobs are removed |
| honker | v0.6.0 | its extension loaded into mattn/go-sqlite3 1.14.48 by its own Go binding |

## Level 1: every message on the disk before the call returns

- **This queue**: `synchronous=FULL`, the default.
- **RabbitMQ**: a [quorum queue](https://www.rabbitmq.com/docs/quorum-queues), persistent messages, and the producer waits for the broker's confirm. Consumers confirm each message and hold one at a time (a prefetch of 1), as a `Consume` with one worker does.
- **BullMQ**: Redis with `appendfsync always`.
- **honker**: its binding sets `synchronous=NORMAL` and has no option for another. For this table the binding was changed in one line to set `FULL`.

| Messages a second | This queue | RabbitMQ, quorum queue | BullMQ, Redis `always` | honker, changed to `FULL` |
| --- | ---: | ---: | ---: | ---: |
| Push, 1 goroutine | 1,845 | 699 | 701 | 704 |
| Push, 16 | 13,065 | 5,829 | 5,322 | 636 |
| Push, 64 | 41,585 | 18,243 | 13,606 | 360 |
| Push 1000 at once | 87,058 | 41,976 | 18,877 | 24,606 |
| Take and confirm, 1 | 909 | 714 | 687 | 326 |
| Take and confirm, 16 | 7,041 | 5,993 | 4,471 | 316 |
| Take and confirm, 64 | 20,019 | 19,173 | 9,391 | 288 |
| Both at once, 1 | 610 | 414 | 386 | 230 |
| Both at once, 16 | 5,630 | 5,311 | 3,697 | 209 |
| Both at once, 64 | 16,088 | 12,881 | 7,088 | 87 |

What the rows say:

- **One goroutine pays for one sync of the disk with each message, and the sync is not the same everywhere.** This driver syncs with `fdatasync`, as SQLite does when it is built for Linux the usual way, and a WAL file that is used again keeps its length: that is the 0.37 ms sync. mattn/go-sqlite3, under honker, is built to call `fsync`, which also writes the times of the file: the 1.1 ms sync. Redis appends to a file that grows: the 1.2 ms sync. All of these are as safe as each other, since `fdatasync` writes everything that reading the data back needs.
- **With more goroutines, this queue, RabbitMQ and Redis all put many messages into one sync.** Here that is the driver's [group commit](group-commit.md). honker has nothing like it, so its numbers fall as goroutines are added: they take turns, and each still pays for its own sync.
- **Handling a message costs this queue two writes, one that takes it and one that writes its result, both on the disk before they return.** RabbitMQ's consumer sends its confirmation and does not wait: the protocol has no answer to it. So a consumer of RabbitMQ never learns when its confirmation is safe, and a consumer here does.
- **On this level, pushing 1000 at once is the fastest way in for all four.** Use it whenever messages come in groups.

## RabbitMQ the way it is usually run

Two things make RabbitMQ faster than the table above shows, and each has a price.

**Consumers that hold many messages.** With a prefetch of 100 the broker sends a consumer up to 100 messages ahead of its confirmations. RabbitMQ's documentation [recommends 100 to 300](https://www.rabbitmq.com/docs/confirms#channel-qos-prefetch-throughput). In v0.2 this queue did the same with `PopN` and `AckAll`, still on level 1: `AckAll` returned once its confirmations were on the disk. Since v0.3 a `Consume` takes as many messages as it has free workers with one write ([How fast](queue.md#how-fast)).

| Messages a second, 1 / 16 / 64 consumers | One at a time | 100 at a time |
| --- | ---: | ---: |
| Take and confirm, this queue (`Pop` and `Ack`, then `PopN` and `AckAll`) | 903 / 7,037 / 19,778 | 40,997 / 98,504 / 110,181 |
| Take and confirm, RabbitMQ quorum queue (prefetch 1, then 100) | 714 / 5,993 / 19,173 | 28,409 / 88,829 / 97,164 |
| Both at once, RabbitMQ quorum queue | 414 / 5,311 / 12,881 | 403 / 5,438 / 12,644 |

With 64 consumers a backlog empties five times as fast as one message at a time, in both, and one consumer alone does 40 to 45 times as much. As in the first table, a RabbitMQ consumer sends its confirmations and does not wait for an answer to each. For RabbitMQ a steady flow gains nothing: there pushing is the limit. The price is the same in both: up to 100 messages sit with a consumer. They are not lost when it dies, they are handed out again, but they wait behind a slow handler while other consumers are idle, and more of them are handled twice.

This queue's two numbers are from a second run of its benchmarks (`linux-amd64-liustack-batch.txt`), which is why `Pop` and `Ack` differs a little from the first table. Its pushing and taking at once was not measured with batches.

**Classic queues.** RabbitMQ's documentation says [classic queues](https://www.rabbitmq.com/docs/classic-queues) are for uses where data safety is not a priority. One producer got 3,409 confirms a second on a disk where a sync takes at least 0.37 ms, which is 2,700 syncs a second at most. So these confirms did not each wait for a sync of the disk, and the numbers are not on level 1:

| Classic queue, 1 / 16 / 64 | Messages a second |
| --- | ---: |
| Push | 3,409 / 17,369 / 28,327 |
| Push 1000 at once | 66,135 |
| Take and confirm, prefetch 1 | 7,597 / 30,300 / 37,607 |
| Take and confirm, prefetch 100 | 55,804 / 69,342 / 54,128 |
| Both at once, prefetch 1 | 2,061 / 11,043 / 16,497 |

## Levels 2 and 3: without waiting for the disk

Here a call returns before the disk has the message. The first two columns are on level 2: a crash of the program loses nothing. BullMQ's column is on level 3, the setting its guide recommends: a crash of Redis can lose what it answered.

| Messages a second | This queue, `NORMAL` | honker, as it comes | BullMQ, Redis `everysec` (level 3) |
| --- | ---: | ---: | ---: |
| Push, 1 goroutine | 13,011 | 13,452 | 7,802 |
| Push, 16 | 63,487 | 12,405 | 30,578 |
| Push, 64 | 113,680 | 11,082 | 34,984 |
| Push 1000 at once | 96,519 | 26,584 | 25,098 |
| Take and confirm, 1 | 8,164 | 911 | 5,024 |
| Take and confirm, 16 | 26,527 | 983 | 16,245 |
| Take and confirm, 64 | 42,137 | 1,014 | 17,699 |
| Both at once, 1 | 4,958 | 895 | 5,184 |
| Both at once, 16 | 20,918 | 996 | 10,940 |
| Both at once, 64 | 31,334 | 1,005 | 11,831 |

honker had no failed call in any run: no `database is locked`. BullMQ's Node process used up to 83% of one core at this setting, so part of its limit here may be Node and not Redis. In the level 1 table it stayed under 55%.

### Why honker takes messages slowly

Before each claim honker runs a statement that moves messages with no attempts left to its table of dead messages (`claim_batch` in [honker_ops.rs](https://github.com/russellromney/honker/blob/350c3e596dfb88dd5cc0b8e0aba963817fbbf561/honker-core/src/honker_ops.rs)). That statement looks at every message of the queue that is ready to be taken, so a claim costs more the more messages wait. Copies of the two statements, timed on their own on a machine of the same kind:

| Messages waiting | The statement before the claim | The claim itself |
| ---: | ---: | ---: |
| 1 | 63 µs | 132 µs |
| 1,000 | 226 µs | 120 µs |
| 10,000 | 1.54 ms | 131 µs |

The take-and-confirm loop starts with thousands of messages waiting, which is why honker stays near 1,000 a second there whatever the number of goroutines. With a short queue it is several times faster.

## What each one gives you

| | This queue | RabbitMQ | BullMQ | honker |
| --- | --- | --- | --- | --- |
| A message is on the disk when the push returns | yes, as it comes | yes, with a quorum queue and confirms | only with `appendfsync always` | not after a power loss |
| Nothing answered is lost when a program crashes | yes | yes, with a quorum queue | not with `everysec`, and not with Redis as released | yes |
| A confirmation is on the disk when it returns | yes | the consumer is not told | only with `appendfsync always` | not after a power loss |
| A message commits with your own write | yes | no | no | yes |
| Programs on other machines | no | yes | yes | no |
| Other processes on the same machine | yes, a waiting `Consume` sees their message within a second | yes | yes | yes, within milliseconds |
| The queue survives the loss of the machine | up to the last upload of the [replica](replication.md) | yes, with three or more nodes | up to what the replica had received: Redis sends to replicas after it answers | not on its own |
| A consumer takes many messages at once | yes, as many as `Consume` has free workers, with one write | yes | in the paid edition | yes |
| Routing, schedules, priorities | no | routing, one message to many queues, priorities | schedules, priorities, rate limits, jobs that wait for other jobs | priorities, schedules |
| Languages | Go | most | Node, Python, Go and more | Python, Node, Go and more |
| What you run beside your program | nothing | a broker | a Redis that holds every job in memory | nothing, but its Go binding needs cgo |

honker is more than a queue: it also has notifications across processes and streams. It calls itself alpha software. Only its queue is compared here.

## Which to choose

**This queue**, when the program is in Go, runs on one machine and already keeps its data in SQLite. The work is what a request should not wait for: emails, webhooks, calls to other services. You get messages that commit with your data and are on the disk when the call returns, and nothing new to run or to back up.

**RabbitMQ**, when producers and consumers are on different machines or in different languages, when one message must reach several kinds of consumers, or when the queue has to survive the loss of a machine without a gap.

**BullMQ**, when the program is in Node, already runs a Redis, and wants schedules, rate limits and jobs that depend on jobs out of the box. Decide first what a lost job costs: run Redis with `always` and take the numbers of the first table, or run it with `everysec` and accept that a crash can lose the jobs of the last seconds.

**honker**, when the program is not in Go, or when you want its notifications and streams, and the load is a few hundred messages a second.

## What these numbers do not say

- RabbitMQ ran as one node. In production a quorum queue has three or more nodes on separate machines: each publish then also waits for the network, and in return the queue survives a machine.
- BullMQ ran in one Node process, which runs on one thread. Several processes can do more, up to what Redis does on its one thread. BullMQ's library for Go and its PostgreSQL backend were not measured.
- Every server ran with the settings it is released with, apart from those named above. Nobody tuned any of the four.
- The loops do nothing with a message. A handler that sends an email takes milliseconds, and then all four are faster than the work.
- The numbers were not checked against PerfTest, RabbitMQ's own load tool.

## Run it yourself

The four programs, the scripts that build and run them, and how to read their output are in [bench/queue/README.md](../bench/queue/README.md). The outputs behind these tables are in `bench/published/queue/`.
