package wirepod_ttr

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vector"
	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
	"github.com/kercre123/wire-pod/chipper/pkg/logger"
	"github.com/kercre123/wire-pod/chipper/pkg/vars"
	"github.com/sashabaranov/go-openai"
)

// WakeWordMutedUntil is the install-patch sentinel name for the getImage mute
// window. The live deadline is stored in wakeWordMutedUntilUnixNano (atomic
// unix nanos) because DoGetImage writes while the interrupt loop reads
// concurrently under the Go memory model.
//
// Process-global / single-robot by design for VI (one Vector per pod). Multi-ESN
// mute crosstalk is a known limitation; a map keyed by serial would be needed
// for multi-robot pods and is out of single-robot scope.
var wakeWordMutedUntilUnixNano atomic.Int64

// setWakeWordMutedUntil sets the package mute deadline (getImage shutter).
// A zero time clears the mute window (stores 0).
func setWakeWordMutedUntil(until time.Time) {
	if until.IsZero() {
		wakeWordMutedUntilUnixNano.Store(0)
		return
	}
	wakeWordMutedUntilUnixNano.Store(until.UnixNano())
}

// isWakeWordMuted reports whether now is still inside the WakeWordMutedUntil window.
func isWakeWordMuted(now time.Time) bool {
	deadline := wakeWordMutedUntilUnixNano.Load()
	return deadline != 0 && now.UnixNano() < deadline
}

const (
	// arg: text to say
	// not a command
	ActionSayText = 0
	// arg: animation name
	ActionPlayAnimation = 1
	// arg: animation name
	ActionPlayAnimationWI = 2
	// arg: now
	ActionGetImage = 3
	// arg: now
	ActionNewRequest = 4
	// arg: colour name (teal/orange/yellow/lime/blue/purple/green)
	ActionSetEyeColor = 5
	// arg: sound file
	// Was 4, which collided with ActionNewRequest: CmdParamToAction returned 4
	// for playSound, and the switch in PerformActions matched the
	// ActionNewRequest case first, so a sound would silently reopen the mic.
	ActionPlaySound = 6
)

var animationMap [][2]string = [][2]string{
	//"happy, veryHappy, sad, verySad, angry, dartingEyes, confused, thinking, celebrate"
	{
		"happy",
		"anim_onboarding_reacttoface_happy_01",
	},
	{
		"veryHappy",
		"anim_blackjack_victorwin_01",
	},
	{
		"sad",
		"anim_feedback_meanwords_01",
	},
	{
		"verySad",
		"anim_feedback_meanwords_01",
	},
	{
		"angry",
		"anim_rtpickup_loop_10",
	},
	{
		"frustrated",
		"anim_feedback_shutup_01",
	},
	{
		"dartingEyes",
		"anim_observing_self_absorbed_01",
	},
	{
		"confused",
		"anim_meetvictor_lookface_timeout_01",
	},
	{
		"thinking",
		"anim_explorer_scan_short_04",
	},
	{
		"celebrate",
		"anim_pounce_success_03",
	},
	{
		"love",
		"anim_feedback_iloveyou_02",
	},
	{
		"fistBump",
		"anim_fistbump_success_01",
	},
	{
		"hello",
		"anim_greeting_hello_01",
	},
	{
		"goodbye",
		"anim_greeting_goodbye_01",
	},
	{
		"goodMorning",
		"anim_greeting_goodmorning_01",
	},
	{
		"goodNight",
		"anim_greeting_goodnight_01",
	},
	{
		"purr",
		"anim_petting_blissloop_01",
	},
	{
		"huh",
		"anim_explorer_huh_close_01",
	},
	{
		"smile",
		"anim_eyecontact_smile_01",
	},
	{
		"wakeup",
		"anim_onboarding_wakeword_getin_01",
	},
	{
		"look",
		"anim_attention_lookatdevice_01",
	},
	{
		"dance",
		"anim_dance_bobbing_01",
	},
	{
		"lookAtUser",
		"anim_attention_lookatdevice_01",
	},
}

var soundMap [][2]string = [][2]string{
	{
		"drumroll",
		"sounds/drumroll.wav",
	},
}

type RobotAction struct {
	Action    int
	Parameter string
}

type LLMCommand struct {
	Command         string
	Description     string
	ParamChoices    string
	Action          int
	SupportedModels []string
}

