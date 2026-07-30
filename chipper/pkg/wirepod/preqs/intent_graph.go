package processreqs

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/kercre123/wire-pod/chipper/pkg/logger"
	"github.com/kercre123/wire-pod/chipper/pkg/vars"
	"github.com/kercre123/wire-pod/chipper/pkg/vtt"
	sr "github.com/kercre123/wire-pod/chipper/pkg/wirepod/speechrequest"
	ttr "github.com/kercre123/wire-pod/chipper/pkg/wirepod/ttr"
)

// sendNoAudioIntent tells the robot there was no usable speech.
// intent_system_noaudio must be sent with no parameters — the firmware logs
// "unexpected params" and treats the intent oddly if error keys are attached.
// EOF is the normal silent-timeout case (user triggered wake word, said nothing).
func sendNoAudioIntent(req interface{}, device string, err error) {
	if err != nil {
		if errors.Is(err, io.EOF) || err.Error() == "EOF" {
			logger.Println("Bot " + device + " stream ended (EOF) — no speech captured")
		} else {
			logger.Println("Bot " + device + " voice processing error: " + err.Error())
		}
	}
	ttr.IntentPass(req, "intent_system_noaudio", "", map[string]string{}, false)
}

func (s *Server) ProcessIntentGraph(req *vtt.IntentGraphRequest) (*vtt.IntentGraphResponse, error) {
	var successMatched bool
	speechReq := sr.ReqToSpeechRequest(req)
	// Raise the speaking volume now, concurrently with speech-to-text, so
	// the level is already up before Vector replies. The read/write overlaps
	// the user still talking, so it costs no perceptible latency.
	go ttr.SpeechVolumeBump(speechReq.Device)
	// Observe the speaker's face concurrently with speech-to-text so the
	// current person is known before the LLM request fires (no one-turn lag).
	go ttr.ObserveFaceBriefly(speechReq.Device)
	var transcribedText string
	if !isSti {
		var err error
		transcribedText, err = sttHandler(speechReq)
		if err != nil {
			sendNoAudioIntent(req, speechReq.Device, err)
			return nil, nil
		}
		if strings.TrimSpace(transcribedText) == "" {
			sendNoAudioIntent(req, speechReq.Device, nil)
			return nil, nil
		}
		successMatched = ttr.ProcessTextAll(req, transcribedText, vars.IntentList, speechReq.IsOpus)

	// Before the LLM replies, turn Vector to face whoever just spoke - his
	// firmware still has the fresh mic-direction cache from the just-finished
	// voice command and rapid-turns toward the user (same mechanism as
	// intent_imperative_come). Skipped when he's on the charger: he must not
	// drive off his pod. Dispatching the intent closes the chipper voice
	// stream, but StreamingKGSim's response goes through the SDK
	// (robot.Conn.SayText), so the LLM answer still reaches the user.
	if !successMatched && !ttr.IsOnCharger() {
		visionQuery := looksLikeVisionQueryForPreDispatch(transcribedText)
		fmt.Println("[face-speaker] turning Vector to face the speaker")
		ttr.IntentPass(req, "intent_imperative_lookatme", transcribedText, map[string]string{}, false)
		if visionQuery {
			// Vision: pause so he faces the user before describing the scene.
			time.Sleep(700 * time.Millisecond)
		}
	}
	} else {
		intent, slots, err := stiHandler(speechReq)
		if err != nil {
			if err.Error() == "inference not understood" {
				logger.Println("Bot " + speechReq.Device + " No intent was matched")
				ttr.IntentPass(req, "intent_system_unmatched", "voice processing error", map[string]string{"error": err.Error()}, true)
				return nil, nil
			}
			logger.Println(err)
			sendNoAudioIntent(req, speechReq.Device, err)
			return nil, nil
		}
		ttr.ParamCheckerSlotsEnUS(req, intent, slots, speechReq.IsOpus, speechReq.Device)
		return nil, nil
	}
	// if !successMatched {
	// 	logger.Println("No intent was matched.")
	// 	if vars.APIConfig.Knowledge.Enable && vars.APIConfig.Knowledge.Provider == "openai" && len([]rune(transcribedText)) >= 8 {
	// 		apiResponse := openaiRequest(transcribedText)
	// 		response := &pb.IntentGraphResponse{
	// 			Session:      req.Session,
	// 			DeviceId:     req.Device,
	// 			ResponseType: pb.IntentGraphMode_KNOWLEDGE_GRAPH,
	// 			SpokenText:   apiResponse,
	// 			QueryText:    transcribedText,
	// 			IsFinal:      true,
	// 		}
	// 		req.Stream.Send(response)
	// 		return nil, nil
	// 	}
	// 	ttr.IntentPass(req, "intent_system_unmatched", transcribedText, map[string]string{"": ""}, false)
	// 	return nil, nil
	// }
	if !successMatched {
		if vars.APIConfig.Knowledge.IntentGraph && vars.APIConfig.Knowledge.Enable {
			if vars.APIConfig.Knowledge.Provider == "houndify" {
				if len([]rune(transcribedText)) >= 8 {
					logger.Println("No intent matched, forwarding to Houndify for device " + req.Device + "...")
					InitKnowledge() // Errors without this for whatever reason even though I think it should be inited already
					apiResponse := houndifyTextRequest(transcribedText, req.Device, req.Session)
					if apiResponse != "" && !strings.Contains(apiResponse, "not enabled") && !strings.Contains(apiResponse, "Knowledge graph is not enabled") && !strings.Contains(apiResponse, "Didn't get that!") {
						ttr.KnowledgeGraphResponseIG(req, apiResponse, transcribedText)
						logger.Println("Bot " + speechReq.Device + " request served via Houndify.")
						return nil, nil
					}
					// If Houndify fails or returns nothing useful, fall through to unmatched
					logger.Println("Houndify returned empty or error response")
				}
			} else {
				logger.Println("Making LLM request for device " + req.Device + "...")
				_, err := ttr.StreamingKGSim(req, req.Device, transcribedText, false)
				if err != nil {
					logger.Println("LLM error: " + err.Error())
					logger.LogUI("LLM error: " + err.Error())
					ttr.IntentPass(req, "intent_system_unmatched", transcribedText, map[string]string{"": ""}, false)
					ttr.KGSim(req.Device, "There was an error getting a response from the L L M. Check the logs in the web interface.")
				}
				logger.Println("Bot " + speechReq.Device + " request served.")
				return nil, nil
			}
		}
		logger.Println("No intent was matched.")
		ttr.IntentPass(req, "intent_system_unmatched", transcribedText, map[string]string{"": ""}, false)
		return nil, nil
	}
	logger.Println("Bot " + speechReq.Device + " request served.")
	return nil, nil
}

// looksLikeVisionQueryForPreDispatch returns true for utterances that benefit
// from Vector facing the user before the LLM responds.
func looksLikeVisionQueryForPreDispatch(text string) bool {
	t := strings.ToLower(text)
	needles := []string{
		"what do you see", "what can you see", "what did you see", "what are you looking at",
		"what you see", "you see this", "you see that", "you see anything",
		"can you see", "see this", "see that",
		"look at this", "look at that", "look at me", "look around", "have a look",
		"what's this", "what's that", "what is this", "what is that",
		"whats this", "whats that",
		"what's on my", "what is on my", "whats on my",
		"how do i look", "how does this look", "how does that look", "do i look",
		"describe this", "describe that", "tell me about this", "tell me about that",
		"check this out", "check that out",
	}
	for _, n := range needles {
		if strings.Contains(t, n) {
			return true
		}
	}
	return false
}
