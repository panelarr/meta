// SPDX-License-Identifier: Apache-2.0

package client_test

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc/metadata"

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
	id := instanceID(t, c)
	checkInstance(t, c, nil, id)

	// The expected instance replaces a value the context already carries.
	ctx := metadata.AppendToOutgoingContext(context.Background(), plugin.ExpectInstanceHeader, "stale")
	ctx = client.ExpectInstance(ctx, id)
	if _, err := c.GetSettings(ctx); err != nil {
		t.Errorf("GetSettings: %v", err)
	}
	if err := syncError(ctx, c); err != nil {
		t.Errorf("Sync: %v", err)
	}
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
			// Once a new ID has been given, the older one is refused.
			p.id.Store(new("own-2"))
			if id := instanceID(t, c); id != "own-2" {
				t.Fatalf("instance_id %q", id)
			}
			if _, err := c.GetSettings(client.ExpectInstance(context.Background(), "own-2")); err != nil {
				t.Errorf("own-2: %v", err)
			}
			if _, err := c.GetSettings(client.ExpectInstance(context.Background(), "own-1")); !plugin.IsInstanceChanged(err) {
				t.Errorf("own-1: want a refusal, got %v", err)
			}
		})
	}
}

// forwarder forwards to a backend through this package's client, passing on
// the context it was called with.
type forwarder struct {
	*plugintest.Fake
	backend client.Client
}

func (p forwarder) Health(ctx context.Context, _ *metadatav1.HealthRequest) (*metadatav1.HealthResponse, error) {
	if _, err := p.backend.GetSettings(ctx); err != nil {
		return nil, err
	}
	return &metadatav1.HealthResponse{Status: metadatav1.HealthStatus_HEALTH_STATUS_OK}, nil
}

func (p forwarder) GetSettings(ctx context.Context, _ *metadatav1.GetSettingsRequest) (*metadatav1.GetSettingsResponse, error) {
	return p.backend.GetSettings(ctx)
}

func (p forwarder) Sync(ctx context.Context, _ *metadatav1.SyncRequest, _ plugin.SendFunc) error {
	_, err := p.backend.GetSettings(ctx)
	return err
}

func TestInProcessKeepsTheExpectedInstanceFromThePlugin(t *testing.T) {
	// The backend's ID differs from the forwarder's.
	backend := client.InProcess(newOwnID("backend"))
	instanceID(t, backend)
	c := client.InProcess(forwarder{fake(), backend})
	ctx := client.ExpectInstance(context.Background(), instanceID(t, c))
	if _, err := c.Health(ctx); err != nil {
		t.Errorf("Health: %v", err)
	}
	if _, err := c.GetSettings(ctx); err != nil {
		t.Errorf("GetSettings: %v", err)
	}
	if err := syncError(ctx, c); err != nil {
		t.Errorf("Sync: %v", err)
	}
}