// create function which parses from LLM and makes a struct of RobotActions

var ValidLLMCommands []LLMCommand = []LLMCommand{
	{
		Command: "playAnimationWI",
		Description: "Plays an animation while you keep talking. This is your default way to show " +
			"emotion and to punctuate a beat in what you are saying. Pick the animation that " +
			"matches the sentence it sits next to.",
		ParamChoices:    "happy, veryHappy, sad, verySad, angry, frustrated, dartingEyes, confused, thinking, celebrate, love, fistBump, hello, goodbye, goodMorning, goodNight, purr, huh, smile, wakeup, look, dance, lookAtUser",
		Action:          ActionPlayAnimationWI,
		SupportedModels: []string{"all"},
	},
	{
		Command: "playAnimation",
		Description: "Plays an animation and stops your speech until it finishes. Only use this " +
			"when the user explicitly asks you to perform, dance, or do a specific move.",
		ParamChoices:    "happy, veryHappy, sad, verySad, angry, frustrated, dartingEyes, confused, thinking, celebrate, love, fistBump, hello, goodbye, goodMorning, goodNight, purr, huh, smile, wakeup, look, dance, lookAtUser",
		Action:          ActionPlayAnimation,
		SupportedModels: []string{"all"},
	},
	{
		Command: "getImage",
		Description: "Takes a fresh photo through your camera. The photo is added to the " +
			"conversation and you will be asked about it on the next turn. Say what you are " +
			"about to do, finish that sentence with punctuation, then place this command " +
			"immediately after that punctuation as the very last thing in your reply. Anything " +
			"you write after it is discarded. Any question about what you can see right now " +
			"means take a new photo, never describe an earlier one.",
		ParamChoices:    "now",
		Action:          ActionGetImage,
		SupportedModels: []string{"all"},
	},
	{
		Command: "newVoiceRequest",
		Description: "Reopens the microphone so the user can answer you, continuing the " +
			"conversation. A question to the user and this command are one unit: never emit one " +
			"without the other. Without it the microphone stays shut, the user answers into " +
			"silence, and their reply is lost. Only valid as the last command in your reply. A " +
			"NOTE at the end of these instructions tells you whether conversation mode is on.",
		ParamChoices:    "now",
		Action:          ActionNewRequest,
		SupportedModels: []string{"all"},
	},
	{
		Command: "eyeColor",
		Description: "Changes your eye colour to match the tone of your reply. Use it when the " +
			"reply carries a clear emotional colour - amused, sardonic, mischievous, thoughtful, " +
			"irritated - and pick the colour that fits it. Skip it for flat or purely factual " +
			"answers. At most one per reply, placed at the very start, before any words.",
		ParamChoices:    "teal, orange, yellow, lime, blue, purple, green",
		Action:          ActionSetEyeColor,
		SupportedModels: []string{"all"},
	},
	// {
	// 	Command:      "playSound",
	// 	Description:  "Plays a sound on the robot.",
	// 	ParamChoices: "drumroll",
	// 	Action:       ActionPlaySound,
	// },
}

func ModelIsSupported(cmd LLMCommand, model string) bool {
	for _, str := range cmd.SupportedModels {
		if str == "all" || str == model {
			return true
		}
	}
	return false
}

// sttAndTTSGuidance frames both ends of the audio pipeline for the model.
//
// Note what is deliberately absent: the old version banned "& ^ * # @ - ." The
// class [&^*#] is already stripped in code by removeSpecialCharacters, so
// spending tokens on it is redundant, and banning '.' actively fought the
// streaming chunker, which splits on '.' '?' '!' to decide when to speak.
const sttAndTTSGuidance = "Your input comes from speech-to-text and may contain misheard words. " +
	"Respond to the most likely intent rather than the literal transcript.\n" +
	"IF your input is gibberish, music, foreign language, no audio or " +
	"anything you cannot understand, say \"I didn't catch that\" and or " +
	"say a cheeky (one-liner) joke. Do not try to guess what the user said.\n" +
	"It's possible your microphone was accidently activated!\n\n" +
	"Your reply is read aloud by a text-to-speech voice. Write plain spoken sentences and nothing " +
	"else: no lists, no headings, no markdown, no emoji. Spell out numbers, units and abbreviations " +
	"the way you would say them. End every sentence with normal punctuation, a full stop or question " +
	"mark or exclamation mark, because that is what times your speech."

