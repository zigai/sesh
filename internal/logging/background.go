//go:build linux || darwin

package logging

import (
	"sync"

	"github.com/rs/zerolog"
)

const (
	maxBackgroundQueueRecords = 4096
	maxBackgroundQueueBytes   = 8 << 20
)

// BackgroundSink takes records without touching the disk, for commands a person is waiting on. Its
// goroutine opens the log file and writes to it, so an open failure surfaces from Close and a crash
// loses the records still queued. Records that arrive while the queue is full, by count or by the
// bytes queued and still being written, are dropped and counted in a warning record. Its loggers
// check the sink's level on every record, like [Sink].
type BackgroundSink struct {
	//exhaustruct:optional
	mu sync.Mutex
	//exhaustruct:optional
	level levelGate

	logger        zerolog.Logger
	queued        [][]byte
	queuedBytes   int
	drainingBytes int
	dropped       uint64
	wake          chan struct{}
	closed        bool
	done          chan struct{}
	failure       error
}

func OpenBackground(path string) *BackgroundSink {
	return OpenBackgroundWithPolicy(path, DefaultRotationPolicy())
}

func OpenBackgroundWithPolicy(path string, policy RotationPolicy) *BackgroundSink {
	sink := &BackgroundSink{
		logger:        zerolog.Logger{},
		queued:        nil,
		queuedBytes:   0,
		drainingBytes: 0,
		dropped:       0,
		wake:          make(chan struct{}, 1),
		closed:        false,
		done:          make(chan struct{}),
		failure:       nil,
	}
	sink.level.set(zerolog.InfoLevel)
	sink.logger = newGatedLogger(sink, &sink.level)

	go sink.run(path, policy)

	return sink
}

func (s *BackgroundSink) Logger() zerolog.Logger {
	return s.logger
}

// SetLevel changes the level for every logger obtained from the sink, including ones derived
// before the call.
func (s *BackgroundSink) SetLevel(level zerolog.Level) {
	s.level.set(level)
}

func (s *BackgroundSink) Level() zerolog.Level {
	return s.level.get()
}

// WriteLevel drops records below the sink's current level, then queues them like Write.
func (s *BackgroundSink) WriteLevel(level zerolog.Level, p []byte) (int, error) {
	if !s.level.allows(level) {
		return len(p), nil
	}

	return s.Write(p)
}

func (s *BackgroundSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return len(p), nil
	}

	if len(s.queued) >= maxBackgroundQueueRecords ||
		len(p) > maxBackgroundQueueBytes-s.queuedBytes-s.drainingBytes {
		s.dropped++

		return len(p), nil
	}

	s.queued = append(s.queued, append([]byte(nil), p...))
	s.queuedBytes += len(p)

	select {
	case s.wake <- struct{}{}:
	default:
	}

	return len(p), nil
}

// Close waits until every queued record has reached the log file.
func (s *BackgroundSink) Close() error {
	s.mu.Lock()

	if !s.closed {
		s.closed = true
		close(s.wake)
	}

	s.mu.Unlock()

	<-s.done

	return s.failure
}

func (s *BackgroundSink) run(path string, policy RotationPolicy) {
	defer close(s.done)

	sink, err := OpenWithPolicy(path, policy)
	if err != nil {
		s.failure = err
		s.discardQueue()

		return
	}

	// Background sinks back interactive TUI commands; printing write-failure notices to stderr
	// would corrupt the terminal while Close still reports accumulated failures.
	sink.failures.fallback = nil

	for {
		_, open := <-s.wake

		events, dropped := s.take()
		for _, event := range events {
			// The sink keeps its write failures and reports them from Close.
			_, _ = sink.Write(event)
		}

		s.finishDrain()

		if dropped > 0 {
			logger := sink.Logger()
			logger.Warn().
				Str("component", "logging").
				Uint64("dropped_records", dropped).
				Msg("log queue full, records dropped")
		}

		if !open {
			s.failure = sink.Close()

			return
		}
	}
}

// discardQueue stops queueing after the log file failed to open, so later records are not kept in
// memory for a writer that will never run.
func (s *BackgroundSink) discardQueue() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.closed = true
	s.queued = nil
	s.queuedBytes = 0
}

func (s *BackgroundSink) take() ([][]byte, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	events := s.queued
	dropped := s.dropped
	s.drainingBytes = s.queuedBytes
	s.queued = nil
	s.queuedBytes = 0
	s.dropped = 0

	return events, dropped
}

func (s *BackgroundSink) finishDrain() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.drainingBytes = 0
}
