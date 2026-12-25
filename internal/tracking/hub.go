package tracking

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/riders"
)

// maxPending caps one stream's queue: a stalled client must not back the
// hub's reader up, so the oldest messages are evicted past it.
const maxPending = 64

// message is one pub/sub payload the hub routed to a stream.
type message struct {
	channel string
	payload []byte
}

// streamQueue buffers hub messages for exactly one consumer goroutine.
// Pending rider pings coalesce to the newest one, so old locations may
// be dropped while order-channel messages never are (section 8).
type streamQueue struct {
	mu      sync.Mutex
	pending []message
	notify  chan struct{}
}

func newStreamQueue() *streamQueue {
	return &streamQueue{notify: make(chan struct{}, 1)}
}

// isLocation reports whether a channel carries rider pings, the only
// coalescible kind of message.
func isLocation(channel string) bool {
	return strings.HasPrefix(channel, riders.ChannelPrefix)
}

// push appends one message, dropping superseded locations, and signals
// the consumer without ever blocking the hub's reader.
func (q *streamQueue) push(msg message) {
	q.mu.Lock()
	if isLocation(msg.channel) {
		kept := q.pending[:0]
		for _, existing := range q.pending {
			if !isLocation(existing.channel) {
				kept = append(kept, existing)
			}
		}
		q.pending = kept
	}
	if len(q.pending) >= maxPending {
		q.pending = q.pending[1:]
	}
	q.pending = append(q.pending, msg)
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

// take returns everything buffered and empties the queue.
func (q *streamQueue) take() []message {
	q.mu.Lock()
	msgs := q.pending
	q.pending = nil
	q.mu.Unlock()
	return msgs
}

// Hub fans Redis pub/sub out to streams over one shared connection,
// opened on the first subscriber and closed with the last.
type Hub struct {
	log   *slog.Logger
	redis *goredis.Client

	mu      sync.Mutex
	subs    map[string]map[*streamQueue]struct{}
	pending map[string]chan struct{}
	ps      *goredis.PubSub
}

func newHub(redisClient *goredis.Client, logger *slog.Logger) *Hub {
	if logger == nil {
		logger = slog.Default()
	}
	return &Hub{
		log:     logger,
		redis:   redisClient,
		subs:    map[string]map[*streamQueue]struct{}{},
		pending: map[string]chan struct{}{},
	}
}

// Subscriber is one stream's registration with the hub: the channels it
// follows and the queue the hub delivers into.
type Subscriber struct {
	hub      *Hub
	queue    *streamQueue
	channels map[string]bool
}

// Subscribe registers a new stream on the given channels.
func (h *Hub) Subscribe(ctx context.Context, channels ...string) (*Subscriber, error) {
	sub := &Subscriber{hub: h, queue: newStreamQueue(), channels: map[string]bool{}}
	for _, channel := range channels {
		if err := h.subscribe(ctx, sub.queue, channel); err != nil {
			sub.Close()
			return nil, err
		}
		sub.channels[channel] = true
	}
	return sub, nil
}

// Add follows one more channel; repeating a channel is a no-op.
func (s *Subscriber) Add(ctx context.Context, channel string) error {
	if s.channels[channel] {
		return nil
	}
	if err := s.hub.subscribe(ctx, s.queue, channel); err != nil {
		return err
	}
	s.channels[channel] = true
	return nil
}

// Close removes the stream from every channel it follows.
func (s *Subscriber) Close() {
	for channel := range s.channels {
		s.hub.unsubscribe(s.queue, channel)
	}
	s.channels = map[string]bool{}
}

// Ready fires whenever the queue holds undelivered messages.
func (s *Subscriber) Ready() <-chan struct{} { return s.queue.notify }

// take drains the queue for the stream's single consumer.
func (s *Subscriber) take() []message { return s.queue.take() }

// subscribe registers q for channel, opening the shared connection on
// the first interest, and returns only once the server confirms the
// subscription: pub/sub never replays a message the SUBSCRIBE missed.
func (h *Hub) subscribe(ctx context.Context, q *streamQueue, channel string) error {
	if h.redis == nil {
		return fmt.Errorf("hub subscribe: no Redis client")
	}
	h.mu.Lock()
	if h.ps == nil {
		h.ps = h.redis.Subscribe(ctx)
		go h.read(h.ps)
	}
	if len(h.subs[channel]) == 0 {
		if _, waiting := h.pending[channel]; !waiting {
			h.pending[channel] = make(chan struct{})
		}
		if err := h.ps.Subscribe(ctx, channel); err != nil {
			delete(h.pending, channel)
			h.mu.Unlock()
			return fmt.Errorf("subscribe to %s: %w", channel, err)
		}
	}
	set, ok := h.subs[channel]
	if !ok {
		set = map[*streamQueue]struct{}{}
		h.subs[channel] = set
	}
	set[q] = struct{}{}
	confirmed, waiting := h.pending[channel]
	h.mu.Unlock()
	if !waiting {
		return nil
	}
	select {
	case <-confirmed:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// unsubscribe drops one queue from a channel and tears the shared
// connection down once nothing is subscribed any more.
func (h *Hub) unsubscribe(q *streamQueue, channel string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	set, ok := h.subs[channel]
	if !ok {
		return
	}
	delete(set, q)
	if len(set) > 0 {
		return
	}
	delete(h.subs, channel)
	// a confirmation still in flight is released too, so a subscriber
	// waiting on it returns instead of blocking on a dying channel
	if confirmed, waiting := h.pending[channel]; waiting {
		delete(h.pending, channel)
		close(confirmed)
	}
	if h.ps == nil {
		return
	}
	// background context: a cancelled request must not leave the channel
	// subscribed on the shared connection
	if err := h.ps.Unsubscribe(context.Background(), channel); err != nil {
		h.log.Error("unsubscribe from pub/sub channel", "channel", channel, "error", err)
	}
	if len(h.subs) == 0 {
		ps := h.ps
		h.ps = nil
		if err := ps.Close(); err != nil {
			h.log.Error("close the shared pub/sub connection", "error", err)
		}
	}
}

// read routes the shared connection's messages to the registered queues
// and unlocks the waiters the server's subscribe replies confirm; it ends
// when the connection closes.
func (h *Hub) read(ps *goredis.PubSub) {
	for item := range ps.ChannelWithSubscriptions(goredis.WithChannelSize(100)) {
		switch msg := item.(type) {
		case *goredis.Subscription:
			if msg.Kind == "subscribe" {
				h.confirm(msg.Channel)
			}
		case *goredis.Message:
			h.route(msg)
		}
	}
}

// confirm releases everyone waiting on the channel's subscription.
func (h *Hub) confirm(channel string) {
	h.mu.Lock()
	if confirmed, waiting := h.pending[channel]; waiting {
		delete(h.pending, channel)
		close(confirmed)
	}
	h.mu.Unlock()
}

// route copies one pub/sub message to every queue registered on the
// channel, without holding the lock while pushing.
func (h *Hub) route(msg *goredis.Message) {
	h.mu.Lock()
	queues := make([]*streamQueue, 0, len(h.subs[msg.Channel]))
	for q := range h.subs[msg.Channel] {
		queues = append(queues, q)
	}
	h.mu.Unlock()
	for _, q := range queues {
		q.push(message{channel: msg.Channel, payload: []byte(msg.Payload)})
	}
}
