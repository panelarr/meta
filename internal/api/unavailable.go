// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"errors"

	"connectrpc.com/connect"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/panelarr/meta/internal/host"
	"github.com/panelarr/meta/sdk/plugin"
)

// ReasonProviderUnavailable is the ErrorInfo reason of calls that fail
// because a provider's plugin can't be reached; metadata["provider"] names
// the provider.
const ReasonProviderUnavailable = "PROVIDER_UNAVAILABLE"

// providerUnavailable turns a "plugin can't be reached" error into
// Unavailable with an ErrorInfo naming the provider, so clients can tell a
// provider that is down from meta itself being unreachable. Other errors
// come back unchanged.
func providerUnavailable(err error) error {
	var ue *host.UnavailableError
	if !errors.As(err, &ue) {
		return err
	}
	return unavailable(ue.Provider, err)
}

// lookupFailed is providerUnavailable for a lookup the plugin didn't answer,
// whatever kept it from answering: it stopped, timed out, was rate limited or
// failed. A retry delay the plugin gave is passed on.
func lookupFailed(provider string, err error) error {
	cerr := unavailable(provider, err)
	var pe *plugin.Error
	if errors.As(err, &pe) && pe.RetryAfter > 0 {
		if d, derr := connect.NewErrorDetail(&errdetails.RetryInfo{RetryDelay: durationpb.New(pe.RetryAfter)}); derr == nil {
			cerr.AddDetail(d)
		}
	}
	return cerr
}

func unavailable(provider string, err error) *connect.Error {
	cerr := connect.NewError(connect.CodeUnavailable, err)
	info := &errdetails.ErrorInfo{Reason: ReasonProviderUnavailable, Domain: "panelarr.meta", Metadata: map[string]string{"provider": provider}}
	if d, derr := connect.NewErrorDetail(info); derr == nil {
		cerr.AddDetail(d)
	}
	return cerr
}
