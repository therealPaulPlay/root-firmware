package relaycomm

import (
	"bytes"
	"encoding/binary"
	"log"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"root-firmware/pkg/globals"
)

// bps = bits per second
const (
	fullQualityVideoBps              = globals.CameraBitsPerSecond
	fullQualityAudioBps              = globals.AudioBitsPerSecond
	fullQualityStreamBps             = fullQualityVideoBps + fullQualityAudioBps
	audioFractionOfBandwidth         = float64(fullQualityAudioBps) / fullQualityStreamBps
	minStreamAudioSampleRate         = globals.AudioSampleRate / 3
	bpsDoublingTimeAfterCongestion   = 4 * time.Second
	bandwidthFractionCongestedStream = 0.85
)

type dynamicStreamQuality struct {
	mu                 sync.Mutex
	isCongested        bool
	congestedStreamBps float64 // The bps the stream gets cut to
	lastCongestedAt    time.Time

	backlogStartedAt       time.Time // Zero while lowPrioSendChan flows well
	bytesSentDuringBacklog int

	bytesAvailableForVideoStream float64 // Negative while the next GOP is skipped
}

// trackWebSocketWrite cuts the stream's bps when the low priority send queue hasn't emptied for a second
func (q *dynamicStreamQuality) trackWebSocketWrite(byteCount int, isLowPrioSendQueueEmpty bool, now time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if isLowPrioSendQueueEmpty {
		q.backlogStartedAt = time.Time{}
		return
	}
	if q.backlogStartedAt.IsZero() {
		q.backlogStartedAt, q.bytesSentDuringBacklog = now, 0
	}

	// Estimate the bitrate from what got through after a second of backlog
	if backlogDuration := now.Sub(q.backlogStartedAt); backlogDuration >= time.Second {
		deliveredBps := float64(q.bytesSentDuringBacklog*8) / backlogDuration.Seconds()
		q.isCongested, q.congestedStreamBps, q.lastCongestedAt = true, bandwidthFractionCongestedStream*deliveredBps, now
		q.backlogStartedAt, q.bytesSentDuringBacklog = now, 0
		log.Printf("RelayComm: Connection congested, upload is estimated at %.2f Mbit/s", deliveredBps/1e6)
	}
	q.bytesSentDuringBacklog += byteCount
}

// bpsPerStreamViewer returns each stream viewer's share of the estimated connection bandwidth
func (q *dynamicStreamQuality) bpsPerStreamViewer() float64 {
	const minBpsPerStreamViewer = minStreamAudioSampleRate * globals.AudioBitsPerSample // Lowest audio quality
	const maxEstimatedBps = globals.MaxConcurrentStreams * fullQualityStreamBps         // Every stream viewer at full quality
	streamViewerCount := float64(max(1, activeStreamViewerCount.Load()))
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.isCongested {
		return maxEstimatedBps / streamViewerCount
	}

	// Doubles every bpsDoublingTimeAfterCongestion
	estimatedBps := max(minBpsPerStreamViewer*streamViewerCount, q.congestedStreamBps) * math.Exp2(time.Since(q.lastCongestedAt).Seconds()/bpsDoublingTimeAfterCongestion.Seconds())
	if estimatedBps >= maxEstimatedBps {
		q.isCongested = false
		log.Println("RelayComm: Connection recovered")
	}
	return min(maxEstimatedBps, estimatedBps) / streamViewerCount
}

// isConnInsufficientForFullQuality reports whether the stream's video or audio gets reduced
func (q *dynamicStreamQuality) isConnInsufficientForFullQuality() bool {
	fullQualityBps := float64(fullQualityVideoBps)
	if activeAudioStreamCount.Load() > 0 {
		fullQualityBps += fullQualityAudioBps
	}
	return q.bpsPerStreamViewer() < fullQualityBps
}

// Stream quality adjustment -------------------------------------------------------------------

// availableVideoBpsPerStreamViewer returns what's left of each stream viewer's bandwidth after audio
func (q *dynamicStreamQuality) availableVideoBpsPerStreamViewer() float64 {
	bps := q.bpsPerStreamViewer()
	if activeAudioStreamCount.Load() == 0 {
		return bps
	}
	return bps - float64(maxAudioSampleRateWithinBandwidth(bps)*globals.AudioBitsPerSample)
}

