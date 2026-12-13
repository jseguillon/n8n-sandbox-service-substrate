package substrate

import (
	"context"
	"errors"
	"testing"
	"time"

	ate "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type templateControl struct {
	ate.ControlClient
	template *ate.ActorTemplate
	err      error
	calls    int
}

func (c *templateControl) GetActorTemplate(ctx context.Context, _ *ate.GetActorTemplateRequest, _ ...grpc.CallOption) (*ate.ActorTemplate, error) {
	c.calls++
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 2*time.Second {
		return nil, errors.New("unbounded probe")
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return c.template, c.err
}

func TestReadyTracksGoldenTemplate(t *testing.T) {
	c := &templateControl{template: &ate.ActorTemplate{SnapshotConfig: &ate.SnapshotConfig{PreferredFidelity: ate.SnapshotFidelity_SNAPSHOT_FIDELITY_ROOTFS}, Status: &ate.ActorTemplateStatus{GoldenSnapshotStatus: &ate.GoldenSnapshotStatus{GoldenTag: &ate.ObjectRef{Name: "golden"}}}}}
	r := &Runtime{client: c, ready: make(chan struct{})}
	if r.Ready(t.Context()) == nil || c.calls != 0 {
		t.Fatal("probed before startup")
	}
	r.Prepare(t.Context())
	select {
	case <-r.ReadyCh():
	default:
		t.Fatal("startup gate did not open")
	}
	check := func(want bool) {
		t.Helper()
		if err := r.Ready(t.Context()); (err == nil) != want {
			t.Fatalf("ready=%v, error=%v", want, err)
		}
	}
	check(true)
	for _, code := range []codes.Code{codes.Unavailable, codes.NotFound} {
		c.err = status.Error(code, "template lookup failed")
		check(false)
	}
	c.err = nil
	c.template.SnapshotConfig.PreferredFidelity = ate.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY
	check(false)
	c.template.SnapshotConfig.PreferredFidelity = ate.SnapshotFidelity_SNAPSHOT_FIDELITY_ROOTFS
	c.template.Status.GoldenSnapshotStatus.GoldenTag.Name = ""
	check(false)
	c.template.Status.GoldenSnapshotStatus.GoldenTag.Name = "restored"
	check(true)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !errors.Is(r.Ready(ctx), context.Canceled) {
		t.Fatal("caller cancellation not propagated")
	}
}
