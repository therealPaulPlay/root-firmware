package record

import (
	"encoding/binary"
	"math"
	"math/cmplx"

	"gonum.org/v1/gonum/dsp/fourier"

	"root-firmware/pkg/globals"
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

const (
	samplesPerStep  = 256
	sampleArraySize = 2 * samplesPerStep    // The previous step and the new one
	bytesPerStep    = 2 * samplesPerStep    // One sample = 2 bytes
	bandCount       = sampleArraySize/2 + 1 // FFT band count for this many samples
	stepsPerSecond  = globals.AudioSampleRate / samplesPerStep
	overSubtraction = 8
	minGain         = 0.18 // -15 dB
)

var (
	powerRise = 1 - math.Exp(-1/(0.008*stepsPerSecond)) // 8 ms
	powerFall = 1 - math.Exp(-1/(0.050*stepsPerSecond)) // 50 ms
	noiseRise = math.Pow(10, 0.2/10/stepsPerSecond)     // 0.2 dB per second
)

// noiseSuppressor makes steady frequencies quieter over time
type noiseSuppressor struct {
	fft            *fourier.FFT
	previousInput  [samplesPerStep]float64
	previousOutput [samplesPerStep]float64
	powerPerBand   [bandCount]float64
	noisePerBand   [bandCount]float64
	steps          int
}

func newNoiseSuppressor() *noiseSuppressor {
	return &noiseSuppressor{fft: fourier.NewFFT(sampleArraySize)}
}

// applyToS16Mono overwrites data with noise suppression applied (the output is delayed by one ~5ms step)
func (s *noiseSuppressor) applyToS16Mono(data []byte) {
	if len(data)%bytesPerStep != 0 {
		panic("noise suppressor data not a multiple of bytesPerStep")
	}

	var samples [sampleArraySize]float64
	var frequencyBands [bandCount]complex128

	for len(data) >= bytesPerStep {

		// Build frame array of 512 samples
		isSilent := true
		for i := range samplesPerStep {
			sample := float64(int16(binary.LittleEndian.Uint16(data[2*i:])))
			if sample != 0 {
				isSilent = false
			}

			samples[i] = s.previousInput[i]    // Populate 0-255 with the previous samples
			samples[samplesPerStep+i] = sample // Populate 256-511 with the new samples

			// Update previous for the next time this runs
			s.previousInput[i] = sample
		}

		// Apply fade (first and last sample is basically silent, center sample is peak volume, on a curve)
		fade(&samples)

		// Run FFT on the samples (outputs into frequencyBands)
		s.fft.Coefficients(frequencyBands[:], samples[:])

		isLearningNoise := s.steps < stepsPerSecond // The first second of audio

		// Skip silence (missing data), would drag down the noise levels
		if !isSilent {
			for i := range frequencyBands {
				// Get loudness and power (loudness^2)
				loudness := cmplx.Abs(frequencyBands[i])
				power := loudness * loudness

				// Moving average of power
				// Increases quickly (by powerRise, ~49% per step), declines more slowly (by powerFall, ~10% per step)
				s.powerPerBand[i] += max(powerFall*(power-s.powerPerBand[i]), powerRise*(power-s.powerPerBand[i]))

				if isLearningNoise {
					s.noisePerBand[i] = s.powerPerBand[i] // Just populate noise per band with the current power
				} else {
					s.noisePerBand[i] = min(s.powerPerBand[i], s.noisePerBand[i]*noiseRise) // Keep noise smoothly rising towards the current power
				}
			}
			s.steps++
		}

		if !isLearningNoise {
			for i := range frequencyBands {
				// A silent band doesn't need to be suppressed
				if s.powerPerBand[i] == 0 {
					continue
				}

				// Calculate gain adjustment factor per band and apply to band's loudness values
				noiseFraction := s.noisePerBand[i] / s.powerPerBand[i]
				gain := max(minGain, 1-overSubtraction*noiseFraction)
				frequencyBands[i] *= complex(gain, 0)
			}
		}

		// Turn frequency bands back into samples (apply the loudness adjustments)
		s.fft.Sequence(samples[:], frequencyBands[:])

		// Re-apply fade since the band adjustment messed with the power values (no longer a sine wave shape)
		// ...cancelled out in the next step
		fade(&samples)

		for i := range samplesPerStep {
			sample := math.Round(s.previousOutput[i] + samples[i]/sampleArraySize) // Crossfade to restore volume
			s.previousOutput[i] = samples[samplesPerStep+i] / sampleArraySize
			binary.LittleEndian.PutUint16(data[2*i:], uint16(int16(max(math.MinInt16, min(math.MaxInt16, sample)))))
		}

		// Move slice's pointer forward by 256 samples
		data = data[bytesPerStep:]
	}
}

// Fade like half a sine wave
func fade(samples *[sampleArraySize]float64) {
	for i := range samples {
		samples[i] *= math.Sin(math.Pi * float64(i) / sampleArraySize)
	}
}
