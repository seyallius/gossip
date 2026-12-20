// Copyright (c) 2025 SeyedAli
// Licensed under the MIT License. See LICENSE file in the project root for details.

// Package bus. event_bus provides the core pub/sub event bus implementation.
package bus

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/seyallius/gossip/v3/event"
	goserr "github.com/seyallius/gossip/v3/event/errors"
	"github.com/seyallius/gossip/v3/event/sub"
)

// ------------------------------------ Types, Variables & Constants -------------------------------- //

// Default configuration values, applied by NewEventBus to any Config field left at (or below) zero.
const (
	defaultWorkers         = 10
	defaultBufferSize      = 1000
	defaultShutdownTimeout = 5 * time.Second
)

// Reasons passed to Config.OnDrop; compare with errors.Is.
var (
	ErrBufferFull = errors.New("event bus buffer is full")
	ErrBusClosed  = errors.New("event bus is shut down")
)

// EventBus manages event publishing and subscription.
type EventBus struct {
	subscriptions map[event.EventType][]*sub.Subscription // subscriptions per event type; the slices are replaced, never edited in place
	eventChan     chan *event.Event                       // the actual event in a channel for async processing

	workers         int           // number of worker goroutines (concurrent)
	shutdownTimeout time.Duration // how long Shutdown waits for buffered events to drain

	subscriptionSeq atomic.Uint64 // monotonic counter behind every subscription ID
	dropped         atomic.Uint64 // events Publish refused; see Dropped
	onDrop          func(*event.Event, error)
	onError         func(*event.Event, string, error)

	ctx          context.Context
	cancel       context.CancelFunc
	mu           sync.RWMutex
	closed       bool // guarded by mu; true once Shutdown has closed eventChan
	shutdownOnce sync.Once
	shutdownErr  error // result of the one real Shutdown, replayed to later callers
	wg           sync.WaitGroup
}

// Config holds configuration for the event bus.
type Config struct {
	Workers    int // Number of worker goroutines
	BufferSize int // Size of the event channel buffer

	// ShutdownTimeout bounds how long Shutdown waits for already-buffered events to be processed.
	// Zero or negative means the default of 5 seconds; there is no "wait forever" setting, because a
	// single wedged processor would otherwise hang process shutdown indefinitely.
	ShutdownTimeout time.Duration

	// OnDrop, if set, is called by Publish for every event it refuses, with the reason: ErrBufferFull
	// or ErrBusClosed. It runs on the publisher's goroutine, so it must be cheap and must not block.
	OnDrop func(event *event.Event, reason error)

	// OnError, if set, is called for every error a subscriber returns -- or panic it raises, which is
	// recovered and turned into an error -- while handling an event published with Publish. It runs on
	// a worker goroutine, so a slow hook stalls that worker. PublishSync returns its errors to the
	// caller instead and does not call OnError.
	OnError func(event *event.Event, subscriptionId string, err error)
}

// ------------------------------------------ Constructor(s) ---------------------------------------- //

