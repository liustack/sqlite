---
summary: '怎么用 watcher 包从 SQLite 得到 realtime 更新和变化通知：监听一张表的改动（别的进程和 sqlite3 命令行写的也算），像 PocketBase realtime 那样通过 Server-Sent Events 推给浏览器，让搜索索引或缓存跟上，为什么 sqlite3_update_hook 不够用，跟 PocketBase、Supabase、Firebase 的对比，以及它的限制'
read_when:
  - 想让页面、看板或角标在一行数据变化时跟着更新（realtime 更新）
  - 被问到怎么在 SQLite 里收到通知、监听改动或订阅改动
  - 被问到程序怎么知道别的进程或 sqlite3 命令行改了数据库
  - 被问到为什么 sqlite3_update_hook 不够用
  - 想让搜索索引、缓存或别的服务跟数据库保持一致
  - 想在状态变化时发邮件或调 webhook
  - 被问到这个驱动跟 PocketBase realtime、Supabase Realtime 或 Firestore 监听比起来怎么样
  - 被问到每个服务进程能不能把所有改动推给自己的浏览器
audience: users
translatedFrom: 234c3fb30a0c
---

# 用 SQLite 做实时更新和变化通知

[English](realtime.md) · 简体中文

页面是你写的，背后的数据会变：订单付了款，来了一条消息，一个任务跑完了。SQLite 里提交的一行，应该马上到达浏览器，即使是 `sqlite3` 命令行写的（你的程序写的马上到，别的进程写的大约 0.1 秒内到），回滚了的写入永远不会到，程序停着的时候也不丢任何东西。搜索索引、缓存和该发出去的邮件也该跟上，而你不用去找每一处写这张表的代码。不需要 Postgres，不需要消息队列服务，不需要 Redis。

这就是 PocketBase 那样的 realtime，放在你自己的 Go 程序里。[`watcher`](watcher.zh-CN.md) 包监听一张表的改动，把每个提交了的改动交给你的一个函数，别的进程写的也一样（这也叫变更数据捕获，CDC）。这个函数拿改动做什么由你定：推给浏览器、更新索引、调一个服务。本页讲用它能做什么、一个完整的服务端、为什么 SQLite 的 update hook 不够用、跟别的产品比起来怎么样，以及它到哪里为止。

## 订阅改动之后能做什么

