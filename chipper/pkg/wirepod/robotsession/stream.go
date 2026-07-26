package robotsession

import (
	"context"
	"fmt"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vector"
	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
	"github.com/kercre123/wire-pod/chipper/pkg/logger"
)

// State stream defaults (TASK-03).
const (
	stateStreamBackoffStart = 2 * time.Second
	stateStreamBackoffCap   = 30 * time.Second
	subscribeStateBuf       = 8
	defaultFaceProbeTimeout = 6 * time.Second
)

// StateConnectionID returns the stable non-empty ConnectionId for the long
// robot_state EventStream (intended primary): "wirepod-" + normalized ESN.
func StateConnectionID(esn string) string {
	return "wirepod-" + normalizeESN(esn)
}

// FaceConnectionID returns a secondary ConnectionId for short face probes:
// "wirepod-face-" + normalized ESN. Must not steal primary from the state stream.
func FaceConnectionID(esn string) string {
	return "wirepod-face-" + normalizeESN(esn)
}

// connectionIDFor is the internal alias used by StartStateStream.
func connectionIDFor(esn string) string {
	return StateConnectionID(esn)
}

// IsOnCharger reports ROBOT_STATUS_IS_ON_CHARGER from a RobotState snapshot.
// Nil-safe (returns false). Flag logic matches add-sensor-reactions.py.
func IsOnCharger(rs *vectorpb.RobotState) bool {
	if rs == nil {
		return false
	}
	return (rs.Status & uint32(vectorpb.RobotStatus_ROBOT_STATUS_IS_ON_CHARGER)) != 0
}

// IsCalmPower reports ROBOT_STATUS_CALM_POWER_MODE from a RobotState snapshot.
// Nil-safe (returns false). Flag logic matches add-sensor-reactions.py.
func IsCalmPower(rs *vectorpb.RobotState) bool {
	if rs == nil {
		return false
	}
	return (rs.Status & uint32(vectorpb.RobotStatus_ROBOT_STATUS_CALM_POWER_MODE)) != 0
}

// StartStateStream opens a long-lived EventStream whitelisted to robot_state and
// wake_word (low volume; needed for kgsim interrupt via SubscribeState), with
// ConnectionId StateConnectionID(esn). Starts a reconnect loop (backoff
// 2s→cap 30s) that exits when the session is Closed. Idempotent: second call
// while already running returns nil.
//
// Never whitelist robot_observed_face on this long stream (face probes are short
// and secondary — see ProbeFace).
//
// parent is used only for the initial EnsureConnected; the background loop is
// owned by the Session until Close.
func (s *Session) StartStateStream(parent context.Context) error {
	if s == nil {
		return fmt.Errorf("robotsession: nil Session")
	}
	if parent == nil {
		return fmt.Errorf("robotsession: nil context")
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return fmt.Errorf("robotsession: session closed for %s", s.ESN)
	}
	if s.streamStarted {
		s.mu.Unlock()
		return nil
	}
	s.streamStarted = true
	s.mu.Unlock()

	if err := s.EnsureConnected(parent); err != nil {
		s.mu.Lock()
		s.streamStarted = false
		s.mu.Unlock()
		return err
	}

	logger.Println("robotsession: starting state stream for " + s.ESN +
		" ConnectionId=" + connectionIDFor(s.ESN))
	go s.stateStreamLoop()
	return nil
}

// stateStreamLoop reconnects EventStream until the session is closed.
func (s *Session) stateStreamLoop() {
	backoff := stateStreamBackoffStart
	for {
		if s.isClosed() {
			return
		}

		// Ensure channel is healthy before opening the stream.
		dialCtx, dialCancel := context.WithTimeout(context.Background(), batteryHealthTimeout)
		err := s.EnsureConnected(dialCtx)
		dialCancel()
		if err != nil {
			logger.Println("robotsession: state stream connect " + s.ESN + ": " + err.Error())
			if s.waitOrClosed(backoff) {
				return
			}
			backoff = nextBackoff(backoff)
			continue
		}

		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return
		}
		v := s.vector
		streamCtx, streamCancel := context.WithCancel(context.Background())
		s.streamCancel = streamCancel
		s.mu.Unlock()

		if v == nil {
			streamCancel()
			if s.waitOrClosed(backoff) {
				return
			}
			backoff = nextBackoff(backoff)
			continue
		}

		gotEvent, recvErr := s.runStateStream(streamCtx, v)
		streamCancel()

		s.mu.Lock()
		// Only clear if we still own the cancel (Close may have replaced/cleared).
		if s.streamCancel != nil {
			// Compare by calling no-op safe clear: Close sets nil after cancel.
			s.streamCancel = nil
		}
		closed := s.closed
		s.mu.Unlock()

		if closed {
			return
		}
		if recvErr != nil {
			logger.Println("robotsession: state stream recv " + s.ESN + ": " + recvErr.Error())
		}
		if gotEvent {
			backoff = stateStreamBackoffStart
		}
		if s.waitOrClosed(backoff) {
			return
		}
		if !gotEvent {
			backoff = nextBackoff(backoff)
		}
	}
}

