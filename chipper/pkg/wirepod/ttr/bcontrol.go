package wirepod_ttr

import (
	"context"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vector"
	"github.com/kercre123/wire-pod/chipper/pkg/logger"
	"github.com/kercre123/wire-pod/chipper/pkg/wirepod/robotsession"
)

// SayText speaks text on the robot identified by esn via robotsession.
// Safe when robotsession.Default is nil (logs and returns). Uses a 30s timeout.
func SayText(esn, text string) {
	if robotsession.Default == nil {
		logger.Println("SayText: robotsession.Default is nil; cannot speak on " + esn)
		return
	}
	// Raise/hold desired speech volume for the estimated utterance length.
	// Session.Say is unary and returns when the robot accepts the request, so
	// we size the hold from the text rather than from end-of-speech.
	SpeechVolumeHoldFor(esn, EstimateSpeechDuration(text))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := robotsession.Default.Get(ctx, esn)
	if err != nil {
		logger.Println("SayText: Get session " + esn + ": " + err.Error())
		return
	}
	if err := s.Say(ctx, text); err != nil {
		logger.Println("SayText: Say " + esn + ": " + err.Error())
	}
}

// sayText is a deprecated transitional stub. Prefer SayText(esn, text).
// Does not open BehaviorControl or dial Vector; logs only.
func sayText(robot *vector.Vector, text string) {
	// Reaction phrases (sensor reactions, ambient remarks) come through
	// here. This path is fire-and-forget - it returns before the robot has
	// spoken - so there's no completion to re-arm on and we hold for the
	// estimated length of the phrase instead.
	SpeechVolumeHoldFor(robot.Cfg.SerialNo, EstimateSpeechDuration(text))
	_ = robot
	_ = text
	logger.Println("sayText(robot,*): deprecated; use SayText(esn, text) via robotsession")
}

// BControl is deprecated (TASK-06). kgsim now uses robotsession.Session.WithControl.
// Kept as a no-op stub so any lingering call sites fail safe without opening BC.
func BControl(robot *vector.Vector, ctx context.Context, start, stop chan bool) {
	_ = robot
	_ = ctx
	_ = stop
	logger.Println("BControl: deprecated; use robotsession.Session.WithControl")
	// Signal start so callers that range on start do not hang forever.
	if start != nil {
		select {
		case start <- true:
		default:
		}
	}
}
