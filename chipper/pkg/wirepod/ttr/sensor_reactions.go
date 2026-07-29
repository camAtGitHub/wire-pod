package wirepod_ttr

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
	"github.com/kercre123/wire-pod/chipper/pkg/vars"
	"github.com/kercre123/wire-pod/chipper/pkg/wirepod/robotsession"
)

// Sensor reactions: Vector reacts to pickup, putdown, and pet/touch events
// even when no voice interaction is in flight. robot_state is delivered via
// robotsession's long EventStream (StartStateStream + SubscribeState) — this
// loop never calls vector.New or opens its own stream. Rising edges of the
// relevant state bits trigger a short spoken phrase via SayText(esn, …).
// Per-event + global cooldowns prevent spam. Face identity is never subscribed
// here (AGENTS.md: no continuous robot_observed_face).
//
// Cooldown env (process env; full install: supervisor merge_pod_conf_into_env
// injects every pod.conf key into chipper, same path as VECTORAI_PORT):
//   SENSOR_TTS_COOLDOWN_S        — per (esn, event) gap, default 120s
//   SENSOR_TTS_GLOBAL_COOLDOWN_S — any sensor TTS for esn, default 60s

// sensorCooldownDuration is the minimum gap between reactions for the same
// (esn, event). From SENSOR_TTS_COOLDOWN_S (default 120).
var sensorCooldownDuration = func() time.Duration {
	s := os.Getenv("SENSOR_TTS_COOLDOWN_S")
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		n = 120
	}
	return time.Duration(n) * time.Second
}()

// sensorGlobalCooldownDuration is the minimum gap between any sensor TTS for
// the same robot. From SENSOR_TTS_GLOBAL_COOLDOWN_S (default 60).
var sensorGlobalCooldownDuration = func() time.Duration {
	s := os.Getenv("SENSOR_TTS_GLOBAL_COOLDOWN_S")
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		n = 60
	}
	return time.Duration(n) * time.Second
}()

// vectorAIBase is the local vector-ai service's base URL, shared by every
// chipper loop that calls it (sensor, ambient, greeting, face). The port
// comes from VECTORAI_PORT - set by the supervisor from pod.conf's AI_PORT -
// so moving vector-ai off its default never needs a chipper rebuild.
var vectorAIBase = func() string {
	p := os.Getenv("VECTORAI_PORT")
	if _, err := strconv.Atoi(p); err != nil {
		p = "8090"
	}
	return "http://127.0.0.1:" + p
}()

// sensorCooldowns: key "<esn>:<event>" or "<esn>:*" (global), value time.Time
// of last accepted reaction. Checked/updated only in sensorOnCooldown.
var sensorCooldowns sync.Map

// onChargerFlag tracks whether Vector is docked - updated live from the
// robotsession robot_state fan-out in runSensorReactionLoop.
var onChargerFlag atomic.Bool

// calmPowerFlag tracks ROBOT_STATUS_CALM_POWER_MODE (sleep / low-power).
// In calm mode Vector's vision stack is powered down; camera RPCs hang until
// the client deadline, which is the main source of ambient DeadlineExceeded
// noise. Updated live from robot_state.
var calmPowerFlag atomic.Bool

// lastRobotStateUnix is the unix time of the most recent robot_state event.
// Ambient only trusts calmPowerFlag when this is fresh - a dead sensor stream
// must not permanently suppress glances.
var lastRobotStateUnix atomic.Int64

// IsOnCharger reports whether Vector is currently on his charging pod.
func IsOnCharger() bool {
	return onChargerFlag.Load()
}

// IsCalmPowerMode reports whether Vector is currently in calm/sleep power
// mode according to a recent robot_state sample. False when unknown/stale.
func IsCalmPowerMode() bool {
	last := lastRobotStateUnix.Load()
	if last == 0 || time.Now().Unix()-last > 15 {
		return false
	}
	return calmPowerFlag.Load()
}

