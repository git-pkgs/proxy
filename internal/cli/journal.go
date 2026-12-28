package cli

import (
	"context"
	"io"
	"log/slog"
	"sync"
)

// Priority prefixes from sd-daemon(3). journald strips the prefix from a
// stderr line and files the line at that priority.
var journalPrefixes = [...]string{
	journalErr:     "<3>",
	journalWarning: "<4>",
	journalInfo:    "<6>",
	journalDebug:   "<7>",
}

const (
	journalErr = iota
	journalWarning
	journalInfo
	journalDebug
)

func journalPriority(level slog.Level) int {
	switch {
	case level >= slog.LevelError:
		return journalErr
	case level >= slog.LevelWarn:
		return journalWarning
	case level >= slog.LevelInfo:
		return journalInfo
	default:
		return journalDebug
	}
}

// journalHandler holds one handler per priority, each writing through a
// writer that adds that priority's prefix.
type journalHandler struct {
	byPriority [len(journalPrefixes)]slog.Handler
}

func newJournalHandler(w io.Writer, newHandler func(io.Writer) slog.Handler) *journalHandler {
	h := &journalHandler{}
	mu := &sync.Mutex{}
	for i, prefix := range journalPrefixes {
		h.byPriority[i] = newHandler(&prefixWriter{mu: mu, w: w, prefix: prefix})
	}
	return h
}

func (h *journalHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.byPriority[journalPriority(level)].Enabled(ctx, level)
}

func (h *journalHandler) Handle(ctx context.Context, r slog.Record) error {
	return h.byPriority[journalPriority(r.Level)].Handle(ctx, r)
}

func (h *journalHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := &journalHandler{}
	for i, inner := range h.byPriority {
		next.byPriority[i] = inner.WithAttrs(attrs)
	}
	return next
}

func (h *journalHandler) WithGroup(name string) slog.Handler {
	next := &journalHandler{}
	for i, inner := range h.byPriority {
		next.byPriority[i] = inner.WithGroup(name)
	}
	return next
}

// prefixWriter writes the prefix and the record in one call, so records from
// the per-priority handlers can't interleave.
type prefixWriter struct {
	mu     *sync.Mutex
	w      io.Writer
	prefix string
}

func (p *prefixWriter) Write(b []byte) (int, error) {
	line := append([]byte(p.prefix), b...)

	p.mu.Lock()
	defer p.mu.Unlock()
	if _, err := p.w.Write(line); err != nil {
		return 0, err
	}
	return len(b), nil
}
