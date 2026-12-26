// SPDX-License-Identifier: Apache-2.0

package instance

import (
	"context"
	"strconv"
	"testing"

	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
)

func TestSetIsBounded(t *testing.T) {
	var s Set
	answer := &metadatav1.HealthResponse{}
	give := func(id string) {
		res, err := s.Health(context.Background(), nil, id,
			func(context.Context, *metadatav1.HealthRequest) (*metadatav1.HealthResponse, error) {
				return answer, nil
			})
		if err != nil || res.GetInstanceId() != id {
			t.Fatalf("got %v %v", res, err)
		}
	}
	give("kept")
	for i := range 3 * limit {
		give(strconv.Itoa(i))
		give("kept") // given again, so never the oldest
	}
	if len(s.ids) != limit || !s.Allows([]string{"kept"}) || s.Allows([]string{"0"}) {
		t.Fatalf("ids: %v", s.ids)
	}
	if !s.Allows(nil) || s.Allows([]string{""}) {
		t.Fatal("only a missing header goes unchecked")
	}
	if answer.GetInstanceId() != "" {
		t.Fatal("the plugin's answer was changed")
	}
}
