// SPDX-License-Identifier: GPL-3.0-or-later

package api_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
)

// The list, its counts and the stored filter leave out a pair with either
// entry above the limit; a request's own filter wins over the stored one.
func TestDuplicatesRatingFilter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := setup(t, "config-key")
	id := addDuplicate(t, f)
	c := f.as(testAdminToken).duplicates
	rate := func(side, rating string) {
		t.Helper()
		if _, err := f.st.Pool.Exec(ctx, `UPDATE entries SET content_rating = $1 WHERE id = (SELECT `+side+` FROM duplicate_candidates WHERE id = $2)`, rating, id); err != nil {
			t.Fatal(err)
		}
	}
	counts := func(filter *metav1.DuplicateRatingFilter) (shown, filtered int64) {
		t.Helper()
		res, err := c.ListDuplicates(ctx, connect.NewRequest(&metav1.ListDuplicatesRequest{RatingFilter: filter}))
		if err != nil {
			t.Fatal(err)
		}
		if int64(len(res.Msg.GetPairs())) != res.Msg.GetTotalSize() {
			t.Fatalf("%d pairs, total %d", len(res.Msg.GetPairs()), res.Msg.GetTotalSize())
		}
		return res.Msg.GetTotalSize(), res.Msg.GetFilteredSize()
	}
	erotic := &metav1.DuplicateRatingFilter{MaxContentRating: metadatav1.ContentRating_CONTENT_RATING_EROTIC}
	set, err := c.SetDuplicateRatingFilter(ctx, connect.NewRequest(&metav1.SetDuplicateRatingFilterRequest{Filter: erotic}))
	if err != nil || set.Msg.GetFilter().GetMaxContentRating() != erotic.MaxContentRating {
		t.Fatalf("set: %v %v", set, err)
	}
	for _, side := range []string{"entry_a", "entry_b"} {
		rate("entry_a", "safe")
		rate("entry_b", "safe")
		if shown, filtered := counts(nil); shown != 1 || filtered != 0 {
			t.Fatalf("within the limit: %d %d", shown, filtered)
		}
		rate(side, "pornographic")
		if shown, filtered := counts(nil); shown != 0 || filtered != 1 {
			t.Fatalf("%s above the limit: %d %d", side, shown, filtered)
		}
		if shown, _ := counts(&metav1.DuplicateRatingFilter{}); shown != 1 {
			t.Fatal("a request's empty filter leaves nothing out")
		}
	}
	rate("entry_b", "unknown")
	rate("entry_a", "safe")
	if shown, _ := counts(nil); shown != 1 {
		t.Fatal("unrated entries are shown by default")
	}
	if shown, _ := counts(&metav1.DuplicateRatingFilter{HideUnrated: true}); shown != 0 {
		t.Fatal("unrated hidden")
	}
	got, err := c.GetDuplicateRatingFilter(ctx, connect.NewRequest(&metav1.GetDuplicateRatingFilterRequest{}))
	if err != nil || got.Msg.GetFilter().GetMaxContentRating() != erotic.MaxContentRating || got.Msg.GetFilter().GetHideUnrated() {
		t.Fatalf("get: %v %v", got, err)
	}
	bad := &metav1.DuplicateRatingFilter{MaxContentRating: metadatav1.ContentRating_CONTENT_RATING_UNKNOWN}
	if _, err := c.SetDuplicateRatingFilter(ctx, connect.NewRequest(&metav1.SetDuplicateRatingFilterRequest{Filter: bad})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("unknown as a limit: %v", err)
	}
	// Admin scope only.
	created, err := f.as(testAdminToken).clients.CreateClient(ctx, connect.NewRequest(&metav1.CreateClientRequest{Name: "reader", Scopes: []string{"catalog:read"}}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.as(created.Msg.GetApiKey()).duplicates.SetDuplicateRatingFilter(ctx, connect.NewRequest(&metav1.SetDuplicateRatingFilterRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("reader: %v", err)
	}
}
