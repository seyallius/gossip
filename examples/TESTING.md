# Testing Guide for Gossip

Complete guide for testing event-driven code using Gossip.

## Unit Testing Processors

### Basic Processor Test

```go
func TestEmailProcessor(t *testing.T) {
    event := gossip.NewEvent(UserCreated, &UserData{
        UserID: "123",
        Email:  "test@example.com",
    })
    
    err := emailProcessor(context.Background(), event)
    
    assert.NoError(t, err)
}
```

### Testing with Mock Dependencies

```go
type MockEmailSender struct {
    SentEmails []string
}

func (m *MockEmailSender) Send(to string) error {
    m.SentEmails = append(m.SentEmails, to)
    return nil
}

func TestEmailProcessorWithMock(t *testing.T) {
    mockSender := &MockEmailSender{}
    handler := createEmailProcessor(mockSender)
    
    event := gossip.NewEvent(UserCreated, &UserData{
        Email: "test@example.com",
    })
    
    err := handler(context.Background(), event)
    
    assert.NoError(t, err)
    assert.Equal(t, 1, len(mockSender.SentEmails))
    assert.Equal(t, "test@example.com", mockSender.SentEmails[0])
}
```

## Integration Testing

> **Synchronise on `Shutdown()`, not on `time.Sleep`.** `Shutdown` drains everything the bus has
> already accepted and returns once the workers are done, so a test that shuts the bus down before
> asserting sees every published event -- with no sleep to tune and nothing to go flaky under load.
> `PublishSync` is the other option when a test wants the handler errors as well.

### Testing Event Flow

```go
func TestUserCreationFlow(t *testing.T) {
    bus := gossip.NewEventBus(gossip.DefaultConfig())
    defer bus.Shutdown() // idempotent: safe alongside the explicit drain below
    
    // Track handler executions
    var emailSent, auditLogged, metricsRecorded bool
    
    bus.Subscribe(UserCreated, func(ctx context.Context, e *gossip.Event) error {
        emailSent = true
        return nil
    })
    
    bus.Subscribe(UserCreated, func(ctx context.Context, e *gossip.Event) error {
        auditLogged = true
        return nil
    })
    
    bus.Subscribe(UserCreated, func(ctx context.Context, e *gossip.Event) error {
        metricsRecorded = true
        return nil
    })
    
    // Publish event
    event := gossip.NewEvent(UserCreated, &UserData{UserID: "123"})
    require.True(t, bus.Publish(event))
    
    // Drain: Shutdown returns once every accepted event has been processed
    require.NoError(t, bus.Shutdown())
    
    assert.True(t, emailSent)
    assert.True(t, auditLogged)
    assert.True(t, metricsRecorded)
}
```

### Testing That Every Event Is Handled (There Is No Ordering)

```go
func TestEveryEventIsHandled(t *testing.T) {
    bus := gossip.NewEventBus(gossip.DefaultConfig())
    defer bus.Shutdown() // idempotent: safe alongside the explicit drain below
    
    var events []string
    var mu sync.Mutex
    
    handler := func(ctx context.Context, e *gossip.Event) error {
        mu.Lock()
        defer mu.Unlock()
        events = append(events, string(e.Type))
        return nil
    }
    
    bus.Subscribe(EventA, handler)
    bus.Subscribe(EventB, handler)
    bus.Subscribe(EventC, handler)
    
    bus.Publish(gossip.NewEvent(EventA, nil))
    bus.Publish(gossip.NewEvent(EventB, nil))
    bus.Publish(gossip.NewEvent(EventC, nil))
    
    require.NoError(t, bus.Shutdown())
    
    // A worker pool handles events concurrently, so `events` may be in any order. Assert on the set,
    // never the sequence.
    assert.ElementsMatch(t, []string{string(EventA), string(EventB), string(EventC)}, events)
}
```

## Testing Synchronous Publishing

```go
func TestSyncPublish(t *testing.T) {
    bus := gossip.NewEventBus(gossip.DefaultConfig())
    defer bus.Shutdown()
    
    executed := false
    
    bus.Subscribe(UserCreated, func(ctx context.Context, e *gossip.Event) error {
        executed = true
        return nil
    })
    
    errors := bus.PublishSync(context.Background(), gossip.NewEvent(UserCreated, nil))
    
    assert.Empty(t, errors)
    assert.True(t, executed, "Processor should execute immediately in sync mode")
}
```

## Testing Error Handling

```go
func TestProcessorError(t *testing.T) {
    bus := gossip.NewEventBus(gossip.DefaultConfig())
    defer bus.Shutdown()
    
    expectedError := errors.New("processing failed")
    
    bus.Subscribe(UserCreated, func(ctx context.Context, e *gossip.Event) error {
        return expectedError
    })
    
    event := gossip.NewEvent(UserCreated, nil)
    errors := bus.PublishSync(context.Background(), event)
    
    assert.Equal(t, 1, len(errors))
    assert.Contains(t, errors[0].Error(), "processing failed")
}
```

## Testing Middleware

```go
func TestRetryMiddleware(t *testing.T) {
    attempts := 0
    
    handler := func(ctx context.Context, e *gossip.Event) error {
        attempts++
        if attempts < 3 {
            return errors.New("temporary error")
        }
        return nil
    }
    
    wrappedProcessor := gossip.WithRetry(3, 10*time.Millisecond)(handler)
    
    err := wrappedProcessor(context.Background(), gossip.NewEvent(UserCreated, nil))
    
    assert.NoError(t, err)
    assert.Equal(t, 3, attempts)
}
```

