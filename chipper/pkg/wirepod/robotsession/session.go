package robotsession

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vector"
	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
	"github.com/kercre123/wire-pod/chipper/pkg/logger"
)

// batteryHealthTimeout is the upper bound for EnsureConnected BatteryState probes.
const batteryHealthTimeout = 5 * time.Second

// Session is one robot: one gRPC channel, optional long EventStream (robot_state),
// and serialized BehaviorControl leases (see control.go, stream.go).
type Session struct {
	ESN    string
	Target string // ip:443

	mu     sync.Mutex
	guid   string
	vector *vector.Vector
	closed bool

	// closeCh is closed exactly once in Close so reconnect/subscribe loops exit.
	closeCh   chan struct{}
	closeOnce sync.Once

	// controlMu serializes BehaviorControl leases (capacity-1 token channel).
	// Token present means free. Lazily initialized via controlOnce.
	controlMu   chan struct{}
	controlOnce sync.Once

	// Long robot_state EventStream + reconnect (stream.go).
	streamStarted bool
	streamCancel  context.CancelFunc

	// lastRobotState is the latest robot_state from the long stream.
	lastStateMu    sync.RWMutex
	lastRobotState *vectorpb.RobotState

	// State stream fan-out subscribers.
	subMu     sync.Mutex
	subs      map[uint64]chan *vectorpb.Event
	nextSubID uint64
}

// EnsureConnected dials Vector if needed and verifies the channel with BatteryState
// under a short timeout (≤5s). Safe for concurrent use.
func (s *Session) EnsureConnected(ctx context.Context) error {
	if s == nil {
		return fmt.Errorf("robotsession: nil Session")
	}
	if ctx == nil {
		return fmt.Errorf("robotsession: nil context")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return fmt.Errorf("robotsession: session closed for %s", s.ESN)
	}

	if s.vector != nil {
		if err := s.batteryHealth(ctx); err == nil {
			return nil
		} else {
			logger.Println("robotsession: health check failed for " + s.ESN + ", redialing: " + err.Error())
			_ = s.vector.Close()
			s.vector = nil
		}
	}

	if s.Target == "" {
		return fmt.Errorf("robotsession: empty Target for %s", s.ESN)
	}
	if s.guid == "" {
		return fmt.Errorf("robotsession: empty GUID for %s", s.ESN)
	}

	v, err := vector.New(
		vector.WithTarget(s.Target),
		vector.WithToken(s.guid),
		vector.WithSerialNo(s.ESN),
	)
	if err != nil {
		return fmt.Errorf("robotsession: vector.New %s: %w", s.ESN, err)
	}
	s.vector = v

	if err := s.batteryHealth(ctx); err != nil {
		_ = s.vector.Close()
		s.vector = nil
		return fmt.Errorf("robotsession: BatteryState %s: %w", s.ESN, err)
	}
	return nil
}

// Robot returns the underlying *vector.Vector for transitional call sites
// (sdkapp HTTP façade, vars.GetRobot). Prefer Unary / WithControl for new code.
//
// Shared: do not Close the returned pointer from sdkapp (Option A removeRobot
// never Drop/Close the shared session). Unsafe if Close runs concurrently —
// the pointer may be closed while the caller still uses it. Call
// EnsureConnected first; may be nil if not connected or session closed.
func (s *Session) Robot() *vector.Vector {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.vector
}

// batteryHealth must be called with s.mu held and s.vector non-nil.
func (s *Session) batteryHealth(parent context.Context) error {
	timeout := batteryHealthTimeout
	if dl, ok := parent.Deadline(); ok {
		remain := time.Until(dl)
		if remain <= 0 {
			return parent.Err()
		}
		if remain < timeout {
			timeout = remain
		}
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	_, err := s.vector.Conn.BatteryState(ctx, &vectorpb.BatteryStateRequest{})
	return err
}

// Close stops the state-stream reconnect loop, cancels the active EventStream,
// closes subscribers, and tears down the Vector channel. Safe to call multiple times.
func (s *Session) Close() error {
	if s == nil {
		return nil
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.stopStateStreamLocked()
	s.closeOnce.Do(func() {
		if s.closeCh != nil {
			close(s.closeCh)
		}
	})
	v := s.vector
	s.vector = nil
	s.mu.Unlock()

	s.clearSubs()

	if v == nil {
		return nil
	}
	return v.Close()
}
