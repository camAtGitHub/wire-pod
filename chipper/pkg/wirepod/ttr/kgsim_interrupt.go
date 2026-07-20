package wirepod_ttr

import (
	"context"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
	"github.com/kercre123/wire-pod/chipper/pkg/logger"
	"github.com/kercre123/wire-pod/chipper/pkg/wirepod/robotsession"
)

// InterruptKGSimWhenTouchedOrWaked watches session state fan-out for touch /
// wake_word and signals stop when the user interrupts a speak. Uses the shared
// Session EventStream (SubscribeState) — does not open vector.New or its own stream.
//
// stopStop cancels this watcher (normal speak completion). Returns true if an
// interrupt was signaled on stop.
func InterruptKGSimWhenTouchedOrWaked(sess *robotsession.Session, stop chan bool, stopStop chan bool) bool {
	if sess == nil {
		logger.Println("KG Interrupter: nil session")
		return false
	}

	// Ensure long stream is running (robot_state + wake_word whitelist).
	if err := sess.StartStateStream(context.Background()); err != nil {
		logger.Println("KG Interrupter: StartStateStream: " + err.Error())
		return false
	}

	watchCtx, watchCancel := context.WithCancel(context.Background())
	defer watchCancel()

	go func() {
		for range stopStop {
			logger.Println("KG Interrupter has been stopped")
			watchCancel()
			return
		}
	}()

	evCh := sess.SubscribeState(watchCtx)

	var origTouchValue uint32
	var origValueGotten bool
	var valsAboveValue int
	const valsAboveValueMax = 5

	// Seed baseline touch from LastRobotState if available, else wait for first robot_state.
	if rs := sess.LastRobotState(); rs != nil && rs.TouchData != nil {
		origTouchValue = rs.TouchData.GetRawTouchValue()
		origValueGotten = true
	}

	for !origValueGotten {
		select {
		case <-watchCtx.Done():
			return false
		case ev, ok := <-evCh:
			if !ok {
				return false
			}
			if ev == nil {
				continue
			}
			if rs := ev.GetRobotState(); rs != nil && rs.TouchData != nil {
				origTouchValue = rs.TouchData.GetRawTouchValue()
				origValueGotten = true
			}
		}
	}

	for {
		select {
		case <-watchCtx.Done():
			return false
		case ev, ok := <-evCh:
			if !ok {
				return false
			}
			if ev == nil {
				continue
			}
			stopResponse := false
			switch ev.EventType.(type) {
			case *vectorpb.Event_RobotState:
				if rs := ev.GetRobotState(); rs != nil && rs.TouchData != nil {
					if rs.TouchData.GetRawTouchValue() > origTouchValue+50 {
						valsAboveValue++
					} else {
						valsAboveValue = 0
					}
				}
			case *vectorpb.Event_WakeWord:
				logger.Println("Interrupting LLM response (source: wake word)")
				stopResponse = true
			default:
			}
			if valsAboveValue > valsAboveValueMax {
				logger.Println("Interrupting LLM response (source: touch sensor)")
				stopResponse = true
			}
			if stopResponse {
				select {
				case stop <- true:
				default:
				}
				time.Sleep(time.Second / 4)
				return true
			}
		}
	}
}
