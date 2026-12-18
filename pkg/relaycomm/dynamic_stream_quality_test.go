package relaycomm

import (
	"bytes"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"root-firmware/pkg/globals"
)

// congestedDynamicStreamQuality returns a connection that just got congested, leaving bps for one stream viewer
func congestedDynamicStreamQuality(bps float64) dynamicStreamQuality {
	return dynamicStreamQuality{isCongested: true, congestedStreamBps: bps, lastCongestedAt: time.Now()}
}

func TestDynamicStreamQualityCutsAndRecovers(t *testing.T) {
	q := &dynamicStreamQuality{}
	now := time.Now()
	for i := range 11 {
		if q.isCongested {
			t.Fatalf("congested after %d sends, but the low priority send queue emptied at the 5th", i)
		}
		now = now.Add(200 * time.Millisecond)
		q.trackWebSocketWrite(1_500_000/8/5, i == 4, now) // 1.5 Mbit/s gets through
	}
	if !q.isCongested || q.congestedStreamBps > 1_500_000 {
		t.Fatalf("expected an estimate below 1.5 Mbit/s after a second of backlog, got %.2f Mbit/s", q.congestedStreamBps/1e6)
	}

	q.lastCongestedAt = time.Now().Add(-8 * time.Second)
	if q.isConnInsufficientForFullQuality() {
		t.Errorf("expected full quality 8s after the congestion, got %.2f Mbit/s", q.bpsPerStreamViewer()/1e6)
	}
	activeStreamViewerCount.Store(2)
	defer activeStreamViewerCount.Store(0)
	if !q.isConnInsufficientForFullQuality() {
		t.Errorf("expected two viewers to split the estimate below full quality, got %.2f Mbit/s each", q.bpsPerStreamViewer()/1e6)
	}
}

func TestVideoGetsBandwidthAudioLeaves(t *testing.T) {
	q := congestedDynamicStreamQuality(2_000_000)
	if got := q.availableVideoBpsPerStreamViewer(); math.Abs(got-2_000_000) > 1000 {
		t.Errorf("without audio, video gets %.3f Mbit/s, want 2 Mbit/s", got/1e6)
	}
	activeAudioStreamCount.Store(1)
	defer activeAudioStreamCount.Store(0)
	if got := q.availableVideoBpsPerStreamViewer(); math.Abs(got-(2_000_000-24000*globals.AudioBitsPerSample)) > 1000 {
		t.Errorf("with 24 kHz audio, video gets %.3f Mbit/s, want 1.616 Mbit/s", got/1e6)
	}
}

func TestVideoFramesWithinBandwidth(t *testing.T) {
	gop := []mp4.Sample{{Size: 60000}, {Size: 15000}, {Size: 15000}, {Size: 15000}, {Size: 15000}}

	for videoBps, want := range map[float64]string{
		globals.CameraBitsPerSecond: "[5/5 5/5 5/5 5/5]",   // Everything fits
		2_160_000:                   "[3/5 3/5 3/5 3/5]",   // Three quarters of the GOP's 2.88 Mbit/s
		500_000:                     "[1/10 0/0 1/10 0/0]", // Less than the keyframes need: each one replaces the next GOP
	} {
		q := congestedDynamicStreamQuality(videoBps)
		var keptOfShown []string
		for range 4 {
			keepCount, shownFrameCount := q.videoFramesWithinBandwidth(gop)
			keptOfShown = append(keptOfShown, fmt.Sprintf("%d/%d", keepCount, shownFrameCount))
		}
		if got := fmt.Sprint(keptOfShown); got != want {
			t.Errorf("%.2f Mbit/s: kept/shown frames %s, want %s", videoBps/1e6, got, want)
		}
	}
}

func TestReduceVideoFragmentSize(t *testing.T) {
	defer func(previous *RelayComm) { instance = previous }(instance)
	instance = &RelayComm{} // Not congested
	frag, _ := mp4.CreateFragment(1, 1)
	for i, size := range []int{60000, 15000, 15000, 15000, 15000} {
		frag.AddFullSample(mp4.FullSample{Sample: mp4.NewSample(0, 6000, uint32(size), 0), DecodeTime: uint64(i * 6000), Data: bytes.Repeat([]byte{byte(i)}, size)})
	}
	var fragment bytes.Buffer
	frag.Encode(&fragment)

	if reduced := reduceVideoFragmentSize(fragment.Bytes()); &reduced[0] != &fragment.Bytes()[0] {
		t.Errorf("full quality fragment got re-encoded")
	}

	instance.dynamicStreamQuality = congestedDynamicStreamQuality(2_160_000)
	file, err := mp4.DecodeFile(bytes.NewReader(reduceVideoFragmentSize(fragment.Bytes())))
	if err != nil {
		t.Fatal(err)
	}
	reduced := file.Segments[0].Fragments[0]
	if frames := reduced.Moof.Traf.Trun.Samples; len(frames) != 3 || frames[2].Dur != 3*6000 {
		t.Errorf("kept %d frames, want 3 with the last one shown for 3 frame durations", len(frames))
	}
	if !bytes.Equal(reduced.Mdat.Data, frag.Mdat.Data[:90000]) {
		t.Errorf("reduced fragment doesn't hold the first three frames")
	}
}

func TestReduceAudioChunkSize(t *testing.T) {
	defer func(previous *RelayComm) { instance = previous }(instance)
	pcm := []byte{0x01, 0x00, 0x03, 0x00, 0xFC, 0xFF, 0xFA, 0xFF, 0x0A, 0x00} // 1, 3, -4, -6 and 10 in a partial last group

	for bps, want := range map[float64][]byte{
		fullQualityStreamBps: pcm,                                  // 48 kHz: unchanged
		2_000_000:            {0x02, 0x00, 0xFB, 0xFF, 0x0A, 0x00}, // 24 kHz: 2, -5, 10
		0:                    {0x00, 0x00, 0x02, 0x00},             // Lowest estimate, 16 kHz: 0, 2
	} {
		instance = &RelayComm{dynamicStreamQuality: congestedDynamicStreamQuality(bps)}
		if got, _ := reduceAudioChunkSize(pcm); !bytes.Equal(got, want) {
			t.Errorf("%.2f Mbit/s: reduced PCM %v, want %v", bps/1e6, got, want)
		}
	}
}
