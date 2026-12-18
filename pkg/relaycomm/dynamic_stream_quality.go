package relaycomm

import (
	"encoding/binary"
	"log"
	"math"
	"slices"
	"sync"
	"time"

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

	backlogStartedAt      time.Time // Zero while lowPrioSendChan flows well
	bitsSentDuringBacklog int
}

// WebSocket measurements ----------------------------------------------------------------------------

// trackWebSocketWrite cuts the stream's bps while the low priority send queue hasn't emptied for a second
func (q *dynamicStreamQuality) trackWebSocketWrite(byteCount int, isLowPrioSendQueueEmpty bool, now time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if isLowPrioSendQueueEmpty {
		q.backlogStartedAt = time.Time{}
		return
	}
	if q.backlogStartedAt.IsZero() {
		q.backlogStartedAt, q.bitsSentDuringBacklog = now, 0
	}

	// Keep the allowed bits per second below what gets through until the backlog is sent
	if backlogDuration := now.Sub(q.backlogStartedAt); backlogDuration >= time.Second {
		deliveredBps := float64(q.bitsSentDuringBacklog) / backlogDuration.Seconds()
		if !q.isCongested {
			log.Println("RelayComm: Reducing stream quality due to insufficient connection bandwidth")
		}
		q.isCongested, q.congestedStreamBps, q.lastCongestedAt = true, bandwidthFractionCongestedStream*deliveredBps, now
	}
	q.bitsSentDuringBacklog += 8 * byteCount
}

// resetBacklog clears the backlog on relay reconnect (since ws.go clears it)
func (q *dynamicStreamQuality) resetBacklog() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.backlogStartedAt = time.Time{}
}

// Bandwidth estimation ---------------------------------------------------------------------

// bpsPerStreamViewer returns each stream viewer's share of the estimated connection bandwidth
func (q *dynamicStreamQuality) bpsPerStreamViewer() float64 {
	const minBpsPerStreamViewer = minStreamAudioSampleRate * globals.AudioBitsPerSample // Lowest audio quality (before no audio)
	const maxEstimatedBps = globals.MaxConcurrentStreams * fullQualityStreamBps         // Every stream viewer at full quality
	streamViewerCount := float64(max(1, activeVideoStreamCount.Load()))
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.isCongested {
		return maxEstimatedBps / streamViewerCount
	}

	// Doubles every bpsDoublingTimeAfterCongestion
	estimatedBps := max(minBpsPerStreamViewer*streamViewerCount, q.congestedStreamBps) * math.Exp2(time.Since(q.lastCongestedAt).Seconds()/bpsDoublingTimeAfterCongestion.Seconds())
	if estimatedBps >= maxEstimatedBps {
		q.isCongested = false
		log.Println("RelayComm: Connection bandwidth recovered, full stream quality restored")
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

// availableVideoBpsPerStreamViewer returns what's left of each stream viewer's bandwidth after audio
func (q *dynamicStreamQuality) availableVideoBpsPerStreamViewer() float64 {
	bps := q.bpsPerStreamViewer()
	sampleRate, noBudgetForAudio := maxAudioSampleRateWithinBandwidth(bps)
	if activeAudioStreamCount.Load() == 0 || noBudgetForAudio {
		return bps
	}
	return bps - float64(sampleRate*globals.AudioBitsPerSample)
}

// Stream quality adjustments -------------------------------------------------------------------

// Video upload budget in frame intervals (1 interval = 1 / camera FPS)
type videoStreamSendBudget struct {
	availableFrameIntervals float64
}

// calcRetainedVideoFrames returns how many frames of a GOP fit the upload budget
func (b *videoStreamSendBudget) calcRetainedVideoFrames(frameSizes []int) (retainedFrameCount, playbackDurationInFrames int) {
	if b.availableFrameIntervals < 0 {
		b.availableFrameIntervals += globals.CameraGOPSize
		return 0, 0 // GOP skipped
	}
	availableVideoBps := Get().dynamicStreamQuality.availableVideoBpsPerStreamViewer()
	if availableVideoBps >= fullQualityVideoBps {
		return len(frameSizes), len(frameSizes) // Full quality
	}
	frameIntervalsPerByte := 8 * globals.CameraFramesPerSecond / availableVideoBps
	availableFrameIntervals := min(b.availableFrameIntervals, float64(len(frameSizes))) + float64(len(frameSizes)) // Saves up at most one GOP

	// Keep the keyframe, and subsequent frames while they fit
	for retainedFrameCount < len(frameSizes) && (retainedFrameCount == 0 || float64(frameSizes[retainedFrameCount])*frameIntervalsPerByte <= availableFrameIntervals) {
		availableFrameIntervals -= float64(frameSizes[retainedFrameCount]) * frameIntervalsPerByte
		retainedFrameCount++
	}
	b.availableFrameIntervals = availableFrameIntervals
	skippedGOPCount := int(math.Ceil(-min(availableFrameIntervals, 0) / globals.CameraGOPSize))
	return retainedFrameCount, len(frameSizes) + skippedGOPCount*globals.CameraGOPSize // Stretch the keyframe across skipped GOPs
}

// maxAudioSampleRateWithinBandwidth returns the highest audio sample rate a stream viewer's bandwidth allows, or noBudgetForAudio
func maxAudioSampleRateWithinBandwidth(bpsPerStreamViewer float64) (sampleRate int, noBudgetForAudio bool) {
	audioBps := bpsPerStreamViewer * audioFractionOfBandwidth
	for divisor := 1; ; divisor++ {
		sampleRate = globals.AudioSampleRate / divisor
		if sampleRate < minStreamAudioSampleRate {
			break
		}
		if float64(sampleRate*globals.AudioBitsPerSample) <= audioBps {
			return sampleRate, false
		}
	}
	return 0, true // Skip audio entirely if bandwidth is too little to carry it so video gets precedence
}

// reduceAudioChunkSize lowers the sample rate of an S16_LE mono PCM chunk to what the bandwidth allows
func reduceAudioChunkSize(pcm []byte) (reducedPCM []byte, sampleRate int, noBudgetForAudio bool) {
	sampleRate, noBudgetForAudio = maxAudioSampleRateWithinBandwidth(Get().dynamicStreamQuality.bpsPerStreamViewer())

	// No audio (not enough bandwidth for it)
	if noBudgetForAudio {
		return nil, 0, true
	}

	// Full quality audio
	if sampleRate == globals.AudioSampleRate {
		return pcm, sampleRate, false
	}

	// Average each group into one sample
	samplesPerGroup := globals.AudioSampleRate / sampleRate
	for group := range slices.Chunk(pcm, 2*samplesPerGroup) {
		var sum int
		for i := 0; i < len(group); i += 2 {
			sum += int(int16(binary.LittleEndian.Uint16(group[i:])))
		}
		reducedPCM = binary.LittleEndian.AppendUint16(reducedPCM, uint16(int16(sum/(len(group)/2))))
	}
	return reducedPCM, sampleRate, false
}
