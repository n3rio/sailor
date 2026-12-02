package query

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/n3rio/sailor/internal/store"
)

// TestEvalRealRepo checks search against answers verified by hand in the
// shopify-bridge-api source (rg + reading the code), so ranking changes
// can be judged on real queries. Skipped unless SAILOR_EVAL_DB points at
// a database holding that module (ranks computed):
//
//	SAILOR_EVAL_DB=/path/sailor.db go test -run TestEvalRealRepo -v ./internal/query/
func TestEvalRealRepo(t *testing.T) {
	db := os.Getenv("SAILOR_EVAL_DB")
	if db == "" {
		t.Skip("SAILOR_EVAL_DB not set")
	}
	ctx := context.Background()
	st, err := store.OpenReadOnly(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	roots, err := st.Roots(ctx)
	if err != nil || len(roots) == 0 {
		t.Fatalf("roots: %v %v", roots, err)
	}
	const mod = "github.com/follett/shopify-bridge-api"
	var root string
	for _, r := range roots {
		if r.Module == mod {
			root = r.Path
		}
	}
	if root == "" {
		t.Skipf("no root with module %s", mod)
	}
	e := New(st, root)

	const topN = 5
	cases := []struct {
		query string
		want  []string // any of these in the top topN passes
		// known marks expected misses (e.g. vocabulary mismatch):
		// reported, not failed.
		known string
	}{
		{"store delete", []string{"internal/workers#StoreDeleteHandler.HandleStoreDelete"}, ""},
		{"verify webhook hmac", []string{"internal/oauth#VerifyWebhookHMAC"}, ""},
		{"shopify throttle wait", []string{"internal/shopify#GraphQLClient.waitForCapacity", "internal/shopify#GraphQLClient.throttleWaitSeconds"}, ""},
		{"retry throttled outbox entries", []string{"internal/repository#outboxRepository.RetryThrottledEntries",
			"internal/repository#OutboxRepository.RetryThrottledEntries", "internal/workers#ThrottledOutboxRetryHandler.HandleRetryThrottled"}, ""},
		{"exponential backoff", []string{"pkg/retry#calculateExponentialBackoff"}, ""},
		{"webhook dedup", []string{"internal/webhooks#WebhookDedup"}, ""},
		{"encrypt with current key", []string{"pkg/crypto#KeyManager.EncryptWithCurrentKey"}, ""},
		{"ftp session pool", []string{"pkg/ftp#SessionPool", "pkg/ftp#NewSessionPool"}, ""},
		{"parse excel", []string{"pkg/parser#ExcelParser.Parse", "pkg/parser#NewExcelParser", "pkg/parser#ExcelParser"}, ""},
		{"clerk session auth", []string{"internal/middleware#ClerkSessionAuth"}, ""},
		{"normalize handle", []string{"pkg/handle#Normalize"}, ""},
		{"exchange legacy token", []string{"internal/shopifytoken#OAuthClient.Exchange"}, ""},
		{"schedule store deletion", []string{"internal/repository#storeRepository.ScheduleDeletion",
			"internal/repository#StoreRepository.ScheduleDeletion"}, ""},
		{"shopify rate limit", []string{"internal/shopify#GraphQLClient.waitForCapacity", "internal/shopify#GraphQLClient.throttleWaitSeconds",
			"internal/shopify#GraphQLClient.updateThrottleStatus", "internal/shopify#Client.logRateLimitStatus"},
			"vocabulary: the code says throttle, not rate limit"},
	}
	pass := 0
	for _, c := range cases {
		start := time.Now()
		rs, err := e.Search(ctx, c.query, SearchOptions{Limit: topN, Neighbors: -1})
		if err != nil {
			t.Fatalf("%q: %v", c.query, err)
		}
		took := time.Since(start)
		pos := -1
		var got []string
		for i, r := range rs {
			id := ShortID(r.Node.ID, mod)
			got = append(got, id)
			if pos < 0 && slices.Contains(c.want, id) {
				pos = i + 1
			}
		}
		switch {
		case pos > 0:
			pass++
			t.Logf("PASS #%d %-32q (%v)", pos, c.query, took.Round(time.Millisecond))
		case c.known != "":
			t.Logf("MISS %-32q known: %s; got %v", c.query, c.known, got)
		default:
			t.Errorf("MISS %-32q want one of %v; got %v", c.query, c.want, got)
		}
	}
	t.Logf("%d/%d in top %d", pass, len(cases), topN)
}
