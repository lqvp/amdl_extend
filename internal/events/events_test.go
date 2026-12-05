package events

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func next(t *testing.T, subscription *Subscription) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	message, err := subscription.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return message
}

func TestSubscribeReplaysBacklogThenLive(t *testing.T) {
	broker := NewBroker(0)
	if err := broker.Publish("jobs", map[string]any{"kind": "job", "id": 1}); err != nil {
		t.Fatal(err)
	}
	subscription, err := broker.Subscribe("jobs", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer subscription.Close()
	if got := next(t, subscription); got != `{"id":1,"kind":"job"}` {
		t.Fatalf("backlog = %s", got)
	}
	if err := broker.Publish("jobs", map[string]string{"kind": "job"}); err != nil {
		t.Fatal(err)
	}
	if got := next(t, subscription); got != `{"kind":"job"}` {
		t.Fatalf("live = %s", got)
	}
}

func TestInitialIsPerSubscriberAndNotBroadcast(t *testing.T) {
	broker := NewBroker(0)
	first, err := broker.Subscribe("jobs", false, func() (any, error) { return map[string]string{"kind": "snapshot"}, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := broker.Subscribe("jobs", false, func() (any, error) { return map[string]string{"kind": "snapshot"}, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if got := next(t, first); got != `{"kind":"snapshot"}` {
		t.Fatalf("first initial = %s", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := first.Next(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first unexpectedly received second snapshot: %v", err)
	}
}

func TestInitialRequiresNoReplay(t *testing.T) {
	broker := NewBroker(0)
	if _, err := broker.Subscribe("jobs", true, func() (any, error) { return map[string]string{}, nil }); err == nil {
		t.Fatal("initial with replay accepted")
	}
}

func TestHistoryIsBounded(t *testing.T) {
	broker := NewBroker(0)
	for index := 0; index < HistorySize+5; index++ {
		if err := broker.Publish("jobs", map[string]int{"id": index}); err != nil {
			t.Fatal(err)
		}
	}
	subscription, err := broker.Subscribe("jobs", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer subscription.Close()
	first := next(t, subscription)
	if first != `{"id":5}` {
		t.Fatalf("oldest replayed message = %s", first)
	}
}

func TestSubscriberOverrunDiscardsStaleFrames(t *testing.T) {
	broker := NewBroker(2)
	subscription, err := broker.Subscribe("jobs", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 3; index++ {
		if err := broker.Publish("jobs", map[string]int{"id": index}); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err = subscription.Next(ctx)
	var overrun *SubscriberOverrun
	if !errors.As(err, &overrun) {
		t.Fatalf("Next error = %v", err)
	}
	if overrun.Depth != 1 || overrun.Limit != 2 {
		t.Fatalf("overrun = %#v", overrun)
	}
	if count := broker.SubscriberCount("jobs"); count != 0 {
		t.Fatalf("subscriber count after overrun = %d", count)
	}
}

func TestCloseUnsubscribes(t *testing.T) {
	broker := NewBroker(0)
	subscription, err := broker.Subscribe("jobs", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if count := broker.SubscriberCount("jobs"); count != 1 {
		t.Fatalf("subscriber count = %d", count)
	}
	subscription.Close()
	subscription.Close()
	if count := broker.SubscriberCount("jobs"); count != 0 {
		t.Fatalf("subscriber count after close = %d", count)
	}
}

func TestRecentLogKeepsNumberedLines(t *testing.T) {
	log := NewRecentLog(2)
	for index := 0; index < 3; index++ {
		log.Append(fmt.Sprintf("line %d", index))
	}
	snapshot := log.Snapshot()
	lines := snapshot["lines"].([]logLine)
	if len(lines) != 2 || lines[0].Seq != 2 || lines[1].Seq != 3 {
		t.Fatalf("snapshot = %#v", snapshot)
	}
	if snapshot["epoch"] == "" {
		t.Fatal("epoch missing")
	}
}

func TestBacklogReplayDoesNotConsumeLiveQueueCapacity(t *testing.T) {
	broker := NewBroker(1)
	for index := 0; index < 3; index++ {
		if err := broker.Publish("jobs", map[string]int{"id": index}); err != nil {
			t.Fatal(err)
		}
	}
	subscription, err := broker.Subscribe("jobs", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer subscription.Close()
	for index := 0; index < 3; index++ {
		if got := next(t, subscription); got != fmt.Sprintf(`{"id":%d}`, index) {
			t.Fatalf("replayed = %s", got)
		}
	}
}

func TestConsumedBacklogIsReleased(t *testing.T) {
	broker := NewBroker(1)
	if err := broker.Publish("jobs", map[string]int{"id": 1}); err != nil {
		t.Fatal(err)
	}
	subscription, err := broker.Subscribe("jobs", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer subscription.Close()
	_ = next(t, subscription)
	if subscription.pending != nil {
		t.Fatalf("pending backlog retained: %#v", subscription.pending)
	}
}
