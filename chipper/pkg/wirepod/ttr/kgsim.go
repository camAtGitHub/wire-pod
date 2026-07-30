package wirepod_ttr

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"

	"github.com/fforchino/vector-go-sdk/pkg/vector"
	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
	"github.com/kercre123/wire-pod/chipper/pkg/logger"
	"github.com/kercre123/wire-pod/chipper/pkg/vars"
	"github.com/kercre123/wire-pod/chipper/pkg/wirepod/robotsession"
	"github.com/sashabaranov/go-openai"
)

// kgsimControlTimeout bounds one speak/search BehaviorControl lease (LLM answers can be long).
const kgsimControlTimeout = 10 * time.Minute

func GetChat(esn string) vars.RememberedChat {
	for _, chat := range vars.RememberedChats {
		if chat.ESN == esn {
			return chat
		}
	}
	return vars.RememberedChat{
		ESN: esn,
	}
}

func PlaceChat(chat vars.RememberedChat) {
	for i, achat := range vars.RememberedChats {
		if achat.ESN == chat.ESN {
			vars.RememberedChats[i] = chat
			return
		}
	}
	vars.RememberedChats = append(vars.RememberedChats, chat)
}

// remember last 16 lines of chat
func Remember(user, ai openai.ChatCompletionMessage, esn string) {
	chatAppend := []openai.ChatCompletionMessage{
		user,
		ai,
	}
	currentChat := GetChat(esn)
	if len(currentChat.Chats) == 16 {
		var newChat vars.RememberedChat
		newChat.ESN = currentChat.ESN
		for i, chat := range currentChat.Chats {
			if i < 2 {
				continue
			}
			newChat.Chats = append(newChat.Chats, chat)
		}
		currentChat = newChat
	}
	currentChat.ESN = esn
	currentChat.Chats = append(currentChat.Chats, chatAppend...)
	PlaceChat(currentChat)
}

func isMn(r rune) bool {
	// Remove the characters that are not related to Vietnamese.
	// Retain the tonal marks and diacritics such as the circumflex, ơ, and ư in Vietnamese.
	keepMarks := []rune{
		'\u0300', // Dấu huyền
		'\u0301', // Dấu sắc
		'\u0303', // Dấu ngã
		'\u0309', // Dấu hỏi
		'\u0323', // Dấu nặng
		'\u0302', // Dấu mũ (â, ê, ô)
		'\u031B', // Dấu ơ và ư
		'\u0306', // Dấu trầm
	}
	if unicode.Is(unicode.Mn, r) {
		for _, mark := range keepMarks {
			if r == mark {
				return false
			}
		}
		return true
	}
	return false
}

func removeSpecialCharacters(str string) string {

	// these two lines create a transformation that decomposes characters, removes non-spacing marks (like diacritics), and then recomposes the characters, effectively removing special characters
	t := transform.Chain(norm.NFD, transform.RemoveFunc(isMn), norm.NFC)
	result, _, _ := transform.String(t, str)

	// Define the regular expression to match special characters.
	// NOTE: '@' is deliberately NOT in this class. It is handled further down
	// by the "(a)" substitution so that email addresses and handles are spoken
	// rather than collapsed into one run-on word.
	re := regexp.MustCompile(`[&^*#]`)

	// Replace special characters with an empty string
	result = removeEmojis(re.ReplaceAllString(result, ""))

	// Replace special characters with ASCII
	// * COPY/PASTE TO ADD MORE CHARACTERS:
	//   result = strings.ReplaceAll(result, "", "")
	result = strings.ReplaceAll(result, "‘", "'")
	result = strings.ReplaceAll(result, "’", "'")
	result = strings.ReplaceAll(result, "“", "\"")
	result = strings.ReplaceAll(result, "”", "\"")
	result = strings.ReplaceAll(result, "—", "-")
	result = strings.ReplaceAll(result, "–", "-")
	result = strings.ReplaceAll(result, "…", "...")
	result = strings.ReplaceAll(result, "\u00A0", " ")
	result = strings.ReplaceAll(result, "•", "*")
	result = strings.ReplaceAll(result, "¼", "1/4")
	result = strings.ReplaceAll(result, "½", "1/2")
	result = strings.ReplaceAll(result, "¾", "3/4")
	result = strings.ReplaceAll(result, "×", "x")
	result = strings.ReplaceAll(result, "÷", "/")
	result = strings.ReplaceAll(result, "ç", "c")
	result = strings.ReplaceAll(result, "©", "(c)")
	result = strings.ReplaceAll(result, "®", "(r)")
	result = strings.ReplaceAll(result, "™", "(tm)")
	result = strings.ReplaceAll(result, "@", "(a)")
	return result
}

