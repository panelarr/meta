// SPDX-License-Identifier: GPL-3.0-or-later

package host_test

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
	"github.com/panelarr/meta/internal/host"
)

// slow is a plugin that takes a while to take a profile, and notes the one it
// has when a lookup reaches it.
type slow struct {
	*served
	delay atomic.Int64
	mu    sync.Mutex
	has   string
	used  []string
}

func (s *slow) SetNetworkProfile(ctx context.Context, req *metadatav1.SetNetworkProfileRequest) (*metadatav1.SetNetworkProfileResponse, error) {
	select {
	case <-time.After(time.Duration(s.delay.Load())):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	res, err := s.served.SetNetworkProfile(ctx, req)
	if err == nil {
		s.mu.Lock()
		s.has = req.GetProfile().GetName()
		s.mu.Unlock()
	}
	return res, err
}

func (s *slow) Get(ctx context.Context, req *metadatav1.GetRequest) (*metadatav1.GetResponse, error) {
	s.mu.Lock()
	s.used = append(s.used, s.has)
	s.mu.Unlock()
	return s.served.Get(ctx, req)
}

// changing serves a slow plugin whose profile in effect is named by the
// returned source.
func changing(t *testing.T, connect bool) (*slow, *profileSource, *host.Host, *host.Provider) {
	t.Helper()
	s := &slow{served: (&served{}).prepare()}
	src := &profileSource{name: "0"}
	a := newAddress(t)
	a.servePlugin(s)
	h, p := newHost(t, a, connect, io.Discard)
	h.SetProfileSource(src.get)
	if err := p.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s, src, h, p
}

func lookup(p *host.Provider) error {
	_, err := p.Get(context.Background(), &metadatav1.ExternalId{Provider: "p", Id: "1"})
	return err
}

// TestCallAfterAChangeGetsTheNewProfile: a lookup made as soon as a change is
// saved never runs on the profile from before it.
func TestCallAfterAChangeGetsTheNewProfile(t *testing.T) {
	overBoth(t, func(t *testing.T, connect bool) {
		s, src, h, p := changing(t, connect)
		s.delay.Store(int64(10 * time.Millisecond))
		var want []string
		for i := 1; i <= 25; i++ {
			name := strconv.Itoa(i)
			src.set(name)
			h.ProfilesChanged(context.Background())
			if err := lookup(p); err != nil {
				t.Fatal(err)
			}
			want = append(want, name)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if got := strings.Join(s.used, " "); got != strings.Join(want, " ") {
			t.Errorf("lookups ran on profiles %s, want %s", got, strings.Join(want, " "))
		}
	})
}

// TestCallAfterARefusedChange: the lookup fails with the plugin's reason and
// doesn't reach it.
func TestCallAfterARefusedChange(t *testing.T) {
	s, _, h, p := changing(t, false)
	s.delay.Store(int64(10 * time.Millisecond))
	s.refuse.Store(true)
	h.ProfilesChanged(context.Background())
	err := lookup(p)
	if !errors.Is(err, host.ErrNotConnected) || !strings.Contains(err.Error(), "unsupported proxy") {
		t.Errorf("lookup: %v", err)
	}
	if n := s.gets.Load(); n != 0 {
		t.Errorf("%d lookups reached the plugin", n)
	}
}

// TestCallAfterAChangeDoesNotWaitForever: with a plugin that doesn't answer
// the handover, a lookup ends in time and doesn't reach it.
func TestCallAfterAChangeDoesNotWaitForever(t *testing.T) {
	s, _, h, p := changing(t, false)
	h.SetPushTimeout(200 * time.Millisecond)
	s.delay.Store(int64(time.Hour))
	h.ProfilesChanged(context.Background())
	var err error
	await(t, "the lookup to give up", in(func() { err = lookup(p) }))
	if !errors.Is(err, host.ErrNotConnected) {
		t.Errorf("lookup: %v", err)
	}
	if n := s.gets.Load(); n != 0 {
		t.Errorf("%d lookups reached the plugin", n)
	}
}
