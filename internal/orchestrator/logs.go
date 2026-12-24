package orchestrator

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"
)

const maxTaskLogs = 1000

type logEvent struct {
	user     string
	platform string
	t        time.Time
	level    string
	msg      string
}

// captureLogs makes the process log also feed the task logs.
func (o *Orchestrator) captureLogs() {
	go func() {
		for evt := range o.logEvents {
			o.appendLog(evt)
		}
	}()
	slog.SetDefault(slog.New(&taskLogHandler{Handler: slog.NewJSONHandler(os.Stderr, nil), events: o.logEvents}))
}

// taskLogHandler copies each record to events. It never blocks or takes o.mu, so code that holds the lock may log.
type taskLogHandler struct {
	slog.Handler
	events chan<- logEvent
	attrs  []slog.Attr
}

func (h *taskLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &taskLogHandler{Handler: h.Handler.WithAttrs(attrs), events: h.events, attrs: slices.Concat(h.attrs, attrs)}
}

func (h *taskLogHandler) WithGroup(name string) slog.Handler {
	return &taskLogHandler{Handler: h.Handler.WithGroup(name), events: h.events, attrs: h.attrs}
}

func (h *taskLogHandler) Handle(ctx context.Context, r slog.Record) error {
	evt := logEvent{t: time.Now(), level: r.Level.String(), msg: r.Message}
	var details []string
	add := func(a slog.Attr) bool {
		switch a.Key {
		case "user", "username", "target":
			evt.user = a.Value.String()
			return true
		case "platform":
			evt.platform = a.Value.String()
		}
		if val := a.Value.Any(); val != nil && val != "" {
			details = append(details, fmt.Sprintf("%s=%v", a.Key, val))
		}
		return true
	}
	for _, a := range h.attrs {
		add(a)
	}
	r.Attrs(add)
	if len(details) > 0 {
		evt.msg += " (" + strings.Join(details, ", ") + ")"
	}
	select {
	case h.events <- evt:
	default:
	}
	return h.Handler.Handle(ctx, r)
}

// appendLog adds a line to the global log and to the targets it names.
func (o *Orchestrator) appendLog(evt logEvent) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if evt.user == "" {
		o.globalLogs = pushLog(o.globalLogs, evt, "[SYSTEM] "+evt.msg)
		o.broadcast(SSEEvent{Type: "log", Username: "system", Level: evt.level, Message: evt.msg})
		return
	}
	for _, t := range o.logTargetsLocked(evt.platform, evt.user) {
		t.Logs = pushLog(t.Logs, evt, evt.msg)
		if t.Status == statusRunning {
			t.UpdatedAt = time.Now()
		}
		if evt.platform == "" {
			evt.platform = t.Platform
		}
	}
	o.globalLogs = pushLog(o.globalLogs, evt, fmt.Sprintf("[@%s] %s", evt.user, evt.msg))
	o.broadcast(SSEEvent{Type: "log", Username: evt.user, Platform: evt.platform, Level: evt.level, Message: evt.msg})
}

func pushLog(logs []TaskLog, evt logEvent, msg string) []TaskLog {
	logs = append(logs, TaskLog{Timestamp: evt.t, Level: evt.level, Message: msg})
	if len(logs) > maxTaskLogs {
		return logs[len(logs)-maxTaskLogs:]
	}
	return logs
}

// logTargetsLocked finds the targets of a line. Without a platform it prefers the active targets of that username.
func (o *Orchestrator) logTargetsLocked(platform, username string) []*target {
	if platform != "" {
		if t, ok := o.targets[taskKey(platform, username)]; ok {
			return []*target{t}
		}
		return nil
	}
	var all, active []*target
	for _, t := range o.targets {
		if !strings.EqualFold(t.Username, username) {
			continue
		}
		all = append(all, t)
		if t.active() {
			active = append(active, t)
		}
	}
	if len(active) > 0 {
		return active
	}
	return all
}

func (o *Orchestrator) GetGlobalLogs() []TaskLog {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return slices.Clone(o.globalLogs)
}
