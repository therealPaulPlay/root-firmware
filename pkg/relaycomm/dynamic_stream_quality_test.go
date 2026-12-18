package relaycomm

import (
	"bytes"
	"fmt"
	"math"
	"testing"
	"time"

	"root-firmware/pkg/globals"
)

// congestedDynamicStreamQuality returns a connection that just got congested, leaving bps for all streams together
func congestedDynamicStreamQuality(bps float64) dynamicStreamQuality {
	return dynamicStreamQuality{isCongested: true, lowPrioThroughputBps: bps, lastCongestedAt: time.Now()}
}

func TestDynamicStreamQualityCutsAndRecovers(t *testing.T) {
	activeVideoStreamCount.Store(1) // Needs 3 Mbit/s for full quality
	defer activeVideoStreamCount.Store(0)
	q := &dynamicStreamQuality{}
	now := time.Now()
	message := func(byteCount int, queueWait time.Duration) queuedMessage {
		return queuedMessage{bytes: make([]byte, byteCount), queuedAt: now.Add(-queueWait)}
	}
	for range 6 {
		now = now.Add(200 * time.Millisecond)
		q.trackLowPrioQueueWrite(message(4_000_000/8/5, 0), false, now) // 4 Mbit/s gets through
	}
	if q.isCongested {
		t.Fatalf("congested by a second of backlog while full quality got through")
	}

	q = &dynamicStreamQuality{}
	for i := range 11 {
		if q.isCongested {
			t.Fatalf("congested after %d sends, but the low priority send queue emptied at the 5th", i)
		}
		now = now.Add(200 * time.Millisecond)
		q.trackLowPrioQueueWrite(message(1_500_000/8/5, 0), i == 4, now) // 1.5 Mbit/s gets through
	}
	if !q.isCongested || q.lowPrioThroughputBps > 1_500_000 {
		t.Fatalf("expected a throughput below 1.5 Mbit/s after a second of backlog, got %.2f Mbit/s", q.lowPrioThroughputBps/1e6)
	}
	if q.trackLowPrioQueueWrite(message(0, 0), false, now.Add(time.Second)); q.lastCongestedAt != now.Add(time.Second) {
		t.Errorf("bps grows while the backlog lasts")
	}
	if q.trackLowPrioQueueWrite(message(0, 2*time.Second), false, now); q.streamBpsBudget() > 300_000 {
		t.Errorf("a 2s queue wait left the stream %.2f Mbit/s", q.streamBpsBudget()/1e6)
	}
	if q.trackLowPrioQueueWrite(message(0, 100*time.Millisecond), false, now); q.streamBpsBudget() < 1_000_000 {
		t.Errorf("a 0.1s queue wait cut the stream to %.2f Mbit/s", q.streamBpsBudget()/1e6)
	}
	q.trackLowPrioQueueWrite(message(0, 2*time.Second), false, now)
	if q.trackLowPrioQueueWrite(message(0, 0), true, now); q.streamBpsBudget() < 1_400_000 { // Backlog sent
		t.Errorf("expected a restart at the measured throughput once the backlog is sent, got %.2f Mbit/s", q.streamBpsBudget()/1e6)
	}

	q.lastCongestedAt = time.Now().Add(-10 * time.Second)
	if q.isConnInsufficientForFullQuality() {
		t.Errorf("expected full quality 10s after the congestion, got %.2f Mbit/s", q.streamBpsBudget()/1e6)
	}
	activeVideoStreamCount.Store(2)
	if !q.isConnInsufficientForFullQuality() {
		t.Errorf("expected two viewers to split the estimate below full quality, got %.2f Mbit/s for both", q.streamBpsBudget()/1e6)
	}
}

