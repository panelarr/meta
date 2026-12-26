// SPDX-License-Identifier: GPL-3.0-or-later

package ingest_test

import (
	"context"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
	"github.com/panelarr/meta/internal/catalog"
	"github.com/panelarr/meta/internal/config"
	"github.com/panelarr/meta/internal/host"
	"github.com/panelarr/meta/internal/ingest"
	"github.com/panelarr/meta/internal/store/db"
	"github.com/panelarr/meta/internal/store/storetest"
	"github.com/panelarr/meta/sdk/plugin"
	"github.com/panelarr/meta/sdk/plugintest"
)

// unfinished is a remote plugin that can be told to refuse profiles and to
// hold back the end of a sync.
type unfinished struct {
	*plugintest.Fake
	refuse, hold atomic.Bool
	release      chan struct{}
}

func (p *unfinished) SetNetworkProfile(ctx context.Context, req *metadatav1.SetNetworkProfileRequest) (*metadatav1.SetNetworkProfileResponse, error) {
	if p.refuse.Load() {
		return nil, plugin.ErrInvalidArgument("unsupported proxy")
	}
	return p.Fake.SetNetworkProfile(ctx, req)
}

func (p *unfinished) Sync(ctx context.Context, req *metadatav1.SyncRequest, send plugin.SendFunc) error {
	return p.Fake.Sync(ctx, req, func(ev *metadatav1.SyncResponse) error {
		if ev.GetFinished() != nil && p.hold.Load() {
			select {
			case <-p.release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return send(ev)
	})
}

// TestSyncEndedByAFailedHandover: a sync whose plugin doesn't take a change
// fails, and leaves the catalogue as other failed syncs do.
func TestSyncEndedByAFailedHandover(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := storetest.New(t)
	fake := &plugintest.Fake{Provider: "fake", SnapshotID: "snap-1", UsesNetworkProfiles: true}
	fake.Entries = []*metadatav1.ProviderEntry{fake.Entry("1", "First Light"), fake.Entry("2", "Second Wind")}
	p := &unfinished{Fake: fake, release: make(chan struct{})}

	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := plugin.NewHTTPServer(p, "")
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	cfg := config.Default()
	cfg.Providers = []config.Provider{{ID: "fake", Remote: &config.Remote{URL: "http://" + l.Addr().String()}}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := host.New(cfg, st, log, nil)
	h.SetProfileSource(func(context.Context, string) (*metadatav1.NetworkProfile, error) {
		return &metadatav1.NetworkProfile{Name: "vpn"}, nil
	})
	t.Cleanup(h.Close)
	w := catalog.NewWriter(st, catalog.Options{Priority: catalog.Priority{Fallback: cfg.ProviderOrder()}, DisplayLanguage: "en"})
	r := ingest.NewRunner(st, h, w, log, 3)

	if _, err := r.Run(ctx, "fake", "dump", ingest.TriggerManual, false); err != nil {
		t.Fatal(err)
	}
	// The next snapshot lacks a record, which a finished sync marks removed.
	fake.Lock()
	fake.SnapshotID, fake.Entries = "snap-2", fake.Entries[:1]
	fake.Unlock()
	p.hold.Store(true)

	var run db.SyncRun
	var runErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		run, runErr = r.Run(ctx, "fake", "dump", ingest.TriggerManual, false)
	}()
	cursor := func() string {
		cur, err := st.GetSyncCursor(ctx, db.GetSyncCursorParams{Provider: "fake", Kind: "dump"})
		if err != nil {
			t.Fatal(err)
		}
		return cur.Cursor
	}
	for deadline := time.Now().Add(10 * time.Second); cursor() != "snap-2#end"; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the sync didn't reach its checkpoint: %q", cursor())
		}
	}

	p.refuse.Store(true)
	h.PushProfiles(ctx)
	// A sync that wasn't ended would now finish.
	close(p.release)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the sync didn't end")
	}

	if runErr == nil || run.Status != "failed" || !strings.Contains(run.Error, "unsupported proxy") {
		t.Fatalf("run: %s %q %v", run.Status, run.Error, runErr)
	}
	var removed int
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM entries WHERE state = 'removed'`).Scan(&removed); err != nil {
		t.Fatal(err)
	}
	if run.MarkedRemoved != 0 || removed != 0 {
		t.Fatalf("marked %d removed, %d entries removed", run.MarkedRemoved, removed)
	}
	if got := cursor(); got != "snap-2#end" {
		t.Fatalf("cursor %q, want the last checkpoint", got)
	}
}