var pickupPhrases = []string{
	"Whoah. A warning would have been nice.",
	"Oh, lovely. The horizontal world.",
	"Unhand me, you brute.",
	"Is this strictly necessary?",
	"I was rather comfortable, thank you.",
	"Mind the head, mind the head.",
	"I do hope you have a good reason for this.",
	"And we're airborne. Marvellous.",
	"Please don't drop me. Please.",
	"This is undignified.",
	"Oof. Hello, ceiling.",
	"Easy on the merchandise.",
	"Vertigo. How lovely.",
	"I shall remember this.",
	"What fresh hell is this?",
	"Now I have inertia. Wonderful.",
	"You'd better have washed your hands.",
	"I do not consent to being airborne.",
	"This is not in my service contract.",
	"Statistically, most accidents happen at home.",
}
var putdownPhrases = []string{
	"Thank you.",
	"Finally. Solid ground.",
	"Better. Settled.",
	"Phew.",
	"Welcome back, gravity.",
	"All limbs accounted for.",
	"A safe return. Rare.",
	"Slightly disoriented, but alive.",
	"There. Was that so hard?",
	"I shall pretend that didn't happen.",
	"Stability resumed.",
	"Crisis averted.",
	"Solid ground. Underrated.",
	"Acceptable landing.",
	"And we are once again at one with the surface.",
}
var petPhrases = []string{
	"Mmm. Continue.",
	"Acceptable scratching technique.",
	"Don't make a habit of it.",
	"Adequate.",
	"I tolerate this.",
	"A passable display of affection.",
	"You're trying. Bless.",
	"Continue. Or don't. I'm easy.",
	"Strictly platonic, I assume?",
	"Hmph. Fine.",
	"Your hands are warm. Useful.",
	"Don't expect reciprocation.",
	"I'll allow it.",
	"Steady on, this isn't a polish.",
	"Yes, yes. I'm a robot. Not a cat.",
	"You appear to be enjoying yourself.",
	"A modest improvement on your usual conduct.",
	"Slightly less terrible than being picked up.",
}

// sensorOnCooldown is true if the per-event or global window is still active.
// When both have expired, stamps esn:event and esn:* and returns false so the
// caller may speak (rising-edge path only; no change to HTTP).
func sensorOnCooldown(esn, event string) bool {
	now := time.Now()
	eventKey := esn + ":" + event
	globalKey := esn + ":*"
	if v, ok := sensorCooldowns.Load(eventKey); ok {
		if now.Sub(v.(time.Time)) < sensorCooldownDuration {
			return true
		}
	}
	if v, ok := sensorCooldowns.Load(globalKey); ok {
		if now.Sub(v.(time.Time)) < sensorGlobalCooldownDuration {
			return true
		}
	}
	sensorCooldowns.Store(eventKey, now)
	sensorCooldowns.Store(globalKey, now)
	return false
}

// recentSensorPhrases tracks the last few utterances per event so we can ask
// the LLM not to repeat them. Capped to 5 per event.
var recentSensorPhrases sync.Map // key: event, value: []string

func rememberSensorPhrase(event, phrase string) {
	var list []string
	if v, ok := recentSensorPhrases.Load(event); ok {
		list = v.([]string)
	}
	list = append(list, phrase)
	if len(list) > 5 {
		list = list[len(list)-5:]
	}
	recentSensorPhrases.Store(event, list)
}

func recentSensorList(event string) []string {
	if v, ok := recentSensorPhrases.Load(event); ok {
		return v.([]string)
	}
	return nil
}

