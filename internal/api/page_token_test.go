// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"encoding/base64"
	"math"
	"strconv"
	"testing"
)

func TestPageTokenOffsetFits32Bits(t *testing.T) {
	token := func(n int64) string {
		return base64.RawURLEncoding.EncodeToString([]byte("o:" + strconv.FormatInt(n, 10)))
	}
	if off, err := decodeOffset(token(math.MaxInt32)); err != nil || off != math.MaxInt32 {
		t.Errorf("largest offset: %d, %v", off, err)
	}
	for _, n := range []int64{math.MaxInt32 + 1, -1} {
		if off, err := decodeOffset(token(n)); err == nil {
			t.Errorf("offset %d taken as %d", n, off)
		}
	}
}
