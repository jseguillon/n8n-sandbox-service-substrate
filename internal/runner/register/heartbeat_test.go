package register

import (
	"context"
	"errors"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/runner/config"
	rt "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

type heartbeatRuntime struct {
	rt.Runtime
	capacityErr, readyErr error
}

func (r *heartbeatRuntime) Capacity(context.Context) (rt.Capacity, error) {
	return rt.Capacity{Total: 2, Used: 1}, r.capacityErr
}

func (r *heartbeatRuntime) Ready(context.Context) error { return r.readyErr }

func TestHeartbeatRecovery(t *testing.T) {
	r := &heartbeatRuntime{}
	err := errors.New("ATE unavailable")
	for i, step := range []struct {
		capacityErr, readyErr error
		healthy               bool
	}{{nil, nil, true}, {err, nil, false}, {nil, nil, true}, {nil, err, false}, {nil, nil, true}} {
		r.capacityErr, r.readyErr = step.capacityErr, step.readyErr
		h := heartbeat(t.Context(), &config.Config{CapacityTotal: 2}, r, false)
		if h.Healthy != step.healthy || (h.Healthy && h.CapacityUsed != 1) {
			t.Fatalf("heartbeat %d: %v", i, h)
		}
	}
}