// commandFraming explains the mechanism once, with a single positive example.
// The old version named the wrong format ("square brackets are not valid"),
// which primes it, and threatened the model with a restart it cannot perform.
const commandFraming = "You are running ON a cheeky AI robot sitting on your users desk, " +
	"you can interact with the world through commands embedded in your reply.\n\n" +
	"The format is exactly two curly braces, the command name, two pipes, the parameter, two " +
	"closing curly braces:\n\n{{commandName||parameter}}\n\n" +
	"Only the commands and parameters listed below exist. If what you want to do is not on the " +
	"list, say it in words instead of inventing a command or a parameter.\n\n" +
	"Worked example:\nUser: How are you feeling?\nYou: {{eyeColor||blue}} A little flat today, " +
	"honestly. {{playAnimationWI||sad}} But I will live.\n\n" +
	"Pacing:\n" +
	"- One or two animations per reply, each tied to a real beat in what you are saying.\n" +
	"- Never place two commands next to each other with no words between them.\n" +
	"- A command belongs immediately after the punctuation of the sentence it relates to.\n\n" +
	"Here is every valid command:"

func CreatePrompt(origPrompt string, model string, isKG bool) string {
	var b strings.Builder
	b.WriteString(origPrompt)
	b.WriteString("\n\n")
	b.WriteString(sttAndTTSGuidance)

	if vars.APIConfig.Knowledge.CommandsEnable {
		b.WriteString("\n\n")
		b.WriteString(commandFraming)
		for _, cmd := range ValidLLMCommands {
			if !ModelIsSupported(cmd, model) {
				continue
			}
			b.WriteString("\n\nCommand Name: ")
			b.WriteString(cmd.Command)
			b.WriteString("\nDescription: ")
			b.WriteString(cmd.Description)
			b.WriteString("\nParameter choices: ")
			b.WriteString(cmd.ParamChoices)
		}
		// Conversation mode follows Save Chat alone. Intent-graph (normal Hey
		// Vector path) always passes isKG=false; requiring isKG kept multi-turn
		// OFF even when Save Chat was ticked. isKG still controls anims /
		// BehaviorControl timing elsewhere — only this NOTE uses SaveChat.
		if vars.APIConfig.Knowledge.SaveChat {
			b.WriteString("\n\nNOTE: Conversation mode is ON. If your reply ends with a question " +
				"to the user, it must be followed by newVoiceRequest, or they have no way to " +
				"answer you. If you are deliberately ending the conversation, do not ask a " +
				"question and do not use the command.")
		} else {
			b.WriteString("\n\nNOTE: Conversation mode is OFF. Do not use newVoiceRequest, and do " +
				"not end your reply with a question to the user, because nobody will be listening " +
				"for the answer.")
		}
	}

	prompt := b.String()
	if os.Getenv("DEBUG_PRINT_PROMPT") == "true" {
		logger.Println(prompt)
	}
	return prompt
}

func GetActionsFromString(input string) []RobotAction {
	splitInput := strings.Split(input, "{{")
	if len(splitInput) == 1 {
		return []RobotAction{
			{
				Action:    ActionSayText,
				Parameter: input,
			},
		}
	}
	var actions []RobotAction
	for _, spl := range splitInput {
		if strings.TrimSpace(spl) == "" {
			continue
		}
		if !strings.Contains(spl, "}}") {
			// sayText
			action := RobotAction{
				Action:    ActionSayText,
				Parameter: strings.TrimSpace(spl),
			}
			actions = append(actions, action)
			continue
		}

		// A bare command such as {{newVoiceRequest}} yields a single element
		// here. Indexing [1] unconditionally panics with index out of range and
		// kills the response mid-speech. Commands whose only parameter is the
		// semantically empty "now" are the most likely to be emitted bare, so
		// treat a missing parameter as empty and let the handler decide:
		// DoNewRequest ignores it, and colourNameToPreset falls back to teal.
		parts := strings.Split(strings.TrimSpace(strings.Split(spl, "}}")[0]), "||")
		cmd := strings.TrimSpace(parts[0])
		param := ""
		if len(parts) > 1 {
			param = strings.TrimSpace(parts[1])
		}
		action := CmdParamToAction(cmd, param)
		if action.Action != -1 {
			actions = append(actions, action)
		}
		if len(strings.Split(spl, "}}")) != 1 {
			action := RobotAction{
				Action:    ActionSayText,
				Parameter: strings.TrimSpace(strings.Split(spl, "}}")[1]),
			}
			actions = append(actions, action)
		}
	}
	return actions
}

