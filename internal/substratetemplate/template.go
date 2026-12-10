// Package substratetemplate defines the workspace template used by bootstrap and by the runner's checks.
package substratetemplate

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"

	ate "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/protobuf/proto"
)

var digestImage = regexp.MustCompile(`^[^\s@]+@sha256:[a-f0-9]{64}$`)

// FromSettings builds the expected template from the settings shared by the Job and runner.
func FromSettings(get func(string) string) (*ate.ActorTemplate, error) {
	image := get("ACTOR_IMAGE")
	if !digestImage.MatchString(image) {
		return nil, errors.New("ACTOR_IMAGE must be pinned by SHA-256 digest")
	}
	var labels map[string]string
	if err := json.Unmarshal([]byte(get("WORKER_LABELS")), &labels); err != nil || len(labels) == 0 {
		return nil, errors.New("WORKER_LABELS must be a non-empty JSON object of label strings")
	}
	positive := func(key string) (int64, error) {
		value, err := strconv.ParseInt(get(key), 10, 32)
		if err != nil || value <= 0 {
			return 0, fmt.Errorf("%s must be a positive 32-bit integer", key)
		}
		return value, nil
	}
	cpu, err := positive("CPU_MILLICORES")
	if err != nil {
		return nil, err
	}
	mib, err := positive("MEMORY_MIB")
	if err != nil {
		return nil, err
	}
	return &ate.ActorTemplate{
		Metadata:       &ate.ResourceMetadata{Atespace: get("ATESPACE"), Name: get("ACTOR_TEMPLATE")},
		WorkerSelector: &ate.Selector{MatchLabels: labels},
		Containers: []*ate.Container{{
			Name: "sandbox", Image: image,
			Command: []string{"/usr/local/bin/sandbox-daemon"}, Args: []string{"--listen-addr", ":80"},
			WakeupProbe:     &ate.WakeupProbe{HttpGet: &ate.HttpGetAction{Path: "/healthz", Port: 80}, TimeoutSeconds: 180},
			SecurityContext: &ate.SecurityContext{Capabilities: &ate.Capabilities{Drop: []string{"ALL"}, Add: []string{"NET_BIND_SERVICE"}}},
		}},
		Resources:      &ate.ResourceRequirements{Limits: &ate.Resources{CpuMillicores: cpu, MemoryBytes: mib * 1048576}},
		SnapshotConfig: &ate.SnapshotConfig{PreferredFidelity: ate.SnapshotFidelity_SNAPSHOT_FIDELITY_ROOTFS, GoldenSnapshotConfig: &ate.GoldenSnapshotConfig{Mode: ate.GoldenSnapshotMode_GOLDEN_SNAPSHOT_MODE_ENABLED}},
	}, nil
}

// Matches compares the immutable template configuration, ignoring server-owned metadata and status.
func Matches(current, expected *ate.ActorTemplate) bool {
	if current.GetMetadata().GetAtespace() != expected.GetMetadata().GetAtespace() || current.GetMetadata().GetName() != expected.GetMetadata().GetName() {
		return false
	}
	actual := proto.CloneOf(current)
	actual.Metadata = expected.Metadata
	actual.Status = nil
	return proto.Equal(actual, expected)
}
