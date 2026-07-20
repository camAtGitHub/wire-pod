package sdkapp

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/digital-dream-labs/hugh/grpc/client"
	"github.com/fforchino/vector-go-sdk/pkg/vector"
	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
	"github.com/kercre123/wire-pod/chipper/pkg/logger"
	"github.com/kercre123/wire-pod/chipper/pkg/vars"
	"github.com/kercre123/wire-pod/chipper/pkg/wirepod/robotsession"
)

var robots []Robot
var timerStopIndexes []int
var inhibitCreation bool

// Robot is the sdkapp HTTP façade entry for one connected bot.
//
// Option A (RobotSession, preferred):
//
//	When robotsession.Default != nil, newRobot uses Default.Get and reuses the
//	shared Session's *vector.Vector. sdkapp does NOT own that channel.
//	removeRobot must NOT call Registry.Drop — ttr (kgsim, sensor, ambient) may
//	still use the same Session. removeRobot only cancels UI-scoped streams/flags
//	(CamStreaming, EventsStreaming, BcAssumption) and the robot UI context.
//
// Fallback (Default nil):
//
//	newRobot dials via vector.New as before (commented path for early startup /
//	tests before TASK-10 wires Default). removeRobot then Close()s that private
//	Vector so it does not leak.
//
// Stim EventStream uses secondary ConnectionId "wirepod-ui-<esn>" (opened on
// demand in begin_event_stream) so it does not steal primary wirepod-<esn>.
type Robot struct {
	ESN               string
	GUID              string
	Target            string
	Vector            *vector.Vector
	Session           *robotsession.Session // non-nil when obtained via robotsession
	BcAssumption      bool
	CamStreaming      bool
	EventStreamClient vectorpb.ExternalInterface_EventStreamClient
	EventsStreaming   bool
	StimState         float32
	ConnTimer         int32
	Ctx               context.Context
	cancel            context.CancelFunc // cancels Ctx (UI streams); never Drop session
}

func newRobot(serial string) (Robot, int, error) {
	inhibitCreation = true
	var RobotObj Robot

	// UI-scoped context: cancelled in removeRobot to tear down EventStream/BC/cam.
	// Does not Drop the shared robotsession.
	ctx, cancel := context.WithCancel(context.Background())
	RobotObj.Ctx = ctx
	RobotObj.cancel = cancel

	// --- Option A: share process-wide robotsession ---
	if robotsession.Default != nil {
		sess, err := robotsession.Default.Get(ctx, serial)
		if err != nil {
			cancel()
			inhibitCreation = false
			return RobotObj, 0, err
		}
		RobotObj.Session = sess
		RobotObj.ESN = sess.ESN
		RobotObj.Target = sess.Target
		for _, bot := range vars.BotInfo.Robots {
			if strings.EqualFold(serial, bot.Esn) {
				if bot.GUID == "" {
					RobotObj.GUID = vars.BotInfo.GlobalGUID
				} else {
					RobotObj.GUID = bot.GUID
				}
				break
			}
		}
		logger.Println("Connecting to " + serial + " via robotsession (GUID " + RobotObj.GUID + ")")
		v := sess.Robot()
		if v == nil {
			cancel()
			inhibitCreation = false
			return RobotObj, 0, fmt.Errorf("robotsession: no vector for %s", sess.ESN)
		}
		RobotObj.Vector = v
		// Stim stream is on-demand (begin_event_stream) with ConnectionId
		// wirepod-ui-<esn>; do not open a primary-hostile empty-id stream here.
		RobotObj.CamStreaming = false
		RobotObj.EventsStreaming = false

		robots = append(robots, RobotObj)
		robotIndex := len(robots) - 1
		go connTimer(robotIndex)
		inhibitCreation = false
		return RobotObj, robotIndex, nil
	}

	// --- Fallback: robotsession.Default is nil (registry not wired yet). ---
	// Prefer Default = NewRegistry() at chipper start (TASK-10). This path
	// keeps sdkapp usable before that wiring lands.
	matched := false
	for _, robot := range vars.BotInfo.Robots {
		if strings.EqualFold(serial, robot.Esn) {
			RobotObj.ESN = strings.TrimSpace(strings.ToLower(serial))
			RobotObj.Target = robot.IPAddress + ":443"
			matched = true
			if robot.GUID == "" {
				RobotObj.GUID = vars.BotInfo.GlobalGUID
			} else {
				RobotObj.GUID = robot.GUID
			}
			logger.Println("Connecting to " + serial + " with GUID " + RobotObj.GUID + " (vector.New fallback; robotsession.Default nil)")
		}
	}
	if !matched {
		cancel()
		inhibitCreation = false
		return RobotObj, 0, fmt.Errorf("error: robot not found in SDK info file")
	}

	var err error
	RobotObj.Vector, err = vector.New(
		vector.WithTarget(RobotObj.Target),
		vector.WithSerialNo(RobotObj.ESN),
		vector.WithToken(RobotObj.GUID),
	)
	if err != nil {
		cancel()
		inhibitCreation = false
		return RobotObj, 0, err
	}

	// connection check
	_, err = RobotObj.Vector.Conn.BatteryState(ctx, &vectorpb.BatteryStateRequest{})
	if err != nil {
		_ = RobotObj.Vector.Close()
		RobotObj.Vector = nil
		cancel()
		inhibitCreation = false
		return RobotObj, 0, err
	}

	// Stim EventStream deferred to begin_event_stream (secondary ConnectionId).
	RobotObj.CamStreaming = false
	RobotObj.EventsStreaming = false

	robots = append(robots, RobotObj)
	robotIndex := len(robots) - 1
	go connTimer(robotIndex)

	inhibitCreation = false
	return RobotObj, robotIndex, nil
}

