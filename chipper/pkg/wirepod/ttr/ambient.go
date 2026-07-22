package wirepod_ttr

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vector"
	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
	"github.com/kercre123/wire-pod/chipper/pkg/vars"
	"github.com/kercre123/wire-pod/chipper/pkg/wirepod/robotsession"
)

// Ambient awareness: whenever Vector is awake and free - not mid-conversation
// and not in his night-hours sleep window - he periodically takes a silent
// camera frame and lets the multimodal model decide whether anything is
// genuinely new. He does this whether or not he is docked: being on the
// charger no longer blocks observation, only being asleep does. Almost always
// nothing happens. On real novelty he speaks a short line and vector-ai
// stores the observation so he can discuss it later.
//
// Restraint is the whole point: a desk barely changes, so the model is told
// its default answer is "nothing", a multi-minute interval keeps glances
// rare, and a post-reaction cooldown stops him remarking again straight away.
//
// All robot I/O goes through robotsession (shared channel per ESN).

const (
	// How often Vector glances around when idle. He only SPEAKS on genuine
	// novelty, so this is the latency to NOTICE a change, not how often he
	// talks. Longer = calmer and less GPU churn (each glance is a vision call
	// that keeps the model warm in VRAM).
	ambientInterval = 3 * time.Minute

	// After Vector reacts to something, stay silent at least this long before
	// reacting to anything again.
	ambientReactCooldown = 15 * time.Minute

	// Skip a glance if a voice interaction happened within this window.
	ambientVoiceCooldown = 2 * time.Minute

	// No ambient activity during these hours (24h clock) - Vector's presumed
	// sleep window, and the sole "asleep" gate now that docking no longer
	// blocks observation. The resulting overnight gap in /v1/ambient calls is
	// also what vector-ai uses to expire quiet mode (a sleep cycle has passed).
	// Tune these to match when Vector actually sleeps.
	ambientNightStart = 23 // 11pm
	ambientNightEnd   = 7  // 7am

	// How often, when idle, Vector briefly probes for a known face to greet.
	// Each probe is a short secondary face EventStream via Session.ProbeFace
	// (≤6s) — never continuous.
	greetingInterval = 2 * time.Minute
)

// lastVoiceActivity is the unix time of the most recent voice interaction,
// set by MarkVoiceActivity (called from the face probe at the start of every
// voice request) so the ambient loop can stay out of the way.
var lastVoiceActivity atomic.Int64

// lastAmbientReaction is the unix time Vector last spoke an ambient reaction.
var lastAmbientReaction atomic.Int64

// MarkVoiceActivity records that a voice interaction is happening right now.
func MarkVoiceActivity() {
	lastVoiceActivity.Store(time.Now().Unix())
}

func recentlyConversed() bool {
	last := lastVoiceActivity.Load()
	return last != 0 && time.Now().Unix()-last < int64(ambientVoiceCooldown/time.Second)
}

func ambientInNightHours() bool {
	h := time.Now().Hour()
	if ambientNightStart > ambientNightEnd {
		return h >= ambientNightStart || h < ambientNightEnd
	}
	return h >= ambientNightStart && h < ambientNightEnd
}

func ambientReactionOnCooldown() bool {
	last := lastAmbientReaction.Load()
	return last != 0 && time.Now().Unix()-last < int64(ambientReactCooldown/time.Second)
}

// StartAmbientLoop launches the ambient observation and proactive-greeting
// loops per enrolled robot. Call once at chipper startup.
func StartAmbientLoop() {
	time.Sleep(30 * time.Second) // let chipper finish init and bots load
	for _, bot := range vars.BotInfo.Robots {
		go runAmbientLoop(bot.Esn)
		go runGreetingLoop(bot.Esn)
	}
}

func runAmbientLoop(esn string) {
	fmt.Printf("[ambient] starting ambient loop for %s (robotsession)\n", esn)
	failStreak := 0
	for {
		// Failure backoff: when glances keep failing (robot asleep, link down,
		// gateway wedged) poke him less often. 3m -> 6m -> 12m -> 24m, reset on
		// the first success.
		sleep := ambientInterval
		if failStreak > 0 {
			shift := failStreak
			if shift > 3 {
				shift = 3
			}
			sleep = ambientInterval * time.Duration(1<<shift)
		}
		time.Sleep(sleep)
		// Idle gate: glance around whenever Vector is awake and free. Being
		// docked is fine - only night hours (asleep) and an in-flight
		// conversation hold him back.
		if recentlyConversed() {
			continue
		}
		if ambientInNightHours() {
			continue
		}
		if ambientReactionOnCooldown() {
			continue
		}
		if ambientObserveOnce(esn) {
			failStreak = 0
		} else {
			failStreak++
		}
	}
}