每一行写了用改动里的哪些字段、哪些选项。需要的信息改动里没有时，都按主键重新读这一行，因为一个改动可能来两次，顺序也不固定（[保证什么](watcher.zh-CN.md#保证什么)）。

| 你想要 | 这样做 |
| --- | --- |
| **实时页面**：看板、订单状态、带数字的角标、聊天列表 | 把每个改动推给已连上的浏览器（[下面的例子](#用-server-sent-events-在浏览器里做-realtime-更新)）。用 `Columns` 带上页面显示的列，浏览器就不用再发第二个请求。 |
| **搜索索引保持一致** | 插入或更新时，按 `c.New` 里的主键读这一行，写进索引。删除时，按 `c.Old` 里的主键从索引里删掉。两种都可以安全地跑两次。 |
| **不会过期的缓存** | 按 `c.New` 或 `c.Old` 里的主键删掉对应的缓存项。用 `UpdateOf` 和 `When` 收窄改动，改不了缓存值的写入就不会清掉它。 |
| **状态变化时的动作**：邮件、webhook、发到聊天里的消息 | 用 `UpdateOf("status")` 和 `When("NEW.status = 'shipped'")` 挑出改动。把 `c.ID` 当作这次调用的幂等键，用 `watcher.RetryIn` 稍后再试，用 `watcher.NoRetry` 处理永远不会好的错误。 |
| **另一个系统里的副本**：数据仓库、第二个服务 | 用 `Columns` 带上它要的列，把每个改动发过去（outbox 模式，outbox 由它替你保管）。失败的会隔越来越长的时间再来，彻底失败的留在 `watcher.Dead` 里，直到你 `Requeue`。 |
| **派生数据**：合计、计数器、汇总表 | 按改动里的主键从表里重新算出这个值，不要在原值上加一，这样一个改动来两次也没有害处。派生数据在同一个数据库里时，自己写一个触发器更简单：它和这次写入在同一个事务里。 |

## 用 Server-Sent Events 在浏览器里做 realtime 更新

Server-Sent Events（SSE）就是一个一直开着的普通 HTTP 响应，浏览器用 `EventSource` 读它。它会自己重连，两边都不用额外的库。

下面的服务端监视 `orders` 表。每个改动交给一个 hub，hub 再发给每个已连上的浏览器。用到的包有 `context`、`database/sql`、`encoding/json`、`errors`、`fmt`、`log`、`net/http`、`sync`、`github.com/liustack/sqlite/cdc` 和 `github.com/liustack/sqlite/queue`，数据库是用 `sqlite.Open("app.db")` 打开的那个。

hub 给每个浏览器一个带缓冲的 channel。跟不上的浏览器不能拖住 `Consume` 的处理函数，所以它的缓冲满了就把它丢掉：关闭它的 channel，它的流随之结束，浏览器会重新连上来。

```go
// client 是一个已连上的浏览器。
type client struct {
	ch   chan []byte
	keep func(*cdc.Change) bool
}

// hub 把每个改动发给想要它的客户端。
type hub struct {
	mu      sync.Mutex
	clients map[*client]struct{}
}

func newHub() *hub { return &hub{clients: map[*client]struct{}{}} }

func (h *hub) register(keep func(*cdc.Change) bool) *client {
	c := &client{ch: make(chan []byte, 16), keep: keep}
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	return c
}

func (h *hub) unregister(c *client) {
	h.mu.Lock()
	delete(h.clients, c)
	h.mu.Unlock()
}

// broadcast 从不等客户端。缓冲满了的客户端会被丢掉，
// 它的 channel 被关闭，流随之结束，浏览器会重新连上来。
func (h *hub) broadcast(change *cdc.Change, msg []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.clients {
		if !c.keep(change) {
			continue
		}
		select {
		case c.ch <- msg:
		default:
			delete(h.clients, c)
			close(c.ch)
		}
	}
}

// publish 是 Consume 的处理函数。Missed 消息说明改动可能丢了：
// 浏览器重新连上时会重新加载这些行。
func (h *hub) publish(ctx context.Context, m *queue.Message) error {
	c, err := cdc.Decode(m)
	if errors.Is(err, cdc.ErrChangesLost) {
		log.Println(err)
		return nil
	}
	if err != nil {
		return err
	}
	msg, err := json.Marshal(map[string]any{"op": c.Op.String(), "new": c.New, "old": c.Old})
	if err != nil {
		return err
	}
	h.broadcast(c, msg)
	return nil
}
```

`keep` 是按浏览器决定它能看什么的地方。每个浏览器有自己的函数，每个改动都会交给它。`broadcast` 对每个客户端跑它的时候占着锁，所以要快，也不要在里面查数据库。需要的信息在浏览器连上来时查好，比如会话里的用户 id，然后拿改动去对照它。

一个浏览器的流，以及把它们拼起来的服务端：

```go
// events 是一个浏览器的事件流。
func (h *hub) events(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming is not supported", http.StatusInternalServerError)
		return
	}
	// 在这里按用户决定：看会话，
	// 只在用户有权看到这一行时才放行这个改动。
	c := h.register(func(*cdc.Change) bool { return true })
	defer h.unregister(c)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	fl.Flush()
	for {
		select {
		case msg, ok := <-c.ch:
			if !ok {
				return // 因为太慢被丢掉了
			}
			fmt.Fprintf(w, "data: %s\n\n", msg)
			fl.Flush()
		case <-r.Context().Done():
			return
		}
	}
}
```

```go
// serve 监视 orders 表，并给出应用的 handler。
func serve(ctx context.Context, db *sql.DB) (http.Handler, error) {
	q, err := cdc.Watch(ctx, db, "orders", cdc.Columns("status", "total"))
	if err != nil {
		return nil, err
	}
	sub, err := q.Subscribe(ctx, "push")
	if err != nil {
		return nil, err
	}
	h := newHub()
	go func() {
		err := sub.Consume(ctx, h.publish, queue.OnError(func(err error) { log.Println("watch orders:", err) }))
		if ctx.Err() == nil {
			log.Println("watch orders ended:", err)
		}
	}()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /events", h.events)
	// 应用的路由放在这里，比如 GET /orders，
	// 它给出当前的各行。
	return mux, nil
}
```

浏览器这一边：

```js
const es = new EventSource("/events");
es.onopen = () => reload();                          // 第一次连上和每次重连时
es.onmessage = (e) => apply(JSON.parse(e.data));     // {"op":"INSERT","new":{"id":7,"status":"paid","total":12.5},"old":null}
```

事件是 `{"op", "new", "old"}`：和改动一样，`new` 和 `old` 里是这张表被监视时带上的列。

这段代码作为测试在跑（`cdc/doc_example_test.go`）：一个客户端连上来，另一个 goroutine 插入一行，客户端收到这个事件。

### 浏览器回来的时候

改动流不是回放日志。一个改动只发给 `Run` 处理它那一刻已连上的浏览器，之后 hub 里就没有它了。离线的、休眠的、因为太慢被丢掉的浏览器，错过了这段时间里的改动，没有谁替它留着。

所以客户端每次连接都按这个顺序做：先打开流，再取页面当前的状态（上面的 `reload()`，从 `GET /orders` 这样的路由取），然后应用后面来的事件。先开流再取，是为了不丢掉两者之间发生的改动：它可能显示两次，而按行的主键应用改动，就让这没有害处。

会缓冲响应的反向代理会把事件扣住，直到缓冲满。给这个路由关掉缓冲（nginx 用 `proxy_buffering off`）。有些代理会关掉安静了一分钟的连接，所以每 30 秒左右往流里写一行注释（`: ping`）。

## 为什么 update hook 不够用

程序想知道 SQLite 变了，第一个想到的通常是 `sqlite3_update_hook`，或者盯着文件。它有四处不够：

- **它看不到别的进程。** hook 在做出写入的那条连接上被调用。程序怎么知道别的进程或 `sqlite3` 命令行改了数据库？用 hook 就是不知道。
- **它在提交之前运行，** 所以后来回滚的写入它也会触发。页面会显示一行从没存在过的数据。
- **它给的是表、操作和 rowid，** 不是这一行，等你去读的时候这一行可能已经没了或者变了。
- **什么都不保存。** 进程在提交之后、hook 的工作做完之前死了，这份工作就丢了。

`watcher` 的改动由触发器和这一行写在同一条语句里，所以它恰好在写入提交时存在，来自任何进程，并在数据库里等着，直到处理函数处理完。

## 跟 PocketBase realtime、Supabase 和 Firebase 比

这些都是把存下来的数据的变化交给程序或浏览器。区别在改动从哪来，以及还带着什么。

| | 它给什么 | 它要什么 |
| --- | --- | --- |
| **这个驱动**（`watcher`） | 一张表每个提交了的改动，连同改动前后的行，交给你程序里的一个函数。改动在写入的事务里写下，所以回滚没有改动，崩溃也不丢。改动留在数据库里直到处理完，失败会隔一段时间重试，没有进程在跑的时候也一样。别的进程和 `sqlite3` 命令行的写入也算。 | 往浏览器推送，以及谁能看到什么的规则，要你自己写。没有查询订阅，没有客户端 SDK，没有离线缓存，客户端之间没有广播和在线状态。至少一次，没有顺序。 |
| **PocketBase**（[realtime](https://pocketbase.io/docs/api-realtime/)） | 一个客户端 SDK 加一条 SSE 连接：客户端订阅一个集合或一条记录，收到它的创建、更新和删除。集合的访问规则决定客户端能收到什么。 | 它自己的服务端和数据模型。 |
| **Supabase Realtime**（[文档](https://supabase.com/docs/guides/realtime)） | Postgres Changes（表的改动，按行级安全规则过滤）、Broadcast（客户端之间的消息）和 Presence（谁在线），带客户端库。 | 一个 Postgres 数据库和 Supabase 服务。 |
| **Firebase Firestore**（[监听](https://firebase.google.com/docs/firestore/query-data/listen)） | 对一个文档或一个查询的监听：先给当前结果，再给它之后的每个变化，带客户端 SDK、离线缓存和安全规则。 | 用 Firestore 当数据库。 |
| **自己写 `update_hook`** | SQLite 的 `sqlite3_update_hook`，在做出写入的那条连接上被调用。 | 每条连接一个回调，而且只在写入发生的进程里有效。它在提交之前运行，所以会看到后来回滚的写入。它没有行的值，也不保存任何东西：崩溃会丢掉没处理的。 |

这个驱动比自己写的 hook 多做的：改动和行一起写下，保存到你的代码处理完为止，来自任何进程，处理函数失败了会再试一次。它比那三个产品少做的：处理函数和浏览器之间什么都没有。hub、事件的格式、谁能看哪一行、重连的客户端拿到什么，都要你来写，例子里就是这样。

## 限制

- **一张表的改动由运行 `Run` 的各个进程共享，每个改动只给其中一个。** 有两个服务进程时，各拿到大约一半的改动，所以谁都没法把所有改动推给自己的浏览器。把推送放在一个进程里，这也是推荐的部署方式（[scaling](scaling.zh-CN.md)）。或者让处理函数自己把每个改动转发给其他进程，比如走消息系统或本机的 socket，每个进程把收到的发给自己的浏览器。发布期间新旧两个服务同时在跑，连在其中一个上的浏览器会错过另一个拿走的改动。重连的浏览器会重新加载，这就补上了。
- **延迟。** 同一个进程里的写入会马上唤醒 `Run`：在 Apple M4 上，处理函数在提交后大约 0.2 毫秒就拿到了改动（中位数，50 次写入里最多 0.6 毫秒）。别的进程或 `sqlite3` 命令行的写入，大约 0.1 秒内到达处理函数：`Run` 等着的时候，驱动每秒查 10 次别的进程有没有提交。
- **至少一次，没有顺序。** 一个改动可能来两次，同一行的两个改动可能以任意顺序到达。按行的主键应用事件，顺序要紧时比较 `At` 或重新读这一行。
- **客户端没有历史。** 改动在数据库里等着处理函数，hub 不保存它们。错过了一些的客户端重新加载。
- **大批量更新。** 一条更新一百万行的 `UPDATE`，会在它的事务里写下一百万个改动，并推出一百万个事件。用 `UpdateOf` 和 `When` 收窄被监视的范围，批量任务则自己推一个「重新加载」事件。
- **被监视的表写得更多。** 每一行还要写下它的改动，所以许多 goroutine 同时写的表，每秒写入的行数会比没被监视的表低（[代价](watcher.zh-CN.md#代价)）。
