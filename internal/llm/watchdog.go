package llm

import (
	"context"
	"sync/atomic"
	"time"
)

// IdleWatchdog cancels a stream when no event arrives for d. Call Kick for
// every stream event and Stop when the stream ends. All methods are safe on a
// nil watchdog, so callers can use one unconditionally.
type IdleWatchdog struct {
	kickCh   chan struct{}
	done     chan struct{}
	cancel   context.CancelFunc
	timedOut atomic.Bool
}

// NewIdleWatchdog starts a watchdog that invokes cancel when no Kick arrives
// for d. The caller stops it when the stream ends.
func NewIdleWatchdog(d time.Duration, cancel context.CancelFunc) *IdleWatchdog {
	w := &IdleWatchdog{
		kickCh: make(chan struct{}, 1),
		done:   make(chan struct{}),
		cancel: cancel,
	}
	go func() {
		timer := time.NewTimer(d)
		defer timer.Stop()
		for {
			select {
			case <-w.done:
				return
			case <-w.kickCh:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(d)
			case <-timer.C:
				w.timedOut.Store(true)
				w.cancel()
				return
			}
		}
	}()
	return w
}

// Kick resets the idle deadline. Safe on a nil watchdog.
func (w *IdleWatchdog) Kick() {
	if w == nil {
		return
	}
	select {
	case w.kickCh <- struct{}{}:
	default:
	}
}

// Stop releases the watchdog. Safe on a nil watchdog.
func (w *IdleWatchdog) Stop() {
	if w == nil {
		return
	}
	select {
	case <-w.done:
		return
	default:
	}
	close(w.done)
	w.cancel()
}

// TimedOut reports whether the watchdog fired. Safe on a nil watchdog.
func (w *IdleWatchdog) TimedOut() bool { return w != nil && w.timedOut.Load() }
