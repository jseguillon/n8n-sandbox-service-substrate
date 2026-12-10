package substratebootstrap

import (
	"context"
	"strings"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/substratetemplate"
	ate "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const runnerMember = "user:system:serviceaccount:sandbox:runner"

type policyClient struct {
	ate.ControlClient
	policy   *ate.AccessPolicy
	onUpdate func(*ate.UpdateAtespaceAccessPolicyRequest) error
}

func (c *policyClient) GetAtespaceAccessPolicy(_ context.Context, req *ate.GetAtespaceAccessPolicyRequest, _ ...grpc.CallOption) (*ate.AccessPolicy, error) {
	if req.GetName() != "default" {
		return nil, status.Error(codes.InvalidArgument, "missing singleton name")
	}
	if c.policy == nil {
		return nil, status.Error(codes.NotFound, "no policy")
	}
	return proto.CloneOf(c.policy), nil
}

func (c *policyClient) CreateAtespaceAccessPolicy(_ context.Context, req *ate.CreateAtespaceAccessPolicyRequest, _ ...grpc.CallOption) (*ate.AccessPolicy, error) {
	c.policy = proto.CloneOf(req.GetAccessPolicy())
	return c.policy, nil
}

func (c *policyClient) UpdateAtespaceAccessPolicy(_ context.Context, req *ate.UpdateAtespaceAccessPolicyRequest, _ ...grpc.CallOption) (*ate.AccessPolicy, error) {
	return nil, c.onUpdate(req)
}

func TestEnsurePolicyPreservesConcurrentBindings(t *testing.T) {
	client := &policyClient{policy: &ate.AccessPolicy{
		Metadata: &ate.ResourceMetadata{Atespace: "space", Name: "default", Uid: "policy-uid", Version: 1},
		Bindings: []*ate.Binding{{Role: "owner", Members: []string{"user:owner"}}},
	}}
	attempts := 0
	client.onUpdate = func(req *ate.UpdateAtespaceAccessPolicyRequest) error {
		attempts++
		if attempts == 1 {
			client.policy.Metadata.Version++
			client.policy.Bindings = append(client.policy.Bindings, &ate.Binding{Role: "viewer", Members: []string{"user:viewer"}})
			return status.Error(codes.Aborted, "conflict")
		}
		want := proto.CloneOf(client.policy)
		want.Metadata.Atespace = ""
		want.Bindings = append(want.Bindings, &ate.Binding{Role: "editor", Members: []string{runnerMember}})
		if !proto.Equal(want, req.AccessPolicy) {
			t.Fatalf("updated policy = %v; want %v", req.AccessPolicy, want)
		}
		client.policy = proto.CloneOf(req.AccessPolicy)
		return nil
	}
	for range 2 {
		if err := ensurePolicy(t.Context(), client, &ate.ObjectRef{Name: "space"}, runnerMember); err != nil {
			t.Fatal(err)
		}
	}
	if attempts != 2 {
		t.Fatalf("update attempts = %d; want one conflict, one update, and then no writes", attempts)
	}
}

func TestEnsurePolicyCreatesSingleton(t *testing.T) {
	client := &policyClient{}
	if err := ensurePolicy(t.Context(), client, &ate.ObjectRef{Name: "space"}, runnerMember); err != nil {
		t.Fatal(err)
	}
	if client.policy.GetMetadata().GetName() != "default" || len(client.policy.GetBindings()) != 1 || grantEditor(client.policy, runnerMember) {
		t.Fatalf("created policy = %v", client.policy)
	}
}

func TestTemplateComparisonDetectsDrift(t *testing.T) {
	settings := map[string]string{"ATESPACE": "space", "ACTOR_TEMPLATE": "template", "ACTOR_IMAGE": "example.org/workspace@sha256:" + strings.Repeat("a", 64), "CPU_MILLICORES": "1000", "MEMORY_MIB": "512", "WORKER_LABELS": `{"workload":"sandbox"}`}
	expected, err := substratetemplate.FromSettings(func(key string) string { return settings[key] })
	if err != nil {
		t.Fatal(err)
	}
	current := proto.CloneOf(expected)
	current.Metadata.Uid = "template-uid"
	current.Status = &ate.ActorTemplateStatus{}
	if !substratetemplate.Matches(current, expected) {
		t.Fatal("server metadata must not require a new template")
	}
	current.Resources.Limits.MemoryBytes++
	if substratetemplate.Matches(current, expected) {
		t.Fatal("changing the immutable memory limit must require a new template")
	}
}
