package wirepod_ttr

import (
	"os"
	"strings"
	"testing"
)

// TestAmbientReactHoldsVolumeBeforeSay is a source invariant: ambientReact must
// raise desired speech volume (SpeechVolumeHoldFor + EstimateSpeechDuration)
// before Conn.SayText. Without this, ambient / greeting / behavior-tick lines
// stay at idle duck. Placement must be after investigate so motion does not
// burn the loudUntil window.
func TestAmbientReactHoldsVolumeBeforeSay(t *testing.T) {
	src, err := os.ReadFile("ambient.go")
	if err != nil {
		t.Fatalf("read ambient.go: %v", err)
	}
	text := string(src)

	const fn = "func ambientReact("
	fnIdx := strings.Index(text, fn)
	if fnIdx < 0 {
		t.Fatal("ambient.go: ambientReact not found")
	}
	// Limit to this function: next top-level func after ambientReact.
	rest := text[fnIdx:]
	// ambientInvestigateMove follows ambientReact in the live file.
	end := strings.Index(rest[len(fn):], "\nfunc ")
	if end < 0 {
		end = len(rest) - len(fn)
	}
	body := rest[:len(fn)+end]

	hold := strings.Index(body, "SpeechVolumeHoldFor(esn, EstimateSpeechDuration(text))")
	if hold < 0 {
		t.Fatal("ambientReact must call SpeechVolumeHoldFor(esn, EstimateSpeechDuration(text))")
	}
	say := strings.Index(body, "robot.Conn.SayText")
	if say < 0 {
		t.Fatal("ambientReact must call robot.Conn.SayText")
	}
	if hold > say {
		t.Fatal("SpeechVolumeHoldFor must run before robot.Conn.SayText (else speech stays ducked)")
	}
	invest := strings.Index(body, "ambientInvestigateMove")
	if invest >= 0 && invest > hold {
		t.Fatal("SpeechVolumeHoldFor must run after ambientInvestigateMove when investigate is true")
	}
}
