// SPDX-License-Identifier: GPL-3.0-or-later

package host

import "time"

// SetPushTimeout shortens the bound on a profile handover. Call it before
// connecting.
func (h *Host) SetPushTimeout(d time.Duration) { h.pushTimeout = d }