// runStateStream opens EventStream and Recv-loops until error or ctx cancel.
// Returns whether any robot_state was processed, and the terminal error.
func (s *Session) runStateStream(ctx context.Context, v *vector.Vector) (gotEvent bool, err error) {
	connID := connectionIDFor(s.ESN)
	if connID == "" || connID == "wirepod-" {
		return false, fmt.Errorf("robotsession: empty ConnectionId for state stream")
	}

	strm, err := v.Conn.EventStream(ctx, &vectorpb.EventRequest{
		ListType: &vectorpb.EventRequest_WhiteList{
			WhiteList: &vectorpb.FilterList{
				// robot_state for sensors/touch; wake_word for speak interrupt.
				// Never robot_observed_face on the long stream.
				List: []string{"robot_state", "wake_word"},
			},
		},
		ConnectionId: connID,
	})
	if err != nil {
		return false, fmt.Errorf("EventStream: %w", err)
	}

	for {
		resp, err := strm.Recv()
		if err != nil {
			return gotEvent, err
		}
		if resp == nil || resp.Event == nil {
			continue
		}
		ev := resp.Event
		if rs := ev.GetRobotState(); rs != nil {
			gotEvent = true
			s.storeRobotState(rs)
		}
		// Fan-out all whitelisted events (robot_state + wake_word) to subscribers.
		s.publishEvent(ev)
	}
}

func (s *Session) storeRobotState(rs *vectorpb.RobotState) {
	s.lastStateMu.Lock()
	s.lastRobotState = rs
	s.lastStateMu.Unlock()
}

// SubscribeState returns a buffered channel of events from the long state stream.
// Buffer is small; on overflow the oldest event is dropped. The channel is closed
// when ctx is cancelled or the session is Closed. Does not block on send.
//
// Caller must cancel via ctx — there is no other unsubscribe API.
func (s *Session) SubscribeState(ctx context.Context) <-chan *vectorpb.Event {
	ch := make(chan *vectorpb.Event, subscribeStateBuf)
	if s == nil {
		close(ch)
		return ch
	}
	if ctx == nil {
		close(ch)
		return ch
	}

	s.subMu.Lock()
	if s.subs == nil {
		s.subs = make(map[uint64]chan *vectorpb.Event)
	}
	id := s.nextSubID
	s.nextSubID++
	s.subs[id] = ch
	s.subMu.Unlock()

	go func() {
		select {
		case <-ctx.Done():
		case <-s.closeNotify():
		}
		s.subMu.Lock()
		if c, ok := s.subs[id]; ok {
			delete(s.subs, id)
			close(c)
		}
		s.subMu.Unlock()
	}()
	return ch
}

// publishEvent non-blocking fan-out; drops oldest on full subscriber buffers.
func (s *Session) publishEvent(ev *vectorpb.Event) {
	if ev == nil {
		return
	}
	s.subMu.Lock()
	defer s.subMu.Unlock()
	for _, ch := range s.subs {
		select {
		case ch <- ev:
		default:
			// Drop oldest, then try once more.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- ev:
			default:
			}
		}
	}
}

// LastRobotState returns the most recent robot_state from the long stream (may be nil).
func (s *Session) LastRobotState() *vectorpb.RobotState {
	if s == nil {
		return nil
	}
	s.lastStateMu.RLock()
	defer s.lastStateMu.RUnlock()
	return s.lastRobotState
}

// OnCharger reports whether the last robot_state has ROBOT_STATUS_IS_ON_CHARGER.
func (s *Session) OnCharger() bool {
	return IsOnCharger(s.LastRobotState())
}

