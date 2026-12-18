package relaycomm

import (
	"log"
	"sync"
	"sync/atomic"
	"time"

	"root-firmware/pkg/globals"
	"root-firmware/pkg/record"
)

type stream struct {
	clientID   string
	ch         chan []byte
	msgType    string
	stopCh     chan struct{}
	startedAt  time.Time
	lastActive time.Time
	wg         sync.WaitGroup
}

type streamManager struct {
	mu          sync.Mutex
	videoWriter *videoStreamWriter
	video       map[string]*stream
	audio       map[string]*stream
}

var streams = &streamManager{
	video: make(map[string]*stream),
	audio: make(map[string]*stream),
}

var activeVideoStreamCount atomic.Int32
var activeAudioStreamCount atomic.Int32

func init() {
	go func() {
		for range time.Tick(2 * time.Second) {
			streams.mu.Lock()
			for id, s := range streams.video {
				if time.Since(s.lastActive) > 10*time.Second {
					log.Printf("RelayComm: Stopping streams for device %s due to inactivity", id)
					streams.stopVideoLocked(id, "", false)
					streams.stopAudioLocked(id, "", false)
				}
			}
			streams.mu.Unlock()
		}
	}()
}

type videoStreamWriter struct {
	*streamManager
	initSegment []byte
}

func (w *videoStreamWriter) Write(segment []byte) (int, error) {
	out := make([]byte, len(segment))
	copy(out, segment)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.videoWriter != w {
		return len(segment), nil // This writer's subscription ended
	}
	if w.initSegment == nil {
		w.initSegment = out // The init segment is cached to provide it to late-joiners (essential for playback)
	}

	// Send the fMP4 segment to all viewers
	for _, s := range w.video {
		select {
		case s.ch <- out:
		default:
			log.Println("RelayComm: Dropped video chunk, viewer channel full")
		}
	}
	return len(segment), nil
}

// stopStream signals a stream's send loop to exit and waits for it to finish
func stopStream(s *stream) {
	close(s.stopCh)
	s.wg.Wait()
}

func (sm *streamManager) stopVideoLocked(deviceID, errorMsg string, restart bool) {
	s, ok := sm.video[deviceID]
	if !ok {
		return
	}
	delete(sm.video, deviceID)
	activeVideoStreamCount.Add(-1)
	stopStream(s)
	if errorMsg != "" {
		pushStreamError(s.clientID, s.msgType, errorMsg, restart)
	}
	// Last viewer left, release the shared video subscription
	if activeVideoStreamCount.Load() == 0 {
		log.Printf("RelayComm: Last viewer left, releasing video subscription")
		record.Get().UnsubscribeVideo()
		sm.videoWriter = nil
	}
}

func (sm *streamManager) stopAudioLocked(deviceID, errorMsg string, restart bool) {
	s, ok := sm.audio[deviceID]
	if !ok {
		return
	}
	delete(sm.audio, deviceID)
	activeAudioStreamCount.Add(-1)
	stopStream(s)
	record.Get().UnsubscribeAudio(s.ch)
	if errorMsg != "" {
		pushStreamError(s.clientID, MsgStreamAudioChunk, errorMsg, restart)
	}
}

// evictOldest kicks the longest-connected device to make room for a new viewer (Must be called with sm.mu held)
func (sm *streamManager) evictOldest() {
	var oldestID string
	var oldest time.Time
	for id, s := range sm.video {
		if oldestID == "" || s.startedAt.Before(oldest) {
			oldestID = id
			oldest = s.startedAt
		}
	}
	if oldestID == "" {
		return
	}
	sm.stopVideoLocked(oldestID, "Stream viewer limit reached", false)
	sm.stopAudioLocked(oldestID, "Stream viewer limit reached", false)
}

// pushChunk sends one chunk of a video or audio stream to its viewer
func pushChunk(s *stream, payload map[string]any) error {
	payload["success"] = true
	payload["slowConnection"] = Get().dynamicStreamQuality.isConnInsufficientForFullQuality() && activeFileTransferCount.Load() == 0 // Stream is throttled + no file transfers running
	err := Get().server.Push(s.clientID, s.msgType, payload, Get().enqueueLowPrio)
	if err != nil {
		log.Printf("RelayComm: Dropped %s chunk message for %s: %v", s.msgType, s.clientID, err)
	}
	return err
}

