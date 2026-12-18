package record

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"log"
	"math"
	"os"
	"os/exec"
	"regexp"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/image/draw"

	"root-firmware/pkg/config"
	"root-firmware/pkg/events"
	"root-firmware/pkg/globals"
	"root-firmware/pkg/sfx"
	"root-firmware/pkg/updater"
)

const maxKeyframeBufferSize = 256 * 1024 // 256KB - must be big enough to contain full I-frame (SPS+PPS+IDR) for preview extraction
const i2sMicCard = "adau7002"            // ALSA card name of the I2S microphone (adau7002-simple overlay)

type Recorder struct {
	mu             sync.RWMutex
	videoCmd       *exec.Cmd
	videoBroadcast *broadcast
	videoSubCh     chan []byte
	lux            atomic.Uint64
	audioCmd       *exec.Cmd
	audioBroadcast *broadcast
	recording      bool
	recordPath     string
	recordStart    time.Time
	recordLookback bool
	recordMic      bool // Mic state snapshotted at recording start
	decoder        *h264Decoder
	videoRing      *lookbackBuffer
	audioRing      *lookbackBuffer
	muxQueue       chan muxJob
	videoHeartbeat atomic.Bool
	OnMicChanged   func() // Called after microphone is enabled/disabled
}

type broadcast struct {
	consumers   []chan []byte
	mu          sync.RWMutex
	latestFrame []byte // video only
	frameMu     sync.RWMutex
}

func (b *broadcast) addConsumer(ch chan []byte) {
	b.mu.Lock()
	b.consumers = append(b.consumers, ch)
	b.mu.Unlock()
}

func (b *broadcast) removeConsumer(ch chan []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, c := range b.consumers {
		if c == ch {
			close(c)
			b.consumers = append(b.consumers[:i], b.consumers[i+1:]...)
			return
		}
	}
}

func (b *broadcast) write(data []byte) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	for _, ch := range b.consumers {
		dataCopy := make([]byte, len(data))
		copy(dataCopy, data)
		select {
		case ch <- dataCopy:
		default:
			log.Printf("Recorder: Dropped chunk, consumer channel full!")
		}
	}
}

func (b *broadcast) closeAll() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, ch := range b.consumers {
		close(ch)
	}
	b.consumers = nil
}

var instance *Recorder
var once sync.Once

func Init() error {
	var initErr error
	once.Do(func() {
		if err := initOpenH264(); err != nil {
			initErr = fmt.Errorf("failed to load OpenH264: %w", err)
			return
		}

		dec, err := newDecoder()
		if err != nil {
			initErr = fmt.Errorf("failed to create H.264 decoder: %w", err)
			return
		}

		instance = &Recorder{
			decoder:        dec,
			videoBroadcast: &broadcast{consumers: make([]chan []byte, 0)},
			audioBroadcast: &broadcast{consumers: make([]chan []byte, 0)},
			videoRing:      newLookbackBuffer(videoRingCapacity),
			audioRing:      newLookbackBuffer(audioRingCapacity),
			muxQueue:       make(chan muxJob, 10),
		}
		go instance.muxWorker()

		if err := instance.startLuxReader(); err != nil {
			initErr = fmt.Errorf("failed to start camera metadata reader: %w", err)
			return
		}
		if err := instance.startCamera(); err != nil {
			initErr = fmt.Errorf("failed to start camera: %w", err)
			return
		}
		go instance.videoWatchdog()

		if err := instance.startMicrophone(); err != nil {
			log.Printf("Recorder: Failed to start microphone: %v", err)
		}
	})
	return initErr
}

func Get() *Recorder {
	if instance == nil {
		panic("recorder not initialized - call Init() first")
	}
	return instance
}

func IsMicEnabled() bool {
	val, ok := config.Get().GetKey("microphoneEnabled")
	if !ok {
		return true
	}
	b, ok := val.(bool)
	return ok && b
}

func IsFlipEnabled() bool {
	val, ok := config.Get().GetKey("flipCamera")
	if !ok {
		return false
	}
	b, ok := val.(bool)
	return ok && b
}

// getMicDevice returns the card number and plughw device string for the first available microphone, or empty strings if none
func getMicDevice() (card string, device string, i2s bool) {
	output, err := exec.Command("arecord", "-l").CombinedOutput()
	if err != nil {
		log.Printf("Recorder: Error getting microphone (arecord failed): %v", err)
		return "", "", false
	}

	for _, match := range regexp.MustCompile(`card (\d+): (\S+).*device (\d+):`).FindAllSubmatch(output, -1) {
		card, device, i2s = string(match[1]), fmt.Sprintf("plughw:%s,%s", match[1], match[3]), string(match[2]) == i2sMicCard
		if !i2s {
			break // Prefer USB over I2S (I2S soundcard is always listed, but outputs silence if mic missing)
		}
	}
	return card, device, i2s
}

