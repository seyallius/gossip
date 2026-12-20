package bus

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seyallius/gossip/v3/event"
)

// Regression tests for the eight bugs reported against v2.2.0. They started life as
// /root/gossip-repro/bus_bugs_repro_test.go; the assertions of the drop and global-bus ones were
// changed to the contract the fix adopted (see each test).

const regTyp = event.EventType("t")

func regNoop(context.Context, *event.Event) error { return nil }

// 1. Ids used to be "<type>-<rand(workers)>", so Workers=1 made every id collide and Unsubscribe
// removed the first match instead of the subscription it was given.
func TestRegression_UnsubscribeRemovesExactlyThatSubscription(t *testing.T) {
	eb := NewEventBus(&Config{Workers: 1, BufferSize: 8})
	defer eb.Shutdown()
	var first, second atomic.Int32
	idFirst := eb.Subscribe(regTyp, func(context.Context, *event.Event) error { first.Add(1); return nil })
	idSecond := eb.Subscribe(regTyp, func(context.Context, *event.Event) error { second.Add(1); return nil })
	if idFirst == idSecond {
		t.Fatalf("subscription ids collide: %q", idFirst)
	}
	if !eb.Unsubscribe(idSecond) {
		t.Fatal("Unsubscribe reported no match")
	}
	eb.PublishSync(context.Background(), event.NewEvent(regTyp, nil))
	if first.Load() != 1 || second.Load() != 0 {
		t.Fatalf("wrong subscriber removed: first=%d second=%d", first.Load(), second.Load())
	}
}

// 2. Subscribe/Unsubscribe while events are dispatched used to race on the shared slice (run with -race).
func TestRegression_SubscribeUnsubscribeDuringDispatch(t *testing.T) {
	eb := NewEventBus(&Config{Workers: 4, BufferSize: 64})
	defer eb.Shutdown()
	for i := 0; i < 5; i++ {
		eb.Subscribe(regTyp, regNoop)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				eb.PublishSync(context.Background(), event.NewEvent(regTyp, nil))
			}
		}
	}()
	go func() {
		defer wg.Done()
		defer close(stop)
		for i := 0; i < 2000; i++ {
			eb.Unsubscribe(eb.Subscribe(regTyp, regNoop))
		}
	}()
	wg.Wait()
}

// 3. Publish after Shutdown used to panic (send on closed channel); now a no-op that says so.
func TestRegression_PublishAfterShutdownIsRefused(t *testing.T) {
	var reasons []error
	eb := NewEventBus(&Config{Workers: 2, BufferSize: 8, OnDrop: func(_ *event.Event, r error) { reasons = append(reasons, r) }})
	if err := eb.Shutdown(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		if eb.Publish(event.NewEvent(regTyp, nil)) {
			t.Fatal("Publish after Shutdown reported acceptance")
		}
	}
	if eb.Dropped() != 200 || len(reasons) != 200 || !errors.Is(reasons[0], ErrBusClosed) {
		t.Fatalf("dropped=%d hook calls=%d reason=%v", eb.Dropped(), len(reasons), reasons[0])
	}
}

// 3b. ...including publishers racing the Shutdown itself (run with -race).
func TestRegression_PublishRacingShutdown(t *testing.T) {
	eb := NewEventBus(&Config{Workers: 2, BufferSize: 4})
	eb.Subscribe(regTyp, regNoop)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				eb.Publish(event.NewEvent(regTyp, nil))
			}
		}()
	}
	eb.Shutdown()
	wg.Wait()
}

// 4. Shutdown used to discard queued events although it promised to process them.
func TestRegression_ShutdownProcessesQueuedEvents(t *testing.T) {
	eb := NewEventBus(&Config{Workers: 1, BufferSize: 100})
	var handled atomic.Int32
	eb.Subscribe(regTyp, func(context.Context, *event.Event) error { time.Sleep(time.Millisecond); handled.Add(1); return nil })
	for i := 0; i < 50; i++ {
		if !eb.Publish(event.NewEvent(regTyp, nil)) {
			t.Fatal("publish unexpectedly refused")
		}
	}
	if err := eb.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if handled.Load() != 50 {
		t.Fatalf("published 50, handled %d", handled.Load())
	}
}

