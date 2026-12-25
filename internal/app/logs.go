package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
)

// LogRing is a bounded in-memory log collector. Every line gets a
// monotonically increasing sequence number so consumers can pull deltas
// with Since(n); trimming old entries never renumbers the survivors.
// The process logger fans out into the ring (for the UI /api/logs view),
// stderr and an optional file.
type LogRing struct {
	mu      sync.Mutex
	entries []logEntry
	max     int
	lastSeq int
}

type logEntry struct {
	seq  int
	line string
}

func NewLogRing(max int) *LogRing {
	if max <= 0 {
		max = 500
	}
	return &LogRing{max: max}
}

func (r *LogRing) Append(line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastSeq++
	r.entries = append(r.entries, logEntry{seq: r.lastSeq, line: line})
	if len(r.entries) > r.max {
		r.entries = r.entries[len(r.entries)-r.max:]
	}
}

// Since returns the lines appended after sequence number since, plus the
// current highest sequence number (the next `since` value).
func (r *LogRing) Since(since int) ([]string, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if since < 0 {
		since = 0
	}
	var lines []string
	for _, e := range r.entries {
		if e.seq > since {
			lines = append(lines, e.line)
		}
	}
	if lines == nil {
		lines = []string{}
	}
	return lines, r.lastSeq
}

// Tail returns a copy of the buffered lines.
func (r *LogRing) Tail() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.entries))
	for _, e := range r.entries {
		out = append(out, e.line)
	}
	return out
}

type fanoutHandler struct {
	ring *LogRing
	out  io.Writer
}

func (h fanoutHandler) Enabled(ctx context.Context, level slog.Level) bool { return true }

func (h fanoutHandler) Handle(ctx context.Context, rec slog.Record) error {
	line := fmt.Sprintf("%s %s %s",
		rec.Time.Format("2006-01-02 15:04:05"),
		levelMark(rec.Level),
		rec.Message)
	h.ring.Append(line)
	if h.out != nil {
		_, err := fmt.Fprintln(h.out, line)
		return err
	}
	return nil
}

func levelMark(l slog.Level) string {
	switch {
	case l >= slog.LevelError:
		return "ERR"
	case l >= slog.LevelWarn:
		return "WRN"
	default:
		return "INF"
	}
}

func (h fanoutHandler) WithAttrs(attrs []slog.Attr) slog.Handler { return h }
func (h fanoutHandler) WithGroup(name string) slog.Handler       { return h }

// SetupLogging installs the process-wide logger. When logPath is empty logs
// go to stderr only; the ring is always collected.
func SetupLogging(ring *LogRing, logPath string) {
	var out io.Writer = os.Stderr
	if logPath != "" {
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err == nil {
			out = io.MultiWriter(os.Stderr, f)
		}
	}
	slog.SetDefault(slog.New(fanoutHandler{ring: ring, out: out}))
}

// NewProfileLogger returns a logger that feeds exactly one profile's ring
// (the UI log panel for that profile) and also mirrors every record into the
// process default logger, so CLI `run` surfaces engine errors on stderr and
// in strategy-trader.log instead of only inside the UI.
func NewProfileLogger(ring *LogRing) *slog.Logger {
	inner := slog.New(fanoutHandler{ring: ring}).Handler()
	return slog.New(mirrorHandler{ring: fanoutHandler{ring: ring}, mirror: inner})
}

// mirrorHandler writes each record through two handlers without reformatting.
type mirrorHandler struct {
	ring   slog.Handler
	mirror slog.Handler
}

func (h mirrorHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.ring.Enabled(ctx, level) || h.mirror.Enabled(ctx, level)
}

func (h mirrorHandler) Handle(ctx context.Context, rec slog.Record) error {
	_ = h.ring.Handle(ctx, rec.Clone())
	return h.mirror.Handle(ctx, rec.Clone())
}

func (h mirrorHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return mirrorHandler{ring: h.ring.WithAttrs(attrs), mirror: h.mirror.WithAttrs(attrs)}
}

func (h mirrorHandler) WithGroup(name string) slog.Handler {
	return mirrorHandler{ring: h.ring.WithGroup(name), mirror: h.mirror.WithGroup(name)}
}
