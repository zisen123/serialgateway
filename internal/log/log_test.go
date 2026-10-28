package log

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zisen123/serialgateway/internal/config"
)

type blockedLogWriter struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	buf     bytes.Buffer
}

func (w *blockedLogWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.entered) })
	<-w.release
	return w.buf.Write(p)
}

func TestCompactHandlerDerivedDuringWrite(t *testing.T) {
	for _, tc := range []struct {
		name   string
		derive func(*slog.Logger) *slog.Logger
	}{
		{
			name: "WithAttrs",
			derive: func(logger *slog.Logger) *slog.Logger {
				return logger.With("device", "COM3")
			},
		},
		{
			name: "WithGroup",
			derive: func(logger *slog.Logger) *slog.Logger {
				return logger.WithGroup("discovery")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, err := New(&config.LoggingConfig{
				Level: "info", Output: "stderr", Format: "text",
			})
			if err != nil {
				t.Fatal(err)
			}
			writer := &blockedLogWriter{
				entered: make(chan struct{}),
				release: make(chan struct{}),
			}
			logger.Handler().(*compactHandler).w = writer
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(writer.release) }) }
			t.Cleanup(release)

			originalDone := make(chan struct{})
			go func() {
				logger.Info("original")
				close(originalDone)
			}()
			select {
			case <-writer.entered:
			case <-time.After(time.Second):
				t.Fatal("original log did not reach writer")
			}

			// Handle 持有输出锁时派生日志，再确认原 handler 已释放锁。
			derived := tc.derive(logger)
			release()
			select {
			case <-originalDone:
			case <-time.After(time.Second):
				t.Fatal("original log did not finish after writer was released")
			}

			derivedDone := make(chan struct{})
			go func() {
				derived.Info("derived", "status", "ready")
				close(derivedDone)
			}()
			select {
			case <-derivedDone:
			case <-time.After(time.Second):
				t.Fatal("derived log remained blocked after the original output lock was released")
			}
		})
	}
}

func TestCompactHandlerConcurrentDerivedHandlers(t *testing.T) {
	logger, err := New(&config.LoggingConfig{
		Level: "info", Output: "stderr", Format: "text",
	})
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	handler := logger.Handler().(*compactHandler)
	handler.w = &output
	handler.color = false

	const workers, records = 12, 64
	start := make(chan struct{})
	var wg sync.WaitGroup
	for worker := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for record := range records {
				// 并行写入时持续派生，覆盖根、属性、组及多级派生 handler。
				current := logger
				switch record % 4 {
				case 1:
					current = current.With("worker", worker)
				case 2:
					current = current.WithGroup("discovery")
				case 3:
					current = current.With("worker", worker).WithGroup("discovery").With("source", "scan")
				}
				current.Info(fmt.Sprintf("record-%d-%d", worker, record))
			}
		}()
	}
	close(start)
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent derived handlers did not finish")
	}

	lines := strings.Split(strings.TrimSuffix(output.String(), "\n"), "\n")
	if len(lines) != workers*records {
		t.Fatalf("got %d log lines, want %d", len(lines), workers*records)
	}
	seen := make(map[string]bool, len(lines))
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[1] != "INFO" || !strings.HasPrefix(fields[2], "record-") {
			t.Fatalf("corrupted log line: %q", line)
		}
		if seen[fields[2]] {
			t.Fatalf("duplicate log record: %q", fields[2])
		}
		seen[fields[2]] = true
	}
	for worker := range workers {
		for record := range records {
			if name := fmt.Sprintf("record-%d-%d", worker, record); !seen[name] {
				t.Fatalf("missing log record: %s", name)
			}
		}
	}
}

func TestCompactHandlerDerivedStateIsolation(t *testing.T) {
	logger, err := New(&config.LoggingConfig{
		Level: "info", Output: "stderr", Format: "text",
	})
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	root := logger.Handler().(*compactHandler)
	root.w = &output
	root.color = false

	parent := logger.With("source", "scan")
	left := parent.With("device", "COM3")
	right := parent.With("device", "COM4")
	group := logger.WithGroup("discovery")
	nested := group.WithGroup("serial").With("device", "COM5")
	for _, derived := range []*slog.Logger{parent, left, right, group, nested} {
		if derived.Handler().(*compactHandler).mu != root.mu {
			t.Fatal("derived handler does not share the root output lock")
		}
	}

	// 属性和组保持独立，但写入锁必须共享；派生不能污染父对象或兄弟对象。
	for _, entry := range []struct {
		logger  *slog.Logger
		message string
	}{
		{logger, "root"},
		{parent, "parent"},
		{left, "left"},
		{right, "right"},
		{group, "group"},
		{nested, "nested"},
	} {
		entry.logger.Info(entry.message, "status", "ready")
	}
	want := []string{
		"root status=ready",
		"parent source=scan status=ready",
		"left source=scan device=COM3 status=ready",
		"right source=scan device=COM4 status=ready",
		"group discovery.status=ready",
		"nested discovery.serial.device=COM5 discovery.serial.status=ready",
	}
	lines := strings.Split(strings.TrimSuffix(output.String(), "\n"), "\n")
	if len(lines) != len(want) {
		t.Fatalf("got %d log lines, want %d", len(lines), len(want))
	}
	for i, line := range lines {
		_, message, found := strings.Cut(line, " INFO  ")
		if !found || message != want[i] {
			t.Fatalf("log line %d: got %q, want message %q", i, line, want[i])
		}
	}
}
