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
	"github.com/n8n-io/sandbox-service/internal/substratetemplate"
	ate "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// Runtime manages general sandboxes as Actors in one Atespace. ATE holds their state.
type Runtime struct {
	client           ate.ControlClient
	conn             *grpc.ClientConn
	space, template  string
	previousTemplate string             // Existing Actors only, during an immutable template upgrade.
	expectedTemplate *ate.ActorTemplate // Managed template configuration, or nil for an operator-supplied template.
	total            int32
	router           *routerTransport
	ready            chan struct{}
	creates          sync.Mutex // Keep concurrent creates from claiming the same capacity slot.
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

// Prepare waits for a golden ROOTFS snapshot before the runner accepts creates.
// ROOTFS preserves writes across a stop without restoring running processes.
func (r *Runtime) Prepare(ctx context.Context) {
	for ctx.Err() == nil {
		probe, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := r.checkTemplate(probe)
		cancel()
		if err == nil {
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

func (r *Runtime) checkTemplate(ctx context.Context) error {
	template, err := r.client.GetActorTemplate(ctx, &ate.GetActorTemplateRequest{ActorTemplate: r.templateRef()})
	if err != nil {
		return err
	}
	if r.expectedTemplate != nil && !substratetemplate.Matches(template, r.expectedTemplate) {
		return fmt.Errorf("ActorTemplate %s differs from the managed configuration; choose a new template name", r.template)
	}
	if template.GetSnapshotConfig().GetPreferredFidelity() != ate.SnapshotFidelity_SNAPSHOT_FIDELITY_ROOTFS || template.GetStatus().GetGoldenSnapshotStatus().GetGoldenTag().GetName() == "" {
		return fmt.Errorf("ActorTemplate %s needs a golden ROOTFS snapshot", r.template)
	}
	return nil
}

// ReadyCh closes when Prepare first finds a usable template.
func (r *Runtime) ReadyCh() <-chan struct{} { return r.ready }

// Ready reports startup readiness. It does not probe ATE on each request.
func (r *Runtime) Ready(context.Context) error {
	select {
	case <-r.ready:
		return nil
	default:
		return errors.New("substrate template not ready")
	}
}

// Shutdown closes the runner's connections. Actors outlive the runner process.
func (r *Runtime) Shutdown(context.Context) {
	r.router.transport.CloseIdleConnections()
	_ = r.conn.Close()
}

// DaemonTransport routes logical Actor URLs through the authenticated ATE router.
func (r *Runtime) DaemonTransport() http.RoundTripper { return r.router }

// Capacity counts this runner's Actors. Suspended Actors still occupy a slot.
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

// get tries both egress-specific names because callers know only the sandbox UUID.
// On success ref names the Actor to use for the next RPC.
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

// CreateSandbox reserves the UUID and capacity before it starts a new Actor.
// An existing Actor is not proof that the caller owns its workspace.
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
		// Detect a template replaced by an operator since the runner became ready.
		if r.expectedTemplate != nil {
			if err := r.checkTemplate(ctx); err != nil {
				return nil, err
			}
		}
		return r.client.CreateActor(ctx, &ate.CreateActorRequest{Actor: &ate.Actor{Metadata: &ate.ResourceMetadata{Atespace: r.space, Name: ref.Name}, ActorTemplate: r.templateRef()}})
	}()
	if err != nil {
		return nil, err
	}
	// Set the Actor's policy before resume, even when offline mode needs zero rules.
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
			// The create context may have expired after ATE allocated the Actor.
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

// GetSandboxInfo resolves the Actor name without waking a stopped sandbox.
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

// DaemonURL returns a logical URL for the runner proxy. A stopped Actor must wake first.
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

// EnsureSandboxRunning resumes the Actor. Recovery from a crash needs an operator
// because reverting to a snapshot can discard workspace writes.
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

// StopSandbox waits for the local checkpoint. ATE uploads it to durable storage
// in the background, so a stopped Actor can still have a pending upload.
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

// remove sends the observed UID as a delete precondition in case the name was reused.
func (r *Runtime) remove(ctx context.Context, ref *ate.ObjectRef, a *ate.Actor) error {
	if a.GetMetadata().GetUid() == "" {
		return fmt.Errorf("missing Actor UID for %s", ref.Name)
	}
	_, err := r.client.DeleteActor(ctx, &ate.DeleteActorRequest{Actor: ref, Options: &ate.DeleteOptions{Uid: a.GetMetadata().GetUid()}})
	return err
}

// DeleteSandbox bounds both lookup and deletion when the caller has no deadline.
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