// endsWithQuestion reports whether an assembled response finishes on a question
// to the user, tolerating a trailing closing quote or bracket.
func endsWithQuestion(s string) bool {
	t := strings.TrimSpace(s)
	t = strings.TrimRight(t, "\"')")
	return strings.HasSuffix(strings.TrimSpace(t), "?")
}

// needsVoiceRequestBackstop reports whether a conversation-mode response asked
// the user something but never emitted newVoiceRequest.
//
// This case is a dead end the user cannot recover from: Vector asks, the
// microphone never opens, and their answer goes nowhere. The prompt states the
// pairing as a hard rule, but a model that ignores it should not be able to
// strand the user, so the pairing is enforced here as well.
//
// Gate matches CreatePrompt: SaveChat alone (not isKG && SaveChat). Intent-graph
// LLM always has isKG=false; requiring isKG left the backstop dead on the
// normal Hey Vector path even when conversation mode was ON in the prompt.
//
// Note this inspects the raw response text, which still contains the {{...}}
// command literals - GetActionsFromString runs later, in the consumer loop.
func needsVoiceRequestBackstop(full string) bool {
	if !vars.APIConfig.Knowledge.CommandsEnable {
		return false
	}
	if !vars.APIConfig.Knowledge.SaveChat {
		// Conversation mode is off; the prompt tells the model not to ask
		// questions at all, and reopening the mic here would contradict that.
		return false
	}
	if strings.Contains(full, "newVoiceRequest") {
		return false
	}
	return endsWithQuestion(full)
}

// voiceRequestBackstopChunk is appended as its own chunk so the consumer loop
// parses it into an ActionNewRequest exactly as if the model had emitted it.
const voiceRequestBackstopChunk = "{{newVoiceRequest||now}}"

// normalizeForSpeech applies substitutions that need more than one character of
// context to match, and so cannot run on individual stream deltas.
//
// removeSpecialCharacters is called per delta, where a rule like " AI " almost
// never matches: the provider streams "AI" as its own token, so the leading and
// trailing spaces land in neighbouring deltas. This runs instead on whole
// sentence chunks, once the chunker has assembled them.
func normalizeForSpeech(str string) string {
	result := str
	result = strings.ReplaceAll(result, " AI ", " A. I. ")
	result = strings.ReplaceAll(result, " AI.", " A. I.")
	result = strings.ReplaceAll(result, " AI,", " A. I.,")
	return result
}

func removeEmojis(input string) string {
	// a mess, but it works!
	re := regexp.MustCompile(`[\x{1F600}-\x{1F64F}]|[\x{1F300}-\x{1F5FF}]|[\x{1F680}-\x{1F6FF}]|[\x{1F1E0}-\x{1F1FF}]|[\x{2600}-\x{26FF}]|[\x{2700}-\x{27BF}]|[\x{1F900}-\x{1F9FF}]|[\x{1F004}]|[\x{1F0CF}]|[\x{1F18E}]|[\x{1F191}-\x{1F251}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]|[\x{1F004}-\x{1F0CF}]|[\x{1F191}-\x{1F251}]|[\x{2B50}]`)
	result := re.ReplaceAllString(input, "")
	return result
}

