package ml

import (
	"fmt"
	"image"
	"log"
	"path/filepath"
	"sync"
	"time"

	"github.com/gofrs/uuid"

	"root-firmware/pkg/config"
	"root-firmware/pkg/events"
	"root-firmware/pkg/globals"
	"root-firmware/pkg/nightvision"
	"root-firmware/pkg/notifications"
	"root-firmware/pkg/record"
	"root-firmware/pkg/sfx"
)

const (
	checkInterval    = 2 * time.Second // Check for motion/events
	cooldownDuration = 6 * time.Second // Wait after recording stops
)

var (
	videoModelPath = filepath.Join(globals.AssetsPath, "models", "nanodet-plus-m_416.onnx")
	audioModelPath = filepath.Join(globals.AssetsPath, "models", "alert_detector.onnx")
)

type ML struct {
	stopChan                chan struct{}
	objectDetector          *videoDetector
	motionDetector          *motionDetector
	alertDetector           *audioDetector
	recordingPath           string
	recordingID             string
	recordingEvent          string
	recordingStart          time.Time
	recordingPreview        []byte
	recordingVideoDetection *events.VideoDetectionResult
	recordingAudioDetection *events.AudioDetectionResult
	recordingSplitAfter     time.Duration // Wall-clock time until split
	lastRecordedAt          time.Time
	motionResetPending      bool
	mu                      sync.Mutex
}

var instance *ML
var once sync.Once

func Init() error {
	var err error
	once.Do(func() {
		objDet, loadErr := newVideoDetector(videoModelPath)
		if loadErr != nil {
			err = fmt.Errorf("failed to load ML model: %w", loadErr)
			return
		}
		instance = &ML{
			objectDetector: objDet,
			motionDetector: newMotionDetector(),
			alertDetector:  newAudioDetector(audioModelPath),
			stopChan:       make(chan struct{}),
		}
		go instance.loop()
	})
	return err
}

func Get() *ML {
	if instance == nil {
		panic("ml not initialized - call Init() first")
	}
	return instance
}

func (m *ML) loop() {
	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()

	for {
		select {
		case <-m.stopChan:
			return
		case <-ticker.C:
			m.check()
		}
	}
}

func (m *ML) stopRecordingIfActive(reason string) {
	if m.recordingPath != "" {
		log.Printf("ML: Stopping recording - %s", reason)
		if err := m.stopRecording(true); err != nil {
			log.Printf("ML: Failed to stop recording: %v", err)
		}
	}
}

