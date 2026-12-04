package record

import (
	"encoding/binary"
	"math"
)

// s32StereoToS16MonoWithGain converts S32_LE stereo to S16_LE mono (keeps only the left channel)
func s32StereoToS16MonoWithGain(data []byte, gainBits int) []byte {
	mono := data[:0] // Converts in place (to avoid allocation)
	for i := 0; i+8 <= len(data); i += 8 {
		sample := int32(binary.LittleEndian.Uint32(data[i:])) >> (16 - gainBits) // Amplify volume, every bit below a shift of 16 doubles it
		sample = max(math.MinInt16, min(math.MaxInt16, sample))
		mono = binary.LittleEndian.AppendUint16(mono, uint16(sample))
	}
	return mono
}
