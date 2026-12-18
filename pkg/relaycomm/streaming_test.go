package relaycomm

import (
	"testing"
	"time"
)

func newTestStream() *stream {
	s := &stream{
		ch:     make(chan []byte, 3),
		stopCh: make(chan struct{}),
	}
	s.wg.Go(func() { <-s.stopCh })
	return s
}

func newTestManager() *streamManager {
	instance = &RelayComm{} // Full quality, segments pass through unreduced
	sm := &streamManager{
		video: make(map[string]*stream),
		audio: make(map[string]*stream),
	}
	sm.videoWriter = &videoStreamWriter{streamManager: sm}
	return sm
}

func TestVideoStreamWriterReachesViewers(t *testing.T) {
	sm := newTestManager()
	s1 := newTestStream()
	s2 := newTestStream()
	defer func() { close(s1.stopCh); close(s2.stopCh) }()

	sm.video["a"] = s1
	sm.video["b"] = s2
	sm.videoWriter.Write([]byte("segment1"))

	if got := string(<-s1.ch); got != "segment1" {
		t.Errorf("viewer a: got %q, want segment1", got)
	}
	if got := string(<-s2.ch); got != "segment1" {
		t.Errorf("viewer b: got %q, want segment1", got)
	}
}

func TestVideoStreamWriterCachesInitSegment(t *testing.T) {
	sm := newTestManager()
	sm.videoWriter.Write([]byte("init"))
	sm.videoWriter.Write([]byte("fragment"))

	if string(sm.videoWriter.initSegment) != "init" {
		t.Errorf("init segment = %q, want 'init'", sm.videoWriter.initSegment)
	}
}

func TestVideoStreamWriterDropsWhenChannelFull(t *testing.T) {
	sm := newTestManager()
	s := newTestStream()
	defer close(s.stopCh)

	sm.video["a"] = s
	sm.videoWriter.Write([]byte("1"))
	sm.videoWriter.Write([]byte("2"))
	sm.videoWriter.Write([]byte("3"))

	// 4th write must not block (channel buffer is 3)
	done := make(chan struct{})
	go func() { sm.videoWriter.Write([]byte("4")); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Write blocked on full channel")
	}
}

func TestVideoStreamWriterIgnoresEndedSubscription(t *testing.T) {
	sm := newTestManager()
	s := newTestStream()
	defer close(s.stopCh)
	sm.video["a"] = s

	endedWriter := sm.videoWriter
	endedWriter.Write([]byte("init-v1"))
	<-s.ch
	sm.videoWriter = &videoStreamWriter{streamManager: sm}

	endedWriter.Write([]byte("stale fragment"))
	sm.videoWriter.Write([]byte("init-v2"))
	if got := string(<-s.ch); got != "init-v2" {
		t.Errorf("viewer got %q, want init-v2", got)
	}
}

func TestVideoStreamWriterCopiesData(t *testing.T) {
	sm := newTestManager()
	s := newTestStream()
	defer close(s.stopCh)

	sm.video["a"] = s
	data := []byte("hello")
	sm.videoWriter.Write(data)
	data[0] = 'X'

	if got := string(<-s.ch); got != "hello" {
		t.Errorf("got %q after mutation, want 'hello'", got)
	}
}
