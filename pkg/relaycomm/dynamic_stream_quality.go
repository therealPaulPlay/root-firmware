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
	fullQualityVideoBps      = globals.CameraBitsPerSecond
	fullQualityAudioBps      = globals.AudioBitsPerSecond
	fullQualityStreamBps     = fullQualityVideoBps + fullQualityAudioBps
	minStreamAudioSampleRate = globals.AudioSampleRate / 3
	backlogSendTime          = time.Second
)

type dynamicStreamQuality struct {
	mu                   sync.Mutex
	isCongested          bool
	lowPrioThroughputBps float64 // Of the last congested backlog
	lastCongestedAt      time.Time

	backlogStartedAt      time.Time // Zero while lowPrioSendChan flows well
	bitsSentDuringBacklog int
	lastMsgBacklogWait    time.Duration // Last message's time spent in the backlog (from queued to sent)
}

// WebSocket measurements (low-priority queue only) ----------------------------------------------------------------------------

// trackLowPrioQueueWrite cuts the stream's bps if low priority throughput bps is below bps required for stream
func (q *dynamicStreamQuality) trackLowPrioQueueWrite(message queuedMessage, isLowPrioSendQueueEmpty bool, now time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()

	if isLowPrioSendQueueEmpty {
		// No backlog ---
		q.backlogStartedAt = time.Time{}
		q.lastMsgBacklogWait = 0
	} else {
		// Has backlog, use it to measure the bandwidth ---
		if q.backlogStartedAt.IsZero() {
			q.backlogStartedAt = now
			q.bitsSentDuringBacklog = 0
		}

		backlogDuration := now.Sub(q.backlogStartedAt)
		lowPrioThroughputBps := float64(q.bitsSentDuringBacklog) / backlogDuration.Seconds()
		q.bitsSentDuringBacklog += 8 * len(message.bytes)

		// Backlog too short to measure the throughput
		if backlogDuration < time.Second {
			return
		}

		// Bandwidth is enough for all streams at full quality, ignore backlog growth
		if lowPrioThroughputBps >= allStreamsFullQualityBps() {
			return
		}

		if !q.isCongested {
			log.Printf("RelayComm: Reducing stream quality, connection bandwidth insufficient (%.2f Mbit/s)", lowPrioThroughputBps/1e6)
		}
		q.isCongested = true
		q.lowPrioThroughputBps = lowPrioThroughputBps
		q.lastMsgBacklogWait = now.Sub(message.queuedAt)
		q.lastCongestedAt = now
	}
}

// resetBacklog clears the backlog on relay reconnect (since ws.go clears it)
func (q *dynamicStreamQuality) resetBacklog() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.backlogStartedAt = time.Time{}
	q.lastMsgBacklogWait = 0
}

// Bandwidth estimation ---------------------------------------------------------------------

// streamBpsBudget returns all streams' bps budget
func (q *dynamicStreamQuality) streamBpsBudget() float64 {
	const minBpsPerStreamViewer = minStreamAudioSampleRate * globals.AudioBitsPerSample // Lowest audio quality (before no audio)
	const maxStreamBpsBudget = globals.MaxConcurrentStreams * fullQualityStreamBps      // Every stream viewer at full quality
	streamViewerCount := float64(max(1, activeVideoStreamCount.Load()))
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.isCongested {
		return maxStreamBpsBudget
	}

	// Leave room to send the queued data within backlogSendTime
	streamShareOfThroughput := 1 - q.lastMsgBacklogWait.Seconds()/backlogSendTime.Seconds()

	// Grows slowly at first, then faster (2x after 8s)
	growth := math.Exp2(math.Pow(time.Since(q.lastCongestedAt).Seconds()/8, 2))
	streamBpsBudget := max(minBpsPerStreamViewer*streamViewerCount, q.lowPrioThroughputBps*streamShareOfThroughput*growth)
	if streamBpsBudget >= maxStreamBpsBudget {
		q.isCongested = false
		log.Println("RelayComm: Full stream quality restored, connection recovered")
	}
	return min(maxStreamBpsBudget, streamBpsBudget)
}

// allStreamsFullQualityBps returns the bps of all running streams at full quality
func allStreamsFullQualityBps() float64 {
	return float64(activeVideoStreamCount.Load()*fullQualityVideoBps + activeAudioStreamCount.Load()*fullQualityAudioBps)
}

// isConnInsufficientForFullQuality reports whether the stream's video or audio gets reduced
func (q *dynamicStreamQuality) isConnInsufficientForFullQuality() bool {
	return q.streamBpsBudget() < allStreamsFullQualityBps()
}

// availableVideoBpsPerStream returns what's left of the bandwidth after audio (per video stream)
func (q *dynamicStreamQuality) availableVideoBpsPerStream() float64 {
	streamBpsBudget := q.streamBpsBudget()
	audioBps := 0.0
	if sampleRate, noBudgetForAudio := maxAudioSampleRateWithinBandwidth(streamBpsBudget); !noBudgetForAudio {
		audioBps = float64(activeAudioStreamCount.Load()) * float64(sampleRate*globals.AudioBitsPerSample)
	}
	return (streamBpsBudget - audioBps) / float64(max(1, activeVideoStreamCount.Load()))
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
	availableVideoBps := Get().dynamicStreamQuality.availableVideoBpsPerStream()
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

// maxAudioSampleRateWithinBandwidth returns the highest audio sample rate the bandwidth allows, or noBudgetForAudio
func maxAudioSampleRateWithinBandwidth(streamBpsBudget float64) (sampleRate int, noBudgetForAudio bool) {
	audioBps := streamBpsBudget * fullQualityAudioBps / allStreamsFullQualityBps() // Each audio stream's share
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
	sampleRate, noBudgetForAudio = maxAudioSampleRateWithinBandwidth(Get().dynamicStreamQuality.streamBpsBudget())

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
