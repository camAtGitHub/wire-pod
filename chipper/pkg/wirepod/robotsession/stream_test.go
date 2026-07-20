package robotsession

import (
	"testing"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
)

func TestStateConnectionID(t *testing.T) {
	tests := []struct {
		name string
		esn  string
		want string
	}{
		{"lower", "00e20145", "wirepod-00e20145"},
		{"upper", "00E20145", "wirepod-00e20145"},
		{"mixed_space", "  AbC123  ", "wirepod-abc123"},
		{"empty", "", "wirepod-"},
		{"spaces_only", "   ", "wirepod-"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := StateConnectionID(tt.esn)
			if got != tt.want {
				t.Fatalf("StateConnectionID(%q) = %q, want %q", tt.esn, got, tt.want)
			}
		})
	}
}

func TestFaceConnectionID(t *testing.T) {
	tests := []struct {
		name string
		esn  string
		want string
	}{
		{"lower", "00e20145", "wirepod-face-00e20145"},
		{"upper", "00E20145", "wirepod-face-00e20145"},
		{"mixed_space", "  AbC123  ", "wirepod-face-abc123"},
		{"empty", "", "wirepod-face-"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := FaceConnectionID(tt.esn)
			if got != tt.want {
				t.Fatalf("FaceConnectionID(%q) = %q, want %q", tt.esn, got, tt.want)
			}
		})
	}
}

func TestConnectionIDForMatchesState(t *testing.T) {
	esn := "00E2ABCD"
	if connectionIDFor(esn) != StateConnectionID(esn) {
		t.Fatalf("connectionIDFor != StateConnectionID for %q", esn)
	}
	// Face id must differ from primary state id.
	if FaceConnectionID(esn) == StateConnectionID(esn) {
		t.Fatal("FaceConnectionID must not equal StateConnectionID")
	}
	// Both non-empty for a real ESN (gateway primary safety).
	if StateConnectionID(esn) == "" || StateConnectionID(esn) == "wirepod-" {
		t.Fatal("StateConnectionID empty for non-empty ESN")
	}
	if FaceConnectionID(esn) == "" || FaceConnectionID(esn) == "wirepod-face-" {
		t.Fatal("FaceConnectionID empty for non-empty ESN")
	}
}

func TestIsOnCharger(t *testing.T) {
	onCharger := uint32(vectorpb.RobotStatus_ROBOT_STATUS_IS_ON_CHARGER)
	calm := uint32(vectorpb.RobotStatus_ROBOT_STATUS_CALM_POWER_MODE)

	tests := []struct {
		name   string
		rs     *vectorpb.RobotState
		want   bool
	}{
		{"nil", nil, false},
		{"zero", &vectorpb.RobotState{Status: 0}, false},
		{"on_charger", &vectorpb.RobotState{Status: onCharger}, true},
		{"calm_only", &vectorpb.RobotState{Status: calm}, false},
		{"both", &vectorpb.RobotState{Status: onCharger | calm}, true},
		{"other_bits", &vectorpb.RobotState{Status: 1 | 2 | 4}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsOnCharger(tt.rs); got != tt.want {
				t.Fatalf("IsOnCharger(%v) = %v, want %v", tt.rs, got, tt.want)
			}
		})
	}
}

func TestIsCalmPower(t *testing.T) {
	onCharger := uint32(vectorpb.RobotStatus_ROBOT_STATUS_IS_ON_CHARGER)
	calm := uint32(vectorpb.RobotStatus_ROBOT_STATUS_CALM_POWER_MODE)

	tests := []struct {
		name string
		rs   *vectorpb.RobotState
		want bool
	}{
		{"nil", nil, false},
		{"zero", &vectorpb.RobotState{Status: 0}, false},
		{"calm", &vectorpb.RobotState{Status: calm}, true},
		{"charger_only", &vectorpb.RobotState{Status: onCharger}, false},
		{"both", &vectorpb.RobotState{Status: onCharger | calm}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsCalmPower(tt.rs); got != tt.want {
				t.Fatalf("IsCalmPower(%v) = %v, want %v", tt.rs, got, tt.want)
			}
		})
	}
}

func TestSessionOnChargerCalmPowerFromCache(t *testing.T) {
	s := &Session{ESN: "00e20145"}
	if s.OnCharger() || s.CalmPower() || s.LastRobotState() != nil {
		t.Fatal("empty session should report no state / not on charger / not calm")
	}

	onCharger := uint32(vectorpb.RobotStatus_ROBOT_STATUS_IS_ON_CHARGER)
	calm := uint32(vectorpb.RobotStatus_ROBOT_STATUS_CALM_POWER_MODE)
	s.storeRobotState(&vectorpb.RobotState{Status: onCharger | calm})

	if !s.OnCharger() {
		t.Fatal("OnCharger want true")
	}
	if !s.CalmPower() {
		t.Fatal("CalmPower want true")
	}
	if s.LastRobotState() == nil {
		t.Fatal("LastRobotState want non-nil")
	}

	// Nil session helpers are safe.
	var nilS *Session
	if nilS.LastRobotState() != nil || nilS.OnCharger() || nilS.CalmPower() {
		t.Fatal("nil Session helpers should be safe false/nil")
	}
}

func TestNextBackoff(t *testing.T) {
	if got := nextBackoff(stateStreamBackoffStart); got != 4*time.Second {
		t.Fatalf("nextBackoff(2s) = %v, want 4s", got)
	}
	// Caps at stateStreamBackoffCap (30s).
	if got := nextBackoff(stateStreamBackoffCap); got != stateStreamBackoffCap {
		t.Fatalf("nextBackoff(cap) = %v, want %v", got, stateStreamBackoffCap)
	}
	if got := nextBackoff(20 * time.Second); got != stateStreamBackoffCap {
		t.Fatalf("nextBackoff(20s) = %v, want %v", got, stateStreamBackoffCap)
	}
}

func TestRobotStatusConstantsMatchSensorPatch(t *testing.T) {
	// Flag values from vectorpb / add-sensor-reactions.py (bit masks).
	if vectorpb.RobotStatus_ROBOT_STATUS_IS_ON_CHARGER != 4096 {
		t.Fatalf("IS_ON_CHARGER = %d, want 4096", vectorpb.RobotStatus_ROBOT_STATUS_IS_ON_CHARGER)
	}
	if vectorpb.RobotStatus_ROBOT_STATUS_CALM_POWER_MODE != 1024 {
		t.Fatalf("CALM_POWER_MODE = %d, want 1024", vectorpb.RobotStatus_ROBOT_STATUS_CALM_POWER_MODE)
	}
}