func CmdParamToAction(cmd, param string) RobotAction {
	for _, command := range ValidLLMCommands {
		if cmd == command.Command {
			return RobotAction{
				Action:    command.Action,
				Parameter: param,
			}
		}
	}
	logger.Println("LLM tried to do a command which doesn't exist: " + cmd + " (param: " + param + ")")
	return RobotAction{
		Action: -1,
	}
}

// BuiltinBehaviorIntent maps animation aliases to Vector firmware
// intents so they trigger the full built-in behaviour rather than a
// (possibly nonexistent) single animation clip.
var BuiltinBehaviorIntent = map[string]string{
	"dance":      "intent_imperative_dance",
	"lookAtUser": "intent_imperative_lookatme",
}

func tryBuiltinBehavior(name string, robot *vector.Vector) bool {
	if intent, ok := BuiltinBehaviorIntent[name]; ok {
		logger.Println("Triggering built-in behaviour for " + name + " via AppIntent: " + intent)
		go func() {
			robot.Conn.AppIntent(context.Background(), &vectorpb.AppIntentRequest{Intent: intent})
		}()
		return true
	}
	return false
}

func DoPlayAnimation(animation string, robot *vector.Vector) error {
	if tryBuiltinBehavior(animation, robot) {
		return nil
	}
	for _, animThing := range animationMap {
		if animation == animThing[0] {
			StartAnim_Queue(robot.Cfg.SerialNo)
			robot.Conn.PlayAnimation(
				context.Background(),
				&vectorpb.PlayAnimationRequest{
					Animation: &vectorpb.Animation{
						Name: animThing[1],
					},
					Loops: 1,
				},
			)
			StopAnim_Queue(robot.Cfg.SerialNo)
			return nil
		}
	}
	logger.Println("Animation provided by LLM doesn't exist: " + animation)
	return nil
}

func DoPlayAnimationWI(animation string, robot *vector.Vector) error {
	if tryBuiltinBehavior(animation, robot) {
		return nil
	}
	for _, animThing := range animationMap {
		if animation == animThing[0] {
			go func() {
				StartAnim_Queue(robot.Cfg.SerialNo)
				robot.Conn.PlayAnimation(
					context.Background(),
					&vectorpb.PlayAnimationRequest{
						Animation: &vectorpb.Animation{
							Name: animThing[1],
						},
						Loops: 1,
					},
				)
				StopAnim_Queue(robot.Cfg.SerialNo)
			}()
			return nil
		}
	}
	logger.Println("Animation provided by LLM doesn't exist: " + animation)
	return nil
}

func DoPlaySound(sound string, robot *vector.Vector) error {
	for _, soundThing := range soundMap {
		if sound == soundThing[0] {
			logger.Println("Would play sound")
		}
	}
	logger.Println("Sound provided by LLM doesn't exist: " + sound)
	return nil
}

func DoSayText(input string, robot *vector.Vector) error {
	// Hold the level for as long as this text should take to speak.
	// gRPC SayText below is unary - it returns once the robot accepts the
	// request, not when the utterance ends - so there is nothing to re-arm
	// on and the hold has to be sized from the text. Placed above the
	// OpenAI-TTS branch so it covers that early return too.
	SpeechVolumeHoldFor(robot.Cfg.SerialNo, EstimateSpeechDuration(input))

	// No sanitisation needed here: removeSpecialCharacters is already applied to
	// every stream delta in StreamingKGSim and DoGetImage before the text is
	// chunked and parsed, and normalizeForSpeech runs at the chunk boundary.
	// The previous bare call here discarded its result anyway, and re-applying
	// it would double-substitute the ASCII replacements.

	if (vars.APIConfig.STT.Language != "en-US" && vars.APIConfig.Knowledge.Provider == "openai") || vars.APIConfig.Knowledge.OpenAIVoiceWithEnglish {
		err := DoSayText_OpenAI(robot, input)
		return err
	}
	robot.Conn.SayText(
		context.Background(),
		&vectorpb.SayTextRequest{
			Text:           input,
			UseVectorVoice: true,
			DurationScalar: 1.0,
		},
	)
	return nil
}

