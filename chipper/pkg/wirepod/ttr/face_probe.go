package wirepod_ttr

import (
	"context"
	"fmt"
	"time"

	"github.com/kercre123/wire-pod/chipper/pkg/wirepod/robotsession"
)

// ObserveFaceBriefly briefly probes for who Vector is looking at and reports
// to vector-ai (via notifyFaceSeen). Launched as a goroutine at the START of
// a voice request so it runs concurrently with speech-to-text - by the time
// the LLM request fires, vector-ai already knows the current speaker, with no
// one-turn lag and no added latency.
//
// Uses Session.ProbeFace (≤6s, secondary ConnectionId wirepod-face-<esn>).
// Never continuous robot_observed_face; never vector.New.
//
// It also marks voice activity so the ambient awareness loop knows a
// conversation is in progress and stays out of the way.
func ObserveFaceBriefly(esn string) {
	MarkVoiceActivity()
	if robotsession.Default == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	sess, err := robotsession.Default.Get(ctx, esn)
	if err != nil {
		fmt.Printf("[face-probe] session get failed for %s: %v\n", esn, err)
		return
	}
	faceID, name, sawAny, err := sess.ProbeFace(ctx, 6*time.Second)
	if err != nil {
		fmt.Printf("[face-probe] ProbeFace failed for %s: %v\n", esn, err)
		return
	}
	if sawAny || faceID != 0 || name != "" {
		// Desk occupancy for workday/jokes is sticky on lastSeenAnyFace.
		// Without this, only the sparse behavior-tick probe can mark the desk
		// occupied — voice-start faces updated chat context but left Work Day
		// stuck in no_show / empty.
		NoteAnyFaceSeen()
		notifyFaceSeen(faceID, name)
		fmt.Printf("[face-probe] saw face id=%d name=%q for %s\n", faceID, name, esn)
	} else {
		fmt.Printf("[face-probe] no face event in window for %s\n", esn)
	}
}
