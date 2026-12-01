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

- **At the same safety, this queue moves messages at RabbitMQ's speed, not faster everywhere:** more single pushes and about as many takes, and fewer than a RabbitMQ consumer that holds 100 messages.
- **With every message on the disk before the call returns, this queue pushes two to three times as many messages a second, one at a time, as a RabbitMQ quorum queue or BullMQ.** It takes about as many as RabbitMQ, and with 64 goroutines twice as many as BullMQ.
- **BullMQ as it is usually run is the least safe of the four.** With the Redis setting its guide recommends, a crash of Redis can lose jobs it already accepted. This queue and honker lose nothing when a program crashes, at any setting, and neither does a RabbitMQ quorum queue. See [the next section](#how-safe-each-setting-is).
- **RabbitMQ empties a backlog faster when its consumers hold 100 messages at a time:** with 64 consumers five times as fast as this queue, and the gap is larger with fewer. The price is up to 100 messages sitting with one consumer, behind a slow handler, while others are idle. Here a `Consume` takes as many messages as it has free workers with one write, and writes the result of each on its own. See [below](#rabbitmq-the-way-it-is-usually-run).
- **RabbitMQ and BullMQ serve programs on many machines.** This queue is a table in one file on one machine.
- **A queue in the database commits a message together with your own write.** This queue and honker do that. A broker and Redis cannot.
- **honker does not get faster with more goroutines**: each of its writes pays for a commit of its own. With 64 goroutines, at honker's own setting, this queue pushed 8 times as many messages a second and took 42 times as many.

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

In this queue the goroutines that take are the workers of one `Consume`. Messages are 100 bytes. Each loop ran for 3 seconds, three times, with 1, 16 and 64 goroutines, and the tables give the middle run in messages a second. The four ran one after the other within about an hour on 2026-12-01, on a machine that did nothing else.

The machine is the one of the [benchmarks](benchmarks.md): a Google Cloud VM with 4 cores of an AMD EPYC 7B13 and ext4 on a persistent disk. On that disk a sync of a file that keeps its length takes 0.37 ms with `fdatasync` and 1.1 ms with `fsync`. When the file grew, either takes 1.2 ms. Clients and servers shared the 4 cores.

| | Version | How it ran |
| --- | --- | --- |
| This queue | commit d75c3b2 | WAL, one `*sql.DB` |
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
| Push, 1 goroutine | 1,710 | 589 | 632 | 675 |
| Push, 16 | 12,193 | 5,343 | 4,715 | 597 |
| Push, 64 | 33,578 | 16,370 | 12,131 | 435 |
| Push 1000 at once | 134,604 | 37,621 | 16,831 | 24,477 |
| Take and confirm, 1 | 768 | 588 | 597 | 265 |
| Take and confirm, 16 | 5,613 | 5,298 | 3,932 | 280 |
| Take and confirm, 64 | 17,188 | 16,091 | 8,562 | 244 |
| Both at once, 1 | 542 | 357 | 358 | 194 |
| Both at once, 16 | 5,066 | 4,523 | 3,427 | 163 |
| Both at once, 64 | 14,430 | 10,674 | 6,513 | 146 |

What the rows say:

- **One goroutine pays for one sync of the disk with each message, and the sync is not the same everywhere.** This driver syncs with `fdatasync`, as SQLite does when it is built for Linux the usual way, and a WAL file that is used again keeps its length: that is the 0.37 ms sync. mattn/go-sqlite3, under honker, is built to call `fsync`, which also writes the times of the file: the 1.1 ms sync. Redis appends to a file that grows: the 1.2 ms sync. All of these are as safe as each other, since `fdatasync` writes everything that reading the data back needs.
- **With more goroutines, this queue, RabbitMQ and Redis all put many messages into one sync.** Here that is the driver's [group commit](group-commit.md). honker has nothing like it, so its numbers fall as goroutines are added: they take turns, and each still pays for its own sync.
- **This queue, as it comes, writes the result of each message on its own, and a worker takes its next message only once that write is on the disk.** The write that takes messages takes as many as there are free workers. RabbitMQ's consumer sends its confirmation and does not wait: the protocol has no answer to it. So a consumer of RabbitMQ never learns when its confirmation is safe.
- **On this level, pushing 1000 at once is the fastest way in for all four.** Use it whenever messages come in groups.

## RabbitMQ the way it is usually run

Two things make RabbitMQ faster than the table above shows, and each has a price.

**Consumers that hold many messages.** With a prefetch of 100 the broker sends a consumer up to 100 messages ahead of its confirmations. RabbitMQ's documentation [recommends 100 to 300](https://www.rabbitmq.com/docs/confirms#channel-qos-prefetch-throughput). A `Consume` here, as it comes, holds no message ahead of its workers: it takes as many as it has free workers with one write, and writes the result of each on its own ([How fast](queue.md#how-fast)). [`Prefetch(n)`](queue.md#prefetch) lets it hold up to `n` more, taken ahead or with the result not yet written, at the price described below.

| Messages a second, 1 / 16 / 64 consumers | Take and confirm | Both at once |
| --- | ---: | ---: |
| This queue, `Consume` with 1, 16 and 64 workers | 768 / 5,613 / 17,188 | 542 / 5,066 / 14,430 |
| RabbitMQ quorum queue, prefetch 1 | 588 / 5,298 / 16,091 | 357 / 4,523 / 10,674 |
| RabbitMQ quorum queue, prefetch 100 | 25,718 / 77,344 / 92,570 | 358 / 5,009 / 11,224 |

With a prefetch of 100 and 64 consumers, RabbitMQ empties a backlog almost six times as fast as with a prefetch of 1, and five times as fast as this queue. One consumer alone does 44 times as much. As in the first table, a RabbitMQ consumer sends its confirmations and does not wait for an answer to each. A steady flow gains little: there pushing is the limit. The price: up to 100 messages sit with a consumer. They are not lost when it dies, they are handed out again, but they wait behind a slow handler while other consumers are idle, and more of them are handled twice. `Prefetch(100)` costs a `Consume` the same, and on a machine of the same type made it drain a backlog 15, 3.9 and 1.6 times as fast with 1, 16 and 64 workers, each result still on the disk once written ([Prefetch](queue.md#prefetch)).

**Classic queues.** RabbitMQ's documentation says [classic queues](https://www.rabbitmq.com/docs/classic-queues) are for uses where data safety is not a priority. One producer got 3,059 confirms a second on a disk where a sync takes at least 0.37 ms, which is 2,700 syncs a second at most. So these confirms did not each wait for a sync of the disk, and the numbers are not on level 1:

| Classic queue, 1 / 16 / 64 | Messages a second |
| --- | ---: |
| Push | 3,059 / 15,781 / 24,266 |
| Push 1000 at once | 61,060 |
| Take and confirm, prefetch 1 | 7,304 / 27,480 / 27,240 |
| Take and confirm, prefetch 100 | 43,025 / 48,011 / 56,429 |
| Both at once, prefetch 1 | 1,888 / 10,073 / 14,413 |

## Levels 2 and 3: without waiting for the disk

Here a call returns before the disk has the message. The first two columns are on level 2: a crash of the program loses nothing. BullMQ's column is on level 3, the setting its guide recommends: a crash of Redis can lose what it answered.

| Messages a second | This queue, `NORMAL` | honker, as it comes | BullMQ, Redis `everysec` (level 3) |
| --- | ---: | ---: | ---: |
| Push, 1 goroutine | 12,959 | 13,435 | 7,701 |
| Push, 16 | 53,566 | 12,238 | 30,078 |
| Push, 64 | 85,408 | 10,784 | 34,307 |
| Push 1000 at once | 157,535 | 26,754 | 24,523 |
| Take and confirm, 1 | 6,134 | 906 | 4,778 |
| Take and confirm, 16 | 21,554 | 951 | 15,812 |
| Take and confirm, 64 | 40,044 | 963 | 17,239 |
| Both at once, 1 | 4,411 | 899 | 4,984 |
| Both at once, 16 | 17,905 | 1,050 | 10,525 |
| Both at once, 64 | 30,379 | 1,000 | 11,461 |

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
| A consumer takes many messages at once | yes, as many as `Consume` has free workers, with one write, and up to `n` more with `Prefetch(n)` | yes | in the paid edition | yes |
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