func (r *Recorder) startCamera() error {
	exec.Command("pkill", "-9", "rpicam-vid").Run()
	time.Sleep(200 * time.Millisecond)

	args := []string{
		"-t", "0", "-o", "-",
		"--codec", "h264", "-n", "--inline",
		"--framerate", fmt.Sprintf("%d", globals.CameraFramesPerSecond),
		"--width", fmt.Sprintf("%d", globals.CameraWidth),
		"--height", fmt.Sprintf("%d", globals.CameraHeight),
		"-b", fmt.Sprintf("%d", globals.CameraBitsPerSecond),
		"-g", fmt.Sprintf("%d", globals.CameraGOPSize),
		"--metadata", globals.CameraMetadataPath, "--metadata-format", "txt",
	}
	if IsFlipEnabled() {
		args = append(args, "--rotation", "180")
	}
	cmd := exec.Command("rpicam-vid", args...)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}

	if err := cmd.Start(); err != nil {
		return err
	}

	r.videoCmd = cmd
	go r.videoBroadcastLoop(stdout, cmd)
	log.Println("Recorder: Camera (video broadcast) started")
	return nil
}

// startLuxReader keeps the lux up to date from the camera metadata
func (r *Recorder) startLuxReader() error {
	syscall.Mkfifo(globals.CameraMetadataPath, 0600)
	fifo, err := os.OpenFile(globals.CameraMetadataPath, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	go func() {
		for scanner := bufio.NewScanner(fifo); scanner.Scan(); {
			var lux float64
			if n, _ := fmt.Sscanf(scanner.Text(), "Lux=%f", &lux); n == 1 {
				r.lux.Store(math.Float64bits(lux))
			}
		}
	}()
	return nil
}

// Lux returns the camera's light level estimate (independent of exposure)
func (r *Recorder) Lux() float64 {
	return math.Float64frombits(r.lux.Load())
}

// restartCamera stops rpicam-vid and starts it again (needed for rpicam-vid argument changes)
func (r *Recorder) restartCamera() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.videoCmd != nil && r.videoCmd.Process != nil {
		r.videoCmd.Process.Kill()
		r.videoCmd.Wait()
	}

	// Drop the stale frame so previews and ML skip (ErrNoFrame)
	r.videoBroadcast.frameMu.Lock()
	r.videoBroadcast.latestFrame = nil
	r.videoBroadcast.frameMu.Unlock()

	return r.startCamera()
}

func (r *Recorder) videoBroadcastLoop(stdout io.ReadCloser, cmd *exec.Cmd) {
	defer stdout.Close()

	buffer := make([]byte, 64*1024)
	keyframeBuffer := &bytes.Buffer{}
	capturingKeyframe := false

	for {
		n, err := stdout.Read(buffer)
		if n > 0 {
			data := buffer[:n]

			// Detect SPS NAL (type 7) to start keyframe capture
			gopStart := 0
			for i := 0; i < len(data)-4; i++ {
				// Check for NAL start code: 0x00 0x00 0x00 0x01
				if data[i] == 0 && data[i+1] == 0 && data[i+2] == 0 && data[i+3] == 1 && i+4 < len(data) {
					if data[i+4]&0x1F == 7 { // SPS - start of keyframe
						// Previous GOP is complete (including its final bytes before this SPS) — save for preview and lookback
						if capturingKeyframe {
							keyframeBuffer.Write(data[:i])
							gopData := append([]byte(nil), keyframeBuffer.Bytes()...)
							r.videoBroadcast.frameMu.Lock()
							r.videoBroadcast.latestFrame = gopData
							r.videoBroadcast.frameMu.Unlock()
							r.videoRing.push(gopData)
						}
						keyframeBuffer.Reset()
						capturingKeyframe = true
						gopStart = i
						break
					}
				}
			}

			if capturingKeyframe {
				keyframeBuffer.Write(data[gopStart:])
				// Safety: cap buffer size to prevent unbounded memory growth
				if keyframeBuffer.Len() > maxKeyframeBufferSize {
					r.videoBroadcast.frameMu.Lock()
					r.videoBroadcast.latestFrame = append([]byte(nil), keyframeBuffer.Bytes()...)
					r.videoBroadcast.frameMu.Unlock()
					capturingKeyframe = false
				}
			}

			r.videoBroadcast.write(data)
			r.videoHeartbeat.Store(true)
		}

		if err != nil {
			// Intentional restart (there's a newer running cmd, just return)
			r.mu.RLock()
			replaced := r.videoCmd != cmd
			r.mu.RUnlock()
			if replaced {
				return
			}

			log.Printf("Recorder: Video broadcast failed: %v", err)
			r.videoBroadcast.closeAll()
			sfx.Get().PlayCameraFailure()
			log.Fatal("Recorder: Camera failure, exiting for restart")
		}
	}
}

