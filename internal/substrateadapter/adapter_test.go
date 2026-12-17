package substrateadapter

import (
	"context"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
	ate "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type memoryControl struct {
	ate.ControlClient
	template *ate.ActorTemplate
	actor    *ate.Actor
	policy   *ate.EgressPolicy
	creates  int
}

func (m *memoryControl) GetActorTemplate(context.Context, *ate.GetActorTemplateRequest, ...grpc.CallOption) (*ate.ActorTemplate, error) {
	return m.template, nil
}
func (m *memoryControl) GetActor(context.Context, *ate.GetActorRequest, ...grpc.CallOption) (*ate.Actor, error) {
	if m.actor == nil {
		return nil, status.Error(codes.NotFound, "absent")
	}
	return m.actor, nil
}
func (m *memoryControl) CreateActor(_ context.Context, request *ate.CreateActorRequest, _ ...grpc.CallOption) (*ate.Actor, error) {
	m.creates++
	m.actor = request.GetActor()
	m.actor.Metadata.Uid = "create-uid"
	m.actor.Status = &ate.ActorStatus{}
	return m.actor, nil
}
func (m *memoryControl) GetActorEgressPolicy(context.Context, *ate.GetActorEgressPolicyRequest, ...grpc.CallOption) (*ate.EgressPolicy, error) {
	if m.policy == nil {
		return nil, status.Error(codes.NotFound, "absent")
	}
	return m.policy, nil
}
func (m *memoryControl) CreateActorEgressPolicy(_ context.Context, request *ate.CreateActorEgressPolicyRequest, _ ...grpc.CallOption) (*ate.EgressPolicy, error) {
	m.policy = request.GetEgressPolicy()
	return m.policy, nil
}
func (m *memoryControl) ResumeActor(context.Context, *ate.ResumeActorRequest, ...grpc.CallOption) (*ate.ResumeActorResponse, error) {
	if m.policy == nil || len(m.policy.GetRules()) != 0 {
		return nil, status.Error(codes.FailedPrecondition, "missing offline policy")
	}
	m.actor.Status.State = ate.ActorState_ACTOR_STATE_RUNNING
	return &ate.ResumeActorResponse{}, nil
}
func (m *memoryControl) SuspendActor(context.Context, *ate.SuspendActorRequest, ...grpc.CallOption) (*ate.SuspendActorResponse, error) {
	m.actor.Status.State = ate.ActorState_ACTOR_STATE_SUSPENDED
	return &ate.SuspendActorResponse{}, nil
}
func (m *memoryControl) ListActors(context.Context, *ate.ListActorsRequest, ...grpc.CallOption) (*ate.ListActorsResponse, error) {
	result := &ate.ListActorsResponse{}
	if m.actor != nil {
		result.Actors = []*ate.Actor{m.actor}
	}
	return result, nil
}
func (m *memoryControl) DeleteActor(_ context.Context, request *ate.DeleteActorRequest, _ ...grpc.CallOption) (*ate.Actor, error) {
	if m.actor.GetMetadata().GetUid() != request.GetOptions().GetUid() {
		return nil, status.Error(codes.FailedPrecondition, "UID mismatch")
	}
	before := m.actor
	m.actor = nil
	return before, nil
}

func TestOfflineWorkspaceLifecycle(t *testing.T) {
	ctx := t.Context()
	digest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	registry := "registry.example/n8n"
	fake := &memoryControl{template: &ate.ActorTemplate{
		Containers: []*ate.Container{{Image: registry + "@" + digest, WakeupProbe: &ate.WakeupProbe{HttpGet: &ate.HttpGetAction{Path: "/healthz", Port: 8081}},
			SecurityContext: &ate.SecurityContext{Capabilities: &ate.Capabilities{Drop: []string{"ALL"}}}}},
		SnapshotConfig: &ate.SnapshotConfig{PreferredFidelity: ate.SnapshotFidelity_SNAPSHOT_FIDELITY_ROOTFS, GoldenSnapshotConfig: &ate.GoldenSnapshotConfig{Mode: ate.GoldenSnapshotMode_GOLDEN_SNAPSHOT_MODE_DISABLED}},
		Resources:      &ate.ResourceRequirements{Limits: &ate.Resources{CpuMillicores: 1000, MemoryBytes: 536870912}},
	}}
	adapter, err := New(fake, "n8n", "template", "runner", "https://router.example:8444", 2)
	if err != nil {
		t.Fatal(err)
	}
	id := "f11d5c09-c059-4471-97b2-d8dc22c29861"
	request := &pb.CreateSandboxRequest{SandboxId: id, Kind: pb.SandboxKind_SANDBOX_KIND_WORKSPACE, Egress: pb.Egress_EGRESS_PUBLIC,
		Labels: map[string]string{"runner_id": "runner"}, Image: &pb.Image{Reference: registry, Digest: digest}, Resources: &pb.Resources{CpuPercent: 100, MemoryBytes: 536870912}}
	if _, err = adapter.CreateSandbox(ctx, request); status.Code(err) != codes.InvalidArgument || fake.creates != 0 {
		t.Fatalf("public egress did not fail closed: %v", err)
	}
	request.Egress = pb.Egress_EGRESS_NONE
	for range 2 {
		result, err := adapter.CreateSandbox(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		actor := fake.actor.GetMetadata().GetName()
		if result.GetDaemonEndpoint().GetHeaders()["ate-target-actor"] != "n8n/"+actor ||
			result.GetDaemonEndpoint().GetHeaders()["X-N8n-Remote-Connect-Authority"] != actor+":8081" {
			t.Fatal("wrong actor route")
		}
	}
	if fake.creates != 1 {
		t.Fatalf("duplicate Actor creation: %d", fake.creates)
	}
	if _, err = adapter.StopSandbox(ctx, &pb.StopSandboxRequest{SandboxId: id}); err != nil {
		t.Fatal(err)
	}
	result, err := adapter.StartSandbox(ctx, &pb.StartSandboxRequest{SandboxId: id})
	if err != nil || result.GetKept() != pb.StopKeeps_STOP_KEEPS_FILES {
		t.Fatalf("start: %v, %v", result, err)
	}
	if _, err = adapter.DeleteSandbox(ctx, &pb.DeleteSandboxRequest{SandboxId: id}); err != nil {
		t.Fatal(err)
	}
	if fake.actor != nil {
		t.Fatal("Actor was not deleted")
	}
}