## Testing Filters

```go
func TestEventFilter(t *testing.T) {
    executed := false
    
    filter := func(e *gossip.Event) bool {
        return e.Metadata["source"] == "api"
    }

    handler := gossip.NewFilteredProcessor(filter, func(ctx context.Context, e *gossip.Event) error {
        executed = true
        return nil
    })

    // Non-api source - should not execute
    event := gossip.NewEvent(UserCreated, nil).WithMetadata("source", "web")
    handler(context.Background(), event)
    assert.False(t, executed)

    // API source - should execute
    event = gossip.NewEvent(UserCreated, nil).WithMetadata("source", "api")
    handler(context.Background(), event)
    assert.True(t, executed)
}
```

## Testing Batch Processing

```go
func TestBatchProcessor(t *testing.T) {
    var processedEvents []*gossip.Event
    var mu sync.Mutex
    
    batchProcessor := func(ctx context.Context, events []*gossip.Event) error {
        mu.Lock()
        defer mu.Unlock()
        processedEvents = append(processedEvents, events...)
        return nil
    }
    
    config := gossip.BatchConfig{
        BatchSize:   3,
        FlushPeriod: 1 * time.Second,
        OnError: func(ctx context.Context, events []*gossip.Event, err error) {
            t.Errorf("batch of %d failed: %v", len(events), err)
        },
    }
    
    processor := gossip.NewBatchProcessor(OrderCreated, config, batchProcessor)
    
    // Add events
    for i := 0; i < 5; i++ {
        require.True(t, processor.Add(gossip.NewEvent(OrderCreated, i)))
    }
    
    // Shutdown flushes the partial batch and blocks until the processor has handled it
    processor.Shutdown()
    
    mu.Lock()
    count := len(processedEvents)
    mu.Unlock()
    
    assert.Equal(t, 5, count, "every added event should be processed")
}
```

## Benchmarking

```go
func BenchmarkEventPublish(b *testing.B) {
    bus := gossip.NewEventBus(gossip.DefaultConfig())
    defer bus.Shutdown()
    
    bus.Subscribe(UserCreated, func(ctx context.Context, e *gossip.Event) error {
        return nil
    })
    
    event := gossip.NewEvent(UserCreated, &UserData{UserID: "123"})
    
    b.ResetTimer()
    for i := 0; i < b.N; i++ {
        bus.Publish(event)
    }
}

func BenchmarkEventPublishSync(b *testing.B) {
    bus := gossip.NewEventBus(gossip.DefaultConfig())
    defer bus.Shutdown()
    
    bus.Subscribe(UserCreated, func(ctx context.Context, e *gossip.Event) error {
        return nil
    })
    
    event := gossip.NewEvent(UserCreated, &UserData{UserID: "123"})
    ctx := context.Background()
    
    b.ResetTimer()
    for i := 0; i < b.N; i++ {
        bus.PublishSync(ctx, event)
    }
}
```

## Test Helpers

```go
// WaitForEvent waits for a handler to execute
func WaitForEvent(timeout time.Duration, condition func() bool) bool {
    deadline := time.Now().Add(timeout)
    for time.Now().Before(deadline) {
        if condition() {
            return true
        }
        time.Sleep(10 * time.Millisecond)
    }
    return false
}

// Usage
func TestWithHelper(t *testing.T) {
    bus := gossip.NewEventBus(gossip.DefaultConfig())
    defer bus.Shutdown()
    
    executed := false
    bus.Subscribe(UserCreated, func(ctx context.Context, e *gossip.Event) error {
        executed = true
        return nil
    })
    
    bus.Publish(gossip.NewEvent(UserCreated, nil))
    
    assert.True(t, WaitForEvent(1*time.Second, func() bool {
        return executed
    }))
    // For a bus you own, draining it with Shutdown() is simpler and exact. Reach for a polling
    // helper only when something outside the bus has to settle as well.
}
```

## Common Testing Patterns

### Table-Driven Tests

```go
func TestEventProcessors(t *testing.T) {
    tests := []struct {
        name      string
        eventType gossip.EventType
        data      interface{}
        wantError bool
    }{
        {"valid user", UserCreated, &UserData{UserID: "123"}, false},
        {"nil data", UserCreated, nil, true},
        {"invalid type", UserCreated, "string", true},
    }
    
    for _, tt := range tests {
        t.Run(tt.name, func(t *testing.T) {
            event := gossip.NewEvent(tt.eventType, tt.data)
            err := myProcessor(context.Background(), event)
            
            if tt.wantError {
                assert.Error(t, err)
            } else {
                assert.NoError(t, err)
            }
        })
    }
}
```

### Testing Cleanup

```go
func TestGracefulShutdown(t *testing.T) {
    bus := gossip.NewEventBus(gossip.DefaultConfig())
    
    processed := int32(0)
    bus.Subscribe(UserCreated, func(ctx context.Context, e *gossip.Event) error {
        time.Sleep(50 * time.Millisecond)
        atomic.AddInt32(&processed, 1)
        return nil
    })
    
    // Publish many events
    for i := 0; i < 10; i++ {
        bus.Publish(gossip.NewEvent(UserCreated, nil))
    }
    
    // Shutdown drains the backlog: every accepted event is processed before it returns
    require.NoError(t, bus.Shutdown())
    
    assert.Equal(t, int32(10), atomic.LoadInt32(&processed))
}
```