func (r *Recorder) videoWatchdog() {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for range ticker.C {
		if !r.videoHeartbeat.Swap(false) {
			// Updates are i/o intensive and can impact the camera stream
			if updater.Get().IsUpdating() {
				log.Println("Recorder: No video data received in last 10s (ignored - updating)")
				continue
			}
			log.Println("Recorder: No video data received in last 10s")
			r.videoBroadcast.closeAll()
			sfx.Get().PlayCameraFailure()
			log.Fatal("Recorder: Camera failure (no data), exiting for restart")
		}
	}
}

func (r *Recorder) startMicrophone() error {
	micCard, micDevice, i2s := getMicDevice()
	if micDevice == "" {
		return fmt.Errorf("no microphone available")
	}

	var format string
	var channels int
	if i2s {
		// I2S mic, 32 bit stereo capture
		format, channels = "S32_LE", 2
	} else {
		// USB mic, 16 bit mono capture
		format, channels = "S16_LE", globals.AudioChannels
		// Max out the mic capture volume
		if output, err := exec.Command("amixer", "-c", micCard, "sset", "Mic", "100%").CombinedOutput(); err != nil {
			log.Printf("Recorder: Failed to set mic volume: %v (%s)", err, bytes.TrimSpace(output))
		}
	}

	cmd := exec.Command("arecord",
		"-D", micDevice,
		"-f", format,
		"-r", fmt.Sprintf("%d", globals.AudioSampleRate),
		"-c", fmt.Sprintf("%d", channels),
		"-t", "raw",
	)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}

	if err := cmd.Start(); err != nil {
		return err
	}

	r.audioCmd = cmd
	go r.audioBroadcastLoop(stdout, i2s)
	log.Printf("Recorder: Microphone (audio broadcast) started on %s (I2S: %t)", micDevice, i2s)
	return nil
}

func (r *Recorder) audioBroadcastLoop(stdout io.ReadCloser, i2s bool) {
	defer stdout.Close()

	chunkBuffer := make([]byte, 0, globals.AudioChunkSize)
	readBuffer := make([]byte, 4096)
	suppressor := newNoiseSuppressor()

	for {
		n, err := io.ReadFull(stdout, readBuffer) // Full read (instead of io.Read) is needed to keep the I2S frames aligned
		if err == nil {
			data := readBuffer[:n]
			if i2s {
				data = s32StereoToS16MonoWithGain(data, 4) // Convert stereo data output by I2S to mono (4 gain bits = 16x volume)
			}
			suppressor.applyToS16Mono(data)
			chunkBuffer = append(chunkBuffer, data...)
			if len(chunkBuffer) >= globals.AudioChunkSize {
				r.audioRing.push(chunkBuffer)
				r.audioBroadcast.write(chunkBuffer)
				chunkBuffer = chunkBuffer[:0]
			}
		} else {
			if err != io.EOF && err != io.ErrUnexpectedEOF {
				log.Printf("Recorder: Audio broadcast error: %v", err)
			}
			r.audioBroadcast.closeAll()
			return
		}
	}
}

func (r *Recorder) SubscribeVideo(w io.Writer, calcRetainedFrames CalcRetainedFramesFunc) error {
	r.mu.Lock()
	if r.videoSubCh != nil {
		r.mu.Unlock()
		return fmt.Errorf("video subscription already active") // Only allow one at a time since muxing is expensive
	}
	videoCh := make(chan []byte, 50) // Buffer up to 50 chunks (~8s)
	r.videoSubCh = videoCh
	r.videoBroadcast.addConsumer(videoCh)
	r.mu.Unlock()

	go func() {
		// Seed init segment (ftyp+moov) from latest keyframe, chunks queue in videoCh until muxing starts
		muxer := newFMP4Muxer(w, calcRetainedFrames)
		r.videoBroadcast.frameMu.RLock()
		keyframe := r.videoBroadcast.latestFrame
		r.videoBroadcast.frameMu.RUnlock()
		if len(keyframe) > 0 {
			muxer.SeedKeyframe(keyframe)
		}
		for data := range videoCh {
			muxer.Write(data)
		}
	}()

	log.Println("Recorder: Video consumer subscribed")
	return nil
}

func (r *Recorder) UnsubscribeVideo() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.videoSubCh != nil {
		r.videoBroadcast.removeConsumer(r.videoSubCh)
		for len(r.videoSubCh) > 0 {
			<-r.videoSubCh // Discard not-yet-muxed chunks
		}
	}
	r.videoSubCh = nil

	log.Println("Recorder: Video consumer unsubscribed")
	return nil
}

