package robotsession

import (
	"context"
	"testing"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vector"
	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
)

func TestNormalizeControlOptionsDefaults(t *testing.T) {
	got := normalizeControlOptions(ControlOptions{})
	if got.Timeout != defaultControlTimeout {
		t.Fatalf("Timeout = %v, want %v (30s)", got.Timeout, defaultControlTimeout)
	}
	if got.Timeout != 30*time.Second {
		t.Fatalf("defaultControlTimeout = %v, plan requires 30s", got.Timeout)
	}
	if got.Priority != vectorpb.ControlRequest_OVERRIDE_BEHAVIORS {
		t.Fatalf("Priority = %v, want OVERRIDE_BEHAVIORS", got.Priority)
	}
}

func TestNormalizeControlOptionsPreservesExplicit(t *testing.T) {
	tests := []struct {
		name string
		in   ControlOptions
		want ControlOptions
	}{
		{
			name: "default_priority_kept",
			in:   ControlOptions{Priority: vectorpb.ControlRequest_DEFAULT, Timeout: 5 * time.Second},
			want: ControlOptions{Priority: vectorpb.ControlRequest_DEFAULT, Timeout: 5 * time.Second},
		},
		{
			name: "override_kept",
			in:   ControlOptions{Priority: vectorpb.ControlRequest_OVERRIDE_BEHAVIORS, Timeout: 10 * time.Second},
			want: ControlOptions{Priority: vectorpb.ControlRequest_OVERRIDE_BEHAVIORS, Timeout: 10 * time.Second},
		},
		{
			name: "reserve_kept",
			in:   ControlOptions{Priority: vectorpb.ControlRequest_RESERVE_CONTROL, Timeout: 1 * time.Second},
			want: ControlOptions{Priority: vectorpb.ControlRequest_RESERVE_CONTROL, Timeout: 1 * time.Second},
		},
		{
			name: "unknown_priority_defaults",
			in:   ControlOptions{Priority: vectorpb.ControlRequest_UNKNOWN, Timeout: 2 * time.Second},
			want: ControlOptions{Priority: vectorpb.ControlRequest_OVERRIDE_BEHAVIORS, Timeout: 2 * time.Second},
		},
		{
			name: "zero_timeout_defaults",
			in:   ControlOptions{Priority: vectorpb.ControlRequest_DEFAULT, Timeout: 0},
			want: ControlOptions{Priority: vectorpb.ControlRequest_DEFAULT, Timeout: defaultControlTimeout},
		},
		{
			name: "negative_timeout_defaults",
			in:   ControlOptions{Priority: vectorpb.ControlRequest_DEFAULT, Timeout: -1},
			want: ControlOptions{Priority: vectorpb.ControlRequest_DEFAULT, Timeout: defaultControlTimeout},
		},
		{
			name: "unrecognized_priority_defaults",
			in:   ControlOptions{Priority: vectorpb.ControlRequest_Priority(999), Timeout: 3 * time.Second},
			want: ControlOptions{Priority: vectorpb.ControlRequest_OVERRIDE_BEHAVIORS, Timeout: 3 * time.Second},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := normalizeControlOptions(tt.in)
			if got != tt.want {
				t.Fatalf("normalizeControlOptions(%+v) = %+v, want %+v", tt.in, got, tt.want)
			}
		})
	}
}

func TestBuildControlRequest(t *testing.T) {
	for _, prio := range []vectorpb.ControlRequest_Priority{
		vectorpb.ControlRequest_OVERRIDE_BEHAVIORS,
		vectorpb.ControlRequest_DEFAULT,
		vectorpb.ControlRequest_RESERVE_CONTROL,
	} {
		req := buildControlRequest(prio)
		if req == nil {
			t.Fatal("buildControlRequest returned nil")
		}
		cr := req.GetControlRequest()
		if cr == nil {
			t.Fatalf("GetControlRequest nil for priority %v", prio)
		}
		if cr.GetPriority() != prio {
			t.Fatalf("priority = %v, want %v", cr.GetPriority(), prio)
		}
		if req.GetControlRelease() != nil {
			t.Fatal("ControlRequest must not set ControlRelease oneof")
		}
	}
}

func TestBuildControlRelease(t *testing.T) {
	req := buildControlRelease()
	if req == nil {
		t.Fatal("buildControlRelease returned nil")
	}
	if req.GetControlRelease() == nil {
		t.Fatal("GetControlRelease want non-nil")
	}
	if req.GetControlRequest() != nil {
		t.Fatal("ControlRelease must not set ControlRequest oneof")
	}
}

func TestWithControlNilGuards(t *testing.T) {
	ctx := context.Background()
	fn := func(context.Context, *vector.Vector) error { return nil }

	var nilS *Session
	if err := nilS.WithControl(ctx, ControlOptions{}, fn); err == nil {
		t.Fatal("nil Session WithControl want error")
	}

	s := &Session{ESN: "00e20145", closeCh: make(chan struct{})}
	if err := s.WithControl(nil, ControlOptions{}, fn); err == nil {
		t.Fatal("nil context WithControl want error")
	}
	if err := s.WithControl(ctx, ControlOptions{}, nil); err == nil {
		t.Fatal("nil fn WithControl want error")
	}
}

func TestUnaryNilGuards(t *testing.T) {
	ctx := context.Background()
	fn := func(context.Context, *vector.Vector) error { return nil }

	var nilS *Session
	if err := nilS.Unary(ctx, fn); err == nil {
		t.Fatal("nil Session Unary want error")
	}

	s := &Session{ESN: "00e20145", closeCh: make(chan struct{})}
	if err := s.Unary(nil, fn); err == nil {
		t.Fatal("nil context Unary want error")
	}
	if err := s.Unary(ctx, nil); err == nil {
		t.Fatal("nil fn Unary want error")
	}
}

func TestAcquireReleaseControlSerializes(t *testing.T) {
	s := &Session{ESN: "00e20145", closeCh: make(chan struct{})}

	// First acquire succeeds immediately.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.acquireControl(ctx); err != nil {
		t.Fatalf("first acquire: %v", err)
	}

	// Second acquire while held should honor cancel (no busy-wait).
	blocked, cancel2 := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel2()
	err := s.acquireControl(blocked)
	if err == nil {
		s.releaseControl()
		t.Fatal("second acquire while held should fail on ctx deadline")
	}
	if err != context.DeadlineExceeded && err != context.Canceled {
		// context.WithTimeout returns DeadlineExceeded via ctx.Err()
		if blocked.Err() == nil {
			t.Fatalf("unexpected acquire error: %v", err)
		}
	}

	// Release then acquire again works.
	s.releaseControl()
	ctx3, cancel3 := context.WithTimeout(context.Background(), time.Second)
	defer cancel3()
	if err := s.acquireControl(ctx3); err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	s.releaseControl()
}
