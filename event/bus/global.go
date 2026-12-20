// Copyright (c) 2025 SeyedAli
// Licensed under the MIT License. See LICENSE file in the project root for details.

// Package bus. global provides a singleton event bus instance for application-wide use.
package bus

import (
	"errors"
	"fmt"
	"sync"
)

// ----------------------------------------------- Types -------------------------------------------- //

var (
	globalBus     *EventBus
	globalBusOnce sync.Once
)

// -------------------------------------------- Public API ------------------------------------------ //

// GetGlobalBus returns the singleton event bus instance.
func GetGlobalBus() *EventBus {
	globalBusOnce.Do(func() {
		globalBus = NewEventBus(DefaultConfig())
	})
	return globalBus
}

// InitGlobalBus initializes the global event bus with custom configuration and must run before
// anything calls GetGlobalBus. It returns an error if cfg is invalid, or if the global bus already
// exists with a different Workers, BufferSize or ShutdownTimeout -- the case that used to be ignored
// silently. Calling it again with an equivalent config is a harmless no-op.
//
// OnDrop and OnError cannot be compared, so a cfg that sets either is accepted only by the call
// that actually creates the bus; on an existing bus it is an error, because the hook would never run.
// A nil cfg means DefaultConfig.
func InitGlobalBus(cfg *Config) error {
	if cfg == nil {
		cfg = DefaultConfig()
	}
	if err := cfg.validate(); err != nil {
		return err
	}

	created := false
	globalBusOnce.Do(func() {
		globalBus = NewEventBus(cfg)
		created = true
	})
	if created {
		return nil
	}

	if cfg.OnDrop != nil || cfg.OnError != nil {
		return errors.New("gossip: the global event bus already exists; its OnDrop/OnError hooks cannot be changed")
	}
	if cfg.Workers != globalBus.workers || cfg.BufferSize != cap(globalBus.eventChan) || cfg.shutdownTimeout() != globalBus.shutdownTimeout {
		return fmt.Errorf("gossip: the global event bus already exists with Workers=%d BufferSize=%d ShutdownTimeout=%v; call InitGlobalBus before GetGlobalBus",
			globalBus.workers, cap(globalBus.eventChan), globalBus.shutdownTimeout)
	}
	return nil
}
