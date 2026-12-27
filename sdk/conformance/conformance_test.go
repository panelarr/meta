// SPDX-License-Identifier: Apache-2.0

package conformance_test

import (
	"context"
	"strings"
	"testing"

	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
	"github.com/panelarr/meta/sdk/client"
	"github.com/panelarr/meta/sdk/conformance"
	"github.com/panelarr/meta/sdk/plugin"
	"github.com/panelarr/meta/sdk/plugintest"
)

// broken breaks several rules on purpose.
type broken struct {
	*plugintest.Fake
}

func (b broken) GetInfo(ctx context.Context, r *metadatav1.GetInfoRequest) (*metadatav1.GetInfoResponse, error) {
	res, _ := b.Fake.GetInfo(ctx, r)
	res.Info.Id = "Not An ID"
	res.Info.Protocols = nil
	return res, nil
}

func (b broken) Sync(_ context.Context, _ *metadatav1.SyncRequest, send plugin.SendFunc) error {
	w := plugin.NewSyncWriter(send)
	e := b.Entry("1", "One")
	other := b.Entry("2", "")
	other.Ref.Provider = "someone-else"
	_ = w.Upsert(e) // before Started
	_ = w.Started(&metadatav1.SyncStarted{Kind: plugin.KindDump})
	_ = w.Upsert(e)                     // duplicate
	_ = w.Upsert(other)                 // wrong provider, empty title
	_ = w.Merge(b.Ref("3"), b.Ref("3")) // merge into itself
	return nil                          // no Finished
}

// unchecked is a plugin that gives an instance_id and runs every call anyway.
type unchecked struct{ c client.Client }

func (u unchecked) GetInfo(context.Context) (*metadatav1.PluginInfo, error) {
	return u.c.GetInfo(context.Background())
}

func (u unchecked) Health(context.Context) (*metadatav1.HealthResponse, error) {
	return u.c.Health(context.Background())
}

func (u unchecked) Search(_ context.Context, r *metadatav1.SearchRequest) (*metadatav1.SearchResponse, error) {
	return u.c.Search(context.Background(), r)
}

func (u unchecked) Get(_ context.Context, r *metadatav1.ExternalId) (*metadatav1.ProviderEntry, error) {
	return u.c.Get(context.Background(), r)
}

func (u unchecked) Sync(_ context.Context, r *metadatav1.SyncRequest) (client.SyncStream, error) {
	return u.c.Sync(context.Background(), r)
}

func (u unchecked) GetSettingsSchema(context.Context) (*metadatav1.GetSettingsSchemaResponse, error) {
	return u.c.GetSettingsSchema(context.Background())
}

func (u unchecked) GetSettings(context.Context) (*metadatav1.GetSettingsResponse, error) {
	return u.c.GetSettings(context.Background())
}

func (u unchecked) SetSettings(_ context.Context, r *metadatav1.SetSettingsRequest) (*metadatav1.SetSettingsResponse, error) {
	return u.c.SetSettings(context.Background(), r)
}

func (u unchecked) SetNetworkProfile(_ context.Context, p *metadatav1.NetworkProfile) error {
	return u.c.SetNetworkProfile(context.Background(), p)
}

func (u unchecked) Close() error { return nil }

func TestReportsUncheckedInstance(t *testing.T) {
	rep, err := conformance.Check(context.Background(), unchecked{client.InProcess(&plugintest.Fake{UsesNetworkProfiles: true})}, conformance.Options{})
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(rep.Problems, "\n")
	for _, m := range []string{"Search", "Get", "Sync", "GetSettingsSchema", "GetSettings", "SetSettings", "SetNetworkProfile"} {
		if !strings.Contains(all, m+" naming an unknown instance") {
			t.Errorf("%s was not tried:\n%s", m, all)
		}
	}
}

// named is a plugin with an instance_id of its own.
type named struct {
	*plugintest.Fake
	id string
}

func (n named) Health(context.Context, *metadatav1.HealthRequest) (*metadatav1.HealthResponse, error) {
	return &metadatav1.HealthResponse{Status: metadatav1.HealthStatus_HEALTH_STATUS_OK, InstanceId: n.id}, nil
}

func TestChecksTheFormOfTheInstanceID(t *testing.T) {
	for id, good := range map[string]bool{
		"a":                        true,
		"!+-~/:=_.":                true,
		strings.Repeat("a", 128):   true,
		strings.Repeat("a", 129):   false,
		" a":                       false,
		"a ":                       false,
		"a b":                      false,
		"a,b":                      false,
		"a\nb":                     false,
		"a\tb":                     false,
		"caf" + string(rune(0xe9)): false,
		"a" + string(rune(0x7f)):   false,
	} {
		rep, err := conformance.Check(context.Background(), client.InProcess(named{&plugintest.Fake{}, id}), conformance.Options{})
		if err != nil {
			t.Fatal(err)
		}
		reported := strings.Contains(strings.Join(rep.Problems, "\n"), "visible ASCII")
		if reported == good || good && !rep.OK() {
			t.Errorf("%q: %v", id, rep.Problems)
		}
	}
}

func TestReportsViolations(t *testing.T) {
	rep, err := conformance.Check(context.Background(), client.InProcess(broken{&plugintest.Fake{}}), conformance.Options{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"id \"Not An ID\"",
		"protocols must include",
		"must be the first",
		"sent twice",
		"provider must be \"fake\"",
		"title 0 is empty",
		"into itself",
		"no SyncFinished",
	}
	all := strings.Join(rep.Problems, "\n")
	for _, w := range want {
		if !strings.Contains(all, w) {
			t.Errorf("missing problem %q in:\n%s", w, all)
		}
	}
}