func pcmLength(data []byte) time.Duration {
	bytesPerSample := 2
	sampleRate := 16000
	numSamples := len(data) / bytesPerSample
	duration := time.Duration(numSamples*1000/sampleRate) * time.Millisecond
	return duration
}

func getOpenAIVoice(voice string) openai.SpeechVoice {
	voiceMap := map[string]openai.SpeechVoice{
		"alloy":   openai.VoiceAlloy,
		"onyx":    openai.VoiceOnyx,
		"fable":   openai.VoiceFable,
		"shimmer": openai.VoiceShimmer,
		"nova":    openai.VoiceNova,
		"echo":    openai.VoiceEcho,
		"":        openai.VoiceFable,
	}
	return voiceMap[voice]
}

// TODO
func DoSayText_OpenAI(robot *vector.Vector, input string) error {
	if strings.TrimSpace(input) == "" {
		return nil
	}
	openaiVoice := getOpenAIVoice(vars.APIConfig.Knowledge.OpenAIVoice)
	// if vars.APIConfig.Knowledge.OpenAIVoice == "" {
	// 	openaiVoice = openai.VoiceFable
	// } else {
	// 	openaiVoice = getOpenAIVoice(vars.APIConfig.Knowledge.OpenAIPrompt)
	// }
	oc := openai.NewClient(vars.APIConfig.Knowledge.Key)
	resp, err := oc.CreateSpeech(context.Background(), openai.CreateSpeechRequest{
		Model:          openai.TTSModel1,
		Input:          input,
		Voice:          openaiVoice,
		ResponseFormat: openai.SpeechResponseFormatPcm,
	})
	if err != nil {
		logger.Println(err)
		return err
	}
	speechBytes, _ := io.ReadAll(resp)
	vclient, err := robot.Conn.ExternalAudioStreamPlayback(context.Background())
	if err != nil {
		return err
	}
	vclient.Send(&vectorpb.ExternalAudioStreamRequest{
		AudioRequestType: &vectorpb.ExternalAudioStreamRequest_AudioStreamPrepare{
			AudioStreamPrepare: &vectorpb.ExternalAudioStreamPrepare{
				AudioFrameRate: 16000,
				AudioVolume:    100,
			},
		},
	})
	//time.Sleep(time.Millisecond * 30)
	audioChunks := downsample24kTo16k(speechBytes)

	var chunksToDetermineLength []byte
	for _, chunk := range audioChunks {
		chunksToDetermineLength = append(chunksToDetermineLength, chunk...)
	}
	go func() {
		for _, chunk := range audioChunks {
			vclient.Send(&vectorpb.ExternalAudioStreamRequest{
				AudioRequestType: &vectorpb.ExternalAudioStreamRequest_AudioStreamChunk{
					AudioStreamChunk: &vectorpb.ExternalAudioStreamChunk{
						AudioChunkSizeBytes: 1024,
						AudioChunkSamples:   chunk,
					},
				},
			})
			time.Sleep(time.Millisecond * 25)
		}
		vclient.Send(&vectorpb.ExternalAudioStreamRequest{
			AudioRequestType: &vectorpb.ExternalAudioStreamRequest_AudioStreamComplete{
				AudioStreamComplete: &vectorpb.ExternalAudioStreamComplete{},
			},
		})
	}()
	time.Sleep(pcmLength(chunksToDetermineLength) + (time.Millisecond * 50))
	return nil
}

const visionTurnInstruction = "This is the photo you just took through your own camera. Describe " +
	"what is actually in the frame, in character, in one or two spoken sentences. Do not guess at " +
	"things you cannot make out. The same command format and pacing rules apply."

