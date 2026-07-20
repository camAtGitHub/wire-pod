package sdkapp

import (
	"context"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vector"
	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
	"github.com/kercre123/wire-pod/chipper/pkg/logger"
	"github.com/kercre123/wire-pod/chipper/pkg/wirepod/robotsession"
)

// uiControlHoldTimeout bounds a UI BehaviorControl lease. release_behavior_control
// clears BcAssumption and removeRobot cancels Ctx so the lease ends earlier.
// WithControl still requires a positive Timeout (0 → 30s default).
const uiControlHoldTimeout = 24 * time.Hour

func assumeBehaviorControl(robot Robot, robotIndex int, priority string) {
	pri := vectorpb.ControlRequest_DEFAULT
	if priority == "high" {
		pri = vectorpb.ControlRequest_OVERRIDE_BEHAVIORS
	}

	robots[robotIndex].BcAssumption = true

	go func() {
		// Prefer Session.WithControl: serialized with ttr speak leases, cancelable
		// BC stream (no busy-wait). Parent ctx is robot UI Ctx (cancelled on remove).
		sess := robot.Session
		if sess == nil && robotsession.Default != nil {
			s, err := robotsession.Default.Get(robot.Ctx, robot.ESN)
			if err != nil {
				logger.Println("assumeBehaviorControl Get: " + err.Error())
			} else {
				sess = s
			}
		}

		if sess != nil {
			err := sess.WithControl(robot.Ctx, robotsession.ControlOptions{
				Priority: pri,
				Timeout:  uiControlHoldTimeout,
			}, func(ctx context.Context, _ *vector.Vector) error {
				// Hold lease until UI releases, removeRobot, or timeout.
				return waitBcAssumptionClear(ctx, robotIndex)
			})
			if err != nil {
				logger.Println("assumeBehaviorControl WithControl: " + err.Error())
			}
			clearBcAssumption(robotIndex)
			return
		}

		// Fallback: private Vector + cancelable BC (Default nil / no session).
		assumeBehaviorControlDirect(robot, robotIndex, pri)
	}()
}

// waitBcAssumptionClear blocks until BcAssumption is false, index is gone, or ctx done.
// Uses a ticker (not busy-wait select/default).
func waitBcAssumptionClear(ctx context.Context, robotIndex int) error {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if robotIndex >= len(robots) || !robots[robotIndex].BcAssumption {
				return nil
			}
		}
	}
}

func clearBcAssumption(robotIndex int) {
	if robotIndex < len(robots) {
		robots[robotIndex].BcAssumption = false
	}
}

// assumeBehaviorControlDirect opens BehaviorControl on a private *vector.Vector
// under a cancelable context (no busy-wait). Used only when robotsession is unavailable.
func assumeBehaviorControlDirect(robot Robot, robotIndex int, pri vectorpb.ControlRequest_Priority) {
	if robot.Vector == nil {
		logger.Println("assumeBehaviorControlDirect: nil Vector")
		clearBcAssumption(robotIndex)
		return
	}

	bcCtx, cancel := context.WithCancel(robot.Ctx)
	defer cancel()

	r, err := robot.Vector.Conn.BehaviorControl(bcCtx)
	if err != nil {
		logger.Println("assumeBehaviorControlDirect BehaviorControl: " + err.Error())
		clearBcAssumption(robotIndex)
		return
	}

	req := &vectorpb.BehaviorControlRequest{
		RequestType: &vectorpb.BehaviorControlRequest_ControlRequest{
			ControlRequest: &vectorpb.ControlRequest{
				Priority: pri,
			},
		},
	}
	if err := r.Send(req); err != nil {
		logger.Println("assumeBehaviorControlDirect ControlRequest: " + err.Error())
		clearBcAssumption(robotIndex)
		return
	}

	// Wait for grant (Recv blocks; KeepAlives ignored). No busy-wait.
	for {
		ctrlresp, err := r.Recv()
		if err != nil {
			logger.Println("assumeBehaviorControlDirect grant: " + err.Error())
			clearBcAssumption(robotIndex)
			return
		}
		if ctrlresp.GetControlGrantedResponse() != nil {
			break
		}
	}

	// Hold until release / remove; then best-effort ControlRelease + cancel.
	_ = waitBcAssumptionClear(bcCtx, robotIndex)
	_ = r.Send(&vectorpb.BehaviorControlRequest{
		RequestType: &vectorpb.BehaviorControlRequest_ControlRelease{
			ControlRelease: &vectorpb.ControlRelease{},
		},
	})
	cancel() // cancel tears the BC stream on the robot
	clearBcAssumption(robotIndex)
}