func CreateAIReq(transcribedText, esn string, gpt3tryagain, isKG bool) openai.ChatCompletionRequest {
	defaultPrompt := "You are a helpful, animated robot called Vector. Keep the response concise yet informative."

	var nChat []openai.ChatCompletionMessage

	smsg := openai.ChatCompletionMessage{
		Role: openai.ChatMessageRoleSystem,
	}
	if strings.TrimSpace(vars.APIConfig.Knowledge.OpenAIPrompt) != "" {
		smsg.Content = strings.TrimSpace(vars.APIConfig.Knowledge.OpenAIPrompt)
	} else {
		smsg.Content = defaultPrompt
	}

	var model string

	if gpt3tryagain {
		model = openai.GPT3Dot5Turbo
	} else if vars.APIConfig.Knowledge.Provider == "openai" {
		model = openai.GPT4oMini
		logger.Println("Using " + model)
	} else {
		logger.Println("Using " + vars.APIConfig.Knowledge.Model)
		model = vars.APIConfig.Knowledge.Model
	}

	smsg.Content = CreatePrompt(smsg.Content, model, isKG)

	nChat = append(nChat, smsg)
	if vars.APIConfig.Knowledge.SaveChat {
		rchat := GetChat(esn)
		logger.Println("Using remembered chats, length of " + fmt.Sprint(len(rchat.Chats)) + " messages")
		nChat = append(nChat, rchat.Chats...)
	}
	nChat = append(nChat, openai.ChatCompletionMessage{
		Role:    openai.ChatMessageRoleUser,
		Content: transcribedText,
	})

	aireq := openai.ChatCompletionRequest{
		Model:            model,
		MaxTokens:        2048,
		Temperature:      1,
		TopP:             1,
		FrequencyPenalty: 0,
		PresencePenalty:  0,
		Messages:         nChat,
		Stream:           true,
	}
	return aireq
}

