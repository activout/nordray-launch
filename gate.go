package main

import (
	"context"
	"sync"
	"time"
)

// gate holds requests while the app is being replaced and counts those being forwarded.
type gate struct {
	mu      sync.Mutex
	opened  chan struct{} // Closed while requests may pass.
	isOpen  bool
	running int
}

func newGate() *gate { return &gate{opened: make(chan struct{})} }

// enter waits until requests may be forwarded. Call leave when the request is done.
func (g *gate) enter(ctx context.Context) error {
	for {
		g.mu.Lock()
		if g.isOpen {
			g.running++
			g.mu.Unlock()
			return nil
		}
		opened := g.opened
		g.mu.Unlock()
		select {
		case <-opened:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (g *gate) leave() {
	g.mu.Lock()
	g.running--
	g.mu.Unlock()
}

func (g *gate) open() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.isOpen {
		g.isOpen = true
		close(g.opened)
	}
}

func (g *gate) close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.isOpen {
		g.isOpen = false
		g.opened = make(chan struct{})
	}
}

// drain lets running requests finish, for a few seconds only: an open stream does not end on its own, and the app's own
// shutdown deals with it.
func (g *gate) drain(timeout time.Duration) {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		g.mu.Lock()
		running := g.running
		g.mu.Unlock()
		if running == 0 {
			return
		}
	}
}
