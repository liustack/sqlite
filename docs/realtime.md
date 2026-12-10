---
summary: 'How to get realtime updates and change notifications from SQLite with the watcher package: listen for changes of a table (also those of other processes and the sqlite3 shell), push them to browsers over Server-Sent Events like PocketBase realtime, keep a search index or a cache in step, why sqlite3_update_hook is not enough, how it compares with PocketBase, Supabase and Firebase, and its limits'
read_when:
  - Making a page, a dashboard or a badge update when a row changes (realtime updates)
  - Asked how to get notified, listen for changes or subscribe to changes in SQLite
  - Asked how a program knows that another process or the sqlite3 shell changed the database
  - Asked why sqlite3_update_hook is not enough
  - Keeping a search index, a cache or another service in step with the database
  - Sending mail or calling a webhook when a status changes
  - Asked how this driver compares with PocketBase realtime, Supabase Realtime or Firestore listeners
  - Asked whether every server process can push every change to its own browsers
audience: users
---

# Realtime updates and change notifications with SQLite

English · [简体中文](realtime.zh-CN.md)

You wrote the page, and the data behind it changes: an order is paid, a message arrives, a job finishes. A row committed in SQLite should reach the browser at once, even when the `sqlite3` shell wrote it (at once when your program wrote it, within about 0.1 seconds when another process did), never for a write that rolled back, and with nothing lost while your program is down. The search index, the cache and the mail that goes out should follow too, without you finding every place that writes the table. No Postgres, no message broker, no Redis.

This is realtime like PocketBase's, inside your own Go program. The [`watcher`](watcher.md) package listens for changes of a table, and hands each committed one to a function of yours, also when another process wrote it (this is also called change data capture, CDC). What your function does with the change is up to you: push it to browsers, update an index, call a service. This page shows what to build with that, one complete server, why SQLite's update hook is not enough, how it compares with other products, and where it stops.

## What you can build when you subscribe to changes