// StartRecording marks the start of a recording
// The ring buffer continuously captures GOPs – on StopRecording, the buffered
// data is muxed to MP4 to ensure a gapless recording
func (r *Recorder) StartRecording(outputPath string, withLookback bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.recording = true
	r.recordPath = outputPath
	r.recordStart = time.Now()
	r.recordLookback = withLookback
	r.recordMic = IsMicEnabled()
	log.Printf("Recorder: Started recording to %s", outputPath)
}

// StopRecording flushes the ring buffer and enqueues an MP4 mux job
func (r *Recorder) StopRecording(eventID string, eventType string, preview []byte, videoDetection *events.VideoDetectionResult, audioDetection *events.AudioDetectionResult) (time.Duration, error) {
	r.mu.Lock()
	if !r.recording {
		r.mu.Unlock()
		return 0, nil
	}
	r.recording = false

	// Calculate how far back to flush: recording duration + lookback
	age := time.Since(r.recordStart)
	if r.recordLookback {
		age += globals.LookbackDuration
	}

	videoEntries := r.videoRing.flush(age)

	// Only include audio if mic was enabled when recording started
	var audioEntries []lookbackEntry
	if r.recordMic {
		audioEntries = r.audioRing.flush(age)
	}

	outputPath := r.recordPath
	r.mu.Unlock()

	if len(videoEntries) == 0 {
		log.Printf("Recorder: No video data to save")
		return 0, fmt.Errorf("no video data")
	}

	gopInterval := time.Second * time.Duration(globals.CameraGOPSize) / time.Duration(globals.CameraFramesPerSecond)
	duration := gopInterval * time.Duration(len(videoEntries))
	durationSec := math.Round(duration.Seconds()*100) / 100
	log.Printf("Recorder: Enqueuing mux job (%.2fs) to %s", durationSec, outputPath)

	job := muxJob{
		videoEntries:   videoEntries,
		audioEntries:   audioEntries,
		outputPath:     outputPath,
		duration:       durationSec,
		eventID:        eventID,
		eventType:      eventType,
		preview:        preview,
		videoDetection: videoDetection,
		audioDetection: audioDetection,
	}

	select {
	case r.muxQueue <- job:
	default:
		log.Printf("Recorder: Mux queue full, dropping recording %s", outputPath)
		return 0, fmt.Errorf("mux queue full")
	}

	return duration, nil
}

func (r *Recorder) IsRecording() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.recording
}

var ErrNoFrame = errors.New("no frame available yet") // Expected briefly after boot

func (r *Recorder) CapturePreview(x int, y int) (image.Image, error) {
	r.videoBroadcast.frameMu.RLock()
	frame := r.videoBroadcast.latestFrame
	r.videoBroadcast.frameMu.RUnlock()

	if len(frame) == 0 {
		return nil, ErrNoFrame
	}

	return r.decoder.decodeAndScale(frame, x, y, draw.BiLinear)
}

// PreviewToJPEG encodes an image to JPEG
func PreviewToJPEG(img image.Image) ([]byte, error) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 65}); err != nil {
		return nil, fmt.Errorf("failed to encode JPEG: %w", err)
	}
	return buf.Bytes(), nil
}

func (r *Recorder) CaptureViewfinderFrame() ([]byte, error) {
	r.videoBroadcast.frameMu.RLock()
	frame := r.videoBroadcast.latestFrame
	r.videoBroadcast.frameMu.RUnlock()

	if len(frame) == 0 {
		return nil, ErrNoFrame
	}

	scaled, err := r.decoder.decodeAndScale(frame, globals.ViewfinderWidth, globals.ViewfinderHeight, draw.NearestNeighbor)
	if err != nil {
		return nil, fmt.Errorf("failed to decode viewfinder frame: %w", err)
	}
	return scaled.Y, nil
}

func (r *Recorder) SetCameraFlip(flip bool) error {
	if IsFlipEnabled() == flip {
		return nil
	}
	if err := config.Get().SetKey("flipCamera", flip); err != nil {
		return err
	}
	return r.restartCamera()
}

func (r *Recorder) SetMicrophoneEnabled(enabled bool) error {
	if err := config.Get().SetKey("microphoneEnabled", enabled); err != nil {
		return err
	}

	// Notify — callback syncs audio streams for active viewers
	if r.OnMicChanged != nil {
		r.OnMicChanged()
	}

	return nil
}

func (r *Recorder) HasMicrophone() bool {
	return r.audioCmd != nil
}

func (r *Recorder) SubscribeAudio() (chan []byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.HasMicrophone() {
		return nil, fmt.Errorf("microphone not available")
	}

	ch := make(chan []byte, 20) // Buffer up to 20 chunks (~10s)
	r.audioBroadcast.addConsumer(ch)

	log.Println("Recorder: Audio consumer subscribed")
	return ch, nil
}

func (r *Recorder) UnsubscribeAudio(ch chan []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.audioBroadcast.removeConsumer(ch)

	log.Println("Recorder: Audio consumer unsubscribed")
}
