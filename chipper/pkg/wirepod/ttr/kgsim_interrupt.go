package wirepod_ttr

import (
	"context"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
	"github.com/kercre123/wire-pod/chipper/pkg/logger"
	"github.com/kercre123/wire-pod/chipper/pkg/wirepod/robotsession"
)

// Interrupt decision constants (exported via helpers for unit tests).
const (
	wakeWordGrace     = 5 * time.Second
	touchSpikeDelta   = uint32(50)
	valsAboveValueMax = 5
)

// wakeWordDecision is the pure result of grace/mute gating for a wake-word event.
type wakeWordDecision int

const (
	wakeWordInterrupt wakeWordDecision = iota
	wakeWordIgnoreGrace
	wakeWordIgnoreMute
)

// decideWakeWord is pure: grace window first, then getImage mute, else interrupt.
// Touch and back-button are never gated by this helper.
func decideWakeWord(now, startTime time.Time, mutedUntilUnixNano int64) wakeWordDecision {
	if now.Sub(startTime) < wakeWordGrace {
		return wakeWordIgnoreGrace
	}
	if mutedUntilUnixNano != 0 && now.UnixNano() < mutedUntilUnixNano {
		return wakeWordIgnoreMute
	}
	return wakeWordInterrupt
}

// isBackButtonPressed reports RobotStatus_ROBOT_STATUS_IS_BUTTON_PRESSED (16).
func isBackButtonPressed(status uint32) bool {
	return (status & uint32(vectorpb.RobotStatus_ROBOT_STATUS_IS_BUTTON_PRESSED)) != 0
}

// nextTouchSpikeCount updates debounce count for raw touch above baseline+delta.
func nextTouchSpikeCount(count int, raw, baseline uint32) int {
	if raw > baseline+touchSpikeDelta {
		return count + 1
	}
	return 0
}

// touchShouldInterrupt is true after valsAboveValueMax consecutive spike samples.
func touchShouldInterrupt(count int) bool {
	return count > valsAboveValueMax
}

// signalSpeakInterrupt non-blocking-sends stop so StreamingKGSim cancels the
// speak action context and BehaviorControl. Action loops (PerformActions /
// DoGetImage) observe that context — they do not compete on stopStop.
// stopStop is only StreamingKGSim → this watcher (normal completion).
func signalSpeakInterrupt(stop chan bool) {
	if stop != nil {
		select {
		case stop <- true:
		default:
		}
	}
}

// InterruptKGSimWhenTouchedOrWaked watches session state fan-out for touch /
// wake_word / back-button and signals stop when the user interrupts a speak.
// Uses the shared Session EventStream (SubscribeState) — does not open
// vector.New or its own stream. Face observation is NOT on this long stream;
// voice-start uses ObserveFaceBriefly / Session.ProbeFace instead.
//
// Wake-word events are gated by a short grace period (wakeWordGrace) and by
// WakeWordMutedUntil (set by DoGetImage via setWakeWordMutedUntil). Touch and
// back-button are not gated.
//
// stopStop is a single-consumer channel: only this function receives; only
// StreamingKGSim sends (normal speak completion). Interrupt signals stop
// only; StreamingKGSim cancels the action context so PerformActions stops.
// Returns true if an interrupt was signaled on stop.
func InterruptKGSimWhenTouchedOrWaked(sess *robotsession.Session, stop chan bool, stopStop chan bool) bool {
	if sess == nil {
		logger.Println("KG Interrupter: nil session")
		return false
	}

	// Grace clock starts at entry so seed wait does not extend the window.
	startTime := time.Now()

	// Ensure long stream is running (robot_state + wake_word whitelist).
	if err := sess.StartStateStream(context.Background()); err != nil {
		logger.Println("KG Interrupter: StartStateStream: " + err.Error())
		return false
	}

	watchCtx, watchCancel := context.WithCancel(context.Background())
	defer watchCancel()

	evCh := sess.SubscribeState(watchCtx)

	var origTouchValue uint32
	var origValueGotten bool
	var valsAboveValue int
	// Log once per grace/mute window to avoid spam from repeated false positives.
	var loggedGraceIgnore, loggedMuteIgnore bool

	// Seed baseline touch from LastRobotState if available, else wait for first robot_state.
	if rs := sess.LastRobotState(); rs != nil && rs.TouchData != nil {
		origTouchValue = rs.TouchData.GetRawTouchValue()
		origValueGotten = true
	}

	// processRobotState updates touch debounce and reports button interrupt.
	processRobotState := func(rs *vectorpb.RobotState) (buttonInterrupt bool) {
		if rs == nil {
			return false
		}
		if rs.TouchData != nil {
			if !origValueGotten {
				origTouchValue = rs.TouchData.GetRawTouchValue()
				origValueGotten = true
			} else {
				valsAboveValue = nextTouchSpikeCount(
					valsAboveValue,
					rs.TouchData.GetRawTouchValue(),
					origTouchValue,
				)
			}
		} else if !origValueGotten {
			// Still allow button before touch baseline is known.
		}
		// Physical back button - interrupt immediately, no grace period.
		// Honored during seed as well as main loop.
		if isBackButtonPressed(rs.Status) {
			return true
		}
		return false
	}

	// seedAndMain shared event handling after baseline logic.
	handleEvent := func(ev *vectorpb.Event) (stopResponse bool, cont bool) {
		if ev == nil {
			return false, true
		}
		switch ev.EventType.(type) {
		case *vectorpb.Event_RobotState:
			if processRobotState(ev.GetRobotState()) {
				logger.Println("Interrupting LLM response (source: back button)")
				return true, false
			}
		case *vectorpb.Event_WakeWord:
			switch decideWakeWord(time.Now(), startTime, wakeWordMutedUntilUnixNano.Load()) {
			case wakeWordIgnoreGrace:
				if !loggedGraceIgnore {
					logger.Println("Ignoring wake-word during grace period")
					loggedGraceIgnore = true
				}
				return false, true
			case wakeWordIgnoreMute:
				if !loggedMuteIgnore {
					logger.Println("Ignoring wake-word during getImage mute window")
					loggedMuteIgnore = true
				}
				return false, true
			default:
				logger.Println("Interrupting LLM response (source: wake word)")
				return true, false
			}
		default:
		}
		if origValueGotten && touchShouldInterrupt(valsAboveValue) {
			logger.Println("Interrupting LLM response (source: touch sensor)")
			return true, false
		}
		return false, true
	}

	for !origValueGotten {
		select {
		case <-stopStop:
			logger.Println("KG Interrupter has been stopped")
			return false
		case <-watchCtx.Done():
			return false
		case ev, ok := <-evCh:
			if !ok {
				return false
			}
			stopResponse, cont := handleEvent(ev)
			if stopResponse {
				signalSpeakInterrupt(stop)
				time.Sleep(time.Second / 4)
				return true
			}
			if !cont {
				continue
			}
		}
	}

	// Main watch: wakeWordGrace already counting from function entry.
	for {
		select {
		case <-stopStop:
			logger.Println("KG Interrupter has been stopped")
			return false
		case <-watchCtx.Done():
			return false
		case ev, ok := <-evCh:
			if !ok {
				return false
			}
			stopResponse, _ := handleEvent(ev)
			if stopResponse {
				signalSpeakInterrupt(stop)
				time.Sleep(time.Second / 4)
				return true
			}
		}
	}
}