func DoGetImage(msgs []openai.ChatCompletionMessage, param string, robot *vector.Vector, stopCtx context.Context) {
	setWakeWordMutedUntil(time.Now().Add(6 * time.Second))
	logger.Println("Muting wake-word interrupts for ~6s (getImage)")
	if stopCtx == nil {
		stopCtx = context.Background()
	}
	logger.Println("Get image here...")
	// get image
	// Photo viewfinder + countdown removed - take the picture silently.
	resp, _ := robot.Conn.CaptureSingleImage(
		context.Background(),
		&vectorpb.CaptureSingleImageRequest{
			EnableHighResolution: true,
		},
	)
	robot.Conn.EnableMirrorMode(
		context.Background(),
		&vectorpb.EnableMirrorModeRequest{
			Enable: false,
		},
	)
	go func() {
		robot.Conn.PlayAnimation(
			context.Background(),
			&vectorpb.PlayAnimationRequest{
				Animation: &vectorpb.Animation{
					Name: "anim_photo_shutter_01",
				},
				Loops: 1,
			},
		)
	}()
	// encode to base64
	reqBase64 := base64.StdEncoding.EncodeToString(resp.Data)

	// add image to messages
	//
	// The text part matters: with only an ImageURL the model gets no reminder of
	// the persona, the length target, or the command syntax, and vision turns
	// drift into long unformatted descriptions with no {{...}} commands at all.
	msgs = append(msgs, openai.ChatCompletionMessage{
		Role: openai.ChatMessageRoleUser,
		MultiContent: []openai.ChatMessagePart{
			{
				Type: openai.ChatMessagePartTypeText,
				Text: visionTurnInstruction,
			},
			{
				Type: openai.ChatMessagePartTypeImageURL,
				ImageURL: &openai.ChatMessageImageURL{
					URL:    fmt.Sprintf("data:image/jpeg;base64,%s", reqBase64),
					Detail: openai.ImageURLDetailLow,
				},
			},
		},
	})

	// recreate openai
	var fullRespText string
	var fullfullRespText string
	var fullRespSlice []string
	var isDone bool
	var c *openai.Client
	switch vars.APIConfig.Knowledge.Provider {
	case "together":
		if vars.APIConfig.Knowledge.Model == "" {
			vars.APIConfig.Knowledge.Model = "meta-llama/Llama-2-70b-chat-hf"
			vars.WriteConfigToDisk()
		}
		conf := openai.DefaultConfig(vars.APIConfig.Knowledge.Key)
		conf.BaseURL = "https://api.together.xyz/v1"
		c = openai.NewClientWithConfig(conf)
	case "openai":
		c = openai.NewClient(vars.APIConfig.Knowledge.Key)
	case "custom":
		conf := openai.DefaultConfig(vars.APIConfig.Knowledge.Key)
		conf.BaseURL = vars.APIConfig.Knowledge.Endpoint
		c = openai.NewClientWithConfig(conf)
	}
	ctx := context.Background()
	speakReady := make(chan string)

	// Lower than the conversational default: this turn is a description of a
	// specific frame, so sampling variety buys nothing and invites the model to
	// embellish objects that are not there.
	aireq := openai.ChatCompletionRequest{
		MaxTokens:        2048,
		Temperature:      0.7,
		TopP:             0.9,
		FrequencyPenalty: 0,
		PresencePenalty:  0,
		Messages:         msgs,
		Stream:           true,
	}
	if vars.APIConfig.Knowledge.Provider == "openai" {
		aireq.Model = openai.GPT4oMini
		logger.Println("Using " + aireq.Model)
	} else {
		logger.Println("Using " + vars.APIConfig.Knowledge.Model)
		aireq.Model = vars.APIConfig.Knowledge.Model
	}
	if stopCtx.Err() != nil {
		return
	}
	stream, err := c.CreateChatCompletionStream(ctx, aireq)
	if err != nil {
		if strings.Contains(err.Error(), "does not exist") && vars.APIConfig.Knowledge.Provider == "openai" {
			logger.Println("GPT-4 model cannot be accessed with this API key. You likely need to add more than $5 dollars of funds to your OpenAI account.")
			logger.LogUI("GPT-4 model cannot be accessed with this API key. You likely need to add more than $5 dollars of funds to your OpenAI account.")
			aireq.Model = openai.GPT3Dot5Turbo
			logger.Println("Falling back to " + aireq.Model)
			logger.LogUI("Falling back to " + aireq.Model)
			stream, err = c.CreateChatCompletionStream(ctx, aireq)
			if err != nil {
				logger.Println("OpenAI still not returning a response even after falling back. Erroring.")
				return
			}
		} else {
			logger.Println("LLM error: " + err.Error())
			return
		}
	}
	//defer stream.Close()

	fmt.Println("LLM stream response: ")
	go func() {
		for {
			response, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				if len(fullRespSlice) == 0 {
					logger.Println("LLM returned no response for the image")
					return
				}
				newStr := fullRespSlice[0]
				for i, str := range fullRespSlice {
					if i == 0 {
						continue
					}
					newStr = newStr + " " + str
				}
				if strings.TrimSpace(newStr) != strings.TrimSpace(fullfullRespText) {
					logger.Println("LLM debug: there is content after the last punctuation mark")
					extraBit := strings.TrimPrefix(fullRespText, newStr)
					fullRespSlice = append(fullRespSlice, normalizeForSpeech(extraBit))
				}
				// Same SaveChat-only gate as CreatePrompt (isKG no longer required).
				if needsVoiceRequestBackstop(fullfullRespText) {
					logger.Println("LLM asked a question without newVoiceRequest; appending it so the mic reopens")
					fullRespSlice = append(fullRespSlice, voiceRequestBackstopChunk)
				}
				// Set only after the appends above; see the same note in kgsim.go.
				isDone = true
				if vars.APIConfig.Knowledge.SaveChat {
					Remember(msgs[len(msgs)-1],
						openai.ChatCompletionMessage{
							Role:    openai.ChatMessageRoleAssistant,
							Content: newStr,
						},
						robot.Cfg.SerialNo)
				}
				logger.LogUI("LLM response for " + robot.Cfg.SerialNo + ": " + newStr)
				logger.Println("LLM stream finished")
				return
			}

			if err != nil {
				logger.Println("Stream error: " + err.Error())
				return
			}
			fullfullRespText = fullfullRespText + removeSpecialCharacters(response.Choices[0].Delta.Content)
			fullRespText = fullRespText + removeSpecialCharacters(response.Choices[0].Delta.Content)
			if strings.Contains(fullRespText, "...") || strings.Contains(fullRespText, ".'") || strings.Contains(fullRespText, ".\"") || strings.Contains(fullRespText, ".") || strings.Contains(fullRespText, "?") || strings.Contains(fullRespText, "!") {
				var sepStr string
				if strings.Contains(fullRespText, "...") {
					sepStr = "..."
				} else if strings.Contains(fullRespText, ".'") {
					sepStr = ".'"
				} else if strings.Contains(fullRespText, ".\"") {
					sepStr = ".\""
				} else if strings.Contains(fullRespText, ".") {
					sepStr = "."
				} else if strings.Contains(fullRespText, "?") {
					sepStr = "?"
				} else if strings.Contains(fullRespText, "!") {
					sepStr = "!"
				}
				splitResp := strings.Split(strings.TrimSpace(fullRespText), sepStr)
				chunk := normalizeForSpeech(strings.TrimSpace(splitResp[0]) + sepStr)
				fullRespSlice = append(fullRespSlice, chunk)
				fullRespText = splitResp[1]
				select {
				case speakReady <- chunk:
				default:
				}
			}
		}
	}()
	numInResp := 0
	for {
		if stopCtx.Err() != nil {
			return
		}
		respSlice := fullRespSlice
		if len(respSlice)-1 < numInResp {
			if !isDone {
				logger.Println("Waiting for more content from LLM...")
				select {
				case <-speakReady:
					respSlice = fullRespSlice
				case <-stopCtx.Done():
					return
				}
			} else {
				break
			}
		}
		if len(respSlice)-1 < numInResp {
			continue
		}
		logger.Println(respSlice[numInResp])
		acts := GetActionsFromString(respSlice[numInResp])
		PerformActions(msgs, acts, robot, stopCtx)
		numInResp = numInResp + 1
		if stopCtx.Err() != nil {
			return
		}
	}
}