func (m *ML) check() {
	// Night vision switches result in a brightness change that would falsely count as motion
	brightnessSettling := nightvision.Get().IsBrightnessSettling()
	if brightnessSettling {
		m.motionResetPending = true
	}

	// Check cooldown
	m.mu.Lock()
	if time.Since(m.lastRecordedAt) < cooldownDuration {
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()

	// Don't record events until the relay has connected at least once
	if !hasInitialRelayConnect() {
		return
	}

	// If event detection is disabled, stop any active recording and return
	if !events.IsEventDetectionEnabled() {
		m.mu.Lock()
		m.stopRecordingIfActive("event detection disabled")
		m.mu.Unlock()
		return
	}

	// Capture frame
	frame, err := record.Get().CapturePreview(640, 360)
	if err != nil {
		log.Printf("ML: Failed to capture frame: %v", err)
		return
	}

	// Check for audio alert
	audioDetectionResult := m.alertDetector.detect()

	// Motion gate followed by object detection
	var eventType string
	var videoDetectionResult *events.VideoDetectionResult

	// Motion detection is paused while the brightness settles from a night vision switch
	if m.motionResetPending {
		m.mu.Lock()
		if m.recordingPath != "" {
			// Keep recordings running (by copying the event data, as if the identical event was still detected)
			eventType = m.recordingEvent
			videoDetectionResult = m.recordingVideoDetection
			audioDetectionResult = m.recordingAudioDetection
		}
		m.mu.Unlock()

		// Reset motion detector background after settling
		if !brightnessSettling {
			m.motionDetector.reset(frame)
			m.motionResetPending = false
		}
	} else if m.motionDetector.detectMotion(frame) {
		det, detErr := m.objectDetector.detect(frame)
		if detErr != nil {
			// Log error, continue without event in case motion event is enabled
			log.Printf("ML: Object detection failed: %v", detErr)
		} else {
			eventType = det.EventType
			videoDetectionResult = det.Result

			// Only set this event type if it's enabled
			if eventType != "" && !events.IsEventTypeEnabled(eventType) {
				eventType = ""
			}
		}

		// Fall back to generic motion when nothing was classified & motion event is enabled
		if eventType == "" && events.IsEventTypeEnabled(events.TypeMotion) {
			eventType = events.TypeMotion
		}
	}

	// Audio alert triggers independently of visual detection
	// Video events take precedence over audio events
	if eventType == "" && audioDetectionResult != nil && events.IsEventTypeEnabled(events.TypeAlert) {
		eventType = events.TypeAlert
	}

	// If there's no detected event, stop any active recording
	if eventType == "" {
		m.mu.Lock()
		m.stopRecordingIfActive("no event detected")
		m.mu.Unlock()
		return
	}

	log.Printf("ML: Detected %s event", eventType)
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.recordingPath == "" {
		// Start fresh recording if none running
		log.Printf("ML: Starting recording for %s event", eventType)
		if err := m.startRecording(eventType, frame, videoDetectionResult, audioDetectionResult, true); err != nil {
			log.Printf("ML: Failed to start recording: %v", err)
			return
		}
		if val, ok := config.Get().GetKey("playRecordingSound"); ok {
			if b, ok := val.(bool); ok && b {
				sfx.Get().PlayRecording()
			}
		}
		if !events.IsEventTypeMuted(eventType) {
			notifications.Get().SendEventToAll(eventType, m.recordingID, m.recordingPreview)
		}
	} else if time.Since(m.recordingStart) >= m.recordingSplitAfter {
		// Split recording if duration limit reached
		log.Printf("ML: Splitting recording (%.2fs elapsed)", time.Since(m.recordingStart).Seconds())
		if err := m.stopRecording(false); err != nil {
			log.Printf("ML: Failed to stop recording for split: %v", err)
		}
		if err := m.startRecording(eventType, frame, videoDetectionResult, audioDetectionResult, false); err != nil {
			log.Printf("ML: Failed to start split recording: %v", err)
		}
	}
}

func (m *ML) startRecording(eventType string, preview image.Image, videoDetection *events.VideoDetectionResult, audioDetection *events.AudioDetectionResult, withLookback bool) error {
	tempPath := filepath.Join(globals.RecordingsDir, fmt.Sprintf("temp-%d.mp4", time.Now().Unix()))

	id, err := uuid.NewV4()
	if err != nil {
		return fmt.Errorf("failed to generate event ID: %w", err)
	}

	previewJPEG, err := record.PreviewToJPEG(preview)
	if err != nil {
		return fmt.Errorf("failed to encode preview: %w", err)
	}

	record.Get().StartRecording(tempPath, withLookback)

	m.recordingPath = tempPath
	m.recordingID = id.String()
	m.recordingEvent = eventType
	m.recordingStart = time.Now()
	m.recordingPreview = previewJPEG
	m.recordingVideoDetection = videoDetection
	m.recordingAudioDetection = audioDetection

	// When lookback is included, the flush adds LookbackDuration of pre-event
	// footage, so we split earlier to compensate & ensure the recording length doesn't exceed MaxRecordDuration
	m.recordingSplitAfter = globals.MaxRecordDuration
	if withLookback {
		m.recordingSplitAfter -= globals.LookbackDuration
	}

	return nil
}

func (m *ML) stopRecording(applyCooldown bool) error {
	_, err := record.Get().StopRecording(m.recordingID, m.recordingEvent, m.recordingPreview, m.recordingVideoDetection, m.recordingAudioDetection)

	m.recordingPath = ""
	m.recordingPreview = nil
	m.recordingVideoDetection = nil
	m.recordingAudioDetection = nil
	if applyCooldown {
		m.lastRecordedAt = time.Now()
	}

	return err
}