// 5. A full buffer used to drop events silently. The repro asserted that all 20 were handled, which a
// non-blocking Publish cannot do; the contract is now "every event is either handled or reported".
func TestRegression_FullBufferIsReported(t *testing.T) {
	var hooked atomic.Int32
	eb := NewEventBus(&Config{Workers: 1, BufferSize: 2, OnDrop: func(_ *event.Event, r error) {
		if errors.Is(r, ErrBufferFull) {
			hooked.Add(1)
		}
	}})
	release := make(chan struct{})
	var handled atomic.Int32
	eb.Subscribe(regTyp, func(context.Context, *event.Event) error { <-release; handled.Add(1); return nil })

	accepted := 0
	for i := 0; i < 20; i++ {
		if eb.Publish(event.NewEvent(regTyp, nil)) {
			accepted++
		}
	}
	dropped := 20 - accepted
	if dropped == 0 {
		t.Fatal("expected some drops with a buffer of 2")
	}
	if eb.Dropped() != uint64(dropped) || hooked.Load() != int32(dropped) {
		t.Fatalf("dropped=%d Dropped()=%d hook=%d", dropped, eb.Dropped(), hooked.Load())
	}
	close(release)
	if err := eb.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if int(handled.Load()) != accepted {
		t.Fatalf("accepted %d, handled %d", accepted, handled.Load())
	}
}

// OnDrop may call back into the bus, so it must run outside the bus lock. Shutdown takes the write
// lock: called synchronously from a hook that ran under the read lock, it would hang forever.
func TestRegression_OnDropMayShutDownTheBus(t *testing.T) {
	var eb *EventBus
	done := make(chan struct{})
	var once sync.Once
	eb = NewEventBus(&Config{Workers: 1, BufferSize: 1, ShutdownTimeout: 10 * time.Millisecond, OnDrop: func(*event.Event, error) {
		eb.Shutdown() // synchronous, from inside the hook
		once.Do(func() { close(done) })
	}})
	release := make(chan struct{})
	defer close(release)
	eb.Subscribe(regTyp, func(context.Context, *event.Event) error { <-release; return nil })
	go func() {
		for i := 0; i < 5; i++ { // the worker is parked on release, so the buffer fills and a publish drops
			eb.Publish(event.NewEvent(regTyp, nil))
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("OnDrop hung calling Shutdown: the hook ran under the bus lock")
	}
}

// 6. A panicking subscriber used to kill the process (panicking_subscriber_main.go.txt). It is now an
// error for that subscription only: the other subscriber and the single worker keep going.
func TestRegression_PanickingSubscriberIsContained(t *testing.T) {
	type report struct {
		id  string
		err error
	}
	reports := make(chan report, 4)
	eb := NewEventBus(&Config{Workers: 1, BufferSize: 8, OnError: func(_ *event.Event, id string, err error) {
		reports <- report{id, err}
	}})
	var ran atomic.Int32
	badID := eb.Subscribe(regTyp, func(context.Context, *event.Event) error { panic("a subscriber bug") })
	eb.Subscribe(regTyp, func(context.Context, *event.Event) error { ran.Add(1); return nil })

	eb.Publish(event.NewEvent(regTyp, nil))
	eb.Publish(event.NewEvent(regTyp, nil))
	if err := eb.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if ran.Load() != 2 {
		t.Fatalf("healthy subscriber ran %d times, want 2", ran.Load())
	}
	r := <-reports
	if r.id != badID || !strings.Contains(r.err.Error(), "a subscriber bug") {
		t.Fatalf("OnError got id=%q err=%v, want id=%q mentioning the panic", r.id, r.err, badID)
	}

	errs := NewEventBus(DefaultConfig())
	defer errs.Shutdown()
	errs.Subscribe(regTyp, func(context.Context, *event.Event) error { panic("boom") })
	if got := errs.PublishSync(context.Background(), event.NewEvent(regTyp, nil)); len(got) != 1 {
		t.Fatalf("PublishSync should return the panic as one error, got %v", got)
	}
}

// 7. Handler errors used to be discarded.
func TestRegression_OnErrorReceivesHandlerErrors(t *testing.T) {
	sentinel := errors.New("handler failed")
	got := make(chan error, 1)
	var gotID string
	eb := NewEventBus(&Config{Workers: 1, BufferSize: 1, OnError: func(e *event.Event, id string, err error) {
		gotID = id
		got <- err
	}})
	id := eb.Subscribe(regTyp, func(context.Context, *event.Event) error { return sentinel })
	eb.Publish(event.NewEvent(regTyp, nil))
	eb.Shutdown()
	if err := <-got; !errors.Is(err, sentinel) || gotID != id {
		t.Fatalf("OnError got id=%q err=%v", gotID, err)
	}
}

// A hook that panics must not kill the worker.
func TestRegression_PanickingOnErrorHookIsContained(t *testing.T) {
	var ran atomic.Int32
	eb := NewEventBus(&Config{Workers: 1, BufferSize: 4, OnError: func(*event.Event, string, error) { panic("hook bug") }})
	eb.Subscribe(regTyp, func(context.Context, *event.Event) error { ran.Add(1); return errors.New("x") })
	eb.Publish(event.NewEvent(regTyp, nil))
	eb.Publish(event.NewEvent(regTyp, nil))
	eb.Shutdown()
	if ran.Load() != 2 {
		t.Fatalf("worker died after hook panic: ran=%d", ran.Load())
	}
}

// 8a. Workers: 0 used to panic in Subscribe (rand.Intn(0)) on a bus that processed nothing. Invalid
// configs now fail loudly in NewEventBus; BufferSize 0 is valid (unbuffered).
func TestRegression_ConfigIsValidated(t *testing.T) {
	for _, cfg := range []*Config{{Workers: 0, BufferSize: 1}, {}, {Workers: -1}, {Workers: 1, BufferSize: -1}} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("NewEventBus(%+v) did not panic", *cfg)
				}
			}()
			NewEventBus(cfg)
		}()
	}
	eb := NewEventBus(&Config{Workers: 1, BufferSize: 0})
	defer eb.Shutdown()
	if cap(eb.eventChan) != 0 {
		t.Fatalf("BufferSize 0 should be unbuffered, got cap %d", cap(eb.eventChan))
	}
}

