---
summary: Why this driver runs SQLite on one server with a backup that never breaks, what it keeps at any cost (data that is consistent, or can be made consistent), what it trades away (failover, staying up across machines), and the rules that keep that promise
read_when:
  - Deciding whether one server with SQLite is enough for a program, or whether it needs a distributed database
  - Asked why the driver or the replicator does not fail over by itself
  - Designing a feature that writes, copies or backs up data, and deciding what may be traded
audience: users
---

# Philosophy: data that stays consistent, and everything else is a trade-off

English · [简体中文](philosophy.zh-CN.md)

This driver exists so that you can run a program's database as one SQLite file on one server, and stop worrying about it. This page says what that rests on, what it gives up, and how every part of the driver and its packages is judged.

## The one thing that is not traded

The data must be consistent, or it must be possible to make it consistent in the end. Every other property is a trade, and each trade is judged by what it costs.

"In the end" allows a person to step in. If something goes wrong and a person, following the docs, can always bring the data back to a correct state, the problem is solved. What is never acceptable is data that is wrong with no way back: a lost commit that was reported as saved, a backup that mixes two histories, a restore that gives a state the database never had.

## Why one machine

A network between machines can always be cut, and a machine cut off cannot tell whether the others are down or only unreachable. While cut off, a system spread over machines must choose: stop answering, or answer and let its copies differ for a while (the CAP theorem). Many choose to answer and make the copies agree later (eventual consistency, often called BASE). Systems that fail over by themselves, such as those built on Raft or Paxos, make the same kind of trade: they buy staying up with several machines that must agree, and with protocols that have to be proven right in every timing.

One SQLite file written by one machine has no network inside it. Its transactions are fully consistent, with no partition to choose around. That is the part this driver keeps. The rest of the world is handled at the edge, with as little machinery as the promise allows:

- **The database:** one process writes it, and every write is committed before the call returns ([principles.md](principles.md)).
- **The backup:** a copy in S3-compatible storage that must never break, and may be a little behind ([replication.md](replication.md#what-it-is-for-and-what-it-is-not)).
- **Moving to another machine:** done by a person, in steps the docs give. While the backup is right, a person can always restore it and carry on.

## What is traded away

- **Failing over by itself.** When the machine is lost, a person starts the program on another one and it restores the backup. Automatic failover needs a design that is right in every timing, and a mistake there is exactly what breaks a backup.
- **Staying up across machines.** A database that must answer while any one machine is down needs several machines that agree on every write.
- **Writes from several machines to one database.** One file has one writer.
- **The last moment before a lost machine.** Writes not yet in the backup are lost with the machine, unless the program waits for the backup first (`replica.Sync`).

If a program cannot accept these, it needs a distributed database, not this driver. That is a fair choice, and a costly one: several machines, a consensus protocol, and its failure modes.

## The rules that keep the promise

- **Consistency first, then stability, then speed, then memory.** A change that is faster or smaller but could lose a write, return a wrong result or weaken a commit is not taken ([principles.md](principles.md#the-order)).
- **What keeps data consistent is enforced by something that cannot be fooled by timing:** SQLite's own lock for the database, and for the backup a write the store refuses when it would not continue the one history. Clocks, timeouts and guesses about whether another machine is alive may make things faster or friendlier, never safe. The replicator does not fully meet this yet: in some rare timings an old machine can still add files to a backup ([limits](replication.md#one-replicator-per-replica)). A restore never builds a mix of the two, but it may fail. Closing that gap is the next change to the replicator.
- **When the driver cannot tell what is right, it stops and says so.** A replicator refused by the store stops uploading, returns an error and reports it. It never guesses and carries on.
- **What a person must do is written down.** Moving a database to another machine is a step in the docs, not hidden automation ([replication.md](replication.md#moving-to-another-machine)). Anything new a person must do is written down the same way.
- **Every promise has its limits written next to it.** What the driver cannot promise is listed in [principles.md](principles.md#what-it-cannot-promise), and each package lists its own.
