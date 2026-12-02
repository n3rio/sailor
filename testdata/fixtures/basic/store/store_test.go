package store_test

import (
	"testing"

	"example.com/basic/store"
)

// CASE: external test package (package store_test); indexed as its own
// package only when include_tests is on.
func TestNewPG(t *testing.T) {
	if store.NewPG("dsn").Describe() == "" {
		t.Fatal("empty description")
	}
}