func videoSendLoop(s *stream) {
	defer s.wg.Done()
	isInit := true
	for {
		select {
		case <-s.stopCh:
			return
		case segment := <-s.ch:
			err := pushChunk(s, map[string]any{"chunk": segment, "isInit": isInit})
			if err == nil {
				isInit = false
				continue
			}
			// Init segment is essential for playback -> end stream if it fails to send
			if isInit {
				log.Printf("RelayComm: Failed to send init segment, stopping stream for %s", s.clientID)
				go func() {
					streams.mu.Lock()
					defer streams.mu.Unlock()
					// Still this client's current stream (race condition)
					if streams.video[s.clientID] == s {
						streams.stopVideoLocked(s.clientID, "WebSocket overwhelmed", false)
						streams.stopAudioLocked(s.clientID, "WebSocket overwhelmed", false)
					}
				}()
				return
			}
		}
	}
}

func audioSendLoop(s *stream) {
	defer s.wg.Done()
	for {
		select {
		case <-s.stopCh:
			return
		case pcm, ok := <-s.ch:
			if !ok {
				return
			}
			reducedPCM, sampleRate, noBudgetForAudio := reduceAudioChunkSize(pcm)
			if noBudgetForAudio {
				continue
			}
			pushChunk(s, map[string]any{"chunk": reducedPCM, "sampleRate": sampleRate})
		}
	}
}

func pushStreamError(clientID, msgType, errorMsg string, restart bool) {
	_ = Get().server.Push(clientID, msgType, map[string]any{
		"success": false,
		"error":   errorMsg,
		"restart": restart,
	}, Get().enqueueLowPrio)
}

func StartStreamForClient(clientID string) {
	streams.mu.Lock()
	defer streams.mu.Unlock()
	if streams.startVideoLocked(clientID) && record.IsMicEnabled() {
		streams.startAudioLocked(clientID) // Only start audio if video was started (to prevent orphaned audio streams)
	}
}

func (sm *streamManager) startVideoLocked(clientID string) bool {
	sm.stopVideoLocked(clientID, "", false) // Stop any existing stream for this client if active
	if activeVideoStreamCount.Load() >= globals.MaxConcurrentStreams {
		sm.evictOldest()
	}

	// First viewer starts the video subscription
	if sm.videoWriter == nil {
		w := &videoStreamWriter{streamManager: sm}
		if err := record.Get().SubscribeVideo(w, new(videoStreamSendBudget).calcRetainedVideoFrames); err != nil {
			log.Printf("RelayComm: Failed to start video stream: %v", err)
			return false
		}
		sm.videoWriter = w
	}

	now := time.Now()
	s := &stream{clientID: clientID, ch: make(chan []byte, 3), msgType: MsgStreamVideoChunk, stopCh: make(chan struct{}), startedAt: now, lastActive: now}
	if sm.videoWriter.initSegment != nil {
		s.ch <- sm.videoWriter.initSegment
	}
	s.wg.Add(1)
	sm.video[clientID] = s
	activeVideoStreamCount.Add(1)
	go videoSendLoop(s)
	log.Printf("RelayComm: Started video stream for device %s (viewers: %d)", clientID, activeVideoStreamCount.Load())
	return true
}

func (sm *streamManager) startAudioLocked(clientID string) {
	sm.stopAudioLocked(clientID, "", false)

	ch, err := record.Get().SubscribeAudio()
	if err != nil {
		log.Printf("RelayComm: Failed to start audio stream for %s: %v", clientID, err)
		return
	}

	now := time.Now()
	s := &stream{clientID: clientID, ch: ch, msgType: MsgStreamAudioChunk, stopCh: make(chan struct{}), startedAt: now, lastActive: now}
	s.wg.Add(1)
	sm.audio[clientID] = s
	activeAudioStreamCount.Add(1)
	go audioSendLoop(s)
	log.Printf("RelayComm: Started audio stream for device %s", clientID)
}

// SyncAudioStreams starts or stops audio for all active video viewers based on current mic state
func SyncAudioStreams() {
	streams.mu.Lock()
	defer streams.mu.Unlock()

	if record.IsMicEnabled() {
		for clientID := range streams.video {
			if _, hasAudio := streams.audio[clientID]; hasAudio {
				continue
			}
			streams.startAudioLocked(clientID)
		}
	} else {
		for clientID := range streams.audio {
			streams.stopAudioLocked(clientID, "", false)
		}
	}
}

func UpdateStreamActivity(clientID string) {
	streams.mu.Lock()
	defer streams.mu.Unlock()
	now := time.Now()
	if s, ok := streams.video[clientID]; ok {
		s.lastActive = now
	}
	if s, ok := streams.audio[clientID]; ok {
		s.lastActive = now
	}
}
