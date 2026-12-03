package app

import (
	"sync"
	"time"
)

// Hub fans out coalesced change notifications to SSE clients. Browsers
// close their stream while the tab is hidden, so Watching() doubles as a
// "someone is looking" signal for adaptive polling.
type Hub struct {
	mu      sync.Mutex
	clients map[chan string]struct{}
	pending bool
}

func NewHub() *Hub { return &Hub{clients: map[chan string]struct{}{}} }

func (h *Hub) Subscribe() chan string {
	ch := make(chan string, 4)
	h.mu.Lock()
	h.clients[ch] = struct{}{}
	h.mu.Unlock()
	return ch
}

func (h *Hub) Unsubscribe(ch chan string) {
	h.mu.Lock()
	delete(h.clients, ch)
	h.mu.Unlock()
}

func (h *Hub) Watching() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.clients) > 0
}

// Broadcast coalesces bursts into at most one event per 400ms.
func (h *Hub) Broadcast(ev string) {
	h.mu.Lock()
	if h.pending || len(h.clients) == 0 {
		h.mu.Unlock()
		return
	}
	h.pending = true
	h.mu.Unlock()
	time.AfterFunc(400*time.Millisecond, func() {
		h.mu.Lock()
		h.pending = false
		for ch := range h.clients {
			select {
			case ch <- ev:
			default:
			}
		}
		h.mu.Unlock()
	})
}