// videoFramesWithinBandwidth returns how many leading frames of a GOP the connection allows + for how many frame durations they are shown
func (q *dynamicStreamQuality) videoFramesWithinBandwidth(frames []mp4.Sample) (keepCount, shownFrameCount int) {
	gopSeconds := float64(len(frames)) / globals.CameraFramesPerSecond
	gopBytes := q.availableVideoBpsPerStreamViewer() / 8 * gopSeconds
	q.mu.Lock()
	defer q.mu.Unlock()

	// Skip this GOP, its bytes were already spent on the previous keyframe
	if q.bytesAvailableForVideoStream < 0 {
		q.bytesAvailableForVideoStream += gopBytes
		return 0, 0
	}

	// Keep this keyframe, and subsequent frames while they fit
	availableBytes := min(q.bytesAvailableForVideoStream+gopBytes, 2*gopBytes)
	for keepCount < len(frames) && (keepCount == 0 || float64(frames[keepCount].Size) <= availableBytes) {
		availableBytes -= float64(frames[keepCount].Size)
		keepCount++
	}

	q.bytesAvailableForVideoStream = max(availableBytes, -gopBytes) // Spend at most the next GOP's bytes

	// Keyframe exceeds the available bytes
	if availableBytes < 0 {
		return keepCount, 2 * len(frames) // Stretch the keyframe over two GOPs, as the next one is skipped
	}
	return keepCount, len(frames)
}

// reduceVideoFragmentSize drops the GOP fragment or its trailing frames when they exceed the bandwidth
func reduceVideoFragmentSize(fragment []byte) []byte {
	q := &Get().dynamicStreamQuality
	if q.availableVideoBpsPerStreamViewer() >= fullQualityVideoBps {
		return fragment // Full quality, skips the expensive decode and encode
	}
	file, err := mp4.DecodeFile(bytes.NewReader(fragment))
	if err != nil {
		log.Printf("RelayComm: Failed to decode video fragment: %v", err)
		return fragment
	}
	frag := file.Segments[0].Fragments[0]
	trun := frag.Moof.Traf.Trun
	keepCount, shownFrameCount := q.videoFramesWithinBandwidth(trun.Samples)
	if keepCount == 0 {
		return nil // GOP skipped
	}
	if keepCount == len(trun.Samples) && shownFrameCount == keepCount {
		return fragment // All frames fit
	}
	trun.Samples = trun.Samples[:keepCount]
	trun.Samples[keepCount-1].Dur *= uint32(shownFrameCount - keepCount + 1)
	frag.Mdat.Data = frag.Mdat.Data[:trun.SizeOfData()]
	var reduced bytes.Buffer
	if err := frag.Encode(&reduced); err != nil {
		log.Printf("RelayComm: Failed to encode reduced video fragment: %v", err)
		return fragment
	}
	return reduced.Bytes()
}

// maxAudioSampleRateWithinBandwidth returns the highest audio sample rate a stream viewer's bandwidth allows
func maxAudioSampleRateWithinBandwidth(bpsPerStreamViewer float64) int {
	audioBps := bpsPerStreamViewer * audioFractionOfBandwidth
	for divisor := 1; ; divisor++ {
		sampleRate := globals.AudioSampleRate / divisor
		if sampleRate <= minStreamAudioSampleRate || float64(sampleRate*globals.AudioBitsPerSample) <= audioBps {
			return sampleRate
		}
	}
}

// reduceAudioChunkSize lowers the sample rate of an S16_LE mono PCM chunk to what the bandwidth allows
func reduceAudioChunkSize(pcm []byte) (reducedPCM []byte, sampleRate int) {
	sampleRate = maxAudioSampleRateWithinBandwidth(Get().dynamicStreamQuality.bpsPerStreamViewer())
	if sampleRate == globals.AudioSampleRate {
		return pcm, sampleRate // Full quality
	}
	samplesPerGroup := globals.AudioSampleRate / sampleRate

	// Average each group into one sample
	for group := range slices.Chunk(pcm, 2*samplesPerGroup) {
		var sum int
		for i := 0; i < len(group); i += 2 {
			sum += int(int16(binary.LittleEndian.Uint16(group[i:])))
		}
		reducedPCM = binary.LittleEndian.AppendUint16(reducedPCM, uint16(int16(sum/(len(group)/2))))
	}
	return reducedPCM, sampleRate
}
