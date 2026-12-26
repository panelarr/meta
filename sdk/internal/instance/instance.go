// SPDX-License-Identifier: Apache-2.0

// Package instance keeps what one served plugin needs to tell whether a
// caller still means this run of it.
package instance

import (
	"context"
	"slices"
	"sync"

	"google.golang.org/protobuf/proto"

	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
)

// Tracker is the instance ID a served plugin gave in its last Health answer.
// The zero value has given none and is ready to use.
type Tracker struct {
	mu    sync.Mutex
	calls uint64 // Health calls begun
	call  uint64 // the one id came from
	id    string
}

// Health calls health, fills in own when the plugin set no ID of its own, and
// makes the ID of the answer the current one, unless a call that began later
// has answered already.
func (t *Tracker) Health(ctx context.Context, req *metadatav1.HealthRequest, own string,
	health func(context.Context, *metadatav1.HealthRequest) (*metadatav1.HealthResponse, error),
) (*metadatav1.HealthResponse, error) {
	call := t.begin()
	res, err := health(ctx, req)
	if err != nil || res == nil {
		return res, err
	}
	if res.GetInstanceId() == "" {
		// A copy: the plugin may answer with the same message every time.
		res = proto.Clone(res).(*metadatav1.HealthResponse)
		res.InstanceId = own
	}
	t.give(call, res.GetInstanceId())
	return res, nil
}

func (t *Tracker) begin() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls++
	return t.calls
}

func (t *Tracker) give(call uint64, id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if call > t.call {
		t.call, t.id = call, id
	}
}

// Allows reports whether a call may run. expected is what the caller sent in
// the header: nothing means no check, otherwise every value must be the
// current ID.
func (t *Tracker) Allows(expected []string) bool {
	if len(expected) == 0 {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.id != "" && !slices.ContainsFunc(expected, func(v string) bool { return v != t.id })
}
