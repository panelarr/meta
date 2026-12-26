// SPDX-License-Identifier: Apache-2.0

package client_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync/atomic"
	"testing"

	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
	"github.com/panelarr/meta/sdk/client"
	"github.com/panelarr/meta/sdk/plugin"
	"github.com/panelarr/meta/sdk/plugintest"
)

// ownID is a plugin that says itself which instance it is.
type ownID struct {
	*plugintest.Fake
	id atomic.Pointer[string]
}

func (p *ownID) Health(context.Context, *metadatav1.HealthRequest) (*metadatav1.HealthResponse, error) {
	return &metadatav1.HealthResponse{Status: metadatav1.HealthStatus_HEALTH_STATUS_OK, InstanceId: *p.id.Load()}, nil
}

func newOwnID(id string) *ownID {
	p := &ownID{Fake: fake()}
	p.id.Store(&id)
	return p
}

// clients are the ways to reach a plugin in this process.
func clients(t *testing.T, p plugin.Plugin) map[string]client.Client {
	t.Helper()
	overConnect := client.Remote(serve(t, p, "secret"), client.RemoteOptions{APIKey: "secret", Connect: true})
	t.Cleanup(func() { _ = overConnect.Close() })
	return map[string]client.Client{
		"in-process": client.InProcess(p),
		"grpc":       remote(t, p, "secret"),
		"connect":    overConnect,
	}
}

// syncError runs a sync and returns what ended it.
func syncError(ctx context.Context, c client.Client) error {
	s, err := c.Sync(ctx, &metadatav1.SyncRequest{Kind: plugin.KindDump})
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()
	for {
		if _, err := s.Recv(); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
	}
}

func instanceID(t *testing.T, c client.Client) string {
	t.Helper()
	// Health and GetInfo are never refused.
	ctx := client.ExpectInstance(context.Background(), "nobody")
	if _, err := c.GetInfo(ctx); err != nil {
		t.Fatalf("GetInfo: %v", err)
	}
	h, err := c.Health(ctx)
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	return h.GetInstanceId()
}

func checkInstance(t *testing.T, c client.Client, syncs func() int, want string) {
	t.Helper()
	ctx := context.Background()
	if id := instanceID(t, c); id != want {
		t.Fatalf("instance_id %q, want %q", id, want)
	}
	for _, id := range []string{want, ""} {
		ctx := client.ExpectInstance(ctx, id)
		if _, err := c.GetSettings(ctx); err != nil {
			t.Errorf("GetSettings naming %q: %v", id, err)
		}
		if err := syncError(ctx, c); err != nil {
			t.Errorf("Sync naming %q: %v", id, err)
		}
	}
	before := 0
	if syncs != nil {
		before = syncs()
	}
	other := client.ExpectInstance(ctx, "nobody")
	if _, err := c.GetSettings(other); !plugin.IsInstanceChanged(err) {
		t.Errorf("GetSettings: want a refusal, got %v", err)
	}
	if err := syncError(other, c); !plugin.IsInstanceChanged(err) {
		t.Errorf("Sync: want a refusal, got %v", err)
	}
	if syncs != nil && syncs() != before {
		t.Error("the refused sync reached the plugin")
	}
}

func TestExpectInstance(t *testing.T) {
	f := fake()
	for name, c := range clients(t, f) {
		t.Run(name, func(t *testing.T) { checkInstance(t, c, f.Syncs, plugin.InstanceID) })
	}
}

func TestExpectInstanceManaged(t *testing.T) {
	c, err := client.Managed(buildExample(t), client.ManagedOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	// The child process has an ID of its own.
	checkInstance(t, c, nil, instanceID(t, c))
}

func TestExpectOwnInstanceID(t *testing.T) {
	p := newOwnID("own-1")
	for name, c := range clients(t, p) {
		t.Run(name, func(t *testing.T) {
			p.id.Store(new("own-1"))
			checkInstance(t, c, p.Syncs, "own-1")
			// The SDK's ID was never given, so it names another instance.
			if _, err := c.GetSettings(client.ExpectInstance(context.Background(), plugin.InstanceID)); !plugin.IsInstanceChanged(err) {
				t.Errorf("want a refusal, got %v", err)
			}
			// An ID given earlier stays good after the plugin moves on.
			p.id.Store(new("own-2"))
			seen := []string{"own-1", instanceID(t, c)}
			if !slices.Equal(seen, []string{"own-1", "own-2"}) {
				t.Fatalf("ids: %v", seen)
			}
			for _, id := range seen {
				if _, err := c.GetSettings(client.ExpectInstance(context.Background(), id)); err != nil {
					t.Errorf("%s: %v", id, err)
				}
			}
		})
	}
}
