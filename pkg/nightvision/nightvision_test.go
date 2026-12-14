package nightvision

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

const (
	dark   = darkThreshold / 2
	bright = brightThreshold * 2

	// Time from a change until enough checks agreed on the next one
	streakDuration = brightnessSettleDuration + (requiredChecks-1)*checkInterval
)

type harness struct {
	t   *testing.T
	n   *NightVision
	now time.Time
}

// setupTest starts night vision in night mode with temp files in place of the LED devices
func setupTest(t *testing.T) *harness {
	t.Helper()

	origLights, origFilter := lightsPath, filterPath
	t.Cleanup(func() { lightsPath, filterPath = origLights, origFilter })
	lightsPath = filepath.Join(t.TempDir(), "ir-led")
	filterPath = filepath.Join(t.TempDir(), "ir-cut")

	h := &harness{t: t, n: &NightVision{}, now: time.Now()}
	h.n.set(stateNight, h.now)
	return h
}

// run feeds the lux into one check per interval for the duration
func (h *harness) run(lux float64, recording bool, duration time.Duration) {
	for end := h.now.Add(duration); h.now.Before(end); {
		h.now = h.now.Add(checkInterval)
		h.n.update(lux, recording, h.now)
	}
}

func (h *harness) expect(s state, lights, filter string) {
	h.t.Helper()

	gotLights, _ := os.ReadFile(lightsPath)
	gotFilter, _ := os.ReadFile(filterPath)
	if h.n.state != s || string(gotLights) != lights || string(gotFilter) != filter {
		h.t.Errorf("state = %s, lights = %s, filter = %s, want %s, %s, %s", h.n.state, gotLights, gotFilter, s, lights, filter)
	}
}

func TestNightVision_SwitchesToDayAfterBrightProbe(t *testing.T) {
	h := setupTest(t)
	h.expect(stateNight, "1", "0")

	h.run(bright, false, streakDuration)
	h.expect(stateProbing, "0", "1")

	h.run(bright, false, brightnessSettleDuration)
	h.expect(stateDay, "0", "1")
}

func TestNightVision_SwitchesToNightWhenDark(t *testing.T) {
	h := setupTest(t)
	h.n.set(stateDay, h.now)

	// A dark streak that gets interrupted has to start over
	h.run(dark, false, streakDuration-checkInterval)
	h.run(bright, false, checkInterval)
	h.run(dark, false, (requiredChecks-1)*checkInterval)
	h.expect(stateDay, "0", "1")

	h.run(dark, false, checkInterval)
	h.expect(stateNight, "1", "0")
}

func TestNightVision_FailedProbeBacksOff(t *testing.T) {
	h := setupTest(t)

	// Bright with the IR lights on, dark without them
	h.run(bright, false, streakDuration)
	h.run(dark, false, brightnessSettleDuration)
	h.expect(stateNight, "1", "0")

	// Brighter than with just the IR lights
	h.run(2*bright, false, minProbeDelay-checkInterval)
	h.expect(stateNight, "1", "0")
	h.run(2*bright, false, checkInterval)
	h.expect(stateProbing, "0", "1")

	h.run(dark, false, brightnessSettleDuration)
	if h.n.probeDelay != 2*minProbeDelay {
		t.Errorf("probeDelay = %v, want %v", h.n.probeDelay, 2*minProbeDelay)
	}

	// No further probes without more light
	h.run(2*bright, false, time.Hour)
	h.expect(stateNight, "1", "0")
}

func TestNightVision_StrongIRLightsNeedMoreLight(t *testing.T) {
	h := setupTest(t)
	const reflected = 20 * bright

	// The IR lights reflected by something close
	h.run(reflected, false, streakDuration)
	h.run(dark, false, brightnessSettleDuration)
	h.expect(stateNight, "1", "0")

	// A rise within their jitter isn't probed
	h.run(reflected+bright, false, time.Hour)
	h.expect(stateNight, "1", "0")

	h.run(2*reflected, false, requiredChecks*checkInterval)
	h.expect(stateProbing, "0", "1")
}

func TestNightVision_LuxDeltaFollowsDrop(t *testing.T) {
	h := setupTest(t)

	// Infrared-heavy light that is bright in night mode but dark in day mode
	h.run(4*bright, false, streakDuration)
	h.run(dark, false, brightnessSettleDuration)
	h.expect(stateNight, "1", "0")

	// Once the infrared-heavy light is off, less light is enough to probe again
	h.run(bright, false, time.Hour)
	h.expect(stateNight, "1", "0")
	h.run(2*bright, false, requiredChecks*checkInterval)
	h.expect(stateProbing, "0", "1")
}

func TestNightVision_DayDurationSetsProbeDelay(t *testing.T) {
	h := setupTest(t)
	h.n.probeDelay = maxProbeDelay

	// A short day backs off, capped at the maximum
	h.n.set(stateDay, h.now)
	h.run(dark, false, streakDuration)
	if h.n.probeDelay != maxProbeDelay {
		t.Errorf("probeDelay after a short day = %v, want %v", h.n.probeDelay, maxProbeDelay)
	}

	// A long day resets it
	h.n.set(stateDay, h.now)
	h.run(bright, false, maxProbeDelay)
	h.run(dark, false, streakDuration)
	if h.n.probeDelay != minProbeDelay {
		t.Errorf("probeDelay after a long day = %v, want %v", h.n.probeDelay, minProbeDelay)
	}
}

func TestNightVision_NoProbeWhileRecording(t *testing.T) {
	h := setupTest(t)

	h.run(bright, true, time.Minute)
	h.expect(stateNight, "1", "0")

	h.run(bright, false, requiredChecks*checkInterval)
	h.expect(stateProbing, "0", "1")
}

func TestInit_WithoutHardwareStaysDisabled(t *testing.T) {
	origLights := lightsPath
	t.Cleanup(func() { lightsPath = origLights })
	lightsPath = filepath.Join(t.TempDir(), "missing")

	if Init() == nil {
		t.Fatal("Init() should fail without IR hardware")
	}
	if Get().IsBrightnessSettling() {
		t.Error("IsBrightnessSettling() should be false without IR hardware")
	}
}
