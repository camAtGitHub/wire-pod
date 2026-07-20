package wirepod_ttr

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
)

func TestDecideWakeWord_Matrix(t *testing.T) {
	start := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	mutedUntil := start.Add(10 * time.Second).UnixNano()

	cases := []struct {
		name  string
		now   time.Time
		muted int64
		want  wakeWordDecision
	}{
		{
			name:  "within grace, not muted",
			now:   start.Add(2 * time.Second),
			muted: 0,
			want:  wakeWordIgnoreGrace,
		},
		{
			name:  "within grace, muted also set — grace wins",
			now:   start.Add(1 * time.Second),
			muted: mutedUntil,
			want:  wakeWordIgnoreGrace,
		},
		{
			name:  "after grace, muted",
			now:   start.Add(6 * time.Second),
			muted: mutedUntil,
			want:  wakeWordIgnoreMute,
		},
		{
			name:  "after grace, not muted",
			now:   start.Add(6 * time.Second),
			muted: 0,
			want:  wakeWordInterrupt,
		},
		{
			name:  "after grace, mute expired",
			now:   start.Add(11 * time.Second),
			muted: mutedUntil,
			want:  wakeWordInterrupt,
		},
		{
			name:  "exactly at grace boundary interrupts if not muted",
			now:   start.Add(wakeWordGrace),
			muted: 0,
			want:  wakeWordInterrupt,
		},
		{
			name:  "just under grace still ignores",
			now:   start.Add(wakeWordGrace - time.Nanosecond),
			muted: 0,
			want:  wakeWordIgnoreGrace,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := decideWakeWord(tc.now, start, tc.muted)
			if got != tc.want {
				t.Fatalf("decideWakeWord = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsBackButtonPressed(t *testing.T) {
	if isBackButtonPressed(0) {
		t.Fatal("zero status should not be button")
	}
	if !isBackButtonPressed(uint32(vectorpb.RobotStatus_ROBOT_STATUS_IS_BUTTON_PRESSED)) {
		t.Fatal("IS_BUTTON_PRESSED bit should interrupt")
	}
	// Combined with other bits still true.
	combined := uint32(vectorpb.RobotStatus_ROBOT_STATUS_IS_BUTTON_PRESSED) | 1
	if !isBackButtonPressed(combined) {
		t.Fatal("button bit with others should still be true")
	}
	if isBackButtonPressed(1) {
		t.Fatal("unrelated bit should not be button")
	}
}

func TestTouchSpikeBoundaries(t *testing.T) {
	baseline := uint32(100)

	// At or under baseline+50 does not count.
	if c := nextTouchSpikeCount(0, baseline+50, baseline); c != 0 {
		t.Fatalf("at delta boundary raw=%d count=%d want 0", baseline+50, c)
	}
	if c := nextTouchSpikeCount(3, baseline+50, baseline); c != 0 {
		t.Fatalf("non-spike should reset count, got %d", c)
	}
	// Above baseline+50 increments.
	if c := nextTouchSpikeCount(0, baseline+51, baseline); c != 1 {
		t.Fatalf("spike count want 1 got %d", c)
	}
	if c := nextTouchSpikeCount(5, baseline+100, baseline); c != 6 {
		t.Fatalf("spike count want 6 got %d", c)
	}

	// Interrupt after > valsAboveValueMax consecutive spikes.
	if touchShouldInterrupt(valsAboveValueMax) {
		t.Fatalf("count==%d should not interrupt yet", valsAboveValueMax)
	}
	if !touchShouldInterrupt(valsAboveValueMax + 1) {
		t.Fatalf("count==%d should interrupt", valsAboveValueMax+1)
	}
}

func TestSetAndIsWakeWordMuted(t *testing.T) {
	// Isolate from other tests by overwriting deadline.
	setWakeWordMutedUntil(time.Now().Add(-time.Second))
	if isWakeWordMuted(time.Now()) {
		t.Fatal("expired mute should be false")
	}
	setWakeWordMutedUntil(time.Now().Add(6 * time.Second))
	if !isWakeWordMuted(time.Now()) {
		t.Fatal("active mute should be true")
	}
	// Clear for other tests (zero time stores 0).
	setWakeWordMutedUntil(time.Time{})
	if isWakeWordMuted(time.Now()) {
		t.Fatal("cleared mute deadline should not mute now")
	}
}

func TestSignalSpeakInterruptNonBlocking(t *testing.T) {
	stop := make(chan bool, 1)
	signalSpeakInterrupt(stop)
	select {
	case <-stop:
	default:
		t.Fatal("expected stop signal")
	}
	// Second signal must not block when buffer full / unbuffered with no receiver.
	stop2 := make(chan bool) // unbuffered
	done := make(chan struct{})
	go func() {
		signalSpeakInterrupt(stop2)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("signalSpeakInterrupt blocked on unbuffered channel")
	}
}

func TestPerformActionsRespectsCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// nil robot is never reached if stopCtx is already cancelled.
	ok := PerformActions(nil, []RobotAction{{Action: ActionSayText, Parameter: "hi"}}, nil, ctx)
	if ok {
		t.Fatal("expected false (stopped) when context already cancelled")
	}
}

func TestInterruptSourceHasNoRobotObservedFace(t *testing.T) {
	// Static regression: face must not live on the long interrupt path.
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	interruptPath := filepath.Join(filepath.Dir(thisFile), "kgsim_interrupt.go")
	data, err := os.ReadFile(interruptPath)
	if err != nil {
		t.Fatalf("read interrupt: %v", err)
	}
	src := string(data)
	if strings.Contains(src, "robot_observed_face") {
		t.Fatal("kgsim_interrupt.go must not reference robot_observed_face")
	}
	if strings.Contains(src, "Event_RobotObservedFace") {
		t.Fatal("kgsim_interrupt.go must not handle Event_RobotObservedFace")
	}
	// Positive: face is documented as ProbeFace-only.
	if !strings.Contains(src, "ProbeFace") && !strings.Contains(src, "ObserveFaceBriefly") {
		t.Fatal("expected doc mention of ObserveFaceBriefly/ProbeFace")
	}
}

func TestStreamLongWhitelistNoFaceFirehose(t *testing.T) {
	// robotsession long stream must not whitelist robot_observed_face in state List.
	// ProbeFace may still open a short secondary stream — check StartStateStream area.
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	// ttr -> wirepod -> pkg -> chipper; robotsession is sibling of ttr under wirepod
	streamPath := filepath.Join(filepath.Dir(thisFile), "..", "robotsession", "stream.go")
	data, err := os.ReadFile(streamPath)
	if err != nil {
		t.Fatalf("read stream.go: %v", err)
	}
	src := string(data)
	// Crude but stable: the long whitelist line must be robot_state + wake_word only.
	if !strings.Contains(src, `List: []string{"robot_state", "wake_word"}`) {
		t.Fatal("expected long stream whitelist robot_state, wake_word only")
	}
}