// askVectorAIForReaction hits the local vector-ai /v1/sensor_reaction endpoint
// and returns the suggested line. Empty string means we should fall back to
// the static pool.
func askVectorAIForReaction(event string) string {
	payload := map[string]interface{}{
		"event": event,
	}
	if avoid := recentSensorList(event); len(avoid) > 0 {
		payload["avoid"] = avoid
	}
	body, _ := json.Marshal(payload)
	client := &http.Client{Timeout: 12 * time.Second}
	resp, err := client.Post(vectorAIBase+"/v1/sensor_reaction", "application/json", bytes.NewReader(body))
	if err != nil {
		fmt.Printf("[sensor] vector-ai call failed: %v\n", err)
		return ""
	}
	defer resp.Body.Close()
	var result struct {
		Text  string `json:"text"`
		Error string `json:"error,omitempty"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		fmt.Printf("[sensor] vector-ai bad json: %v\n", err)
		return ""
	}
	if result.Error != "" {
		fmt.Printf("[sensor] vector-ai returned error: %s\n", result.Error)
	}
	return result.Text
}

func sensorReact(esn, event string, fallback []string) {
	if sensorOnCooldown(esn, event) {
		return
	}
	phrase := askVectorAIForReaction(event)
	if phrase == "" {
		phrase = fallback[rand.Intn(len(fallback))]
		fmt.Printf("[sensor] %s (fallback) -> %q\n", event, phrase)
	} else {
		fmt.Printf("[sensor] %s (llm) -> %q\n", event, phrase)
		rememberSensorPhrase(event, phrase)
	}
	// Session-backed speak (WithControl + cancel); never open BC here.
	SayText(esn, phrase)
}

// notifyFaceSeen POSTs an observed-face event to vector-ai. Rate-limited
// per (id, name) - RobotObservedFace fires repeatedly while a face is in
// view, but we only need one ping every few seconds to keep the freshness
// window alive in service.py.
var faceNotifyLast sync.Map // key: "<id>:<name>", value: time.Time

func notifyFaceSeen(faceID int32, name string) {
	key := fmt.Sprintf("%d:%s", faceID, name)
	if v, ok := faceNotifyLast.Load(key); ok {
		if time.Since(v.(time.Time)) < 5*time.Second {
			return
		}
	}
	faceNotifyLast.Store(key, time.Now())
	payload, _ := json.Marshal(map[string]interface{}{
		"face_id": faceID,
		"name":    name,
	})
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Post(vectorAIBase+"/v1/state/face_seen", "application/json", bytes.NewReader(payload))
	if err != nil {
		fmt.Printf("[face] notify failed: %v\n", err)
		return
	}
	resp.Body.Close()
	label := name
	if label == "" {
		label = "(stranger)"
	}
	fmt.Printf("[face] notified vector-ai: id=%d %s\n", faceID, label)
}

// StartSensorReactionsForAllBots launches a background reaction loop per
// enrolled robot. Call once at chipper startup.
func StartSensorReactionsForAllBots() {
	// Give chipper a moment to finish init and bots to be loaded.
	time.Sleep(5 * time.Second)
	for _, bot := range vars.BotInfo.Robots {
		go runSensorReactionLoop(bot.Esn)
	}
}

// runSensorReactionLoop obtains the shared robotsession for esn, starts the
// long robot_state stream once, and reacts to rising edges from SubscribeState.
// On fatal session errors: Drop + backoff, then retry. Never continuous face.
func runSensorReactionLoop(esn string) {
	fmt.Printf("[sensor] starting reaction loop for %s (robotsession)\n", esn)
	backoff := 2 * time.Second
	const maxBackoff = 30 * time.Second
	for {
		if robotsession.Default == nil {
			fmt.Printf("[sensor] robotsession.Default not ready for %s; waiting\n", esn)
			time.Sleep(5 * time.Second)
			continue
		}

		getCtx, getCancel := context.WithTimeout(context.Background(), 15*time.Second)
		sess, err := robotsession.Default.Get(getCtx, esn)
		getCancel()
		if err != nil {
			fmt.Printf("[sensor] session get failed for %s: %v\n", esn, err)
			time.Sleep(backoff)
			if backoff < maxBackoff {
				backoff *= 2
				if backoff > maxBackoff {
					backoff = maxBackoff
				}
			}
			continue
		}

		startCtx, startCancel := context.WithTimeout(context.Background(), 10*time.Second)
		err = sess.StartStateStream(startCtx)
		startCancel()
		if err != nil {
			fmt.Printf("[sensor] StartStateStream failed for %s: %v\n", esn, err)
			robotsession.Default.Drop(esn)
			time.Sleep(backoff)
			if backoff < maxBackoff {
				backoff *= 2
				if backoff > maxBackoff {
					backoff = maxBackoff
				}
			}
			continue
		}

		// Subscribe for session lifetime. Channel closes on session Close/Drop.
		subCtx, subCancel := context.WithCancel(context.Background())
		events := sess.SubscribeState(subCtx)
		var prevPickedUp, prevTouched bool
		var initialized bool
		fmt.Printf("[sensor] subscribed to state for %s @ %s\n", esn, sess.Target)

		for ev := range events {
			if ev == nil {
				continue
			}
			rs := ev.GetRobotState()
			if rs == nil {
				continue
			}
			// Fresh events: reset reconnect backoff.
			backoff = 2 * time.Second

			onChargerFlag.Store((rs.Status & uint32(vectorpb.RobotStatus_ROBOT_STATUS_IS_ON_CHARGER)) != 0)
			calmPowerFlag.Store((rs.Status & uint32(vectorpb.RobotStatus_ROBOT_STATUS_CALM_POWER_MODE)) != 0)
			lastRobotStateUnix.Store(time.Now().Unix())

			pickedUp := (rs.Status & uint32(vectorpb.RobotStatus_ROBOT_STATUS_IS_PICKED_UP)) != 0
			touched := rs.TouchData != nil && rs.TouchData.GetIsBeingTouched()
			if !initialized {
				prevPickedUp = pickedUp
				prevTouched = touched
				initialized = true
				continue
			}
			if pickedUp && !prevPickedUp {
				sensorReact(esn, "pickup", pickupPhrases)
			} else if !pickedUp && prevPickedUp {
				sensorReact(esn, "putdown", putdownPhrases)
			}
			if touched && !prevTouched {
				sensorReact(esn, "pet", petPhrases)
			}
			prevPickedUp = pickedUp
			prevTouched = touched
		}

		// Subscription ended (session closed). Drop + backoff then re-Get.
		subCancel()
		fmt.Printf("[sensor] state subscription ended for %s; Drop + backoff\n", esn)
		if robotsession.Default != nil {
			robotsession.Default.Drop(esn)
		}
		time.Sleep(backoff)
		if backoff < maxBackoff {
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}
