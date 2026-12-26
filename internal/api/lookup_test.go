// SPDX-License-Identifier: GPL-3.0-or-later

package api_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/rpc/errdetails"

	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
	"github.com/panelarr/meta/internal/api"
	"github.com/panelarr/meta/internal/catalog"
	"github.com/panelarr/meta/internal/config"
	"github.com/panelarr/meta/internal/host"
	"github.com/panelarr/meta/internal/search"
	"github.com/panelarr/meta/internal/store"
	"github.com/panelarr/meta/internal/store/storetest"
	"github.com/panelarr/meta/sdk/client"
	"github.com/panelarr/meta/sdk/plugin"
	"github.com/panelarr/meta/sdk/plugintest"
)

// TestLookupExternalSharedID: when several entries carry an ID, the answer
// keeps the entry it always gave and lists the others, up to a bound.
func TestLookupExternalSharedID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := setup(t)
	// One record per batch: the provider keeps records apart, so each gets
	// an entry of its own, in this order.
	add := func(id string) string {
		t.Helper()
		rec := entry(f.fake, id, func(e *metadatav1.ProviderEntry) {
			e.Titles = []*metadatav1.Title{{Text: "Paper Harbor " + id, Language: "en", IsPrimary: true}}
			e.ExternalIds = []*metadatav1.ExternalId{{Provider: "anilist", Id: "100"}}
		})
		if _, err := f.writer.Apply(ctx, catalog.Batch{Provider: "fake", Upserts: []*metadatav1.ProviderEntry{rec}}); err != nil {
			t.Fatal(err)
		}
		return f.entryID(t, "fake", id)
	}
	look := func() *metav1.LookupExternalResponse {
		t.Helper()
		res, err := f.meta.LookupExternal(ctx, connect.NewRequest(&metav1.LookupExternalRequest{Provider: "anilist", ExternalId: "100"}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg
	}
	others := func(res *metav1.LookupExternalResponse) []string {
		var ids []string
		for _, e := range res.GetOtherEntries() {
			ids = append(ids, e.GetId())
		}
		return ids
	}
	check := func(step string, first string, rest []string, more bool) {
		t.Helper()
		res := look()
		if res.GetEntry().GetId() != first || !slices.Equal(others(res), rest) || res.GetMoreEntries() != more {
			t.Fatalf("%s: entry %s others %v more %v, want %s %v %v",
				step, res.GetEntry().GetId(), others(res), res.GetMoreEntries(), first, rest, more)
		}
	}

	a := add("a")
	check("one entry", a, nil, false)
	b, c := add("b"), add("c")
	check("three entries", a, []string{b, c}, false)
	if title := look().GetOtherEntries()[0].GetTitle(); title != "Paper Harbor b" {
		t.Fatalf("other entries are whole entries: title %q", title)
	}

	merge := func(from, into string) {
		t.Helper()
		if _, err := f.writer.MergeEntries(ctx, uuid.MustParse(from), uuid.MustParse(into), "test"); err != nil {
			t.Fatal(err)
		}
	}
	// Two that were merged are one.
	merge(c, b)
	check("merged others", a, []string{b}, false)
	merge(b, a)
	check("all merged", a, nil, false)

	d, e, g, h := add("d"), add("e"), add("g"), add("h")
	check("at the bound", a, []string{d, e, g, h}, false)
	add("i")
	check("over the bound", a, []string{d, e, g, h}, true)

	// A removed record's entry is no longer one of the possibilities.
	if _, err := f.writer.Apply(ctx, catalog.Batch{Provider: "fake", Removals: []string{"d", "i"}}); err != nil {
		t.Fatal(err)
	}
	check("removed", a, []string{e, g, h}, false)
}

// lookupPlugins are meta's plugins for the unavailability tests: "base"
// resolves other sites' IDs, "plain" only looks up its own.
type lookupPlugins struct {
	mu     sync.Mutex
	down   map[string]bool  // can't be connected to
	getErr map[string]error // what Get answers, instead of the records
	gets   map[string]int
}

func (l *lookupPlugins) dial(_ context.Context, p config.Provider, _ *slog.Logger) (client.Client, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.down[p.ID] {
		return nil, errors.New("connection refused")
	}
	return lookupClient{Client: client.InProcess(&plugintest.Fake{Provider: p.ID}), id: p.ID, l: l}, nil
}

type lookupClient struct {
	client.Client
	id string
	l  *lookupPlugins
}

func (c lookupClient) GetInfo(ctx context.Context) (*metadatav1.PluginInfo, error) {
	info, err := c.Client.GetInfo(ctx)
	if err == nil && c.id == "base" {
		info.Capabilities = append(info.Capabilities, "lookup_by_external_id")
	}
	return info, err
}

func (c lookupClient) Get(ctx context.Context, ref *metadatav1.ExternalId) (*metadatav1.ProviderEntry, error) {
	c.l.mu.Lock()
	c.l.gets[c.id]++
	err := c.l.getErr[c.id]
	c.l.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return c.Client.Get(ctx, ref)
}

// meta starts the service as a new process would, on the same database.
func (l *lookupPlugins) meta(st *store.Store) (*api.Meta, *host.Host) {
	cfg := config.Default()
	cfg.Providers = []config.Provider{
		{ID: "base", Remote: &config.Remote{URL: "x"}},
		{ID: "plain", Remote: &config.Remote{URL: "x"}},
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := host.New(cfg, st, log, l.dial)
	w := catalog.NewWriter(st, catalog.Options{Priority: catalog.Priority{Fallback: cfg.ProviderOrder()}, DisplayLanguage: "en"})
	return api.NewMeta(st, h, w, api.MetaOptions{DisplayLanguage: "en", Log: log, Index: search.NewPostgres(st.Pool)}), h
}

func newLookupPlugins() *lookupPlugins {
	return &lookupPlugins{down: map[string]bool{}, getErr: map[string]error{}, gets: map[string]int{}}
}

func lookup(ctx context.Context, m *api.Meta, provider, id string) error {
	_, err := m.LookupExternal(ctx, connect.NewRequest(&metav1.LookupExternalRequest{Provider: provider, ExternalId: id}))
	return err
}

func wantNotFound(t *testing.T, err error) {
	t.Helper()
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("want NotFound, got %v", err)
	}
}

func wantUnavailable(t *testing.T, err error, provider string) {
	t.Helper()
	info := providerInfo(t, err)
	if info.GetReason() != api.ReasonProviderUnavailable || info.GetMetadata()["provider"] != provider {
		t.Fatalf("ErrorInfo %v, want provider %s", info, provider)
	}
}

// TestLookupExternalAnswers: what the plugin that resolves an ID answers
// decides between "not found" and "unavailable".
func TestLookupExternalAnswers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newLookupPlugins()
	m, _ := l.meta(storetest.New(t))

	wantNotFound(t, lookup(ctx, m, "anilist", "1"))
	if l.gets["base"] != 1 || l.gets["plain"] != 0 {
		t.Fatalf("an unknown ID is asked for once, of the resolver: %v", l.gets)
	}
	// The plugin stopped after meta connected to it, is rate limited, or
	// failed in some other way: it wasn't told no.
	for name, err := range map[string]error{
		"stopped":      plugin.Errorf(plugin.CodeUnavailable, "connection refused"),
		"rate limited": plugin.ErrRateLimited(time.Minute, "slow down"),
		"timeout":      context.DeadlineExceeded,
		"internal":     plugin.Errorf(plugin.CodeInternal, "unreadable answer"),
		"unclassified": errors.New("boom"),
	} {
		l.getErr["base"] = err
		t.Run(name, func(t *testing.T) { wantUnavailable(t, lookup(ctx, m, "anilist", "1"), "base") })
	}

	l.getErr["base"] = plugin.ErrRateLimited(time.Minute, "slow down")
	var cerr *connect.Error
	if !errors.As(lookup(ctx, m, "anilist", "1"), &cerr) {
		t.Fatal("no connect error")
	}
	var delay time.Duration
	for _, d := range cerr.Details() {
		if v, err := d.Value(); err == nil {
			if ri, ok := v.(*errdetails.RetryInfo); ok {
				delay = ri.GetRetryDelay().AsDuration()
			}
		}
	}
	if delay != time.Minute {
		t.Fatalf("retry delay %v", delay)
	}

	// An answer about the ID itself.
	for _, err := range []error{plugin.ErrInvalidArgument("not an ID"), plugin.ErrUnimplemented("get")} {
		l.getErr["base"] = err
		wantNotFound(t, lookup(ctx, m, "anilist", "1"))
	}

	// The caller giving up says nothing about the plugin.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	l.getErr["base"] = context.Canceled
	if err := lookup(cancelled, m, "anilist", "1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
}

// TestLookupExternalPluginDown: a plugin that can't be connected to makes
// the answer "unavailable" only if it could have resolved the ID.
func TestLookupExternalPluginDown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := storetest.New(t)
	l := newLookupPlugins()

	// Never reached, so nothing says what either of them can do.
	l.down["base"] = true
	m, _ := l.meta(st)
	wantUnavailable(t, lookup(ctx, m, "anilist", "1"), "base")
	// The provider of the ID answered for itself.
	wantNotFound(t, lookup(ctx, m, "plain", "404"))

	// Both have been reached once. After a restart the database still says
	// what they can do.
	l.down["base"] = false
	_, h := l.meta(st)
	for _, p := range h.List() {
		if err := p.Connect(ctx); err != nil {
			t.Fatal(err)
		}
	}
	l.down["plain"] = true
	m, _ = l.meta(st)
	wantNotFound(t, lookup(ctx, m, "anilist", "1")) // "plain" can't resolve it
	wantUnavailable(t, lookup(ctx, m, "plain", "1"), "plain")
	l.down["base"], l.down["plain"] = true, false
	m, _ = l.meta(st)
	wantUnavailable(t, lookup(ctx, m, "anilist", "1"), "base")

	// An ID meta knows needs no plugin.
	l.down["base"], l.down["plain"] = false, false
	f := &plugintest.Fake{Provider: "base"}
	rec := f.Entry("7", "Glass Orchard")
	rec.ExternalIds = []*metadatav1.ExternalId{{Provider: "anilist", Id: "7"}}
	f.Entries = []*metadatav1.ProviderEntry{rec}
	w := catalog.NewWriter(st, catalog.Options{DisplayLanguage: "en"})
	if _, err := w.Apply(ctx, catalog.Batch{Provider: "base", Upserts: f.Entries}); err != nil {
		t.Fatal(err)
	}
	l.down["base"] = true
	m, _ = l.meta(st)
	if err := lookup(ctx, m, "anilist", "7"); err != nil {
		t.Fatalf("known ID: %v", err)
	}
}