func getRobot(serial string) (Robot, int, error) {
	// look in robot list
	for {
		if !inhibitCreation {
			break
		}
		time.Sleep(time.Second / 2)
	}
	for index, robot := range robots {
		if strings.EqualFold(serial, robot.ESN) {
			return robot, index, nil
		}
	}
	return newRobot(serial)
}

// if connection is inactive for more than 5 minutes, remove robot
// run this as a goroutine
func connTimer(ind int) {
	// Check if the index is in the list
	if len(robots) <= ind {
		return
	}

	robots[ind].ConnTimer = 0
	for {
		time.Sleep(time.Second)
		// check if timer needs to be stopped
		for _, num := range timerStopIndexes {
			if num == ind {
				logger.Println("Conn timer for robot index " + strconv.Itoa(ind) + " stopping")
				var newIndexes []int
				for _, num := range timerStopIndexes {
					if num != ind {
						newIndexes = append(newIndexes, num)
					}
				}
				timerStopIndexes = newIndexes
				return
			}
		}
		if robots[ind].ConnTimer >= 300 {
			logger.Println("Closing SDK connection for " + robots[ind].ESN + ", source: connTimer")
			removeRobot(robots[ind].ESN, "connTimer")
			return
		}
		robots[ind].ConnTimer = robots[ind].ConnTimer + 1
	}
}

// removeRobot tears down the sdkapp UI façade for serial.
//
// Session-sharing policy (Option A): never robotsession.Default.Drop from here.
// Shared sessions remain for ttr/sensor/ambient. Only UI flags and Ctx are
// cancelled. If this entry used a private vector.New (Default was nil), Close
// that Vector to avoid channel leaks.
func removeRobot(serial, source string) {
	inhibitCreation = true
	var newRobots []Robot
	for ind, robot := range robots {
		if !strings.EqualFold(serial, robot.ESN) {
			newRobots = append(newRobots, robot)
		} else {
			if source == "server" {
				timerStopIndexes = append(timerStopIndexes, ind)
			}
			// Stop UI streams/flags first so loops exit.
			robots[ind].CamStreaming = false
			robots[ind].EventsStreaming = false
			robots[ind].BcAssumption = false
			if robots[ind].cancel != nil {
				robots[ind].cancel()
			}
			// Private dial only: shared Session.Vector must not be Closed here.
			if robots[ind].Session == nil && robots[ind].Vector != nil {
				if err := robots[ind].Vector.Close(); err != nil {
					logger.Println("removeRobot Close " + robots[ind].ESN + ": " + err.Error())
				}
			}
			// give time for UI loops to notice flags / ctx cancel
			time.Sleep(time.Second * 3)
		}
	}
	robots = newRobots
	inhibitCreation = false
}

func NewWP(serial string, useGlobal bool) (*vector.Vector, error) {
	var target, guid string
	if serial == "" {
		return nil, fmt.Errorf("serial string missing")
	}
	matched := false
	for _, robot := range vars.BotInfo.Robots {
		if strings.EqualFold(serial, robot.Esn) {
			matched = true
			target = robot.IPAddress + ":443"
			guid = robot.GUID
			break
		}
	}
	if !matched {
		logger.Println("serial did not match any bot in bot json")
		return nil, errors.New("serial did not match any bot in bot json")
	}
	c, err := client.New(
		client.WithTarget(target),
		client.WithInsecureSkipVerify(),
	)
	if err != nil {
		return nil, err
	}
	if err := c.Connect(); err != nil {
		return nil, err
	}
	return vector.New(
		vector.WithTarget(target),
		vector.WithSerialNo(serial),
		vector.WithToken(guid),
	)
}
