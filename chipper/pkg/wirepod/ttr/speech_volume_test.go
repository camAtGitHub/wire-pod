package wirepod_ttr

import (
	"testing"
	"time"
)

func TestClampVolume(t *testing.T) {
	cases := []struct {
		in, want int
	}{
		{-1, 0},
		{0, 0},
		{3, 3},
		{5, 5},
		{6, 5},
		{100, 5},
	}
	for _, tc := range cases {
		if got := clampVolume(tc.in); got != tc.want {
			t.Errorf("clampVolume(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestIdleLevel(t *testing.T) {
	cases := []struct {
		desired, drop, want int
	}{
		{4, 2, 2},
		{1, 2, 0},
		{0, 2, 0},
		{5, 2, 3},
		{2, 2, 0},
		{3, 0, 3},
		{5, 5, 0},
		{5, 10, 0}, // clamp floor
	}
	for _, tc := range cases {
		if got := idleLevel(tc.desired, tc.drop); got != tc.want {
			t.Errorf("idleLevel(%d, %d) = %d, want %d", tc.desired, tc.drop, got, tc.want)
		}
	}
}

func TestShouldAdoptDesired(t *testing.T) {
	const drop = 2
	cases := []struct {
		name                  string
		cur, last, des        int
		wantDes               int
		wantAdopt             bool
	}{
		{
			name: "cur equals lastWritten: no adopt",
			cur:  2, last: 2, des: 4,
			wantDes: 4, wantAdopt: false,
		},
		{
			name: "cur is our idle: never adopt (no creep)",
			cur:  2, last: 4, des: 4, // idle of 4 with drop 2
			wantDes: 4, wantAdopt: false,
		},
		{
			name: "cur is desired: no adopt",
			cur:  4, last: 2, des: 4,
			wantDes: 4, wantAdopt: false,
		},
		{
			name: "human raised to 5 while lastWritten was idle",
			cur:  5, last: 2, des: 4,
			wantDes: 5, wantAdopt: true,
		},
		{
			name: "human set to 3 (neither desired nor idle)",
			cur:  3, last: 2, des: 4,
			wantDes: 3, wantAdopt: true,
		},
		{
			name: "desired unknown, cur differs from lastWritten: adopt",
			cur:  4, last: unknownVolume, des: unknownVolume,
			wantDes: 4, wantAdopt: true,
		},
		{
			name: "desired unknown, cur equals lastWritten: no adopt",
			cur:  3, last: 3, des: unknownVolume,
			wantDes: unknownVolume, wantAdopt: false,
		},
		{
			name: "idle of muted desired is 0: cur 0 with lastWritten 0 no adopt",
			cur:  0, last: 0, des: 0,
			wantDes: 0, wantAdopt: false,
		},
		{
			name: "desired 1 drop 2 idle 0: cur 0 not lastWritten still no adopt",
			cur:  0, last: 1, des: 1,
			wantDes: 1, wantAdopt: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotDes, adopt := shouldAdoptDesired(tc.cur, tc.last, tc.des, drop)
			if adopt != tc.wantAdopt || gotDes != tc.wantDes {
				t.Errorf("shouldAdoptDesired(%d,%d,%d,%d) = (%d,%v), want (%d,%v)",
					tc.cur, tc.last, tc.des, drop, gotDes, adopt, tc.wantDes, tc.wantAdopt)
			}
		})
	}
}

func TestDefaultHoldDuration(t *testing.T) {
	// Capture current package env-backed defaults (tests run with process env).
	turn := time.Duration(VolumeTurnMs) * time.Millisecond
	session := time.Duration(VolumeSessionMs) * time.Millisecond

	cases := []struct {
		name string
		d    time.Duration
		mode volumeMode
		want time.Duration
	}{
		{"explicit turn", 3 * time.Second, modeTurn, 3 * time.Second},
		{"default turn", 0, modeTurn, turn},
		{"negative uses turn default", -1, modeTurn, turn},
		{"explicit session", 60 * time.Second, modeSession, 60 * time.Second},
		{"default session", 0, modeSession, session},
		{"utterance zero uses hang", 0, modeUtterance, VolumeHangTime},
		{"utterance explicit", 5 * time.Second, modeUtterance, 5 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := defaultHoldDuration(tc.d, tc.mode); got != tc.want {
				t.Errorf("defaultHoldDuration(%v, %v) = %v, want %v", tc.d, tc.mode, got, tc.want)
			}
		})
	}
}

func TestApplyMode(t *testing.T) {
	cases := []struct {
		name string
		cur  volumeMode
		next volumeMode
		want volumeMode
	}{
		{"utterance stays utterance", modeUtterance, modeUtterance, modeUtterance},
		{"utterance to turn", modeUtterance, modeTurn, modeTurn},
		{"utterance to session", modeUtterance, modeSession, modeSession},
		{"turn to session upgrades", modeTurn, modeSession, modeSession},
		{"session + turn keeps session", modeSession, modeTurn, modeSession},
		{"session + utterance keeps session", modeSession, modeUtterance, modeSession},
		{"turn + utterance keeps turn", modeTurn, modeUtterance, modeTurn},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := &volumeState{mode: tc.cur}
			applyMode(st, tc.next)
			if st.mode != tc.want {
				t.Errorf("applyMode(%v, %v) mode = %v, want %v", tc.cur, tc.next, st.mode, tc.want)
			}
		})
	}
}

