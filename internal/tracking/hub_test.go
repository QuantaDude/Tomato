package tracking

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/platform/redis"
)

// openTestRedis connects to a dedicated logical database (default 1)
// so the tracking tests never touch db 0 or another package's database:
// dispatch owns db 11, and both packages FlushDB their own.
// The database is flushed on open, so tests must not run in parallel.
func openTestRedis(t *testing.T) *goredis.Client {
	t.Helper()
	addr := firstEnv("TEST_TRACKING_REDIS_ADDR", "TEST_REDIS_ADDR", "REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set; skipping Redis test")
	}
	db := 1
	if raw := os.Getenv("TEST_TRACKING_REDIS_DB"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			t.Fatalf("TEST_TRACKING_REDIS_DB = %q: must be a non-negative integer", raw)
		}
		db = parsed
	}
	ctx := context.Background()
	client, err := redis.Open(ctx, addr, "", db)
	if err != nil {
		t.Fatalf("open tracking-test Redis db %d at %s: %v", db, addr, err)
	}
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatalf("flush tracking-test Redis db %d: %v", db, err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func firstEnv(names ...string) string {
	for _, name := range names {
		if v := os.Getenv(name); v != "" {
			return v
		}
	}
	return ""
}

// waitReady polls the subscriber until the queue holds something, with a
// deadline instead of a sleep.
func waitReady(t *testing.T, sub *Subscriber, deadline time.Time) {
	t.Helper()
	for {
		select {
		case <-sub.Ready():
			return
		case <-time.After(5 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("no message arrived before %s", deadline.Format(time.RFC3339))
		}
	}
}

func TestQueueCoalescesLocationsAndKeepsOrderMessages(t *testing.T) {
	q := newStreamQueue()
	channel := "rider:1"
	for _, lat := range []string{"1", "2", "3"} {
		q.push(message{channel: channel, payload: []byte(lat)})
	}
	q.push(message{channel: "order:1", payload: []byte(`{"type":"status"}`)})

	msgs := q.take()
	if len(msgs) != 2 {
		t.Fatalf("take() returned %d messages, want the newest location and the status", len(msgs))
	}
	if string(msgs[0].payload) != "3" {
		t.Fatalf("first message = %s, want the newest location", msgs[0].payload)
	}
	if msgs[1].channel != "order:1" {
		t.Fatalf("second message channel = %s, want the order message", msgs[1].channel)
	}
	if leftover := q.take(); len(leftover) != 0 {
		t.Fatalf("take() left %d messages in the queue", len(leftover))
	}
}

func TestQueueEvictsPastTheCap(t *testing.T) {
	q := newStreamQueue()
	for i := range maxPending + 5 {
		q.push(message{channel: "order:1", payload: []byte{byte('a' + i)}})
	}
	msgs := q.take()
	if len(msgs) != maxPending {
		t.Fatalf("queue holds %d messages, want the cap %d", len(msgs), maxPending)
	}
	// the oldest five were evicted; the newest message survived
	if msgs[len(msgs)-1].payload[0] != byte('a'+maxPending+4) {
		t.Fatalf("newest message = %q, want %q", msgs[len(msgs)-1].payload, string(byte('a'+maxPending+4)))
	}
}

// TestHubFansOutToEverySubscriber pins the fan-out: both queues on one
// channel see the same publish.
func TestHubFansOutToEverySubscriber(t *testing.T) {
	client := openTestRedis(t)
	ctx := context.Background()
	hub := newHub(client, nil)
	channel := "order:" + t.Name()

	first, err := hub.Subscribe(ctx, channel)
	if err != nil {
		t.Fatalf("subscribe first: %v", err)
	}
	defer first.Close()
	second, err := hub.Subscribe(ctx, channel)
	if err != nil {
		t.Fatalf("subscribe second: %v", err)
	}
	defer second.Close()

	if err := client.Publish(ctx, channel, []byte("hello")).Err(); err != nil {
		t.Fatalf("publish: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	waitReady(t, first, deadline)
	waitReady(t, second, deadline)
	for _, sub := range []*Subscriber{first, second} {
		msgs := sub.take()
		if len(msgs) != 1 || string(msgs[0].payload) != "hello" {
			t.Fatalf("subscriber got %v, want one hello", msgs)
		}
	}
}

// TestSubscribeReturnsOnlyAfterTheServerConfirmed pins the fix for the
// subscribe/publish race: pub/sub never replays, so the publish that
// follows the return must arrive, and no gate may be left pending.
func TestSubscribeReturnsOnlyAfterTheServerConfirmed(t *testing.T) {
	client := openTestRedis(t)
	ctx := context.Background()
	hub := newHub(client, nil)
	channel := "order:" + t.Name()

	sub, err := hub.Subscribe(ctx, channel)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer sub.Close()

	hub.mu.Lock()
	pending := len(hub.pending)
	hub.mu.Unlock()
	if pending != 0 {
		t.Fatalf("%d channels still await their confirmation after Subscribe returned", pending)
	}

	if err := client.Publish(ctx, channel, []byte("first")).Err(); err != nil {
		t.Fatalf("publish: %v", err)
	}
	waitReady(t, sub, time.Now().Add(3*time.Second))
	if msgs := sub.take(); len(msgs) != 1 || string(msgs[0].payload) != "first" {
		t.Fatalf("subscriber got %v, want the first message", msgs)
	}

	// Add, which follows the assigned rider mid-stream, waits the same way
	rider := "rider:" + t.Name()
	if err := sub.Add(ctx, rider); err != nil {
		t.Fatalf("add channel: %v", err)
	}
	if err := client.Publish(ctx, rider, []byte("ping")).Err(); err != nil {
		t.Fatalf("publish ping: %v", err)
	}
	waitReady(t, sub, time.Now().Add(3*time.Second))
	if msgs := sub.take(); len(msgs) != 1 || msgs[0].channel != rider {
		t.Fatalf("subscriber got %v, want the ping", msgs)
	}
}

func TestHubUnsubscribeStopsDeliveryForThatQueueOnly(t *testing.T) {
	client := openTestRedis(t)
	ctx := context.Background()
	hub := newHub(client, nil)
	channel := "order:" + t.Name()

	first, err := hub.Subscribe(ctx, channel)
	if err != nil {
		t.Fatalf("subscribe first: %v", err)
	}
	second, err := hub.Subscribe(ctx, channel)
	if err != nil {
		t.Fatalf("subscribe second: %v", err)
	}
	defer second.Close()

	first.Close()
	if err := client.Publish(ctx, channel, []byte("after-close")).Err(); err != nil {
		t.Fatalf("publish: %v", err)
	}

	// the closed queue must stay empty: assert absence by waiting past
	// the time the live queue proves delivery happened
	waitReady(t, second, time.Now().Add(3*time.Second))
	time.Sleep(50 * time.Millisecond)
	if msgs := first.take(); len(msgs) != 0 {
		t.Fatalf("the closed queue received %v", msgs)
	}
	if msgs := second.take(); len(msgs) != 1 {
		t.Fatalf("the live queue received %d messages, want 1", len(msgs))
	}
	hub.mu.Lock()
	left := len(hub.subs)
	hub.mu.Unlock()
	if left != 1 {
		t.Fatalf("%d queues still registered on the channel, want 1", left)
	}
}

// TestHubConcurrentPublishAndSubscribe gives the race detector the hub's
// every locked path: statuses must arrive in per-publisher order on
// every subscriber, and none may be dropped while draining.
func TestHubConcurrentPublishAndSubscribe(t *testing.T) {
	client := openTestRedis(t)
	ctx := context.Background()
	hub := newHub(client, nil)
	channel := "order:" + t.Name()

	const publishers = 4
	const perPublisher = 50
	const total = publishers * perPublisher

	// consumers drain while the publishers publish, the way real
	// streams do; a queue nobody drains would evict at the cap
	type result struct {
		count int
		ok    bool
	}
	results := make(chan result, 3)
	subs := make([]*Subscriber, 3)
	for i := range subs {
		sub, err := hub.Subscribe(ctx, channel)
		if err != nil {
			t.Fatalf("subscribe %d: %v", i, err)
		}
		defer sub.Close()
		subs[i] = sub
		go func(sub *Subscriber) {
			seen := map[int]int{} // publisher -> latest seq
			count := 0
			deadline := time.Now().Add(10 * time.Second)
			for count < total {
				select {
				case <-sub.Ready():
				case <-time.After(5 * time.Millisecond):
				}
				if time.Now().After(deadline) {
					results <- result{count, false}
					return
				}
				for _, msg := range sub.take() {
					count++
					var payload struct {
						Publisher int `json:"publisher"`
						Seq       int `json:"seq"`
					}
					if err := json.Unmarshal(msg.payload, &payload); err != nil {
						t.Errorf("decode: %v", err)
						results <- result{count, false}
						return
					}
					if last, ok := seen[payload.Publisher]; ok && payload.Seq <= last {
						t.Errorf("publisher %d went backwards: %d after %d",
							payload.Publisher, payload.Seq, last)
						results <- result{count, false}
						return
					}
					seen[payload.Publisher] = payload.Seq
				}
			}
			results <- result{count, true}
		}(sub)
	}

	var wg sync.WaitGroup
	for p := range publishers {
		wg.Add(1)
		go func(p int) {
			defer wg.Done()
			for i := range perPublisher {
				// paced, so the test asserts ordering under concurrency,
				// not behaviour past the queue's stalled-client cap
				time.Sleep(500 * time.Microsecond)
				if err := client.Publish(ctx, channel,
					[]byte(`{"publisher":`+strconv.Itoa(p)+`,"seq":`+strconv.Itoa(i)+`}`)).
					Err(); err != nil {
					t.Errorf("publish: %v", err)
					return
				}
			}
		}(p)
	}
	wg.Wait()

	for range subs {
		if r := <-results; !r.ok || r.count != total {
			t.Fatalf("a subscriber received %d messages (ok=%v), want %d", r.count, r.ok, total)
		}
	}
}
