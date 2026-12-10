package substrate

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	rt "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	ate "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const testID = "550e8400-e29b-41d4-a716-446655440000"

type recordingControl struct {
	ate.ControlClient
	actor            *ate.Actor
	policyErr        error
	policy           *ate.EgressPolicy
	resumed, deleted bool
}

type templateControl struct {
	recordingControl
	template *ate.ActorTemplate
}

func (c *templateControl) GetActorTemplate(context.Context, *ate.GetActorTemplateRequest, ...grpc.CallOption) (*ate.ActorTemplate, error) {
	return c.template, nil
}

func TestCreateRefusesManagedTemplateDrift(t *testing.T) {
	expected := &ate.ActorTemplate{
		Metadata:  &ate.ResourceMetadata{Atespace: "test", Name: "golden"},
		Resources: &ate.ResourceRequirements{Limits: &ate.Resources{CpuMillicores: 1000}},
	}
	actual := proto.CloneOf(expected)
	actual.Resources.Limits.CpuMillicores = 2000
	c := &templateControl{template: actual}
	r := Runtime{client: c, router: &routerTransport{prefix: "sb-"}, space: "test", template: "golden", expectedTemplate: expected}
	_, err := r.CreateSandbox(t.Context(), testID, &rt.CreateOptions{Egress: rt.EgressNone})
	if err == nil || !strings.Contains(err.Error(), "choose a new template name") || c.actor != nil {
		t.Fatalf("expected template drift before allocation; got %v, actor %v", err, c.actor)
	}
}

type suspendControl struct {
	recordingControl
	request *ate.SuspendActorRequest
}

func (c *suspendControl) SuspendActor(_ context.Context, req *ate.SuspendActorRequest, _ ...grpc.CallOption) (*ate.SuspendActorResponse, error) {
	c.request = req
	return &ate.SuspendActorResponse{}, nil
}

func TestStopRetainsPreviouslySelectedTemplate(t *testing.T) {
	c := &suspendControl{}
	r := Runtime{client: c, router: &routerTransport{prefix: "sb-"}, space: "test", template: "rootfs", previousTemplate: "previous"}
	c.actor = &ate.Actor{Metadata: &ate.ResourceMetadata{Name: "sb-" + testID}, ActorTemplate: &ate.ObjectRef{Atespace: "test", Name: "another"}}
	if err := r.StopSandbox(t.Context(), testID); err == nil || c.request != nil {
		t.Fatal("stop should refuse an unrelated template")
	}
	c.actor.ActorTemplate.Name = "previous"
	if err := r.StopSandbox(t.Context(), testID); err != nil {
		t.Fatal(err)
	}
	if c.request.GetOptions().GetMode() != ate.DurabilityMode_DURABILITY_MODE_ASYNCHRONOUS {
		t.Fatal("expected local checkpoint with background upload")
	}
}

func (c *recordingControl) GetActor(_ context.Context, req *ate.GetActorRequest, _ ...grpc.CallOption) (*ate.Actor, error) {
	if c.actor != nil && req.Actor.Name == c.actor.Metadata.Name {
		return c.actor, nil
	}
	return nil, status.Error(codes.NotFound, "no actor")
}
func (c *recordingControl) CreateActor(_ context.Context, req *ate.CreateActorRequest, _ ...grpc.CallOption) (*ate.Actor, error) {
	c.actor = req.Actor
	c.actor.Metadata.Uid = "actor-uid"
	return c.actor, nil
}
func (c *recordingControl) CreateActorEgressPolicy(_ context.Context, req *ate.CreateActorEgressPolicyRequest, _ ...grpc.CallOption) (*ate.EgressPolicy, error) {
	c.policy = req.EgressPolicy
	return c.policy, c.policyErr
}
func (c *recordingControl) ResumeActor(context.Context, *ate.ResumeActorRequest, ...grpc.CallOption) (*ate.ResumeActorResponse, error) {
	if c.policy == nil || c.policyErr != nil {
		return nil, errors.New("resume without egress policy")
	}
	c.resumed = true
	return &ate.ResumeActorResponse{}, nil
}
func (c *recordingControl) DeleteActor(_ context.Context, req *ate.DeleteActorRequest, _ ...grpc.CallOption) (*ate.Actor, error) {
	c.deleted = req.Options.Uid == c.actor.Metadata.Uid && req.Actor.Name == c.actor.Metadata.Name
	return c.actor, nil
}

func TestCreationPolicyAndOwnership(t *testing.T) {
	for _, mode := range []rt.Egress{rt.EgressPublic, rt.EgressNone} {
		t.Run(string(mode), func(t *testing.T) {
			c := &recordingControl{}
			r := Runtime{client: c, router: &routerTransport{prefix: "sb-"}, space: "test", template: "golden", publicHosts: []string{"*"}}
			info, err := r.CreateSandbox(t.Context(), testID, &rt.CreateOptions{Egress: mode})
			if err != nil || !c.resumed {
				t.Fatalf("create: %v", err)
			}
			if mode == rt.EgressPublic {
				if !strings.HasPrefix(info.Name, "sb-web-") || len(c.policy.Rules) != 2 || c.policy.Rules[0].GetHttp().GetHostnames()[0] != "*" || c.policy.Rules[0].GetHttp().GetPorts().GetNumbers()[0] != 80 || c.policy.Rules[1].GetTlsPassthrough().GetHostnames()[0] != "*" || c.policy.Rules[1].GetTlsPassthrough().GetPorts().GetAll() == nil {
					t.Fatal("wrong public policy")
				}
			} else if len(c.policy.Rules) != 0 || info.Name != "sb-"+testID {
				t.Fatal("wrong offline policy")
			}
			if _, err = r.CreateSandbox(t.Context(), testID, &rt.CreateOptions{Egress: mode}); err == nil || c.deleted {
				t.Fatal("must not adopt or delete a pre-existing actor")
			}
		})
	}
}

func TestPolicyFailureRollsBackBeforeResume(t *testing.T) {
	c := &recordingControl{policyErr: errors.New("policy rejected")}
	r := Runtime{client: c, router: &routerTransport{prefix: "sb-"}, space: "test", template: "golden"}
	_, err := r.CreateSandbox(t.Context(), testID, &rt.CreateOptions{Egress: rt.EgressNone})
	if !errors.Is(err, c.policyErr) || c.resumed || !c.deleted {
		t.Fatalf("err=%v resumed=%v deleted=%v", err, c.resumed, c.deleted)
	}
}

func TestRouterOwnsDestinationAndHeaders(t *testing.T) {
	actor := "sb-" + testID
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/executions/test?follow=true&after=2" || r.Header.Get("ate-target-actor") != "test/"+actor || r.Header.Get("X-Api-Key") != "" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected target or forwarded credentials")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	transport := routerTransport{host: strings.TrimPrefix(srv.URL, "https://"), space: "test", prefix: "sb-", transport: srv.Client().Transport.(*http.Transport)}
	req := httptest.NewRequest(http.MethodGet, "https://"+actor+"/executions/test?follow=true&after=2", nil)
	req.Header.Set("ate-target-actor", "other/actor")
	req.Header.Set("Authorization", "test")
	req.Header.Set("X-Api-Key", "test")
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatal(resp.StatusCode)
	}
	req.URL.Host = "wrong-origin"
	if _, err = transport.RoundTrip(req); err == nil {
		t.Fatal("accepted foreign logical target")
	}
}
