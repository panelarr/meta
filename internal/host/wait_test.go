// SPDX-License-Identifier: GPL-3.0-or-later

package host_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
	"github.com/panelarr/meta/internal/config"
	"github.com/panelarr/meta/internal/host"
	"github.com/panelarr/meta/sdk/client"
	"github.com/panelarr/meta/sdk/plugintest"
)

// mute is a plugin that takes two lookups at once and, while hung, answers
// nothing that is asked to set it up.
type mute struct {
	*plugintest.Fake
	hung atomic.Bool
	gets atomic.Int64
}

func (h *mute) wait(ctx context.Context) error {
	if !h.hung.Load() {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

func (h *mute) GetInfo(ctx context.Context, req *metadatav1.GetInfoRequest) (*metadatav1.GetInfoResponse, error) {
	if err := h.wait(ctx); err != nil {
		return nil, err
	}
	res, err := h.Fake.GetInfo(ctx, req)
	for _, in := range res.GetInfo().GetIngestions() {
		in.Limits = &metadatav1.Limits{MaxConcurrency: 2}
	}
	return res, err
}

func (h *mute) SetNetworkProfile(ctx context.Context, req *metadatav1.SetNetworkProfileRequest) (*metadatav1.SetNetworkProfileResponse, error) {
	if err := h.wait(ctx); err != nil {
		return nil, err
	}
	return h.Fake.SetNetworkProfile(ctx, req)
}

func (h *mute) Get(ctx context.Context, req *metadatav1.GetRequest) (*metadatav1.GetResponse, error) {
	h.gets.Add(1)
	return h.Fake.Get(ctx, req)
}

// TestLookupsAfterSeveralChangesGiveUpInTime: with a plugin that stops
// answering, every lookup ends within the time a handover may take, however
// many changes were saved and whether it waits for a free slot first or not.
// The time is real, not synctest's: a goroutine waiting for a mutex keeps the
// fake clock from moving.
func TestLookupsAfterSeveralChangesGiveUpInTime(t *testing.T) {
	const limit = 1500 * time.Millisecond
	// Room for a busy machine, far from the second wait a lookup must
	// not make.
	const slack = limit / 2
	s := &mute{Fake: &plugintest.Fake{Provider: "p", UsesNetworkProfiles: true}}
	cfg := config.Default()
	cfg.Providers = []config.Provider{{ID: "p", Remote: &config.Remote{URL: "x"}}}
	h := host.New(cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), func(context.Context, config.Provider, *slog.Logger) (client.Client, error) {
		return client.InProcess(s), nil
	})
	defer h.Close()
	h.SetPushTimeout(limit)
	h.SetProfileSource(func(context.Context, string) (*metadatav1.NetworkProfile, error) {
		return &metadatav1.NetworkProfile{Name: "vpn"}, nil
	})
	p, _ := h.Get("p")
	if err := p.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	lookups := func(n int) {
		for range n {
			wg.Go(func() {
				start := time.Now()
				err := lookup(p)
				if d := time.Since(start); d > limit+slack {
					t.Errorf("a lookup took %s", d)
				}
				if !errors.Is(err, host.ErrNotConnected) {
					t.Errorf("lookup: %v", err)
				}
			})
		}
	}
	s.hung.Store(true)
	for range 3 {
		h.ProfilesChanged(context.Background())
		lookups(3)
		time.Sleep(limit / 30)
	}
	// Just before the first handover gives up.
	time.Sleep(limit * 25 / 30)
	lookups(3)
	// After it: these set the plugin up themselves, one for all.
	time.Sleep(limit * 5 / 30)
	lookups(5)
	await(t, "the lookups to give up", in(wg.Wait))
	if n := s.gets.Load(); n != 0 {
		t.Errorf("%d lookups reached the plugin", n)
	}

	// A plugin that answers again works on the next call.
	s.hung.Store(false)
	// The fake has no record, which only a lookup that reaches it can say.
	if err := lookup(p); errors.Is(err, host.ErrNotConnected) || s.gets.Load() != 1 {
		t.Errorf("lookup after the plugin is back: %v", err)
	}
}

// paced is a plugin that takes a lookup every while and can refuse a profile.
type paced struct {
	*plugintest.Fake
	refuse atomic.Bool
	gets   atomic.Int64
}

func (s *paced) GetInfo(ctx context.Context, req *metadatav1.GetInfoRequest) (*metadatav1.GetInfoResponse, error) {
	res, err := s.Fake.GetInfo(ctx, req)
	for _, in := range res.GetInfo().GetIngestions() {
		in.Limits = &metadatav1.Limits{RateLimits: []*metadatav1.RateLimit{{
			Operation: "get", Requests: 1, Per: durationpb.New(200 * time.Millisecond),
		}}}
	}
	return res, err
}

func (s *paced) SetNetworkProfile(ctx context.Context, req *metadatav1.SetNetworkProfileRequest) (*metadatav1.SetNetworkProfileResponse, error) {
	if s.refuse.Load() {
		return nil, errors.New("refused")
	}
	return s.Fake.SetNetworkProfile(ctx, req)
}

func (s *paced) Get(ctx context.Context, req *metadatav1.GetRequest) (*metadatav1.GetResponse, error) {
	s.gets.Add(1)
	return s.Fake.Get(ctx, req)
}

// TestLookupsHeldByTheRateLimitOutliveAFailure: a handover that fails while
// lookups wait for the rate limit isn't their answer once their turn comes.
func TestLookupsHeldByTheRateLimitOutliveAFailure(t *testing.T) {
	s := &paced{Fake: &plugintest.Fake{Provider: "p", UsesNetworkProfiles: true}}
	cfg := config.Default()
	cfg.Providers = []config.Provider{{ID: "p", Remote: &config.Remote{URL: "x"}}}
	h := host.New(cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), func(context.Context, config.Provider, *slog.Logger) (client.Client, error) {
		return client.InProcess(s), nil
	})
	defer h.Close()
	h.SetProfileSource(func(context.Context, string) (*metadatav1.NetworkProfile, error) {
		return &metadatav1.NetworkProfile{Name: "vpn"}, nil
	})
	p, _ := h.Get("p")
	if err := p.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}

	const n = 4
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			// The fake has no record, which only a lookup that reaches it
			// can say.
			if err := lookup(p); errors.Is(err, host.ErrNotConnected) {
				t.Errorf("lookup: %v", err)
			}
		})
	}
	// The first has gone, the others wait for their turns.
	time.Sleep(50 * time.Millisecond)
	s.refuse.Store(true)
	h.PushProfiles(context.Background())
	s.refuse.Store(false)
	await(t, "the lookups", in(wg.Wait))
	if got := s.gets.Load(); got != n {
		t.Errorf("%d lookups reached the plugin, want %d", got, n)
	}
}