func StreamingKGSim(req interface{}, esn string, transcribedText string, isKG bool) (string, error) {
	if robotsession.Default == nil {
		return "", errors.New("robotsession.Default is nil")
	}
	baseCtx := context.Background()
	sess, err := robotsession.Default.Get(baseCtx, esn)
	if err != nil {
		return "", err
	}
	// Shared session: do not Close after this query.
	_ = sess.StartStateStream(context.Background())

	stop := make(chan bool, 1)
	// stopStop: single consumer = InterruptKGSimWhenTouchedOrWaked only.
	// StreamingKGSim is the sole sender (normal completion / teardown).
	stopStop := make(chan bool, 1)
	kgReadyToAnswer := make(chan bool, 1)
	kgStopLooping := false

	// actionCtx is cancelled on interrupt or speak end; PerformActions /
	// DoGetImage check it instead of competing on stopStop.
	actionCtx, actionCancel := context.WithCancel(baseCtx)
	defer actionCancel()

	// Parent cancel for BehaviorControl lease (interrupt + normal completion).
	controlParent, controlCancel := context.WithCancel(baseCtx)
	defer controlCancel()

	// isKG: hold one WithControl lease for searching anims + speak (start after grant).
	// !isKG: control starts only after first LLM content (below).
	startGranted := make(chan bool, 1)
	controlDone := make(chan error, 1)
	var speakRobot *vector.Vector
	var speakCtx context.Context

	if isKG {
		go func() {
			controlDone <- sess.WithControl(controlParent, robotsession.ControlOptions{Timeout: kgsimControlTimeout},
				func(ctx context.Context, v *vector.Vector) error {
					speakRobot = v
					speakCtx = ctx
					// Searching animation until ready to answer.
					searchDone := make(chan struct{})
					go func() {
						defer close(searchDone)
						for {
							if kgStopLooping {
								select {
								case kgReadyToAnswer <- true:
								default:
								}
								return
							}
							select {
							case <-ctx.Done():
								return
							default:
							}
							_, _ = v.Conn.PlayAnimation(ctx, &vectorpb.PlayAnimationRequest{
								Animation: &vectorpb.Animation{
									Name: "anim_knowledgegraph_searching_01",
								},
								Loops: 1,
							})
							time.Sleep(time.Second / 3)
						}
					}()
					select {
					case startGranted <- true:
					default:
					}
					// Hold lease until control parent cancelled (speak loop finished or interrupt).
					// Concurrent speak RPCs use speakRobot set below before this signal.
					<-ctx.Done()
					<-searchDone
					return nil
				})
		}()
		// Wait for BC grant before LLM so searching anims run under control.
		select {
		case <-startGranted:
		case err := <-controlDone:
			return "", err
		}
	}

	var fullRespText string
	var fullfullRespText string
	var fullRespSlice []string
	var isDone bool
	var c *openai.Client
	switch vars.APIConfig.Knowledge.Provider {
	case "together":
		if vars.APIConfig.Knowledge.Model == "" {
			vars.APIConfig.Knowledge.Model = "meta-llama/Llama-3-70b-chat-hf"
			vars.WriteConfigToDisk()
		}
		conf := openai.DefaultConfig(vars.APIConfig.Knowledge.Key)
		conf.BaseURL = "https://api.together.xyz/v1"
		c = openai.NewClientWithConfig(conf)
	case "custom":
		conf := openai.DefaultConfig(vars.APIConfig.Knowledge.Key)
		conf.BaseURL = vars.APIConfig.Knowledge.Endpoint
		c = openai.NewClientWithConfig(conf)
	case "openai":
		c = openai.NewClient(vars.APIConfig.Knowledge.Key)
	}
	speakReady := make(chan string)
	successIntent := make(chan bool)

	aireq := CreateAIReq(transcribedText, esn, false, isKG)

	stream, err := c.CreateChatCompletionStream(baseCtx, aireq)
	if err != nil {
		log.Printf("Error creating chat completion stream: %v", err)
		if strings.Contains(err.Error(), "does not exist") && vars.APIConfig.Knowledge.Provider == "openai" {
			logger.Println("GPT-4 model cannot be accessed with this API key. You likely need to add more than $5 dollars of funds to your OpenAI account.")
			logger.LogUI("GPT-4 model cannot be accessed with this API key. You likely need to add more than $5 dollars of funds to your OpenAI account.")
			aireq := CreateAIReq(transcribedText, esn, true, isKG)
			logger.Println("Falling back to " + aireq.Model)
			logger.LogUI("Falling back to " + aireq.Model)
			stream, err = c.CreateChatCompletionStream(baseCtx, aireq)
			if err != nil {
				logger.Println("OpenAI still not returning a response even after falling back. Erroring.")
				controlCancel()
				return "", err
			}
		} else {
			if isKG {
				kgStopLooping = true
				select {
				case <-kgReadyToAnswer:
				case <-time.After(2 * time.Second):
				}
				controlCancel()
				time.Sleep(time.Second / 3)
				KGSim(esn, "There was an error getting data from the L. L. M.")
			}
			return "", err
		}
	}
	nChat := aireq.Messages
	nChat = append(nChat, openai.ChatCompletionMessage{
		Role: openai.ChatMessageRoleAssistant,
	})
	fmt.Println("LLM stream response: ")
	go func() {
		for {
			response, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				// prevents a crash
				if len(fullRespSlice) == 0 {
					logger.Println("LLM returned no response")
					successIntent <- false
					if isKG {
						kgStopLooping = true
						select {
						case <-kgReadyToAnswer:
						case <-time.After(2 * time.Second):
						}
						controlCancel()
						time.Sleep(time.Second / 3)
						KGSim(esn, "There was an error getting data from the L. L. M.")
					}
					break
				}
				// if fullRespSlice != fullRespText, add that missing bit to fullRespSlice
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
				if needsVoiceRequestBackstop(fullfullRespText) {
					logger.Println("LLM asked a question without newVoiceRequest; appending it so the mic reopens")
					fullRespSlice = append(fullRespSlice, voiceRequestBackstopChunk)
				}
				// isDone is set only after every append above. Setting it earlier
				// lets the consumer loop see an exhausted slice and break out
				// before the trailing chunks land, dropping them silently.
				isDone = true
				if vars.APIConfig.Knowledge.SaveChat {
					Remember(openai.ChatCompletionMessage{
						Role:    openai.ChatMessageRoleUser,
						Content: transcribedText,
					},
						openai.ChatCompletionMessage{
							Role:    openai.ChatMessageRoleAssistant,
							Content: newStr,
						},
						esn)
				}
				logger.LogUI("LLM response for " + esn + ": " + newStr)
				logger.Println("LLM stream finished")
				return
			}

			if err != nil {
				logger.Println("Stream error: " + err.Error())
				return
			}

			if len(response.Choices) == 0 {
				logger.Println("Empty response")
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
				case successIntent <- true:
				default:
				}
				select {
				case speakReady <- chunk:
				default:
				}
			}
		}
	}()
	for is := range successIntent {
		if is {
			if !isKG {
				IntentPass(req, "intent_greeting_hello", transcribedText, map[string]string{}, false)
			}
			break
		} else {
			controlCancel()
			return "", errors.New("llm returned no response")
		}
	}
	time.Sleep(time.Millisecond * 200)

	// !isKG: take control only for the speak segment.
	if !isKG {
		go func() {
			controlDone <- sess.WithControl(controlParent, robotsession.ControlOptions{Timeout: kgsimControlTimeout},
				func(ctx context.Context, v *vector.Vector) error {
					speakRobot = v
					speakCtx = ctx
					select {
					case startGranted <- true:
					default:
					}
					<-ctx.Done()
					return nil
				})
		}()
		select {
		case <-startGranted:
		case err := <-controlDone:
			return "", err
		}
	}

	var interrupted atomic.Bool
	go func() {
		if InterruptKGSimWhenTouchedOrWaked(sess, stop, stopStop) {
			interrupted.Store(true)
			actionCancel()
			controlCancel()
		}
	}()
	// When stop is signaled by interrupt, cancel actionCtx + control.
	go func() {
		select {
		case <-stop:
			actionCancel()
			controlCancel()
		case <-controlParent.Done():
			actionCancel()
		}
	}()

	var TTSLoopAnimation string
	var TTSGetinAnimation string
	if isKG {
		TTSLoopAnimation = "anim_knowledgegraph_answer_01"
		TTSGetinAnimation = "anim_knowledgegraph_searching_getout_01"
	} else {
		TTSLoopAnimation = "anim_tts_loop_02"
		TTSGetinAnimation = "anim_getin_tts_01"
	}

	// Wait until We have a robot under control.
	if speakRobot == nil || speakCtx == nil {
		controlCancel()
		return "", errors.New("kgsim: behavior control not granted")
	}
	robot := speakRobot
	ctx := speakCtx

	var stopTTSLoop bool
	TTSLoopStopped := make(chan bool)
	if isKG {
		kgStopLooping = true
		select {
		case <-kgReadyToAnswer:
		case <-time.After(5 * time.Second):
		}
	} else {
		time.Sleep(time.Millisecond * 300)
	}
	robot.Conn.PlayAnimation(
		ctx,
		&vectorpb.PlayAnimationRequest{
			Animation: &vectorpb.Animation{
				Name: TTSGetinAnimation,
			},
			Loops: 1,
		},
	)
	if !vars.APIConfig.Knowledge.CommandsEnable {
		go func() {
			for {
				if stopTTSLoop {
					TTSLoopStopped <- true
					break
				}
				select {
				case <-ctx.Done():
					TTSLoopStopped <- true
					return
				default:
				}
				robot.Conn.PlayAnimation(
					ctx,
					&vectorpb.PlayAnimationRequest{
						Animation: &vectorpb.Animation{
							Name: TTSLoopAnimation,
						},
						Loops: 1,
					},
				)
			}
		}()
	}
	var disconnect bool
	numInResp := 0
	for {
		respSlice := fullRespSlice
		if len(respSlice)-1 < numInResp {
			if !isDone {
				logger.Println("Waiting for more content from LLM...")
				select {
				case <-speakReady:
					respSlice = fullRespSlice
				case <-ctx.Done():
					interrupted.Store(true)
				}
				if interrupted.Load() || ctx.Err() != nil {
					break
				}
			} else {
				break
			}
		}
		if interrupted.Load() || ctx.Err() != nil {
			break
		}
		if len(respSlice)-1 < numInResp {
			continue
		}
		logger.Println(respSlice[numInResp])
		acts := GetActionsFromString(respSlice[numInResp])
		nChat[len(nChat)-1].Content = fullRespText
		disconnect = PerformActions(nChat, acts, robot, actionCtx)
		if disconnect {
			break
		}
		numInResp = numInResp + 1
	}
	if !vars.APIConfig.Knowledge.CommandsEnable {
		stopTTSLoop = true
		select {
		case <-TTSLoopStopped:
		case <-time.After(3 * time.Second):
		}
	}
	time.Sleep(time.Millisecond * 100)
	// End action loops (if not already cancelled by interrupt) and wake interrupter.
	actionCancel()
	select {
	case stopStop <- true:
	default:
	}
	// Release BehaviorControl (cancel tears stream; WithControl also sends ControlRelease).
	controlCancel()
	select {
	case <-controlDone:
	case <-time.After(5 * time.Second):
	}
	return "", nil
}

