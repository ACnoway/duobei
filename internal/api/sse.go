package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"
)

type SSEEvent struct {
	ID      int64           `json:"id"`
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
	At      int64           `json:"at"`
}

// EventBroker fans out live control-plane events over SSE and keeps a bounded ring buffer for Last-Event-ID resume.
type EventBroker struct {
	mu      sync.RWMutex
	nextID  int64
	history []SSEEvent
	maxHist int
	subs    map[chan SSEEvent]struct{}
}

func NewEventBroker() *EventBroker {
	return &EventBroker{
		maxHist: 512,
		subs:    make(map[chan SSEEvent]struct{}),
	}
}

func (b *EventBroker) Publish(kind string, payload any) {
	raw, _ := json.Marshal(payload)
	b.mu.Lock()
	b.nextID++
	ev := SSEEvent{
		ID:      b.nextID,
		Kind:    kind,
		Payload: raw,
		At:      time.Now().UTC().UnixMilli(),
	}
	b.history = append(b.history, ev)
	if len(b.history) > b.maxHist {
		b.history = b.history[len(b.history)-b.maxHist:]
	}
	for ch := range b.subs {
		select {
		case ch <- ev:
		default:
		}
	}
	b.mu.Unlock()
}

func (b *EventBroker) subscribe(lastID int64) (ch chan SSEEvent, replay []SSEEvent, expired bool) {
	ch = make(chan SSEEvent, 32)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	if lastID > 0 && len(b.history) > 0 {
		if lastID < b.history[0].ID-1 {
			expired = true
		} else {
			for _, ev := range b.history {
				if ev.ID > lastID {
					replay = append(replay, ev)
				}
			}
		}
	}
	b.mu.Unlock()
	return ch, replay, expired
}

func (b *EventBroker) unsubscribe(ch chan SSEEvent) {
	b.mu.Lock()
	delete(b.subs, ch)
	close(ch)
	b.mu.Unlock()
}

func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, r, http.StatusInternalServerError, "SSE_UNSUPPORTED", "streaming unsupported", "", "", false)
		return
	}
	var lastID int64
	if raw := r.Header.Get("Last-Event-ID"); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			lastID = n
		}
	} else if raw := r.URL.Query().Get("lastEventId"); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			lastID = n
		}
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch, replay, expired := s.broker.subscribe(lastID)
	defer s.broker.unsubscribe(ch)

	if expired {
		fmt.Fprintf(w, "event: reset\ndata: {\"reason\":\"cursor_expired\"}\n\n")
		flusher.Flush()
	}
	for _, ev := range replay {
		fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.ID, ev.Kind, string(ev.Payload))
	}
	flusher.Flush()

	keepalive := time.NewTicker(20 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-ch:
			fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.ID, ev.Kind, string(ev.Payload))
			flusher.Flush()
		case <-keepalive.C:
			fmt.Fprintf(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}
