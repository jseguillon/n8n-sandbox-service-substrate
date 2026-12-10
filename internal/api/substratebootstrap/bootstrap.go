// Package substratebootstrap provisions ATE resources before the runner serves sandboxes.
package substratebootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/n8n-io/sandbox-service/internal/substratetemplate"
	ate "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Run verifies the template and policy, then probes the router as the runner.
func Run(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 7*time.Minute)
	defer cancel()
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	owner, closeOwner, err := cfg.control(cfg.ownerToken)
	if err != nil {
		return err
	}
	defer func() { _ = closeOwner() }()
	space := &ate.ObjectRef{Name: cfg.space}
	if _, err := owner.GetAtespace(ctx, &ate.GetAtespaceRequest{Atespace: space}); err != nil {
		return fmt.Errorf("read existing Atespace %s with bootstrap credential: %w", cfg.space, err)
	}
	if err := ensureTemplate(ctx, owner, cfg.template); err != nil {
		return err
	}
	if err := ensurePolicy(ctx, owner, space, cfg.member); err != nil {
		return err
	}
	runner, closeRunner, err := cfg.control(cfg.runnerToken)
	if err != nil {
		return err
	}
	defer func() { _ = closeRunner() }()
	if err := cfg.probe(ctx, runner); err != nil {
		return err
	}
	slog.Info("Substrate bootstrap ready", "atespace", cfg.space, "template", cfg.templateName)
	return nil
}

// ensurePolicy retries version conflicts without replacing another operator's bindings.
func ensurePolicy(ctx context.Context, client ate.ControlClient, space *ate.ObjectRef, member string) error {
	for range 6 {
		policy, err := client.GetAtespaceAccessPolicy(ctx, &ate.GetAtespaceAccessPolicyRequest{Atespace: space, Name: "default"})
		switch status.Code(err) {
		case codes.NotFound:
			_, err = client.CreateAtespaceAccessPolicy(ctx, &ate.CreateAtespaceAccessPolicyRequest{Atespace: space, AccessPolicy: &ate.AccessPolicy{Metadata: &ate.ResourceMetadata{Name: "default"}, Bindings: []*ate.Binding{{Role: "editor", Members: []string{member}}}}})
		case codes.OK:
			if !grantEditor(policy, member) {
				return nil
			}
			// ATE includes the parent on read but requires it only in the request on write.
			policy.Metadata.Atespace = ""
			_, err = client.UpdateAtespaceAccessPolicy(ctx, &ate.UpdateAtespaceAccessPolicyRequest{Atespace: space, AccessPolicy: policy})
		}
		if err == nil {
			return nil
		}
		if code := status.Code(err); code != codes.Aborted && code != codes.AlreadyExists {
			return fmt.Errorf("grant runner access in Atespace %s (bootstrap requires owner): %w", space.Name, err)
		}
	}
	return fmt.Errorf("access policy for %s changed repeatedly during bootstrap", space.Name)
}

func grantEditor(policy *ate.AccessPolicy, member string) bool {
	var editor *ate.Binding
	for _, binding := range policy.GetBindings() {
		if binding.GetRole() == "editor" || binding.GetRole() == "owner" {
			for _, existing := range binding.GetMembers() {
				if existing == member {
					return false
				}
			}
		}
		if binding.GetRole() == "editor" {
			editor = binding
		}
	}
	if editor == nil {
		editor = &ate.Binding{Role: "editor"}
		policy.Bindings = append(policy.Bindings, editor)
	}
	editor.Members = append(editor.Members, member)
	return true
}

func ensureTemplate(ctx context.Context, client ate.ControlClient, expected *ate.ActorTemplate) error {
	_, err := client.CreateActorTemplate(ctx, &ate.CreateActorTemplateRequest{ActorTemplate: expected})
	if err != nil && status.Code(err) != codes.AlreadyExists {
		return fmt.Errorf("create ActorTemplate: %w", err)
	}
	ref := &ate.ObjectRef{Atespace: expected.Metadata.Atespace, Name: expected.Metadata.Name}
	for {
		current, err := client.GetActorTemplate(ctx, &ate.GetActorTemplateRequest{ActorTemplate: ref})
		if err != nil {
			return fmt.Errorf("read ActorTemplate: %w", err)
		}
		if !substratetemplate.Matches(current, expected) {
			return fmt.Errorf("ActorTemplate %s differs from the requested configuration; choose a new template name", ref.Name)
		}
		golden := current.GetStatus().GetGoldenSnapshotStatus()
		if golden.GetGoldenTag().GetName() != "" {
			return nil
		}
		if golden.GetErrorMessage() != "" {
			return fmt.Errorf("ActorTemplate %s golden snapshot failed; inspect ATE template status", ref.Name)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for golden snapshot of %s: %w", ref.Name, ctx.Err())
		case <-time.After(3 * time.Second):
		}
	}
}

// probe exercises the runner's token and mTLS identity on a disposable offline Actor.
func (cfg config) probe(ctx context.Context, client ate.ControlClient) (err error) {
	ref := &ate.ObjectRef{Atespace: cfg.space, Name: "bootstrap-" + uuid.NewString()}
	actor, err := client.CreateActor(ctx, &ate.CreateActorRequest{Actor: &ate.Actor{
		Metadata:      &ate.ResourceMetadata{Atespace: ref.Atespace, Name: ref.Name},
		ActorTemplate: &ate.ObjectRef{Atespace: cfg.space, Name: cfg.templateName},
	}})
	if err != nil {
		return fmt.Errorf("allocate router probe with runner token: %w", err)
	}
	if actor.GetMetadata().GetUid() == "" {
		return errors.New("ATE returned a router probe without a UID")
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_, deleteErr := client.DeleteActor(cleanup, &ate.DeleteActorRequest{Actor: ref, Options: &ate.DeleteOptions{Uid: actor.GetMetadata().GetUid()}})
		if deleteErr != nil && status.Code(deleteErr) != codes.NotFound {
			err = errors.Join(err, fmt.Errorf("delete router probe %s: %w", ref.Name, deleteErr))
		}
	}()
	if _, err := client.CreateActorEgressPolicy(ctx, &ate.CreateActorEgressPolicyRequest{Actor: ref, EgressPolicy: &ate.EgressPolicy{Metadata: &ate.ResourceMetadata{Atespace: cfg.space, Name: "default"}}}); err != nil {
		return fmt.Errorf("configure offline router probe: %w", err)
	}
	// Restore before probing so the router's header-processing deadline does not bound the restore.
	if _, err := client.ResumeActor(ctx, &ate.ResumeActorRequest{Actor: ref}); err != nil {
		return fmt.Errorf("resume router probe: %w", err)
	}
	return cfg.checkRouter(ctx, ref)
}