// CalmPower reports whether the last robot_state has ROBOT_STATUS_CALM_POWER_MODE.
func (s *Session) CalmPower() bool {
	return IsCalmPower(s.LastRobotState())
}

// ProbeFace opens a short-lived EventStream for robot_observed_face only.
// Default timeout is 6s when timeout <= 0. ConnectionId is FaceConnectionID(esn)
// (secondary; must not use empty id). The stream context is always cancelled
// before return — never left open.
//
// sawAny is true if any RobotObservedFace event arrived. faceID/name are set from
// the first recognized named face (FaceId > 0 and Name non-empty), if any.
func (s *Session) ProbeFace(ctx context.Context, timeout time.Duration) (faceID int32, name string, sawAny bool, err error) {
	if s == nil {
		return 0, "", false, fmt.Errorf("robotsession: nil Session")
	}
	if ctx == nil {
		return 0, "", false, fmt.Errorf("robotsession: nil context")
	}
	if timeout <= 0 {
		timeout = defaultFaceProbeTimeout
	}

	if err := s.EnsureConnected(ctx); err != nil {
		return 0, "", false, err
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return 0, "", false, fmt.Errorf("robotsession: session closed for %s", s.ESN)
	}
	v := s.vector
	s.mu.Unlock()
	if v == nil {
		return 0, "", false, fmt.Errorf("robotsession: no connection for %s", s.ESN)
	}

	connID := FaceConnectionID(s.ESN)
	if connID == "" || connID == "wirepod-face-" {
		return 0, "", false, fmt.Errorf("robotsession: empty Face ConnectionId")
	}

	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel() // always tear down; never leave face stream open

	strm, err := v.Conn.EventStream(probeCtx, &vectorpb.EventRequest{
		ListType: &vectorpb.EventRequest_WhiteList{
			WhiteList: &vectorpb.FilterList{
				List: []string{"robot_observed_face"},
			},
		},
		ConnectionId: connID,
	})
	if err != nil {
		return 0, "", false, fmt.Errorf("robotsession: face EventStream %s: %w", s.ESN, err)
	}

	for {
		resp, err := strm.Recv()
		if err != nil {
			// Timeout / cancel / stream end — normal for a short probe.
			if sawAny || faceID != 0 {
				return faceID, name, sawAny, nil
			}
			if probeCtx.Err() != nil {
				return 0, "", false, nil
			}
			return 0, "", false, err
		}
		if resp == nil || resp.Event == nil {
			continue
		}
		rof := resp.Event.GetRobotObservedFace()
		if rof == nil {
			continue
		}
		sawAny = true
		// Prefer first enrolled (named) face; keep scanning if unnamed.
		if rof.GetFaceId() > 0 && rof.GetName() != "" {
			return rof.GetFaceId(), rof.GetName(), true, nil
		}
		// Remember first any-face ids if we never get a named one.
		if faceID == 0 && rof.GetFaceId() != 0 {
			faceID = rof.GetFaceId()
			name = rof.GetName()
		}
	}
}

func nextBackoff(cur time.Duration) time.Duration {
	next := cur * 2
	if next > stateStreamBackoffCap {
		return stateStreamBackoffCap
	}
	if next < stateStreamBackoffStart {
		return stateStreamBackoffStart
	}
	return next
}

// waitOrClosed sleeps d or until session close. Returns true if closed.
func (s *Session) waitOrClosed(d time.Duration) bool {
	if s.isClosed() {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return s.isClosed()
	case <-s.closeNotify():
		return true
	}
}

func (s *Session) isClosed() bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// closeNotify returns the session close channel (never nil after init).
func (s *Session) closeNotify() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closeCh == nil {
		// Session constructed without closeCh (shouldn't happen); closed-ready.
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return s.closeCh
}

// stopStateStream cancels the active stream and marks closed for the reconnect
// loop. Called from Close with s.mu held... actually Close will call this carefully.
func (s *Session) stopStateStreamLocked() {
	// caller holds s.mu
	if s.streamCancel != nil {
		s.streamCancel()
		s.streamCancel = nil
	}
}

// clearSubs closes all subscriber channels. Call without holding s.mu.
func (s *Session) clearSubs() {
	s.subMu.Lock()
	defer s.subMu.Unlock()
	for id, ch := range s.subs {
		delete(s.subs, id)
		close(ch)
	}
}
