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

// limit bounds the IDs remembered. A plugin's ID normally never changes while
// it runs; one that builds its ID from a backend's gets a new one now and then.
const limit = 16

// Set is the instance IDs given out in Health answers. The zero value is
// empty and ready to use.
type Set struct {
	mu  sync.Mutex
	ids []string // least recently given first
}

// Health calls health, fills in own when the plugin set no ID of its own, and
// remembers the ID of the answer.
func (s *Set) Health(ctx context.Context, req *metadatav1.HealthRequest, own string,
	health func(context.Context, *metadatav1.HealthRequest) (*metadatav1.HealthResponse, error),
) (*metadatav1.HealthResponse, error) {
	res, err := health(ctx, req)
	if err != nil || res == nil {
		return res, err
	}
	if res.GetInstanceId() == "" {
		// A copy: the plugin may answer with the same message every time.
		res = proto.Clone(res).(*metadatav1.HealthResponse)
		res.InstanceId = own
	}
	s.add(res.GetInstanceId())
	return res, nil
}

func (s *Set) add(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := slices.Index(s.ids, id); i >= 0 {
		s.ids = slices.Delete(s.ids, i, i+1)
	}
	s.ids = append(s.ids, id)
	if len(s.ids) > limit {
		s.ids = slices.Delete(s.ids, 0, 1)
	}
}

// Allows reports whether a call may run. expected is what the caller sent in
// the header: nothing means no check.
func (s *Set) Allows(expected []string) bool {
	if len(expected) == 0 {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Contains(s.ids, expected[0])
}
