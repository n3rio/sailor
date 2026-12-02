package worker

import (
	"testing"

	"example.com/basic/store"
)

// CASE: test file; indexed only when include_tests is on.
func TestHandleStoreDelete(t *testing.T) {
	h := &Handler{Repo: store.MemRepo{IDs: []string{"a"}}}
	if err := h.HandleStoreDelete(); err != nil {
		t.Fatal(err)
	}
}
