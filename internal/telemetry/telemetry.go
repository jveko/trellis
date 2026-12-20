// Package telemetry buffers request events and persists them to the store in
// batches, and estimates per-request provider costs.
package telemetry

import (
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jveko/trellis/internal/store"
)

const (
	defaultFlushInterval = 250 * time.Millisecond
	batchSize            = 128
	eventBufferSize      = 1024
	dropWarnInterval     = 5 * time.Second
)

// Event is one request telemetry record.
type Event struct {
	Timestamp         time.Time
	RequestID         string
	TokenID           int64
	Method            string
	Path              string
	Tool              string
	ProviderUsed      string
	Status            int
	LatencyMS         float64
	BytesOut          int
	CostUSD           float64
	Error             string
	ErrorCode         string
	RateLimited       bool
	RetryAfterSeconds int
	ProviderErrors    int
}

// Logger asynchronously batches events into the request log store.
type Logger struct {
	st            *store.Store
	flushInterval time.Duration
	logger        *slog.Logger
	events        chan Event
	done          chan struct{}

	mu        sync.RWMutex
	closed    bool
	closeOnce sync.Once
	closeErr  error

	dropped      atomic.Int64
	warnMu       sync.Mutex
	lastDropWarn time.Time
}

// NewLogger starts a logger with one background worker. A non-positive
// flushInterval defaults to 250ms.
func NewLogger(st *store.Store, flushInterval time.Duration, logger *slog.Logger) *Logger {
	if flushInterval <= 0 {
		flushInterval = defaultFlushInterval
	}
	if logger == nil {
		logger = slog.Default()
	}
	l := &Logger{
		st:            st,
		flushInterval: flushInterval,
		logger:        logger,
		events:        make(chan Event, eventBufferSize),
		done:          make(chan struct{}),
	}
	go l.worker()
	return l
}

// Enqueue submits an event without blocking. Events are dropped when the
// buffer is full or the logger is closed.
func (l *Logger) Enqueue(e Event) {
	if l == nil {
		return
	}
	if e.Timestamp.IsZero() {
		e.Timestamp = time.Now().UTC()
	}
	l.mu.RLock()
	if l.closed {
		l.mu.RUnlock()
		return
	}
	select {
	case l.events <- e:
		l.mu.RUnlock()
	default:
		l.mu.RUnlock()
		l.recordDrop(1)
	}
}

// Close stops accepting events, drains all pending events, and waits for the
// final flush. It is safe to call more than once.
func (l *Logger) Close() error {
	if l == nil {
		return nil
	}
	l.closeOnce.Do(func() {
		l.mu.Lock()
		l.closed = true
		close(l.events)
		l.mu.Unlock()
		<-l.done
		if dropped := l.dropped.Load(); dropped > 0 {
			l.logger.Warn("telemetry logger closed with dropped events", "dropped_total", dropped)
		}
	})
	return l.closeErr
}

func (l *Logger) recordDrop(n int64) {
	total := l.dropped.Add(n)
	now := time.Now()
	l.warnMu.Lock()
	warn := now.Sub(l.lastDropWarn) >= dropWarnInterval
	if warn {
		l.lastDropWarn = now
	}
	l.warnMu.Unlock()
	if warn {
		l.logger.Warn("telemetry event dropped; buffer full", "dropped_total", total)
	}
}

func (l *Logger) worker() {
	defer close(l.done)
	ticker := time.NewTicker(l.flushInterval)
	defer ticker.Stop()

	batch := make([]Event, 0, batchSize)
	entries := make([]store.RequestLogEntry, 0, batchSize)

	flush := func(isClose bool) error {
		if len(batch) == 0 {
			return nil
		}
		if l.st == nil {
			batch = batch[:0]
			return nil
		}
		entries = entries[:0]
		for _, e := range batch {
			entries = append(entries, store.RequestLogEntry{
				Timestamp:         e.Timestamp,
				RequestID:         e.RequestID,
				TokenID:           e.TokenID,
				Method:            e.Method,
				Path:              e.Path,
				Tool:              e.Tool,
				ProviderUsed:      e.ProviderUsed,
				Status:            e.Status,
				LatencyMS:         e.LatencyMS,
				BytesOut:          e.BytesOut,
				CostUSD:           e.CostUSD,
				Error:             e.Error,
				ErrorCode:         e.ErrorCode,
				RateLimited:       e.RateLimited,
				RetryAfterSeconds: e.RetryAfterSeconds,
				ProviderErrors:    e.ProviderErrors,
			})
		}
		batch = batch[:0]
		if err := l.st.InsertRequestLogs(entries); err != nil {
			l.logger.Warn("insert request logs failed", "error", err, "count", len(entries))
			if isClose {
				return err
			}
		}
		return nil
	}

	for {
		select {
		case e, ok := <-l.events:
			if !ok {
				l.closeErr = flush(true)
				return
			}
			batch = append(batch, e)
			if len(batch) >= batchSize {
				_ = flush(false)
			}
		case <-ticker.C:
			_ = flush(false)
		}
	}
}

var (
	operatorWords = map[string]struct{}{
		"blended": {},
		"verify":  {},
		"max":     {},
	}
	skippedWords = map[string]struct{}{
		"":        {},
		"native":  {},
		"error":   {},
		"timeout": {},
	}
)

// EstimateCost estimates the USD cost of a provider_used value. It understands
// single provider names, blended(a+b), verify(a+b+c), max(a+b+...), hybrid
// (tavily+xai), and plus-joined names such as native+firecrawl. Unknown or
// empty values return zero.
func EstimateCost(providerUsed string, costs map[string]float64) float64 {
	s := strings.ToLower(strings.TrimSpace(providerUsed))
	if s == "" || len(costs) == 0 {
		return 0
	}
	normalized := strings.NewReplacer("(", " ", ")", " ", ",", " ", "+", " ").Replace(s)
	fields := strings.Fields(normalized)
	seen := make(map[string]struct{}, len(fields)+2)
	names := make([]string, 0, len(fields)+2)
	add := func(name string) {
		if _, skip := skippedWords[name]; skip {
			return
		}
		if _, skip := operatorWords[name]; skip {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	for _, field := range fields {
		if field == "hybrid" {
			add("tavily")
			add("xai")
			continue
		}
		add(field)
	}
	var total float64
	for _, name := range names {
		if cost, ok := costs[name]; ok {
			total += cost
		}
	}
	return total
}
