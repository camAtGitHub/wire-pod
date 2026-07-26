package robotsession

import (
	"context"
	"fmt"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vector"
	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
)

// defaultControlTimeout bounds one BehaviorControl lease when ControlOptions.Timeout is zero.
const defaultControlTimeout = 30 * time.Second

// ControlOptions configures a WithControl lease.
type ControlOptions struct {
	// Priority defaults to OVERRIDE_BEHAVIORS when zero/UNKNOWN.
	Priority vectorpb.ControlRequest_Priority
	// Timeout defaults to 30s when zero. Bounds the BehaviorControl stream ctx
	// (and thus grant wait + work). cancel always tears the stream down.
	Timeout time.Duration
}

// normalizeControlOptions applies plan defaults (30s, OVERRIDE_BEHAVIORS).
func normalizeControlOptions(opt ControlOptions) ControlOptions {
	if opt.Timeout <= 0 {
		opt.Timeout = defaultControlTimeout
	}
	switch opt.Priority {
	case vectorpb.ControlRequest_OVERRIDE_BEHAVIORS,
		vectorpb.ControlRequest_DEFAULT,
		vectorpb.ControlRequest_RESERVE_CONTROL:
		// keep explicit priorities
	default:
		// UNKNOWN (0) or unrecognized → speak-safe default
		opt.Priority = vectorpb.ControlRequest_OVERRIDE_BEHAVIORS
	}
	return opt
}

// buildControlRequest builds a ControlRequest message (package helper for tests).
func buildControlRequest(priority vectorpb.ControlRequest_Priority) *vectorpb.BehaviorControlRequest {
	return &vectorpb.BehaviorControlRequest{
		RequestType: &vectorpb.BehaviorControlRequest_ControlRequest{
			ControlRequest: &vectorpb.ControlRequest{
				Priority: priority,
			},
		},
	}
}

// buildControlRelease builds a ControlRelease message.
func buildControlRelease() *vectorpb.BehaviorControlRequest {
	return &vectorpb.BehaviorControlRequest{
		RequestType: &vectorpb.BehaviorControlRequest_ControlRelease{
			ControlRelease: &vectorpb.ControlRelease{},
		},
	}
}

// acquireControl queues for the single BehaviorControl lease, respecting ctx cancel.
func (s *Session) acquireControl(ctx context.Context) error {
	s.controlOnce.Do(func() {
		s.controlMu = make(chan struct{}, 1)
		s.controlMu <- struct{}{} // free
	})
	select {
	case <-s.controlMu:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// releaseControl returns the lease token. Must pair with a successful acquireControl.
func (s *Session) releaseControl() {
	s.controlMu <- struct{}{}
}

// WithControl serializes BehaviorControl: one lease at a time per Session.
// Opens BC under ctx∩timeout, waits for grant, runs fn, then ControlRelease + cancel.
// Cancel always runs (defer) so the robot-side stream is torn down even if
// ControlRelease fails — ControlRelease alone leaves the stream open.
func (s *Session) WithControl(ctx context.Context, opt ControlOptions, fn func(ctx context.Context, v *vector.Vector) error) error {
	if s == nil {
		return fmt.Errorf("robotsession: nil Session")
	}
	if ctx == nil {
		return fmt.Errorf("robotsession: nil context")
	}
	if fn == nil {
		return fmt.Errorf("robotsession: nil control fn")
	}

	opt = normalizeControlOptions(opt)

	if err := s.EnsureConnected(ctx); err != nil {
		return err
	}

	if err := s.acquireControl(ctx); err != nil {
		return fmt.Errorf("robotsession: control wait %s: %w", s.ESN, err)
	}
	defer s.releaseControl()

	// Bound the whole acquire→grant→work→release cycle. defer cancel ALWAYS
	// tears the BehaviorControl stream on the robot.
	bcCtx, cancel := context.WithTimeout(ctx, opt.Timeout)
	defer cancel()

	s.mu.Lock()
	v := s.vector
	s.mu.Unlock()
	if v == nil {
		return fmt.Errorf("robotsession: no connection for %s", s.ESN)
	}

	bc, err := v.Conn.BehaviorControl(bcCtx)
	if err != nil {
		return fmt.Errorf("robotsession: BehaviorControl %s: %w", s.ESN, err)
	}

	if err := bc.Send(buildControlRequest(opt.Priority)); err != nil {
		return fmt.Errorf("robotsession: ControlRequest %s: %w", s.ESN, err)
	}

	// Wait for grant. KeepAlive / other messages are ignored. No busy-wait.
	for {
		resp, err := bc.Recv()
		if err != nil {
			return fmt.Errorf("robotsession: control grant %s: %w", s.ESN, err)
		}
		if resp.GetControlGrantedResponse() != nil {
			break
		}
	}

	fnErr := fn(bcCtx, v)

	// Best-effort release; cancel (deferred) is what actually ends the stream.
	_ = bc.Send(buildControlRelease())

	return fnErr
}

// Say is WithControl + SayText (UseVectorVoice true, DurationScalar 1.0).
// Default priority OVERRIDE_BEHAVIORS and 30s timeout.
func (s *Session) Say(ctx context.Context, text string) error {
	return s.WithControl(ctx, ControlOptions{}, func(ctx context.Context, v *vector.Vector) error {
		_, err := v.Conn.SayText(ctx, &vectorpb.SayTextRequest{
			Text:           text,
			UseVectorVoice: true,
			DurationScalar: 1.0,
		})
		if err != nil {
			return fmt.Errorf("robotsession: SayText %s: %w", s.ESN, err)
		}
		return nil
	})
}

// Unary runs fn with *vector.Vector without taking BehaviorControl
// (e.g. BatteryState, camera, settings-style unaries).
func (s *Session) Unary(ctx context.Context, fn func(ctx context.Context, v *vector.Vector) error) error {
	if s == nil {
		return fmt.Errorf("robotsession: nil Session")
	}
	if ctx == nil {
		return fmt.Errorf("robotsession: nil context")
	}
	if fn == nil {
		return fmt.Errorf("robotsession: nil unary fn")
	}
	if err := s.EnsureConnected(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	v := s.vector
	s.mu.Unlock()
	if v == nil {
		return fmt.Errorf("robotsession: no connection for %s", s.ESN)
	}
	return fn(ctx, v)
}
