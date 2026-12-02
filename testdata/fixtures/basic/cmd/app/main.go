// Command app wires the fixture together.
package main

import (
	"fmt"

	"example.com/basic/store"
	"example.com/basic/worker"
)

// registry maps task names to handlers.
var registry = map[string]func() error{}

// CASE: compile-time interface assertion; blank var, references are
// attributed to the package node.
var _ store.Repository = (*store.PGRepo)(nil)

// CASE: two init functions in one package must get distinct IDs.
func init() { register("noop", func() error { return nil }) }

func init() { register("noop2", func() error { return nil }) }

// register adds a handler under name.
func register(name string, fn func() error) { registry[name] = fn }

func main() {
	repo := store.NewPG("postgres://localhost/app")
	fmt.Println(repo.Describe()) // CASE: promoted method call via embedding.
	h := &worker.Handler{Repo: repo}
	// CASE: method value. HandleStoreDelete is referenced, not called here.
	register("store:delete", h.HandleStoreDelete)
	for _, fn := range registry {
		_ = fn()
	}
}