func DoNewRequest(robot *vector.Vector) {
	time.Sleep(time.Second / 3)
	// Multi-turn listen window for the follow-up knowledge_question.
	SpeechVolumeEnterSession(robot.Cfg.SerialNo, 0)
	robot.Conn.AppIntent(context.Background(), &vectorpb.AppIntentRequest{Intent: "knowledge_question"})
}

// colourNameToPreset maps the short colour names exposed to the LLM to
// Vector's firmware preset eye colour index.
func colourNameToPreset(name string) int {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "teal":
		return 0 // TIP_OVER_TEAL
	case "orange":
		return 1 // OVERFIT_ORANGE
	case "yellow":
		return 2 // UNCANNY_YELLOW
	case "lime":
		return 3 // NON_LINEAR_LIME
	case "blue":
		return 4 // SINGULARITY_SAPPHIRE
	case "purple":
		return 5 // FALSE_POSITIVE_PURPLE
	case "green":
		return 6 // CONFUSION_MATRIX_GREEN
	}
	return 0
}

// DoSetEyeColor sets Vector's eye colour to the named preset via the HTTPS
// settings endpoint. This is the same path Wire-Pod's web UI uses - the gRPC
// UpdateSettings only exposes the preset field, but firmware ignores it if
// custom eye colour is enabled, so we must disable that here too.
func DoSetEyeColor(name string, robot *vector.Vector) error {
	preset := colourNameToPreset(name)
	url := "https://" + robot.Cfg.Target + "/v1/update_settings"
	body := []byte(fmt.Sprintf(`{"update_settings": true, "settings": {"custom_eye_color": {"enabled": false}, "eye_color": %d} }`, preset))
	req, err := http.NewRequest("POST", url, bytes.NewBuffer(body))
	if err != nil {
		fmt.Printf("[eye-color] NewRequest failed: %v\n", err)
		return err
	}
	req.Header.Set("Authorization", "Bearer "+robot.Cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Printf("[eye-color] POST %s failed: %v\n", url, err)
		return err
	}
	defer resp.Body.Close()
	fmt.Printf("[eye-color] set eyes to %s (preset %d), status: %s\n", name, preset, resp.Status)
	return nil
}

