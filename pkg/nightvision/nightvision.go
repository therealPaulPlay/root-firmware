package nightvision

import (
	"fmt"
	"log"
	"os"
	"sync"
	"time"

	"root-firmware/pkg/record"
)

// LED class devices (gpio-led overlays)
var (
	lightsPath = "/sys/class/leds/ir-led/brightness"
	filterPath = "/sys/class/leds/ir-cut/brightness"
)

const (
	checkInterval            = 2 * time.Second
	darkThreshold            = 8  // Lux gate, below this -> enable night vision
	brightThreshold          = 15 // Lux gate, above this -> disable night vision
	requiredChecks           = 5  // Consecutive checks that have to agree to trigger a switch
	brightnessSettleDuration = 3 * time.Second
	minProbeDelay            = time.Minute
	maxProbeDelay            = 4 * time.Minute
	irLuxTolerance           = 0.25 // Share of irLuxDelta ignored as fluctuation
)

type state int

const (
	stateNight   state = iota // IR lights on, filter out
	stateProbing              // Day on trial, checks if it is sufficiently bright without the IR lights
	stateDay                  // IR lights off, filter in
)

func (s state) String() string {
	return [...]string{"night", "probing", "day"}[s]
}

// Since the IR lights brighten the image, night mode is only disabled after a probing phase (lights off) confirms the image is bright enough
type NightVision struct {
	mu         sync.Mutex
	state      state
	changedAt  time.Time
	streak     int           // Consecutive checks in favor of switching
	probeDelay time.Duration // Time in night mode before the next probe, grows to prevent flip-flopping
	luxAtProbe float64       // Lux from right before probing (night vision still on)
	irLuxDelta float64       // Lux added by the IR lights
}

var instance *NightVision
var once sync.Once

func Init() error {
	var initErr error
	once.Do(func() {
		instance = &NightVision{}
		for _, path := range []string{lightsPath, filterPath} {
			if _, err := os.Stat(path); err != nil {
				initErr = fmt.Errorf("no IR hardware found: %w", err)
				return
			}
		}

		// The IR filter position is unknown at boot, hence we set it to day once to ensure it's day
		// The GPIO pin is low during boot, and through the instance.set(stateDay, ...) we set it to high
		//
		// The circuit board only reacts when the level of that pin changes:
		// From low to high: Move IR filter in (day mode)
		// From high to low: Move IR filter out (night mode)
		instance.set(stateDay, time.Now())
		go instance.loop()
	})
	return initErr
}

func Get() *NightVision {
	if instance == nil {
		panic("nightvision not initialized - call Init() first")
	}
	return instance
}

// Whether the camera exposure is adapting to a light change
func (n *NightVision) IsBrightnessSettling() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return time.Since(n.changedAt) < brightnessSettleDuration
}

func (n *NightVision) loop() {
	for range time.Tick(checkInterval) {
		n.update(record.Get().Lux(), record.Get().IsRecording(), time.Now())
	}
}

func (n *NightVision) update(lux float64, recording bool, now time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()

	// Brightness from switch is still settling, skip re-check
	if now.Sub(n.changedAt) < brightnessSettleDuration {
		return
	}

	switch n.state {
	case stateDay:
		if !n.sustained(lux < darkThreshold) {
			return
		}
		// Day mode that did not last means the probe misjudged the light
		if now.Sub(n.changedAt) < maxProbeDelay {
			n.backOff()
		} else {
			n.probeDelay = minProbeDelay
		}
		n.set(stateNight, now)
	case stateNight:
		n.irLuxDelta = min(n.irLuxDelta, lux) // Capped at lux (dayLux should not be negative)
		dayLux := lux - n.irLuxDelta          // What day mode lux would be

		// Start probing if bright enough for day mode + not recording for sustained checks
		if n.sustained(dayLux >= max(brightThreshold, n.irLuxDelta*irLuxTolerance) && !recording) && now.Sub(n.changedAt) >= n.probeDelay {
			n.luxAtProbe = lux
			n.set(stateProbing, now)
		}
	case stateProbing:
		n.irLuxDelta = max(n.luxAtProbe-lux, 0)

		// Probing briefly disables night vision and checks if the image is sufficiently bright, if it is, it keeps it disabled
		if lux >= brightThreshold {
			n.set(stateDay, now)
		} else {
			n.backOff()
			n.set(stateNight, now)
		}
	}
}

// Whether the condition for switching state held true for the required consecutive checks
func (n *NightVision) sustained(condition bool) bool {
	if !condition {
		n.streak = 0
		return false
	}
	n.streak++
	return n.streak >= requiredChecks
}

func (n *NightVision) backOff() {
	n.probeDelay = min(max(n.probeDelay*2, minProbeDelay), maxProbeDelay)
}

func (n *NightVision) set(s state, now time.Time) {
	log.Printf("NightVision: Switching to %s", s)
	write(lightsPath, s == stateNight)
	write(filterPath, s != stateNight)
	n.state, n.changedAt, n.streak = s, now, 0
}

// No atomic write needed since sysfs is virtual and passes the value straight to the kernel driver
func write(path string, level bool) {
	value := "0"
	if level {
		value = "1"
	}
	if err := os.WriteFile(path, []byte(value), 0644); err != nil {
		log.Printf("NightVision: Failed to write %s: %v", path, err)
	}
}
