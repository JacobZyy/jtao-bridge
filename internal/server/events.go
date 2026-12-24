package server

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"time"
)

func (b *Bridge) events(w http.ResponseWriter, r *http.Request, keepaliveInterval time.Duration) {
	ctx := r.Context()
	changed := b.changes()
	snapshot, err := b.Overview(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	control := http.NewResponseController(w)
	write := func(frame string) error {
		_ = control.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if _, err := fmt.Fprint(w, frame); err != nil {
			return err
		}
		if err := control.Flush(); err != nil {
			return err
		}
		_ = control.SetWriteDeadline(time.Time{})
		return nil
	}
	sendSnapshot := func(snapshot BugOverviewSnapshot) error {
		data, err := json.Marshal(snapshot)
		if err != nil {
			return err
		}
		return write("event: snapshot\ndata: " + string(data) + "\n\n")
	}
	if err := sendSnapshot(snapshot); err != nil {
		return
	}
	keepalive := time.NewTicker(keepaliveInterval)
	defer keepalive.Stop()
	// Config and SQLite are also used by separate CLI and MCP processes. Check for their
	// writes and asynchronous Solo updates even without an in-process signal.
	poll := time.NewTicker(time.Second)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-b.ctx.Done():
			return
		case <-keepalive.C:
			if err := write(": keepalive\n\n"); err != nil {
				return
			}
			continue
		case <-changed:
			changed = b.changes()
		case <-poll.C:
			b.reloadExternalConfig()
		}
		current, err := b.Overview(ctx)
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("refresh bug event snapshot", "error", err)
			}
			continue
		}
		snapshot.GeneratedAt = current.GeneratedAt
		if reflect.DeepEqual(snapshot, current) {
			continue
		}
		if err := sendSnapshot(current); err != nil {
			return
		}
		snapshot = current
	}
}