func TestVideoGetsBandwidthAudioLeaves(t *testing.T) {
	activeVideoStreamCount.Store(1)
	defer activeVideoStreamCount.Store(0)
	q := congestedDynamicStreamQuality(2_000_000)
	if got := q.availableVideoBpsPerStream(); math.Abs(got-2_000_000) > 1000 {
		t.Errorf("without audio, video gets %.3f Mbit/s, want 2 Mbit/s", got/1e6)
	}
	activeAudioStreamCount.Store(1)
	defer activeAudioStreamCount.Store(0)
	if got := q.availableVideoBpsPerStream(); math.Abs(got-(2_000_000-24000*globals.AudioBitsPerSample)) > 1000 {
		t.Errorf("with 24 kHz audio, video gets %.3f Mbit/s, want 1.616 Mbit/s", got/1e6)
	}
	q = congestedDynamicStreamQuality(1_000_000)
	if got := q.availableVideoBpsPerStream(); math.Abs(got-1_000_000) > 1000 {
		t.Errorf("without room for 16 kHz audio, video gets %.3f Mbit/s, want 1 Mbit/s", got/1e6)
	}
	activeVideoStreamCount.Store(2) // Only one of them has audio
	q = congestedDynamicStreamQuality(4_000_000)
	if got := q.availableVideoBpsPerStream(); math.Abs(got-(4_000_000-24000*globals.AudioBitsPerSample)/2) > 1000 {
		t.Errorf("two video streams and one 24 kHz audio stream, video gets %.3f Mbit/s each, want 1.808 Mbit/s", got/1e6)
	}
}

func TestCalcRetainedVideoFrames(t *testing.T) {
	defer func(previous *RelayComm) { instance = previous }(instance)
	gop := []int{60000, 15000, 15000, 15000, 15000}

	for videoBps, want := range map[float64]string{
		globals.CameraBitsPerSecond: "[5/5 5/5 5/5 5/5]",   // Everything fits
		2_200_000:                   "[3/5 3/5 3/5 3/5]",   // Keyframe and two P-frames fit
		500_000:                     "[1/15 0/0 0/0 1/15]", // Each keyframe takes three GOPs to send
	} {
		instance = &RelayComm{dynamicStreamQuality: congestedDynamicStreamQuality(videoBps)}
		var b videoStreamSendBudget
		var retainedOfPlayback []string
		for range 4 {
			retainedFrameCount, playbackDurationInFrames := b.calcRetainedVideoFrames(gop)
			retainedOfPlayback = append(retainedOfPlayback, fmt.Sprintf("%d/%d", retainedFrameCount, playbackDurationInFrames))
		}
		if got := fmt.Sprint(retainedOfPlayback); got != want {
			t.Errorf("%.2f Mbit/s: retained frames/playback duration in frames %s, want %s", videoBps/1e6, got, want)
		}
	}
}

func TestReduceAudioChunkSize(t *testing.T) {
	defer func(previous *RelayComm) { instance = previous }(instance)
	activeVideoStreamCount.Store(1)
	activeAudioStreamCount.Store(1)
	defer activeVideoStreamCount.Store(0)
	defer activeAudioStreamCount.Store(0)
	pcm := []byte{0x01, 0x00, 0x03, 0x00, 0xFC, 0xFF, 0xFA, 0xFF, 0x0A, 0x00} // 1, 3, -4, -6 and 10 in a partial last group

	for bps, want := range map[float64][]byte{
		fullQualityStreamBps: pcm,                                  // 48 kHz: unchanged
		2_000_000:            {0x02, 0x00, 0xFB, 0xFF, 0x0A, 0x00}, // 24 kHz: 2, -5, 10
		1_500_000:            {0x00, 0x00, 0x02, 0x00},             // 16 kHz: 0, 2
		1_000_000:            nil,                                  // No budget for audio
	} {
		instance = &RelayComm{dynamicStreamQuality: congestedDynamicStreamQuality(bps)}
		if got, _, _ := reduceAudioChunkSize(pcm); !bytes.Equal(got, want) {
			t.Errorf("%.2f Mbit/s: reduced PCM %v, want %v", bps/1e6, got, want)
		}
	}
}
