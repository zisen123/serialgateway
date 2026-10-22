package recorder

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// discardLogger returns a logger that discards all output, safe for tests.
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError + 1}))
}

func TestNewFileRecorder_CreatesDirAndFile(t *testing.T) {
	tmpDir := filepath.Join(os.TempDir(), "recorder_test_new")
	defer os.RemoveAll(tmpDir)

	r, err := NewFileRecorder("COM1", tmpDir, 1, 1, discardLogger())
	if err != nil {
		t.Fatalf("NewFileRecorder failed: %v", err)
	}
	defer r.Stop()

	filePath := filepath.Join(tmpDir, "COM1")
	if _, err := os.Stat(filePath); os.IsNotExist(err) {
		t.Fatalf("expected file %s to exist", filePath)
	}
}

func TestFileRecorder_Write(t *testing.T) {
	tmpDir := filepath.Join(os.TempDir(), "recorder_test_write")
	defer os.RemoveAll(tmpDir)

	r, err := NewFileRecorder("COM2", tmpDir, 1, 1, discardLogger())
	if err != nil {
		t.Fatalf("NewFileRecorder failed: %v", err)
	}

	r.Write([]byte("hello"))
	r.Write([]byte(" world"))
	r.Stop()

	data, err := os.ReadFile(filepath.Join(tmpDir, "COM2"))
	if err != nil {
		t.Fatalf("read file failed: %v", err)
	}
	if string(data) != "hello world" {
		t.Fatalf("expected 'hello world', got '%s'", string(data))
	}
}

func TestFileRecorder_Append(t *testing.T) {
	tmpDir := filepath.Join(os.TempDir(), "recorder_test_append")
	defer os.RemoveAll(tmpDir)

	r1, err := NewFileRecorder("COM3", tmpDir, 1, 1, discardLogger())
	if err != nil {
		t.Fatalf("first NewFileRecorder failed: %v", err)
	}
	r1.Write([]byte("first "))
	r1.Stop()

	r2, err := NewFileRecorder("COM3", tmpDir, 1, 1, discardLogger())
	if err != nil {
		t.Fatalf("second NewFileRecorder failed: %v", err)
	}
	r2.Write([]byte("second"))
	r2.Stop()

	data, err := os.ReadFile(filepath.Join(tmpDir, "COM3"))
	if err != nil {
		t.Fatalf("read file failed: %v", err)
	}
	if string(data) != "first second" {
		t.Fatalf("expected 'first second', got '%s'", string(data))
	}
}

func TestFileRecorder_StopIdempotent(t *testing.T) {
	tmpDir := filepath.Join(os.TempDir(), "recorder_test_stop")
	defer os.RemoveAll(tmpDir)

	r, err := NewFileRecorder("COM4", tmpDir, 1, 1, discardLogger())
	if err != nil {
		t.Fatalf("NewFileRecorder failed: %v", err)
	}
	r.Stop()
	r.Stop() // 不应 panic
}

func TestFileRecorder_StopWaitsForDrainAndClose(t *testing.T) {
	tmpDir := t.TempDir()
	r, err := NewFileRecorder("COM1", tmpDir, 1, 1, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Stop)

	// 阻塞文件处理，让停止调用必须等待队列写完并关闭句柄。
	r.mu.Lock()
	file := r.file
	r.Write([]byte("queued before stop"))
	stopped := make(chan struct{})
	go func() {
		r.Stop()
		close(stopped)
	}()
	returnedEarly := false
	select {
	case <-stopped:
		returnedEarly = true
	case <-time.After(20 * time.Millisecond):
	}
	r.mu.Unlock()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not finish after the file lock was released")
	}
	if returnedEarly {
		t.Fatal("Stop returned before draining and closing the file")
	}
	r.mu.Lock()
	fileClosed := r.file == nil
	r.mu.Unlock()
	if !fileClosed {
		t.Fatal("Stop must clear the file handle before returning")
	}
	if _, err := file.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Stop must close the original file handle: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(tmpDir, "COM1"))
	if err != nil || string(data) != "queued before stop" {
		t.Fatalf("Stop must drain queued bytes: data=%q error=%v", data, err)
	}
}

