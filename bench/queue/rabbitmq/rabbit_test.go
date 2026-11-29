// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

// The benchmarks of queue/bench_test.go against RabbitMQ, as close as the
// two allow: messages of 100 bytes, persistent, in a durable queue, each
// publish waited for until the broker confirms it, each delivery confirmed
// by the consumer. As PerfTest does, each producer and each consumer has a
// connection of its own.
//
//	RMQ_URL         amqp://guest:guest@127.0.0.1:5672/
//	RMQ_QUEUE_TYPE  quorum (default) or classic
//	RMQ_PREFETCH    messages a consumer may hold unconfirmed, 1 if not set
package rabbit

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
)

var (
	body       = make([]byte, 100)
	goroutines = []int{1, 16, 64}
	seq        atomic.Int64
)

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func dial(b *testing.B) (*amqp.Connection, *amqp.Channel) {
	b.Helper()
	c, err := amqp.Dial(env("RMQ_URL", "amqp://guest:guest@127.0.0.1:5672/"))
	if err != nil {
		b.Fatal(err)
	}
	ch, err := c.Channel()
	if err != nil {
		b.Fatal(err)
	}
	return c, ch
}

// newQueue declares a queue of its own for a benchmark.
func newQueue(b *testing.B) string {
	b.Helper()
	c, ch := dial(b)
	defer c.Close()
	name := fmt.Sprintf("bench-%d-%d", os.Getpid(), seq.Add(1))
	if _, err := ch.QueueDeclare(name, true, false, false, false, amqp.Table{"x-queue-type": env("RMQ_QUEUE_TYPE", "quorum")}); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		c, ch := dial(b)
		defer c.Close()
		ch.QueueDelete(name, false, false, false)
	})
	return name
}

type producer struct {
	c  *amqp.Connection
	ch *amqp.Channel
}

func newProducer(b *testing.B) *producer {
	b.Helper()
	c, ch := dial(b)
	if err := ch.Confirm(false); err != nil {
		b.Fatal(err)
	}
	return &producer{c, ch}
}

func (p *producer) send(q string) (*amqp.DeferredConfirmation, error) {
	return p.ch.PublishWithDeferredConfirmWithContext(context.Background(), "", q, true, false,
		amqp.Publishing{DeliveryMode: amqp.Persistent, Body: body})
}

// fill publishes n messages 1000 at a time, each batch waited for.
func fill(b *testing.B, q string, n int) {
	b.Helper()
	p := newProducer(b)
	defer p.c.Close()
	confirms := make([]*amqp.DeferredConfirmation, 0, 1000)
	for n > 0 {
		confirms = confirms[:0]
		for i := min(n, 1000); i > 0; i-- {
			dc, err := p.send(q)
			if err != nil {
				b.Fatal(err)
			}
			confirms = append(confirms, dc)
		}
		for _, dc := range confirms {
			if !dc.Wait() {
				b.Fatal("a publish was refused")
			}
		}
		n -= len(confirms)
	}
}

// pushAll connects g producers. start runs them: they publish n messages
// between them, one at a time, each waited for.
func pushAll(b *testing.B, q string, g, n int) (start func() *sync.WaitGroup) {
	b.Helper()
	ps := make([]*producer, g)
	for i := range ps {
		ps[i] = newProducer(b)
	}
	var left atomic.Int64
	left.Store(int64(n))
	return func() *sync.WaitGroup {
		var wg sync.WaitGroup
		for _, p := range ps {
			wg.Go(func() {
				defer p.c.Close()
				for left.Add(-1) >= 0 {
					dc, err := p.send(q)
					if err != nil {
						b.Error(err)
						return
					}
					if !dc.Wait() {
						b.Error("a publish was refused")
						return
					}
				}
			})
		}
		return &wg
	}
}

// drain connects g consumers. start lets them consume: they take n messages
// between them and confirm each. A consumer closes its channel when all are
// taken, which the broker answers after the confirmations before it.
func drain(b *testing.B, q string, g, n int) (start func() *sync.WaitGroup) {
	b.Helper()
	prefetch, err := strconv.Atoi(env("RMQ_PREFETCH", "1"))
	if err != nil {
		b.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	b.Cleanup(cancel)
	var taken atomic.Int64
	type consumer struct {
		c  *amqp.Connection
		ch *amqp.Channel
	}
	cs := make([]consumer, g)
	for i := range cs {
		c, ch := dial(b)
		if err := ch.Qos(prefetch, 0, false); err != nil {
			b.Fatal(err)
		}
		cs[i] = consumer{c, ch}
	}
	return func() *sync.WaitGroup {
		var wg sync.WaitGroup
		for _, x := range cs {
			wg.Go(func() { consume(b, ctx, cancel, x.c, x.ch, q, n, &taken) })
		}
		return &wg
	}
}

func consume(b *testing.B, ctx context.Context, cancel func(), c *amqp.Connection, ch *amqp.Channel, q string, n int, taken *atomic.Int64) {
	defer c.Close()
	defer ch.Close()
	msgs, err := ch.Consume(q, "", false, false, false, false, nil)
	if err != nil {
		b.Error(err)
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case d, ok := <-msgs:
			if !ok {
				b.Error("the channel of a consumer was closed")
				return
			}
			if int(taken.Add(1)) > n {
				return // more than asked: left unconfirmed
			}
			if err := d.Ack(false); err != nil {
				b.Error(err)
				return
			}
			if int(taken.Load()) >= n {
				cancel()
			}
		}
	}
}

func perSecond(b *testing.B) {
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "msg/s")
}

func BenchmarkPush(b *testing.B) {
	for _, g := range goroutines {
		b.Run(fmt.Sprint("goroutines=", g), func(b *testing.B) {
			q := newQueue(b)
			start := pushAll(b, q, g, b.N)
			b.ResetTimer()
			start().Wait()
			perSecond(b)
		})
	}
}

// BenchmarkPushBatch: one producer publishes 1000 messages and then waits
// for the broker to confirm them, as BenchmarkPushTx commits 1000 at once.
func BenchmarkPushBatch(b *testing.B) {
	q := newQueue(b)
	b.ResetTimer()
	fill(b, q, b.N)
	perSecond(b)
}

func BenchmarkPopAck(b *testing.B) {
	for _, g := range goroutines {
		b.Run(fmt.Sprint("goroutines=", g), func(b *testing.B) {
			q := newQueue(b)
			fill(b, q, b.N)
			start := drain(b, q, g, b.N)
			b.ResetTimer()
			start().Wait()
			perSecond(b)
		})
	}
}

func BenchmarkThrough(b *testing.B) {
	for _, g := range goroutines {
		b.Run(fmt.Sprint("goroutines=", g), func(b *testing.B) {
			q := newQueue(b)
			pop, push := drain(b, q, g, b.N), pushAll(b, q, g, b.N)
			b.ResetTimer()
			popped := pop()
			push().Wait()
			popped.Wait()
			perSecond(b)
		})
	}
}
