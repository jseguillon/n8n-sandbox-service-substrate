// This file maps sandbox-service lifecycle operations to the ATE v1 Control API.
package substrate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	rt "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	ate "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type Runtime struct {
	client           ate.ControlClient
	conn             *grpc.ClientConn
	space, template  string
	previousTemplate string // Existing Actors only, during an immutable template upgrade.
	total            int32
	router           *routerTransport
	ready            chan struct{}
	creates          sync.Mutex
	publicHosts      []string
}

func (r *Runtime) templateRef() *ate.ObjectRef {
	return &ate.ObjectRef{Atespace: r.space, Name: r.template}
}
func (r *Runtime) ref(id string) (*ate.ObjectRef, error) {
	u, err := uuid.Parse(id)
	if err != nil || u.String() != id {
		return nil, errors.New("invalid sandbox UUID")
	}
	return &ate.ObjectRef{Atespace: r.space, Name: r.router.prefix + id}, nil
}
func (r *Runtime) Prepare(ctx context.Context) {
	for ctx.Err() == nil {
		probe, cancel := context.WithTimeout(ctx, 10*time.Second)
		t, err := r.client.GetActorTemplate(probe, &ate.GetActorTemplateRequest{ActorTemplate: r.templateRef()})
		cancel()
		if err == nil && t.GetSnapshotConfig().GetPreferredFidelity() == ate.SnapshotFidelity_SNAPSHOT_FIDELITY_ROOTFS && t.GetStatus().GetGoldenSnapshotStatus().GetGoldenTag().GetName() != "" {
			close(r.ready)
			return
		}
		slog.Warn("waiting for rootfs golden Substrate template", "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}
func (r *Runtime) ReadyCh() <-chan struct{} { return r.ready }
func (r *Runtime) Ready(context.Context) error {
	select {
	case <-r.ready:
		return nil
	default:
		return errors.New("substrate template not ready")
	}
}
func (r *Runtime) Shutdown(context.Context) {
	r.router.transport.CloseIdleConnections()
	_ = r.conn.Close()
}
func (r *Runtime) DaemonTransport() http.RoundTripper { return r.router }
func (r *Runtime) Capacity(ctx context.Context) (rt.Capacity, error) {
	cap := rt.Capacity{Total: r.total}
	q := &ate.ListActorsRequest{Atespace: r.space, Options: &ate.ListOptions{PageSize: 100}}
	for {
		p, err := r.client.ListActors(ctx, q)
		if err != nil {
			return rt.Capacity{}, err
		}
		for _, a := range p.GetActors() {
			if strings.HasPrefix(a.GetMetadata().GetName(), r.router.prefix) && r.acceptsTemplate(a.GetActorTemplate()) {
				cap.Used++
				if a.GetStatus().GetState() == ate.ActorState_ACTOR_STATE_SUSPENDED {
					cap.Stopped++
				}
			}
		}
		q.Options.PageToken = p.GetNextPageToken()
		if q.Options.PageToken == "" {
			return cap, nil
		}
	}
}
func (r *Runtime) acceptsTemplate(ref *ate.ObjectRef) bool {
	return proto.Equal(ref, r.templateRef()) || (r.previousTemplate != "" && ref.GetAtespace() == r.space && ref.GetName() == r.previousTemplate)
}
func (r *Runtime) get(ctx context.Context, ref *ate.ObjectRef) (*ate.Actor, error) {
	a, err := r.client.GetActor(ctx, &ate.GetActorRequest{Actor: ref})
	if status.Code(err) == codes.NotFound {
		ref.Name = r.router.prefix + "web-" + strings.TrimPrefix(ref.Name, r.router.prefix)
		a, err = r.client.GetActor(ctx, &ate.GetActorRequest{Actor: ref})
	}
	if status.Code(err) == codes.NotFound {
		return nil, rt.ErrSandboxNotFound
	}
	if err == nil && !r.acceptsTemplate(a.GetActorTemplate()) {
		return nil, errors.New("existing Actor belongs to a different template")
	}
	return a, err
}
func rules(hosts []string) []*ate.EgressRule {
	if len(hosts) == 0 {
		return nil
	}
	tlsPorts := &ate.Ports{Numbers: []int32{443}}
	if len(hosts) == 1 && hosts[0] == "*" {
		tlsPorts = &ate.Ports{All: &ate.AllPorts{}}
	}
	return []*ate.EgressRule{
		{Http: &ate.HttpRule{Hostnames: hosts, Ports: &ate.Ports{Numbers: []int32{80}}}},
		{TlsPassthrough: &ate.TlsPassthroughRule{Hostnames: hosts, Ports: tlsPorts}},
	}
}
func (r *Runtime) CreateSandbox(ctx context.Context, id string, opts *rt.CreateOptions) (*rt.SandboxInfo, error) {
	ref, err := r.ref(id)
	if err != nil {
		return nil, err
	}
	if opts != nil && opts.CodeOpts != nil {
		return nil, rt.ErrCodeSandboxesUnsupported
	}
	if opts != nil && len(opts.Volumes) > 0 {
		return nil, rt.ErrVolumesUnsupported
	}
	public := !opts.BlockEgress()
	if public && len(r.publicHosts) == 0 {
		return nil, errors.New("public web egress requires an operator-approved Substrate egress boundary")
	}
	a, err := func() (*ate.Actor, error) {
		r.creates.Lock()
		defer r.creates.Unlock()
		_, err := r.get(ctx, ref)
		if err == nil {
			return nil, errors.New("sandbox UUID already allocated")
		}
		if !errors.Is(err, rt.ErrSandboxNotFound) {
			return nil, err
		}
		ref.Name = r.router.prefix + id
		if public {
			ref.Name = r.router.prefix + "web-" + id
		}
		if r.total > 0 {
			c, err := r.Capacity(ctx)
			if err != nil {
				return nil, err
			}
			if c.Used >= c.Total {
				return nil, rt.ErrCapacityExhausted
			}
		}
		return r.client.CreateActor(ctx, &ate.CreateActorRequest{Actor: &ate.Actor{Metadata: &ate.ResourceMetadata{Atespace: r.space, Name: ref.Name}, ActorTemplate: r.templateRef()}})
	}()
	if err != nil {
		return nil, err
	}
	policy := &ate.EgressPolicy{Metadata: &ate.ResourceMetadata{Atespace: r.space, Name: "default"}}
	if public {
		policy.Rules = rules(r.publicHosts)
	}
	_, err = r.client.CreateActorEgressPolicy(ctx, &ate.CreateActorEgressPolicyRequest{Actor: ref, EgressPolicy: policy})
	if err == nil {
		_, err = r.client.ResumeActor(ctx, &ate.ResumeActorRequest{Actor: ref})
	}
	if err != nil {
		{
			rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), rt.TransitionBudget)
			defer cancel()
			if cleanup := r.remove(rollback, ref, a); cleanup != nil {
				slog.Warn("Substrate create rollback failed", "actor", ref.Name, "error", cleanup)
			}
		}
		return nil, err
	}
	return &rt.SandboxInfo{ID: id, Name: ref.Name}, nil
}
func (r *Runtime) GetSandboxInfo(ctx context.Context, id string) (*rt.SandboxInfo, error) {
	ref, err := r.ref(id)
	if err != nil {
		return nil, err
	}
	_, err = r.get(ctx, ref)
	if err != nil {
		return nil, err
	}
	return &rt.SandboxInfo{ID: id, Name: ref.Name}, nil
}
func (r *Runtime) DaemonURL(ctx context.Context, id string) (string, error) {
	ref, err := r.ref(id)
	if err != nil {
		return "", err
	}
	a, err := r.get(ctx, ref)
	if err != nil {
		return "", err
	}
	if a.GetStatus().GetState() != ate.ActorState_ACTOR_STATE_RUNNING {
		return "", rt.ErrSandboxNotRunning
	}
	return "https://" + ref.Name, nil
}
func (r *Runtime) EnsureSandboxRunning(ctx context.Context, id string) (rt.WakeResult, error) {
	ref, err := r.ref(id)
	if err != nil {
		return rt.WakeResult{}, err
	}
	a, err := r.get(ctx, ref)
	if err != nil {
		return rt.WakeResult{}, err
	}
	if a.GetStatus().GetState() == ate.ActorState_ACTOR_STATE_CRASHED {
		return rt.WakeResult{}, errors.New("actor crashed; operator recovery required")
	}
	_, err = r.client.ResumeActor(ctx, &ate.ResumeActorRequest{Actor: ref})
	return rt.WakeResult{}, err
}
func (r *Runtime) StopSandbox(ctx context.Context, id string) error {
	ref, err := r.ref(id)
	if err != nil {
		return err
	}
	a, err := r.get(ctx, ref)
	if err != nil {
		return err
	}
	if a.GetStatus().GetState() == ate.ActorState_ACTOR_STATE_SUSPENDED {
		return nil
	}
	_, err = r.client.SuspendActor(ctx, &ate.SuspendActorRequest{Actor: ref, Options: &ate.SuspendOptions{Mode: ate.DurabilityMode_DURABILITY_MODE_ASYNCHRONOUS}})
	return err
}
func (r *Runtime) remove(ctx context.Context, ref *ate.ObjectRef, a *ate.Actor) error {
	if a.GetMetadata().GetUid() == "" {
		return fmt.Errorf("missing Actor UID for %s", ref.Name)
	}
	_, err := r.client.DeleteActor(ctx, &ate.DeleteActorRequest{Actor: ref, Options: &ate.DeleteOptions{Uid: a.GetMetadata().GetUid()}})
	return err
}
func (r *Runtime) DeleteSandbox(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, rt.TransitionBudget)
	defer cancel()
	ref, err := r.ref(id)
	if err != nil {
		return err
	}
	a, err := r.get(ctx, ref)
	if err != nil {
		return err
	}
	return r.remove(ctx, ref, a)
}
