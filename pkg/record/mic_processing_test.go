package record

import (
	"bytes"
	"encoding/binary"
	"math"
	"math/rand"
	"testing"

	"root-firmware/pkg/globals"
)

func TestS32StereoToS16MonoWithGain(t *testing.T) {
	// Left samples 1<<16, -(1<<16), the S32 maximum and minimum, right samples are noise, trailing partial frame
	data := []byte{
		0x00, 0x00, 0x01, 0x00, 0xAA, 0xAA, 0xAA, 0xAA,
		0x00, 0x00, 0xFF, 0xFF, 0xAA, 0xAA, 0xAA, 0xAA,
		0xFF, 0xFF, 0xFF, 0x7F, 0xAA, 0xAA, 0xAA, 0xAA,
		0x00, 0x00, 0x00, 0x80, 0xAA, 0xAA, 0xAA, 0xAA,
		0x01, 0x02,
	}
	want := []byte{0x10, 0x00, 0xF0, 0xFF, 0xFF, 0x7F, 0x00, 0x80} // 16, -16 and clipped to the S16 maximum and minimum

	if got := s32StereoToS16MonoWithGain(data, 4); !bytes.Equal(got, want) {
		t.Errorf("s32StereoToS16MonoWithGain() = %v, want %v", got, want)
	}
}

func TestNoiseSuppressor(t *testing.T) {
	// 1 second of digital silence (starting mic), then 3 seconds of steady noise with a quarter second
	// of digital silence in the middle (mic dropout) and a loud 1 kHz tone during the last second
	random := rand.New(rand.NewSource(1))
	data := make([]byte, 4*globals.AudioBytesPerSecond)
	for i := len(data) / 4; i < len(data); i += 2 {
		if i >= len(data)*9/16 && i < len(data)*5/8 {
			continue
		}
		sample := 200 * random.NormFloat64()
		if i >= len(data)*3/4 {
			sample += 8000 * math.Sin(2*math.Pi*1000*float64(i/2)/globals.AudioSampleRate)
		}
		binary.LittleEndian.PutUint16(data[i:], uint16(int16(sample)))
	}
	original := bytes.Clone(data)

	newNoiseSuppressor().applyToS16Mono(data)

	sample := func(buffer []byte, i int) float64 {
		return float64(int16(binary.LittleEndian.Uint16(buffer[i:])))
	}

	// While the noise levels are measured, the noise has to come out unmodified (and not e.g. muted)
	if !bytes.Equal(data[len(data)/4+bytesPerStep:len(data)*3/8], original[len(data)/4:len(data)*3/8-bytesPerStep]) {
		t.Error("the first half second of noise was changed")
	}

	// The noise between the dropout and the tone has to get quieter
	noiseSum := 0.0
	for i := len(data) * 5 / 8; i < len(data)*3/4; i += 2 {
		noiseSum += sample(data, i) * sample(data, i)
	}
	if noise := math.Sqrt(noiseSum / float64(len(data)/16)); noise > 100 {
		t.Errorf("noise level = %.0f, should be well below the original 200", noise)
	}

	// The tone has to come out unmodified (delayed by one step)
	differenceSum := 0.0
	for i := len(data) * 7 / 8; i < len(data); i += 2 {
		difference := sample(data, i) - sample(original, i-bytesPerStep)
		differenceSum += difference * difference
	}
	if difference := math.Sqrt(differenceSum / float64(len(data)/16)); difference > 250 {
		t.Errorf("difference to the input delayed by one step = %.0f, should stay below 250", difference)
	}
}