func TestFileRecorder_WriteAfterStopIsDiscarded(t *testing.T) {
	tmpDir := t.TempDir()
	r, err := NewFileRecorder("COM1", tmpDir, 1, 1, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Stop)
	r.Write([]byte("before stop"))
	r.Stop()
	for i := 0; i < 300; i++ {
		r.Write([]byte("after stop"))
	}
	if queued := len(r.writeCh); queued != 0 {
		t.Fatalf("Write after Stop must not enqueue data: queued=%d", queued)
	}
	r.Stop()
	data, err := os.ReadFile(filepath.Join(tmpDir, "COM1"))
	if err != nil || string(data) != "before stop" {
		t.Fatalf("Write after Stop must not append: data=%q error=%v", data, err)
	}
}

func TestFileRecorder_ConcurrentStopAndWrite(t *testing.T) {
	tmpDir := t.TempDir()
	r, err := NewFileRecorder("COM1", tmpDir, 1, 1, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Stop)

	// 暂停文件写入，预先入队的数据必须全部保留，随后并发入队允许满时丢弃。
	r.mu.Lock()
	file := r.file
	before := bytes.Repeat([]byte("before\n"), 32)
	for i := 0; i < 32; i++ {
		r.Write([]byte("before\n"))
	}
	start := make(chan struct{})
	failures := make(chan error, 32)
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			r.Stop()
			if _, err := file.Stat(); !errors.Is(err, os.ErrClosed) {
				failures <- err
			}
		}()
	}
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < 64; j++ {
				r.Write([]byte("concurrent\n"))
			}
		}()
	}
	close(start)
	r.mu.Unlock()
	finished := make(chan struct{})
	go func() {
		wg.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("concurrent Stop and Write must not deadlock")
	}
	close(failures)
	for err := range failures {
		t.Errorf("every Stop must wait for file close: %v", err)
	}
	if queued := len(r.writeCh); queued != 0 {
		t.Fatalf("concurrent Stop and Write left queued bytes: queued=%d", queued)
	}
	select {
	case <-r.done:
	default:
		t.Fatal("Stop must wait for the writer to finish")
	}
	data, err := os.ReadFile(filepath.Join(tmpDir, "COM1"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(data, before) {
		t.Fatalf("Stop lost preexisting queued bytes: data=%q", data)
	}
	remaining := bytes.ReplaceAll(data[len(before):], []byte("concurrent\n"), nil)
	if len(remaining) != 0 {
		t.Fatalf("concurrent writes must remain whole: trailing=%q", remaining)
	}
}

func TestFileRecorder_NonBlockingWrite(t *testing.T) {
	tmpDir := filepath.Join(os.TempDir(), "recorder_test_nonblock")
	defer os.RemoveAll(tmpDir)

	r, err := NewFileRecorder("COM5", tmpDir, 1, 1, discardLogger())
	if err != nil {
		t.Fatalf("NewFileRecorder failed: %v", err)
	}
	defer r.Stop()

	// 快速写入大量数据，超出 channel buffer (256)
	// 文件 I/O 慢于 channel send，buffer 必然溢出
	data := []byte("x")
	for i := 0; i < 500; i++ {
		r.Write(data)
	}

	// 不应死锁，不应 panic
	r.Stop()
}

func TestFileRecorder_Trim(t *testing.T) {
	tmpDir := filepath.Join(os.TempDir(), "recorder_test_trim")
	defer os.RemoveAll(tmpDir)

	r, err := NewFileRecorder("COM6", tmpDir, 0, 0, discardLogger())
	if err != nil {
		t.Fatalf("NewFileRecorder failed: %v", err)
	}
	// 手动设置小值以加速测试
	r.maxSize = 1024 // 1KB
	r.trimSize = 512 // 512B

	// 写入 1KB+ 数据 (序号 0-10, 每个 100 字节)
	chunk := bytes.Repeat([]byte("0123456789"), 10) // 100 bytes
	for i := 0; i < 11; i++ {
		r.Write(chunk)
	}
	r.Stop()

	data, err := os.ReadFile(filepath.Join(tmpDir, "COM6"))
	if err != nil {
		t.Fatalf("read file failed: %v", err)
	}

	// 总共写入 11*100=1100 字节
	// 写满 1024 字节后 trim 掉最旧 512 字节，剩余在 588 左右
	if len(data) > 1024 {
		t.Errorf("expected file size <= 1024, got %d", len(data))
	}
	if len(data) < 400 {
		t.Errorf("expected file size >= 400, got %d (trim too aggressive?)", len(data))
	}
}
