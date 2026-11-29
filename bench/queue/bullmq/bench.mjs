// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

// The benchmarks of queue/bench_test.go against BullMQ, as close as the two
// allow: jobs with 100 bytes of data, each add waited for, each job
// completed by a worker and removed. As a Node program does, one process
// has one Queue for all that add and one Worker with a concurrency, so
// "goroutines=16" is 16 loops that add and a Worker with concurrency 16.
// The lines are those of go test -bench. Like it, a benchmark runs with
// more and more jobs until it takes BENCH_SECS seconds.
//
//	REDIS_PORT   the port of Redis on 127.0.0.1, 6390 if not set
//	BENCH_SECS   seconds a benchmark runs, 3 if not set
//	BENCH_COUNT  times each benchmark runs, 3 if not set
import os from 'node:os';
import { Queue, Worker } from 'bullmq';

const connection = { host: '127.0.0.1', port: Number(process.env.REDIS_PORT || 6390), maxRetriesPerRequest: null };
const secs = Number(process.env.BENCH_SECS || 3);
const count = Number(process.env.BENCH_COUNT || 3);
const body = 'x'.repeat(100);
const levels = [1, 16, 64];
let seq = 0;

async function newQueue() {
	const q = new Queue(`bench-${process.pid}-${++seq}`, { connection, defaultJobOptions: { removeOnComplete: true } });
	await q.waitUntilReady();
	return q;
}

async function drop(q) {
	await q.obliterate({ force: true });
	await q.close();
}

// timed runs f and gives the milliseconds it took and the share of one core
// this process used meanwhile.
async function timed(f) {
	const cpu = process.cpuUsage(), start = performance.now();
	await f();
	const ms = performance.now() - start, used = process.cpuUsage(cpu);
	return { ms, cpu: (used.user + used.system) / 10 / ms };
}

// fill adds n jobs 1000 at a time.
async function fill(q, n) {
	for (; n > 0; n -= 1000) {
		await q.addBulk(Array.from({ length: Math.min(n, 1000) }, () => ({ name: 'm', data: body })));
	}
}

// pushAll adds n jobs from g loops, one at a time, each waited for.
function pushAll(q, g, n) {
	let left = n;
	return Promise.all(Array.from({ length: g }, async () => {
		while (left-- > 0) {
			await q.add('m', body);
		}
	}));
}

// newWorker connects a Worker that does nothing with a job. start lets it
// work: the promise it gives ends when n jobs are completed, which is when
// Redis has answered that each is.
async function newWorker(q, g, n) {
	const w = new Worker(q.name, async () => {}, { connection, concurrency: g, autorun: false });
	await w.waitUntilReady();
	const start = () => new Promise((resolve, reject) => {
		let done = 0;
		w.on('completed', () => {
			if (++done === n) {
				resolve();
			}
		});
		w.on('failed', (job, err) => reject(err));
		w.on('error', reject);
		w.run().catch(reject);
	});
	return { start, close: () => w.close() };
}

const push = (g) => async (n) => {
	const q = await newQueue();
	const r = await timed(() => pushAll(q, g, n));
	await drop(q);
	return r;
};

const pushBatch = async (n) => {
	const q = await newQueue();
	const r = await timed(() => fill(q, n));
	await drop(q);
	return r;
};

const popAck = (g) => async (n) => {
	const q = await newQueue();
	await fill(q, n);
	const w = await newWorker(q, g, n);
	const r = await timed(w.start);
	await w.close();
	await drop(q);
	return r;
};

const through = (g) => async (n) => {
	const q = await newQueue();
	const w = await newWorker(q, g, n);
	const r = await timed(() => Promise.all([w.start(), pushAll(q, g, n)]));
	await w.close();
	await drop(q);
	return r;
};

async function bench(name, run) {
	for (let c = 0; c < count; c++) {
		let n = 100, r;
		for (;;) {
			r = await run(n);
			if (r.ms >= secs * 1000 || n >= 1e7) {
				break;
			}
			n = Math.max(n + 1, Math.min(n * 100, Math.ceil(n * secs * 1000 / r.ms * 1.2)));
		}
		console.log(`${name}-${os.availableParallelism()}\t${n}\t${Math.round(r.ms * 1e6 / n)} ns/op\t${Math.round(n * 1000 / r.ms)} msg/s\t${Math.round(r.cpu)} client-cpu%`);
	}
}

const only = new RegExp(process.env.BENCH || '.');
const all = [];
for (const g of levels) {
	all.push([`BenchmarkPush/goroutines=${g}`, push(g)]);
}
all.push(['BenchmarkPushBatch', pushBatch]);
for (const g of levels) {
	all.push([`BenchmarkPopAck/goroutines=${g}`, popAck(g)]);
}
for (const g of levels) {
	all.push([`BenchmarkThrough/goroutines=${g}`, through(g)]);
}
for (const [name, run] of all) {
	if (only.test(name)) {
		await bench(name, run);
	}
}
process.exit(0);