// KGSim speaks textToSay on the robot via robotsession (async; returns immediately).
// Uses WithControl — does not dial vector.New or hold a per-query channel.
func KGSim(esn string, textToSay string) error {
	if robotsession.Default == nil {
		return errors.New("robotsession.Default is nil")
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), kgsimControlTimeout)
		defer cancel()
		sess, err := robotsession.Default.Get(ctx, esn)
		if err != nil {
			logger.Println("KGSim: Get session " + esn + ": " + err.Error())
			return
		}
		err = sess.WithControl(ctx, robotsession.ControlOptions{Timeout: kgsimControlTimeout},
			func(ctx context.Context, robot *vector.Vector) error {
				time.Sleep(time.Millisecond * 300)
				_, _ = robot.Conn.PlayAnimation(
					ctx,
					&vectorpb.PlayAnimationRequest{
						Animation: &vectorpb.Animation{
							Name: "anim_getin_tts_01",
						},
						Loops: 1,
					},
				)
				var stopTTSLoop bool
				var TTSLoopStopped bool
				go func() {
					for {
						if stopTTSLoop {
							TTSLoopStopped = true
							return
						}
						select {
						case <-ctx.Done():
							TTSLoopStopped = true
							return
						default:
						}
						_, _ = robot.Conn.PlayAnimation(
							ctx,
							&vectorpb.PlayAnimationRequest{
								Animation: &vectorpb.Animation{
									Name: "anim_tts_loop_02",
								},
								Loops: 1,
							},
						)
					}
				}()
				textToSaySplit := strings.Split(textToSay, ". ")
				for _, str := range textToSaySplit {
					_, err := robot.Conn.SayText(
						ctx,
						&vectorpb.SayTextRequest{
							Text:           str + ".",
							UseVectorVoice: true,
							DurationScalar: 1.0,
						},
					)
					if err != nil {
						logger.Println("KG SayText error: " + err.Error())
						break
					}
					if ctx.Err() != nil {
						break
					}
				}
				stopTTSLoop = true
				for i := 0; i < 500 && !TTSLoopStopped; i++ {
					time.Sleep(time.Millisecond * 10)
				}
				time.Sleep(time.Millisecond * 100)
				return nil
			})
		if err != nil {
			logger.Println("KGSim: WithControl " + esn + ": " + err.Error())
		}
	}()
	return nil
}