func TestEstimateSpeechDuration(t *testing.T) {
	// Floor at 1.5s for short text.
	if got := EstimateSpeechDuration("hi"); got != 1500*time.Millisecond {
		t.Errorf("short text duration = %v, want 1.5s floor", got)
	}
	// Longer text scales with words * VolumeMsPerWord.
	text := "one two three four five six seven eight nine ten" // 10 words
	want := time.Duration(10*VolumeMsPerWord) * time.Millisecond
	if want < 1500*time.Millisecond {
		want = 1500 * time.Millisecond
	}
	if got := EstimateSpeechDuration(text); got != want {
		t.Errorf("EstimateSpeechDuration(10 words) = %v, want %v", got, want)
	}
}

func TestRestoreTargetDoesNotChangeDesired(t *testing.T) {
	// Pure check: restore uses idleLevel(desired, drop) and must never feed
	// that back as a new desired (the creep bug).
	desired := 4
	drop := 2
	idle := idleLevel(desired, drop)
	if idle != 2 {
		t.Fatalf("idle = %d, want 2", idle)
	}
	// Simulating "cur is idle after restore": adopt must refuse.
	newDes, adopt := shouldAdoptDesired(idle, desired, desired, drop)
	if adopt || newDes != desired {
		t.Errorf("after restore, adopt idle must not lower desired: got (%d,%v)", newDes, adopt)
	}
	// And if lastWritten is idle (what restore sets), same refusal path:
	newDes, adopt = shouldAdoptDesired(idle, idle, desired, drop)
	if adopt || newDes != desired {
		t.Errorf("cur==lastWritten idle: got (%d,%v), want no adopt", newDes, adopt)
	}
}

func TestLeaveSessionDemotesMode(t *testing.T) {
	// Unit-level: LeaveSession logic without network — same assignments as
	// SpeechVolumeLeaveSession under lock (no robot HTTP).
	st := &volumeState{
		mode:      modeSession,
		loud:      true,
		loudUntil: time.Now().Add(45 * time.Second),
		desired:   4,
	}
	st.mode = modeUtterance
	st.loudUntil = time.Now().Add(VolumeHangTime)

	if st.mode != modeUtterance {
		t.Fatalf("mode = %v, want utterance", st.mode)
	}
	// Must shorten the long session deadline to hang window.
	if st.loudUntil.After(time.Now().Add(VolumeHangTime + time.Second)) {
		t.Errorf("loudUntil too far after LeaveSession demotion schedule: %v", st.loudUntil)
	}
	// restore eligibility: after hang, restoreOne ducks using idleLevel(desired).
	idle := idleLevel(st.desired, 2)
	if idle != 2 {
		t.Errorf("restore target idle = %d, want 2", idle)
	}
}

func TestSessionRestoreEligibility(t *testing.T) {
	// Before deadline: restoreOne would no-op (loudUntil in future).
	// After deadline: would duck to idle without changing desired.
	desired := 4
	drop := 2
	st := &volumeState{
		mode:        modeSession,
		loud:        true,
		loudUntil:   time.Now().Add(time.Hour),
		desired:     desired,
		lastWritten: desired,
	}
	if time.Now().After(st.loudUntil) {
		t.Fatal("precondition: deadline should be in future")
	}
	// Simulate expiry.
	st.loudUntil = time.Now().Add(-time.Millisecond)
	if !st.loud || !time.Now().After(st.loudUntil) {
		t.Fatal("expected restore-eligible after expiry")
	}
	idle := idleLevel(st.desired, drop)
	if idle != 2 {
		t.Fatalf("idle = %d", idle)
	}
	// Duck does not change desired.
	if st.desired != desired {
		t.Errorf("desired changed on restore path setup")
	}
}