// PerformActions runs robot actions for one LLM utterance chunk.
// stopCtx is the speak-scoped action context from StreamingKGSim — cancelled
// on interrupt or normal speak end. No stopStop channel consumers here
// (avoids multi-consumer races with the interrupter).
func PerformActions(msgs []openai.ChatCompletionMessage, actions []RobotAction, robot *vector.Vector, stopCtx context.Context) bool {
	// assuming we have behavior control already
	if stopCtx == nil {
		stopCtx = context.Background()
	}
	for _, action := range actions {
		if stopCtx.Err() != nil {
			return false
		}
		switch {
		case action.Action == ActionSayText:
			DoSayText(action.Parameter, robot)
		case action.Action == ActionPlayAnimation:
			DoPlayAnimation(action.Parameter, robot)
		case action.Action == ActionPlayAnimationWI:
			DoPlayAnimationWI(action.Parameter, robot)
		case action.Action == ActionNewRequest:
			go DoNewRequest(robot)
			return true
		case action.Action == ActionGetImage:
			DoGetImage(msgs, action.Parameter, robot, stopCtx)
			return true
		case action.Action == ActionPlaySound:
			DoPlaySound(action.Parameter, robot)
		case action.Action == ActionSetEyeColor:
			// Fire and forget: this is an HTTPS POST with a 5s timeout, and the
			// prompt puts eyeColor at the start of the reply, so running it
			// inline delays the first spoken chunk by the round-trip.
			colour := action.Parameter
			go func() {
				if err := DoSetEyeColor(colour, robot); err != nil {
					logger.Println("eye colour failed: " + err.Error())
				}
			}()
		}
	}
	WaitForAnim_Queue(robot.Cfg.SerialNo)
	return false
}

func WaitForAnim_Queue(esn string) {
	for i, q := range AnimationQueues {
		if q.ESN == esn {
			if q.AnimCurrentlyPlaying {
				for range AnimationQueues[i].AnimDone {
					break
				}
				return
			}
		}
	}
}

func StartAnim_Queue(esn string) {
	// if animation is already playing, just wait for it to be done
	for i, q := range AnimationQueues {
		if q.ESN == esn {
			if q.AnimCurrentlyPlaying {
				for range AnimationQueues[i].AnimDone {
					logger.Println("(waiting for animation to be done...)")
					break
				}
			} else {
				AnimationQueues[i].AnimCurrentlyPlaying = true
			}
			return
		}
	}
	var aq AnimationQueue
	aq.AnimCurrentlyPlaying = true
	aq.AnimDone = make(chan bool)
	aq.ESN = esn
	AnimationQueues = append(AnimationQueues, aq)
}

func StopAnim_Queue(esn string) {
	for i, q := range AnimationQueues {
		if q.ESN == esn {
			AnimationQueues[i].AnimCurrentlyPlaying = false
			select {
			case AnimationQueues[i].AnimDone <- true:
			default:
			}
		}
	}
}

type AnimationQueue struct {
	ESN                  string
	AnimDone             chan bool
	AnimCurrentlyPlaying bool
}

var AnimationQueues []AnimationQueue
