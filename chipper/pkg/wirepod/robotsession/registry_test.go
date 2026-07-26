package robotsession

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
	"github.com/kercre123/wire-pod/chipper/pkg/vars"
)

func TestNewRegistry(t *testing.T) {
	r := NewRegistry()
	if r == nil {
		t.Fatal("NewRegistry returned nil")
	}
	if r.sessions == nil {
		t.Fatal("NewRegistry sessions map is nil")
	}
	if len(r.sessions) != 0 {
		t.Fatalf("NewRegistry sessions len = %d, want 0", len(r.sessions))
	}
}

func TestDropAllEmptyNoPanic(t *testing.T) {
	r := NewRegistry()
	// Must not panic on empty.
	r.DropAll()
	r.DropAll()

	// Nil registry is a no-op.
	var nilR *Registry
	nilR.DropAll()
	nilR.Drop("anything")
}

func TestDropEmptyNoPanic(t *testing.T) {
	r := NewRegistry()
	r.Drop("")
	r.Drop("00e20145")
	r.Drop("missing")
}

func TestNormalizeESN(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"00E20145", "00e20145"},
		{"  AbC  ", "abc"},
		{"", ""},
		{"   ", ""},
		{"00e20145", "00e20145"},
	}
	for _, tt := range tests {
		if got := normalizeESN(tt.in); got != tt.want {
			t.Errorf("normalizeESN(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestLookupBotEmptyESN(t *testing.T) {
	_, _, _, err := lookupBot("")
	if err == nil {
		t.Fatal("lookupBot empty ESN want error")
	}
	if !strings.Contains(err.Error(), "empty ESN") {
		t.Fatalf("error = %v, want empty ESN", err)
	}
	_, _, _, err = lookupBot("   ")
	if err == nil {
		t.Fatal("lookupBot whitespace ESN want error")
	}
}

func TestLookupBotNotFound(t *testing.T) {
	// Save/restore global BotInfo so we do not permanently mutate process state.
	prev := vars.BotInfo
	defer func() { vars.BotInfo = prev }()

	vars.BotInfo = vars.RobotInfoStore{}
	_, _, _, err := lookupBot("00e2dead")
	if err == nil {
		t.Fatal("lookupBot with empty BotInfo want not-found error")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Fatalf("error = %v, want not found", err)
	}
}

func TestLookupBotResolvesTargetAndGUID(t *testing.T) {
	prev := vars.BotInfo
	defer func() { vars.BotInfo = prev }()

	vars.BotInfo = vars.RobotInfoStore{
		GlobalGUID: "global-guid-fallback",
		Robots: []struct {
			Esn       string `json:"esn"`
			IPAddress string `json:"ip_address"`
			GUID      string `json:"guid"`
			Activated bool   `json:"activated"`
		}{
			{Esn: "00E2ABCD", IPAddress: "192.168.1.50", GUID: "per-robot-guid", Activated: true},
			{Esn: "00e2ef00", IPAddress: "10.0.0.9", GUID: "", Activated: true},
		},
	}

	// Case-insensitive match + own GUID.
	esn, target, guid, err := lookupBot("00e2abcd")
	if err != nil {
		t.Fatalf("lookupBot: %v", err)
	}
	if esn != "00e2abcd" {
		t.Fatalf("norm ESN = %q, want 00e2abcd", esn)
	}
	if target != "192.168.1.50:443" {
		t.Fatalf("target = %q, want 192.168.1.50:443", target)
	}
	if guid != "per-robot-guid" {
		t.Fatalf("guid = %q, want per-robot-guid", guid)
	}

	// Empty per-robot GUID falls back to GlobalGUID.
	_, target, guid, err = lookupBot("00E2EF00")
	if err != nil {
		t.Fatalf("lookupBot global guid: %v", err)
	}
	if target != "10.0.0.9:443" {
		t.Fatalf("target = %q", target)
	}
	if guid != "global-guid-fallback" {
		t.Fatalf("guid = %q, want global-guid-fallback", guid)
	}
}

func TestLookupBotEmptyIPOrGUID(t *testing.T) {
	prev := vars.BotInfo
	defer func() { vars.BotInfo = prev }()

	vars.BotInfo = vars.RobotInfoStore{
		Robots: []struct {
			Esn       string `json:"esn"`
			IPAddress string `json:"ip_address"`
			GUID      string `json:"guid"`
			Activated bool   `json:"activated"`
		}{
			{Esn: "00e2noip", IPAddress: "", GUID: "g"},
		},
	}
	_, _, _, err := lookupBot("00e2noip")
	if err == nil || !strings.Contains(err.Error(), "empty IPAddress") {
		t.Fatalf("want empty IPAddress error, got %v", err)
	}

	vars.BotInfo = vars.RobotInfoStore{
		GlobalGUID: "",
		Robots: []struct {
			Esn       string `json:"esn"`
			IPAddress string `json:"ip_address"`
			GUID      string `json:"guid"`
			Activated bool   `json:"activated"`
		}{
			{Esn: "00e2noguid", IPAddress: "1.2.3.4", GUID: ""},
		},
	}
	_, _, _, err = lookupBot("00e2noguid")
	if err == nil || !strings.Contains(err.Error(), "empty GUID") {
		t.Fatalf("want empty GUID error, got %v", err)
	}
}

func TestRegistryGetEmptyESN(t *testing.T) {
	r := NewRegistry()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	_, err := r.Get(ctx, "")
	if err == nil {
		t.Fatal("Get empty ESN want error")
	}
	_, err = r.Get(ctx, "   ")
	if err == nil {
		t.Fatal("Get whitespace ESN want error")
	}
}

func TestRegistryGetEmptyBotInfoFailsGracefully(t *testing.T) {
	prev := vars.BotInfo
	defer func() { vars.BotInfo = prev }()
	vars.BotInfo = vars.RobotInfoStore{}

	r := NewRegistry()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	s, err := r.Get(ctx, "00e2ghost")
	if err == nil {
		t.Fatal("Get with empty BotInfo want error (no dial)")
	}
	if s != nil {
		t.Fatal("Get failed but returned non-nil session")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Fatalf("error = %v, want not found", err)
	}
	// Registry must not retain a half-built session on lookup failure.
	if len(r.sessions) != 0 {
		t.Fatalf("sessions map len = %d after failed Get, want 0", len(r.sessions))
	}
}

func TestRegistryGetNilRegistry(t *testing.T) {
	var r *Registry
	ctx := context.Background()
	_, err := r.Get(ctx, "00e20145")
	if err == nil {
		t.Fatal("nil Registry Get want error")
	}
}

func TestRegistryDropRemovesSessionWithoutDial(t *testing.T) {
	// Inject a session that was never dialed (vector nil) so Close is offline-safe.
	r := NewRegistry()
	s := &Session{
		ESN:     "00e2test",
		Target:  "127.0.0.1:443",
		guid:    "test-guid",
		closeCh: make(chan struct{}),
		subs:    make(map[uint64]chan *vectorpb.Event),
	}
	r.sessions["00e2test"] = s

	r.Drop("00E2TEST") // case-insensitive key
	if len(r.sessions) != 0 {
		t.Fatalf("sessions after Drop = %d, want 0", len(r.sessions))
	}
	if !s.closed {
		t.Fatal("Drop should Close the session")
	}

	// Drop again is harmless.
	r.Drop("00e2test")
}

func TestRegistryDropAllClosesInjectedSessions(t *testing.T) {
	r := NewRegistry()
	s1 := &Session{ESN: "a", closeCh: make(chan struct{}), subs: make(map[uint64]chan *vectorpb.Event)}
	s2 := &Session{ESN: "b", closeCh: make(chan struct{}), subs: make(map[uint64]chan *vectorpb.Event)}
	r.sessions["a"] = s1
	r.sessions["b"] = s2

	r.DropAll()
	if len(r.sessions) != 0 {
		t.Fatalf("sessions after DropAll = %d, want 0", len(r.sessions))
	}
	if !s1.closed || !s2.closed {
		t.Fatal("DropAll should Close every session")
	}
	// Idempotent.
	r.DropAll()
}