// 8b. InitGlobalBus after GetGlobalBus used to be ignored silently; it is now an error unless the
// config is equivalent.
func TestRegression_InitGlobalBusAfterGet(t *testing.T) {
	g := GetGlobalBus()
	if err := InitGlobalBus(&Config{Workers: 77, BufferSize: 5}); err == nil {
		t.Fatal("conflicting InitGlobalBus returned nil")
	}
	if g.workers == 77 {
		t.Fatal("conflicting config was applied")
	}
	if err := InitGlobalBus(DefaultConfig()); err != nil {
		t.Fatalf("equivalent InitGlobalBus returned %v", err)
	}
	if err := InitGlobalBus(&Config{Workers: 10, BufferSize: 1000, OnError: func(*event.Event, string, error) {}}); err == nil {
		t.Fatal("hooks on an existing global bus must be an error")
	}
	if err := InitGlobalBus(&Config{Workers: 0}); err == nil {
		t.Fatal("invalid config must be an error")
	}
}

// SubscribeMultiple/UnsubscribeMultiple (used by casdoor) must hand out distinct ids and remove only
// what they are given.
func TestSubscribeMultipleAndUnsubscribeMultiple(t *testing.T) {
	eb := NewEventBus(nil) // nil means DefaultConfig
	defer eb.Shutdown()
	other := event.EventType("other")
	var hits atomic.Int32
	ids := eb.SubscribeMultiple([]event.EventType{regTyp, other}, func(context.Context, *event.Event) error { hits.Add(1); return nil })
	keep := eb.Subscribe(regTyp, regNoop)
	if len(ids) != 2 || ids[0] == ids[1] || keep == ids[0] {
		t.Fatalf("ids not distinct: %v %q", ids, keep)
	}
	eb.PublishSync(context.Background(), event.NewEvent(regTyp, nil))
	eb.PublishSync(context.Background(), event.NewEvent(other, nil))
	if hits.Load() != 2 {
		t.Fatalf("hits=%d, want 2", hits.Load())
	}
	eb.UnsubscribeMultiple(ids)
	eb.PublishSync(context.Background(), event.NewEvent(regTyp, nil))
	if hits.Load() != 2 {
		t.Fatal("processor still subscribed after UnsubscribeMultiple")
	}
	if !eb.Unsubscribe(keep) || eb.Unsubscribe(keep) || eb.Unsubscribe("no-such-id") {
		t.Fatal("Unsubscribe should report true once, then false")
	}
}

// A subscription with a nil processor is skipped, not a nil-call panic.
func TestNilProcessorIsSkipped(t *testing.T) {
	eb := NewEventBus(DefaultConfig())
	defer eb.Shutdown()
	eb.Subscribe(regTyp, nil)
	if errs := eb.PublishSync(context.Background(), event.NewEvent(regTyp, nil)); len(errs) != 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
}

// The create-first path of InitGlobalBus cannot share a process with the tests above (the global
// bus is a sync.Once), so it runs in a re-executed test binary.
func TestInitGlobalBusBeforeGet(t *testing.T) {
	if os.Getenv("GOSSIP_INIT_FIRST") == "1" {
		if err := InitGlobalBus(&Config{Workers: 100, BufferSize: 1000}); err != nil {
			t.Fatal(err)
		}
		if g := GetGlobalBus(); g.workers != 100 || cap(g.eventChan) != 1000 {
			t.Fatalf("config not applied: workers=%d buffer=%d", g.workers, cap(g.eventChan))
		}
		if err := InitGlobalBus(&Config{Workers: 100, BufferSize: 1000}); err != nil {
			t.Fatalf("equivalent repeat call: %v", err)
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestInitGlobalBusBeforeGet$")
	cmd.Env = append(os.Environ(), "GOSSIP_INIT_FIRST=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child failed: %v\n%s", err, out)
	}
}