// NewEventBus creates a new event bus with the given configuration.
// It also starts the configured number of worker goroutines and creates
// a context.WithCancel for cancellation.
//
// A nil cfg means DefaultConfig. NewEventBus panics if Workers < 1 or BufferSize < 0, because a bus
// with no workers accepts events and never processes them. BufferSize 0 is honoured: the channel is
// unbuffered, so Publish accepts an event only when a worker is idle at that instant.
func NewEventBus(cfg *Config) *EventBus {
	if cfg == nil {
		cfg = DefaultConfig()
	}
	if err := cfg.validate(); err != nil {
		panic(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	bus := &EventBus{
		subscriptions: make(map[event.EventType][]*sub.Subscription),
		eventChan:     make(chan *event.Event, cfg.BufferSize), // Publish never blocks on it: a full buffer is a reported drop

		workers:         cfg.Workers,
		shutdownTimeout: cfg.shutdownTimeout(),
		onDrop:          cfg.OnDrop,
		onError:         cfg.OnError,

		ctx:    ctx,
		cancel: cancel,
	}

	bus.start()

	return bus
}

// validate reports whether cfg can build a bus.
func (c *Config) validate() error {
	if c.Workers < 1 {
		return fmt.Errorf("gossip: invalid Config: Workers must be >= 1, got %d", c.Workers)
	}
	if c.BufferSize < 0 {
		return fmt.Errorf("gossip: invalid Config: BufferSize must be >= 0, got %d", c.BufferSize)
	}
	return nil
}

// shutdownTimeout is ShutdownTimeout with zero or negative replaced by the default.
func (c *Config) shutdownTimeout() time.Duration {
	if c.ShutdownTimeout <= 0 {
		return defaultShutdownTimeout
	}
	return c.ShutdownTimeout
}

// DefaultConfig returns sensible default configuration.
func DefaultConfig() *Config {
	return &Config{
		Workers:         defaultWorkers,
		BufferSize:      defaultBufferSize,
		ShutdownTimeout: defaultShutdownTimeout,
	}
}

// -------------------------------------------- Public API ------------------------------------------ //

// Subscribe registers a sub.EventProcessor for a specific event type and returns a subscription ID.
// The ID is unique for the lifetime of the bus and is the only handle Unsubscribe accepts, so keep
// it if the subscription is ever to be removed.
//
// Several processors may subscribe to the same event type; each one receives every published event.
func (eb *EventBus) Subscribe(eventType event.EventType, eventProcessor sub.EventProcessor) string {
	eb.mu.Lock()
	defer eb.mu.Unlock()

	subscription := &sub.Subscription{
		Id:         fmt.Sprintf("%s-%d", eventType, eb.subscriptionSeq.Add(1)),
		Type:       eventType,
		EProcessor: eventProcessor,
	}

	// A plain append is safe against a concurrent dispatch even though the removal below is not:
	// append either writes at index len -- which no in-flight reader can observe, since its slice
	// header carries the old, smaller length -- or allocates a new array outright. Removal has to
	// shift elements down into the indices readers *are* walking, which is why it copies instead.
	eb.subscriptions[eventType] = append(eb.subscriptions[eventType], subscription)
	return subscription.Id
}

// SubscribeMultiple registers a processor for multiple event types and returns subscription IDs.
// This is useful when the same logic applies to multiple event types (e.g., audit logging,
// metrics collection, or generic event handling).
func (eb *EventBus) SubscribeMultiple(eventTypes []event.EventType, processor sub.EventProcessor) []string {
	subscriptionIDs := make([]string, 0, len(eventTypes))
	for _, eventType := range eventTypes {
		id := eb.Subscribe(eventType, processor)
		subscriptionIDs = append(subscriptionIDs, id)
	}
	return subscriptionIDs
}

// Unsubscribe removes a subscription from EventBus and reports whether one was found.
func (eb *EventBus) Unsubscribe(subscriptionId string) bool {
	eb.mu.Lock()
	defer eb.mu.Unlock()

	// O(n * m)! consider map for O(1)
	for eventType, subscriptions := range eb.subscriptions {
		for i, subscription := range subscriptions {
			if subscription.Id != subscriptionId {
				continue
			}
			if remaining := removeSubscriptionAt(subscriptions, i); len(remaining) > 0 {
				eb.subscriptions[eventType] = remaining
			} else {
				// Drop the key instead of leaving an empty slice behind, so an application that
				// churns through short-lived event types does not grow the map forever.
				delete(eb.subscriptions, eventType)
			}
			return true
		}
	}
	return false
}

// UnsubscribeMultiple removes multiple subscriptions by their IDs.
func (eb *EventBus) UnsubscribeMultiple(subscriptionIDs []string) {
	for _, id := range subscriptionIDs {
		eb.Unsubscribe(id)
	}
}

// PublishSync sends an event to all registered handlers synchronously and returns their errors.
func (eb *EventBus) PublishSync(ctx context.Context, eventToPub *event.Event) []error {
	if eventToPub == nil {
		return []error{goserr.NewInvalidEventErrorf("cannot publish a nil event")}
	}
	var errs []error
	for _, he := range eb.dispatch(ctx, eventToPub) {
		errs = append(errs, fmt.Errorf("handler %s: %w", he.id, he.err))
	}
	return errs
}

// Publish queues an event for the worker pool and reports whether the bus accepted it. It never
// blocks. Handlers run concurrently on a pool of workers, so there is NO ordering guarantee between
// events, not even two published back to back by the same goroutine.
//
// Delivery policy: when the buffer is full, or the bus is shut down, the event is dropped -- never
// queued, never retried. Every drop makes Publish return false, increments Dropped, and calls
// Config.OnDrop. Callers that cannot lose an event should check the result and retry, or use
// PublishSync. A nil event is rejected with false but is not counted as a drop.
func (eb *EventBus) Publish(eventToPub *event.Event) bool {
	if eventToPub == nil {
		return false
	}
	reason := eb.enqueue(eventToPub)
	if reason == nil {
		return true
	}
	// After the lock is released, so a hook that publishes or shuts the bus down cannot deadlock.
	eb.dropped.Add(1)
	if eb.onDrop != nil {
		eb.onDrop(eventToPub, reason)
	}
	return false
}

// Dropped returns how many events Publish has refused since the bus was created.
func (eb *EventBus) Dropped() uint64 {
	return eb.dropped.Load()
}

// enqueue tries to put the event on the channel and returns why it could not, or nil.
//
// The read lock is what makes the send safe against a concurrent Shutdown: Shutdown takes the write
// lock before closing eventChan, so the channel cannot be closed between the closed check and the
// send. Without it, publishing during shutdown panics with "send on closed channel".
func (eb *EventBus) enqueue(eventToPub *event.Event) error {
	eb.mu.RLock()
	defer eb.mu.RUnlock()

	if eb.closed {
		return ErrBusClosed
	}
	select {
	case eb.eventChan <- eventToPub:
		return nil
	default:
		return ErrBufferFull
	}
}

// Shutdown gracefully stops the event bus: it stops accepting new events, lets the workers finish
// everything Publish has already accepted, and then cancels the bus context.
//
// It returns an error only if buffered events were still being processed when ShutdownTimeout
// elapsed; the context is cancelled in that case too, so context-aware processors unwind. Calling it
// more than once is safe -- later calls do nothing and return the first call's result.
func (eb *EventBus) Shutdown() error {
	eb.shutdownOnce.Do(func() {
		eb.mu.Lock()
		eb.closed = true
		close(eb.eventChan) // workers drain what is left, then their range loops end
		eb.mu.Unlock()

		drained := make(chan struct{})
		go func() {
			eb.wg.Wait()
			close(drained)
		}()

		select {
		case <-drained:
		case <-time.After(eb.shutdownTimeout):
			eb.shutdownErr = goserr.NewTimeoutErrorf(eb.shutdownTimeout.String(),
				"event bus shutdown timed out with events still in flight")
		}

		// Cancelled last, not first: the context is what processors are handed, so cancelling it up
		// front would abort the very events this shutdown is trying to drain.
		eb.cancel()
	})
	return eb.shutdownErr
}

// -------------------------------------------- Private Functions --------------------------------------------

// start initializes worker goroutines to process events.
func (eb *EventBus) start() {
	for i := 0; i < eb.workers; i++ {
		eb.wg.Add(1)
		go eb.worker()
	}
}

// worker processes events from the channel.
//
// It ranges over the channel rather than also selecting on ctx.Done(): closing eventChan in Shutdown
// ends the range once the buffer is empty, so events the bus already accepted are delivered instead
// of being discarded the moment shutdown starts.
func (eb *EventBus) worker() {
	defer eb.wg.Done()

	for eventToPub := range eb.eventChan {
		for _, he := range eb.dispatch(eb.ctx, eventToPub) {
			eb.reportError(eventToPub, he)
		}
	}
}

// reportError hands a handler error to Config.OnError. A panicking hook is swallowed: the worker has
// to outlive it, or one bad hook would take the process down -- the failure dispatch exists to prevent.
func (eb *EventBus) reportError(eventToPub *event.Event, he handlerError) {
	if eb.onError == nil {
		return
	}
	defer func() { _ = recover() }()
	eb.onError(eventToPub, he.id, he.err)
}

// handlerError is one failed subscription: its raw ID and the unwrapped error.
type handlerError struct {
	id  string
	err error
}

// dispatch sends an event to all registered sub.EventProcessor(s) and returns what failed.
// A processor that panics is recovered into an error for its own subscription; the remaining
// subscribers still run.
func (eb *EventBus) dispatch(ctx context.Context, eventToPub *event.Event) []handlerError {
	eb.mu.RLock()
	subscriptions := eb.subscriptions[eventToPub.Type]
	eb.mu.RUnlock()

	// Iterating with the lock released is safe because neither Subscribe nor Unsubscribe rewrites any
	// element this snapshot covers -- see the comments on each. Holding the lock for the whole loop
	// would instead let one slow processor block every subscription change on the bus.
	var failed []handlerError
	for _, subscription := range subscriptions {
		if subscription.EProcessor == nil {
			continue
		}
		if err := safeProcess(ctx, subscription.EProcessor, eventToPub); err != nil {
			failed = append(failed, handlerError{id: subscription.Id, err: err})
		}
	}

	return failed
}

// safeProcess calls the processor and converts a panic into an error carrying the stack.
func safeProcess(ctx context.Context, processor sub.EventProcessor, eventToPub *event.Event) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = goserr.NewProcessingErrorf("subscriber panicked: %v\n%s", r, debug.Stack())
		}
	}()
	return processor(ctx, eventToPub)
}

// removeSubscriptionAt returns a new slice holding every subscription except the one at index i.
//
// Copy-on-write, because dispatch keeps reading the old slice after releasing the read lock. The
// obvious append(subscriptions[:i], subscriptions[i+1:]...) shifts elements down inside the backing
// array a publish may be walking right now, which the race detector flags. Removal is rare next to
// publishing, so paying an allocation on this side is the cheap direction.
func removeSubscriptionAt(subscriptions []*sub.Subscription, i int) []*sub.Subscription {
	remaining := make([]*sub.Subscription, 0, len(subscriptions)-1)
	remaining = append(remaining, subscriptions[:i]...)
	return append(remaining, subscriptions[i+1:]...)
}
