// SPDX-License-Identifier: Apache-2.0

package instance

import (
	"context"
	"testing"

	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
)

// health answers with res once release is closed; a nil release doesn't wait.
func health(res *metadatav1.HealthResponse, release <-chan struct{}) func(context.Context, *metadatav1.HealthRequest) (*metadatav1.HealthResponse, error) {
	return func(context.Context, *metadatav1.HealthRequest) (*metadatav1.HealthResponse, error) {
		if release != nil {
			<-release
		}
		return res, nil
	}
}

func TestOnlyTheLastIDIsAllowed(t *testing.T) {
	var tr Tracker
	answer := &metadatav1.HealthResponse{}
	if !tr.Allows(nil) || tr.Allows([]string{""}) || tr.Allows([]string{"first"}) {
		t.Fatal("before Health only a missing header is allowed")
	}
	for _, id := range []string{"first", "second"} {
		res, err := tr.Health(context.Background(), nil, id, health(answer, nil))
		if err != nil || res.GetInstanceId() != id {
			t.Fatalf("got %v %v", res, err)
		}
	}
	for _, c := range []struct {
		sent []string
		want bool
	}{
		{nil, true},
		{[]string{"second"}, true},
		{[]string{"second", "second"}, true},
		{[]string{"first"}, false},
		{[]string{""}, false},
		{[]string{"second", "first"}, false},
		{[]string{"first", "second"}, false},
		{[]string{"second", ""}, false},
	} {
		if got := tr.Allows(c.sent); got != c.want {
			t.Errorf("Allows(%q) = %v", c.sent, got)
		}
	}
	if answer.GetInstanceId() != "" {
		t.Fatal("the plugin's answer was changed")
	}
}

func TestEarlierHealthCallDoesNotReplaceALaterAnswer(t *testing.T) {
	var tr Tracker
	begun, release, done := make(chan struct{}), make(chan struct{}), make(chan error)
	slow := health(&metadatav1.HealthResponse{InstanceId: "old"}, release)
	go func() {
		_, err := tr.Health(context.Background(), nil, "own",
			func(ctx context.Context, req *metadatav1.HealthRequest) (*metadatav1.HealthResponse, error) {
				close(begun)
				return slow(ctx, req)
			})
		done <- err
	}()
	<-begun
	if _, err := tr.Health(context.Background(), nil, "own",
		health(&metadatav1.HealthResponse{InstanceId: "new"}, nil)); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !tr.Allows([]string{"new"}) || tr.Allows([]string{"old"}) {
		t.Fatal("the answer of the earlier call replaced the later one")
	}
}
