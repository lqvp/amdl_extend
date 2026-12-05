package events

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"
)

const (
	HistorySize         = 50
	SubscriberQueueSize = 1000
	RecentLogLines      = 200
)

type SubscriberOverrun struct {
	Channel string
	Depth   int
	Limit   int
}

func (err *SubscriberOverrun) Error() string {
	return fmt.Sprintf("the subscriber to %q fell %d message(s) behind and was given up on: its queue holds at most %d", err.Channel, err.Depth, err.Limit)
}

func EncodeMessage(data any) (string, error) {
	encoded, err := json.Marshal(data)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

type channelState struct {
	history     []string
	subscribers map[*Subscription]struct{}
}

type Broker struct {
	mu        sync.Mutex
	queueSize int
	channels  map[string]*channelState
}

func NewBroker(queueSize int) *Broker {
	if queueSize <= 0 {
		queueSize = SubscriberQueueSize
	}
	return &Broker{queueSize: queueSize, channels: make(map[string]*channelState)}
}

func (broker *Broker) Publish(channel string, data any) error {
	message, err := EncodeMessage(data)
	if err != nil {
		return err
	}
	broker.mu.Lock()
	defer broker.mu.Unlock()
	state := broker.stateLocked(channel)
	state.history = append(state.history, message)
	if len(state.history) > HistorySize {
		copy(state.history, state.history[len(state.history)-HistorySize:])
		state.history = state.history[:HistorySize]
	}
	for subscriber := range state.subscribers {
		if len(subscriber.queue) >= cap(subscriber.queue) {
			subscriber.overrun++
			continue
		}
		subscriber.queue <- message
	}
	return nil
}

func (broker *Broker) Subscribe(channel string, replay bool, initial func() (any, error)) (*Subscription, error) {
	if initial != nil && replay {
		return nil, fmt.Errorf("an initial message requires replay=false")
	}
	broker.mu.Lock()
	state := broker.stateLocked(channel)
	subscriber := &Subscription{
		broker:  broker,
		channel: channel,
		queue:   make(chan string, broker.queueSize),
		limit:   broker.queueSize,
		done:    make(chan struct{}),
	}
	state.subscribers[subscriber] = struct{}{}

	var messages []string
	if initial != nil {
		value, initialErr := initial()
		message, err := EncodeMessage(value)
		if initialErr != nil {
			err = initialErr
		}
		if err != nil {
			delete(state.subscribers, subscriber)
			broker.mu.Unlock()
			return nil, err
		}
		messages = append(messages, message)
	}
	if replay {
		messages = append(messages, state.history...)
	}
	subscriber.pending = messages
	broker.mu.Unlock()
	return subscriber, nil
}

func (broker *Broker) SubscriberCount(channel string) int {
	broker.mu.Lock()
	defer broker.mu.Unlock()
	state := broker.channels[channel]
	if state == nil {
		return 0
	}
	return len(state.subscribers)
}

func (broker *Broker) stateLocked(channel string) *channelState {
	state := broker.channels[channel]
	if state == nil {
		state = &channelState{subscribers: make(map[*Subscription]struct{})}
		broker.channels[channel] = state
	}
	return state
}

type Subscription struct {
	broker  *Broker
	channel string
	queue   chan string
	limit   int
	overrun int
	pending []string
	done    chan struct{}
	closeMu sync.Once
}

func (subscription *Subscription) Next(ctx context.Context) (string, error) {
	if len(subscription.pending) > 0 {
		message := subscription.pending[0]
		subscription.pending[0] = ""
		subscription.pending = subscription.pending[1:]
		if len(subscription.pending) == 0 {
			subscription.pending = nil
		}
		return message, nil
	}
	select {
	case message := <-subscription.queue:
		subscription.broker.mu.Lock()
		overrun := subscription.overrun
		subscription.broker.mu.Unlock()
		if overrun > 0 {
			subscription.Close()
			return "", &SubscriberOverrun{Channel: subscription.channel, Depth: overrun, Limit: subscription.limit}
		}
		return message, nil
	case <-subscription.done:
		return "", context.Canceled
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (subscription *Subscription) Close() {
	subscription.closeMu.Do(func() {
		subscription.broker.mu.Lock()
		state := subscription.broker.channels[subscription.channel]
		if state != nil {
			delete(state.subscribers, subscription)
		}
		subscription.broker.mu.Unlock()
		close(subscription.done)
	})
}

type RecentLog struct {
	mu    sync.Mutex
	epoch string
	seq   int
	lines []logLine
	limit int
}

type logLine struct {
	Seq  int    `json:"seq"`
	Line string `json:"line"`
}

func NewRecentLog(capacity int) *RecentLog {
	if capacity <= 0 {
		capacity = RecentLogLines
	}
	random := make([]byte, 4)
	if _, err := rand.Read(random); err != nil {
		panic(err)
	}
	return &RecentLog{epoch: hex.EncodeToString(random), limit: capacity}
}

func (log *RecentLog) Append(line string) int {
	log.mu.Lock()
	defer log.mu.Unlock()
	log.seq++
	log.lines = append(log.lines, logLine{Seq: log.seq, Line: line})
	if len(log.lines) > log.limit {
		copy(log.lines, log.lines[len(log.lines)-log.limit:])
		log.lines = log.lines[:log.limit]
	}
	return log.seq
}

func (log *RecentLog) Snapshot() map[string]any {
	log.mu.Lock()
	defer log.mu.Unlock()
	lines := append([]logLine(nil), log.lines...)
	return map[string]any{"epoch": log.epoch, "lines": lines}
}
