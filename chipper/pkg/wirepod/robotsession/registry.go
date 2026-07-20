package robotsession

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vector"
	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
	"github.com/kercre123/wire-pod/chipper/pkg/logger"
	"github.com/kercre123/wire-pod/chipper/pkg/vars"
)

// Default is the process-wide registry. Ensured at chipper start via
// initwirepod.ensureRobotSessionRegistry (only if nil — never overwrite a
// lazy-created registry). DropAll on SIGTERM / StopServer / Serve return.
var Default *Registry

// defaultOnce guards lazy creation of Default when GetRobot runs before
// chipper startserver ensures NewRegistry().
var defaultOnce sync.Once

// getRobotTimeout bounds EnsureConnected for vars.GetRobot / Lua scripting.
const getRobotTimeout = 10 * time.Second

func init() {
	// Avoid import cycle: robotsession imports vars; vars.GetRobot calls this.
	vars.RobotGetter = robotFromDefault
}

// robotFromDefault returns the shared session Vector for esn.
// Session-owned; callers must not Close.
func robotFromDefault(esn string) (*vector.Vector, error) {
	defaultOnce.Do(func() {
		if Default == nil {
			Default = NewRegistry()
			logger.Println("robotsession: Default registry auto-created for GetRobot")
		}
	})
	// TASK-10 may assign Default after auto-create; always read the package var.
	r := Default
	if r == nil {
		r = NewRegistry()
		Default = r
	}
	ctx, cancel := context.WithTimeout(context.Background(), getRobotTimeout)
	defer cancel()
	s, err := r.Get(ctx, esn)
	if err != nil {
		return nil, err
	}
	v := s.Robot()
	if v == nil {
		return nil, fmt.Errorf("robotsession: no connection for %s", esn)
	}
	return v, nil
}

// Registry is process-wide. Safe for concurrent use.
type Registry struct {
	mu       sync.Mutex
	sessions map[string]*Session // key: lowercased ESN
}

// NewRegistry returns an empty session registry.
func NewRegistry() *Registry {
	return &Registry{
		sessions: make(map[string]*Session),
	}
}

func normalizeESN(esn string) string {
	return strings.ToLower(strings.TrimSpace(esn))
}

// lookupBot resolves ESN via vars.BotInfo.Robots (case-insensitive match).
// Returns normalized ESN, target (ip:443), and GUID token.
func lookupBot(esn string) (normESN, target, guid string, err error) {
	serial := strings.TrimSpace(esn)
	if serial == "" {
		return "", "", "", fmt.Errorf("robotsession: empty ESN")
	}
	for _, robot := range vars.BotInfo.Robots {
		if !strings.EqualFold(serial, robot.Esn) {
			continue
		}
		normESN = normalizeESN(serial)
		if robot.IPAddress == "" {
			return "", "", "", fmt.Errorf("robotsession: robot %s has empty IPAddress", normESN)
		}
		target = robot.IPAddress + ":443"
		if robot.GUID == "" {
			guid = vars.BotInfo.GlobalGUID
		} else {
			guid = robot.GUID
		}
		if guid == "" {
			return "", "", "", fmt.Errorf("robotsession: robot %s has empty GUID and GlobalGUID", normESN)
		}
		return normESN, target, guid, nil
	}
	return "", "", "", fmt.Errorf("robotsession: robot not found in SDK info file: %s", serial)
}

// Get returns the Session for esn, creating and connecting it if needed.
// Two calls with the same ESN (case-insensitive) return the same *Session pointer.
func (r *Registry) Get(ctx context.Context, esn string) (*Session, error) {
	if r == nil {
		return nil, fmt.Errorf("robotsession: nil Registry")
	}
	key := normalizeESN(esn)
	if key == "" {
		return nil, fmt.Errorf("robotsession: empty ESN")
	}

	r.mu.Lock()
	s, ok := r.sessions[key]
	if !ok {
		normESN, target, guid, err := lookupBot(esn)
		if err != nil {
			r.mu.Unlock()
			return nil, err
		}
		s = &Session{
			ESN:     normESN,
			Target:  target,
			guid:    guid,
			closeCh: make(chan struct{}),
			subs:    make(map[uint64]chan *vectorpb.Event),
		}
		r.sessions[key] = s
		logger.Println("robotsession: created session for " + normESN + " @" + target)
	}
	r.mu.Unlock()

	if err := s.EnsureConnected(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// Drop closes the session for esn (if any) and removes it from the map.
func (r *Registry) Drop(esn string) {
	if r == nil {
		return
	}
	key := normalizeESN(esn)
	r.mu.Lock()
	s, ok := r.sessions[key]
	if ok {
		delete(r.sessions, key)
	}
	r.mu.Unlock()
	if ok && s != nil {
		if err := s.Close(); err != nil {
			logger.Println("robotsession: Drop close " + key + ": " + err.Error())
		}
	}
}

// DropAll closes every session and clears the registry (chipper shutdown / wedge prep).
func (r *Registry) DropAll() {
	if r == nil {
		return
	}
	r.mu.Lock()
	all := make([]*Session, 0, len(r.sessions))
	for k, s := range r.sessions {
		all = append(all, s)
		delete(r.sessions, k)
	}
	r.mu.Unlock()
	for _, s := range all {
		if s == nil {
			continue
		}
		if err := s.Close(); err != nil {
			logger.Println("robotsession: DropAll close " + s.ESN + ": " + err.Error())
		}
	}
}
