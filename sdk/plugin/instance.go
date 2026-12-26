// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
)

// ExpectInstanceHeader is the request header (gRPC metadata) in which a host
// names the instance_id it got from Health and set up. A plugin refuses the
// call unless that is the ID it gave last; see the protocol documentation.
// Health and GetInfo are never checked.
const ExpectInstanceHeader = "panelarr-expect-instance"

// The ErrorInfo of a call refused because of [ExpectInstanceHeader].
const (
	ReasonInstanceChanged = "INSTANCE_CHANGED"
	ErrorDomain           = "panelarr.plugin"
)

// InstanceID identifies this run of the process: random, set at start. The
// SDK puts it in Health answers that don't carry their own, so hosts notice a
// restart and set the plugin up again.
var InstanceID = func() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b) // never fails
	return hex.EncodeToString(b)
}()

// ErrInstanceChanged says the caller named an instance this plugin isn't. The
// SDK returns it by itself, before the plugin's code runs, but learns of a new
// ID only from Health. A plugin that forwards to a backend and notices during
// a call that the backend restarted returns it itself, if the call has done
// nothing.
func ErrInstanceChanged() *Error {
	e := Errorf(CodeFailedPrecondition, "the plugin was restarted: set it up again")
	e.Reason = ReasonInstanceChanged
	return e
}

// IsInstanceChanged reports whether err is that refusal. The refused call did
// nothing, so it can be repeated once the plugin is set up again.
func IsInstanceChanged(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == CodeFailedPrecondition && e.Reason == ReasonInstanceChanged
}