// askVectorAIAmbient sends a camera frame to vector-ai and returns the line
// Vector should speak. Empty string means "nothing worth saying" - the
// overwhelmingly common case.
func askVectorAIAmbient(jpeg []byte) string {
	payload, _ := json.Marshal(map[string]string{
		"image": base64.StdEncoding.EncodeToString(jpeg),
	})
	client := &http.Client{Timeout: 35 * time.Second}
	resp, err := client.Post(vectorAIBase+"/v1/ambient", "application/json", bytes.NewReader(payload))
	if err != nil {
		fmt.Printf("[ambient] vector-ai call failed: %v\n", err)
		return ""
	}
	defer resp.Body.Close()
	var result struct {
		Text  string `json:"text"`
		Quiet bool   `json:"quiet"`
		Error string `json:"error,omitempty"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		fmt.Printf("[ambient] vector-ai bad json: %v\n", err)
		return ""
	}
	if result.Error != "" {
		fmt.Printf("[ambient] vector-ai returned error: %s\n", result.Error)
	}
	return result.Text
}

// ambientObserveOnce takes one silent photo via Session.Unary, asks vector-ai
// whether anything is new, and speaks the reaction if there is one. Returns
// false when the robot couldn't be reached or photographed, so the caller can
// back off. Returns true (no backoff) when we deliberately skip - e.g. Vector
// is in calm/sleep power mode where camera RPCs hang to deadline.
func ambientObserveOnce(esn string) bool {
	// Calm/sleep: vision stack is powered down. Sensor loop tracks this bit
	// live; only trust it when robot_state is fresh.
	if IsCalmPowerMode() {
		return true
	}
	if robotsession.Default == nil {
		fmt.Printf("[ambient] robotsession.Default nil for %s\n", esn)
		return false
	}

	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	sess, err := robotsession.Default.Get(ctx, esn)
	if err != nil {
		fmt.Printf("[ambient] session get failed for %s: %v\n", esn, err)
		return false
	}
	// Ensure state stream is up so IsOnCharger / calm flags stay fresh.
	_ = sess.StartStateStream(ctx)

	var jpeg []byte
	err = sess.Unary(ctx, func(ctx context.Context, robot *vector.Vector) error {
		// CaptureSingleImage on Vector's gateway: enables streaming, waits for
		// one full JPEG, then disables. One RPC, one dedicated budget.
		imgCtx, imgCancel := context.WithTimeout(ctx, 30*time.Second)
		defer imgCancel()
		img, capErr := robot.Conn.CaptureSingleImage(imgCtx, &vectorpb.CaptureSingleImageRequest{
			EnableHighResolution: false,
		})
		if capErr != nil || img == nil || len(img.Data) == 0 {
			if capErr == nil {
				capErr = fmt.Errorf("empty image")
			}
			return capErr
		}
		jpeg = img.Data
		return nil
	})
	if err != nil {
		fmt.Printf("[ambient] image capture failed for %s: %v\n", esn, err)
		return false
	}

	line := askVectorAIAmbient(jpeg)
	if line == "" {
		return true // nothing novel - the overwhelmingly common case
	}

	// Re-check: a conversation may have started while we were thinking. The
	// observation is already stored by vector-ai, so Vector can still mention
	// it later - we just don't speak over the user now.
	if recentlyConversed() {
		fmt.Printf("[ambient] suppressing reaction (conversation in progress): %q\n", line)
		return true
	}

	fmt.Printf("[ambient] reaction: %q\n", line)
	lastAmbientReaction.Store(time.Now().Unix())
	// Off the charger, Vector physically investigates before commenting;
	// docked, he simply speaks (we never drive him off his pod).
	onCharger := sess.OnCharger()
	if sess.LastRobotState() == nil {
		onCharger = IsOnCharger()
	}
	ambientReact(esn, line, !onCharger)
	return true
}

// ambientReact makes Vector react via Session.WithControl: optionally a brief
// investigative move, then SayText, all under one cancelable lease.
func ambientReact(esn, text string, investigate bool) {
	if robotsession.Default == nil {
		fmt.Printf("[ambient] robotsession.Default nil; cannot speak\n")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	sess, err := robotsession.Default.Get(ctx, esn)
	if err != nil {
		fmt.Printf("[ambient] session get failed: %v\n", err)
		return
	}
	err = sess.WithControl(ctx, robotsession.ControlOptions{Timeout: 40 * time.Second},
		func(ctx context.Context, robot *vector.Vector) error {
			if investigate {
				ambientInvestigateMove(ctx, robot)
			}
			// Raise to desired speech volume for this phrase (same as SayText(esn)).
			// After investigate so motion does not burn the hold window.
			SpeechVolumeHoldFor(esn, EstimateSpeechDuration(text))
			_, sayErr := robot.Conn.SayText(ctx, &vectorpb.SayTextRequest{
				Text:           text,
				UseVectorVoice: true,
				DurationScalar: 1.0,
			})
			if sayErr != nil {
				return sayErr
			}
			// Brief pause so audio tail is not cut by control release.
			select {
			case <-ctx.Done():
			case <-time.After(500 * time.Millisecond):
			}
			return nil
		})
	if err != nil {
		fmt.Printf("[ambient] react failed: %v\n", err)
		return
	}
	// Count ambient speech as voice activity so workday/greeting suppress
	// windows and other loops stay clear (avoids ambient→workday double-speak).
	MarkVoiceActivity()
}

// ambientInvestigateMove is a brief, modest "I noticed something" beat - a
// curious tilt of the head and a short approach toward what Vector saw. It is
// deliberately small, not navigation. Behavior control must already be held,
// and Vector must be off the charger.
func ambientInvestigateMove(ctx context.Context, robot *vector.Vector) {
	robot.Conn.SetHeadAngle(ctx, &vectorpb.SetHeadAngleRequest{
		AngleRad:          0.30,
		MaxSpeedRadPerSec: 2.0,
		AccelRadPerSec2:   10.0,
		DurationSec:       0.4,
	})
	robot.Conn.DriveStraight(ctx, &vectorpb.DriveStraightRequest{
		SpeedMmps:           50,
		DistMm:              35,
		ShouldPlayAnimation: true,
	})
}

// runGreetingLoop periodically, when Vector is idle, briefly probes for a known
// face via Session.ProbeFace. If someone he knows has come into view, vector-ai
// decides whether a greeting is warranted; if so, Vector says it unprompted.
func runGreetingLoop(esn string) {
	fmt.Printf("[greeting] starting proactive-greeting loop for %s\n", esn)
	failStreak := 0
	for {
		// Same failure backoff as the ambient loop: 2m -> 4m -> 8m -> 16m,
		// reset on the first successful connect.
		sleep := greetingInterval
		if failStreak > 0 {
			shift := failStreak
			if shift > 3 {
				shift = 3
			}
			sleep = greetingInterval * time.Duration(1<<shift)
		}
		time.Sleep(sleep)
		if recentlyConversed() || ambientInNightHours() {
			continue
		}
		faceID, name := probeForKnownFace(esn)
		if faceID <= 0 {
			// Probe completed (possibly empty) — count as success for backoff
			// only when robotsession is ready; nil registry keeps failing.
			if robotsession.Default == nil {
				failStreak++
			} else {
				failStreak = 0
			}
			continue
		}
		failStreak = 0
		line := askVectorAIGreeting(faceID, name)
		if line == "" || recentlyConversed() {
			continue
		}
		fmt.Printf("[greeting] %s -> %q\n", name, line)
		MarkVoiceActivity() // a greeting counts as an interaction - keep loops clear
		ambientReact(esn, line, false)
	}
}

// probeForKnownFace uses Session.ProbeFace (≤6s secondary face stream) and
// returns the first enrolled (named) face, or (0, "") if none.
func probeForKnownFace(esn string) (int32, string) {
	if robotsession.Default == nil {
		return 0, ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	sess, err := robotsession.Default.Get(ctx, esn)
	if err != nil {
		fmt.Printf("[greeting] session get failed for %s: %v\n", esn, err)
		return 0, ""
	}
	faceID, name, _, err := sess.ProbeFace(ctx, 6*time.Second)
	if err != nil {
		fmt.Printf("[greeting] ProbeFace failed for %s: %v\n", esn, err)
		return 0, ""
	}
	if faceID > 0 && name != "" {
		NoteAnyFaceSeen()
		return faceID, name
	}
	return 0, ""
}

// askVectorAIGreeting asks vector-ai whether to greet this person and for the
// line. Empty string means "do not greet" (e.g. they were seen recently).
func askVectorAIGreeting(faceID int32, name string) string {
	payload, _ := json.Marshal(map[string]interface{}{
		"face_id": faceID,
		"name":    name,
	})
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Post(vectorAIBase+"/v1/proactive_greeting", "application/json", bytes.NewReader(payload))
	if err != nil {
		fmt.Printf("[greeting] vector-ai call failed: %v\n", err)
		return ""
	}
	defer resp.Body.Close()
	var result struct {
		Text  string `json:"text"`
		Error string `json:"error,omitempty"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		fmt.Printf("[greeting] vector-ai bad json: %v\n", err)
		return ""
	}
	return result.Text
}
