package substrate

import (
	"context"
	"errors"
	"testing"

	rt "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	ate "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
)

type capacityControl struct{ recordingControl }

func (c *capacityControl) ListActors(context.Context, *ate.ListActorsRequest, ...grpc.CallOption) (*ate.ListActorsResponse, error) {
	return &ate.ListActorsResponse{Actors: []*ate.Actor{c.actor}}, nil
}

func TestSuspendedActorRetainsSlot(t *testing.T) {
	c := &capacityControl{}
	r := &Runtime{client: c, total: 1, space: "test", template: "golden", router: &routerTransport{prefix: "sb-"}}
	occupied := &ate.Actor{Metadata: &ate.ResourceMetadata{Name: "sb-" + testID}, ActorTemplate: r.templateRef(), Status: &ate.ActorStatus{State: ate.ActorState_ACTOR_STATE_SUSPENDED}}
	c.actor = occupied
	got, err := r.Capacity(t.Context())
	if err != nil || got != (rt.Capacity{Used: 1, Total: 1, Stopped: 0}) {
		t.Fatalf("capacity=%v, error=%v", got, err)
	}
	_, err = r.CreateSandbox(t.Context(), "01234567-89ab-4cde-8123-456789abcdef", &rt.CreateOptions{Egress: rt.EgressNone})
	if !errors.Is(err, rt.ErrCapacityExhausted) || c.actor != occupied {
		t.Fatalf("create error=%v; existing actor preserved=%v", err, c.actor == occupied)
	}
}