Each line says which fields of the change and which options to use. All of them read the row again by its key when they need more than the change holds, because a change may come twice and in no set order ([What it guarantees](watcher.md#what-it-guarantees)).

| You want | Do this |
| --- | --- |
| **A live page**: a dashboard, the status of an order, a badge with a count, a list of chats | Push each change to the connected browsers ([the example below](#realtime-updates-in-the-browser-over-server-sent-events)). Carry the columns the page shows with `Columns`, so the browser needs no second request. |
| **A search index in step** | On an Insert or an Update, read the row by `c.New`'s key and write it to the index. On a Delete, remove the key in `c.Old`. Both are safe to run twice. |
| **A cache that does not go stale** | Delete the cached entry named by the key in `c.New` or `c.Old`. Narrow the changes with `UpdateOf` and `When` so that a write that cannot change the cached value does not clear it. |
| **An action when a state changes**: mail, a webhook, a message to a chat | `UpdateOf("status")` and `When("NEW.status = 'shipped'")` pick the change. Use `c.ID` as the idempotency key of the call, `watcher.RetryIn` to try later and `watcher.NoRetry` for an error that will not go away. |
| **A copy in another system**: a warehouse, a second service | Carry the columns it needs with `Columns` and send each change (the outbox pattern, with the outbox kept for you). A failure comes again with growing waits, and what failed for good waits in `watcher.Dead` until you `Requeue` it. |
| **Derived data**: totals, counters, a summary table | Compute the value again from the table by the key in the change, instead of adding one to it, so that a change that comes twice does no harm. When the derived data is in the same database, a trigger of your own is simpler: it runs in the same transaction as the write. |

## Realtime updates in the browser, over Server-Sent Events

Server-Sent Events (SSE) is a plain HTTP response that stays open, and the browser reads it with `EventSource`. It reconnects by itself, and needs no extra library on either side.

The server below watches the `orders` table. Each change goes to a hub, and the hub gives it to every connected browser. The imports are `context`, `database/sql`, `encoding/json`, `errors`, `fmt`, `log`, `net/http`, `sync`, `github.com/liustack/sqlite/cdc`, `github.com/liustack/sqlite/queue`, and the database is one opened with `sqlite.Open("app.db")`.

The hub keeps one buffered channel for each browser. A browser that cannot keep up must not hold the handler of `Consume` back, so when its buffer is full it is dropped: its channel is closed and its stream ends. The browser connects again.

```go
// A client is one connected browser.
type client struct {
	ch   chan []byte
	keep func(*cdc.Change) bool
}

// A hub sends each change to the clients that want it.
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

// broadcast never waits for a client. One whose buffer is full is dropped
// and its channel closed, and its stream ends: the browser connects again.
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

// publish is the handler of Consume. A Missed message says changes may be
// lost: the browsers load the rows again as they connect again.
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

`keep` is the place to decide per browser what it may see. Each browser gets its own function, and it is given each change. `broadcast` runs it for each client while it holds the lock, so keep it fast and do not query the database in it. Look up what you need when the browser connects, such as the user id from the session, and test the change against that.

The stream of one browser, and the server that puts it together:

```go
// events is the stream of one browser.
func (h *hub) events(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming is not supported", http.StatusInternalServerError)
		return
	}
	// Decide per user here: look at the session, and let a change through
	// only when the user may see the row.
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
				return // dropped for being too slow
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
// serve watches the orders table and gives the handler of the app.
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
	// The routes of the app go here, such as GET /orders, which gives the
	// current rows.
	return mux, nil
}
```

The browser:

```js
const es = new EventSource("/events");
es.onopen = () => reload();                          // at the first connection and at each reconnection
es.onmessage = (e) => apply(JSON.parse(e.data));     // {"op":"INSERT","new":{"id":7,"status":"paid","total":12.5},"old":null}
```

The event is `{"op", "new", "old"}`: the same as the change, with `new` and `old` holding the columns the table was watched with.

This code runs as a test (`cdc/doc_example_test.go`): a client connects, another goroutine inserts a row, and the client gets the event.

### When the browser comes back

The change stream is not a replay log. A change goes to the browsers connected at the moment `Run` handles it, and is gone from the hub after that. A browser that was offline, asleep or dropped for being slow missed the changes in between, and nothing keeps them for it.

So a client does this at each connection, in this order: open the stream first, then fetch the current state of the page (`reload()` above, from a route such as `GET /orders`), then apply the events that follow. The stream is opened before the fetch so that a change made between the two is not lost: it may show twice, and applying a change by the key of the row makes that harmless.

A reverse proxy that buffers responses holds the events back until its buffer is full. Turn buffering off for the route (for nginx, `proxy_buffering off`). Some proxies close a connection that stays quiet for a minute, so write a comment line (`: ping`) to the stream every 30 seconds or so.

## Why an update hook is not enough

The usual first try, when a program wants to know that SQLite changed, is `sqlite3_update_hook`, or watching the file. It falls short in four ways:

- **It does not see other processes.** The hook is called on the connection that made the write. How does your program know that another process, or the `sqlite3` shell, changed the database? It does not, with a hook.
- **It runs before the commit,** so it also fires for a write that is rolled back afterwards. A page would show a row that never existed.
- **It gives the table, the operation and the rowid,** not the row, and the row may be gone or changed by the time you read it.
- **Nothing is kept.** If the process dies after the commit and before the hook's work is done, that work is lost.

A change of `watcher` is written by a trigger in the same statement as the row, so it exists exactly when the write is committed, from any process, and waits in the database until a handler has run on it.

## How it compares with PocketBase realtime, Supabase and Firebase

All of these show changes of stored data to a program or a browser. They differ in where the changes come from and what else comes with them.

| | What it gives | What it asks |
| --- | --- | --- |
| **This driver** (`watcher`) | Each committed change of a table to a function of your program, with the row before and after. Written in the transaction of the write, so no change for a rollback and none lost for a crash. Kept in the database until handled, retried with waits, also when no process runs. Writes by other processes and by the `sqlite3` shell count. | You write the push to browsers, and the rules of who sees what. No query subscriptions, no client SDK, no offline cache, no broadcast or presence between clients. At least once, no order. |
| **PocketBase** ([realtime](https://pocketbase.io/docs/api-realtime/)) | A client SDK and an SSE connection: clients subscribe to a collection or a record and get its creates, updates and deletes. The access rules of the collection decide what a client gets. | Its own server and data model. |
| **Supabase Realtime** ([docs](https://supabase.com/docs/guides/realtime)) | Postgres Changes (changes of tables, filtered by the row security rules), Broadcast (messages between clients) and Presence (who is online), with client libraries. | A Postgres database and the Supabase service. |
| **Firebase Firestore** ([listeners](https://firebase.google.com/docs/firestore/query-data/listen)) | Listeners on a document or a query: the current result first, then each change to it, with client SDKs, an offline cache and security rules. | Firestore as the database. |
| **`update_hook` by hand** | SQLite's `sqlite3_update_hook`, called on the connection that made the write. | One callback for each connection, in the process that writes only. It runs before the commit, so it also sees writes that are rolled back. It has no row values, and nothing is kept: a crash loses what was not handled. |

What this driver does that a hand-made hook does not: the change is written with the row and kept until your code has handled it, it comes from any process, and a failed handler is tried again. What it does not do, that the three products do: there is nothing between your handler and the browser. The hub, the format of the event, who may see which row and what a reconnecting client gets are yours to write, as the example shows.

## Limits

- **The changes of a table are shared among the processes that run `Run`, and each change goes to one of them.** With two server processes, each gets about half of the changes, so neither can push all changes to its own browsers. Run the push in one process, which is the recommended way to deploy ([scaling](scaling.md)). Or have the handler forward each change to the others yourself, such as over a message system or a local socket, and have each process send what it receives to its own browsers. During a deploy, when the old and the new server run together, browsers connected to one of them miss the changes the other took. A reconnecting browser reloads, which covers it.
- **Latency.** A write made in the same process wakes `Run` at once: on an Apple M4 the handler had the change about 0.2 ms after the commit (median, 0.6 ms at most in 50 writes). A write made by another process, or by the `sqlite3` shell, reaches the handler within about 0.1 seconds: while `Run` waits, the driver looks for commits of other processes 10 times a second.
- **At least once and no order.** A change can come twice, and two changes of one row can come in either order. Apply an event by the key of the row, and compare `At` or read the row again when the order matters.
- **No history for a client.** The changes wait in the database for the handler, and the hub does not keep them. A client that missed some reloads.
- **Large bulk updates.** An `UPDATE` of a million rows writes a million changes in its transaction and pushes a million events. Narrow what is watched with `UpdateOf` and `When`, and for a bulk job push one event that says "reload" yourself.
- **A watched table writes more.** Each row also writes its change, so a table that many goroutines write at once reaches fewer rows a second than one that is not watched ([What it costs](watcher.md#what-it-costs)).
