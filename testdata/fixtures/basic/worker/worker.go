// Package worker contains the store deletion sweep.
package worker

import (
	"log"

	"example.com/basic/errs"
	"example.com/basic/generic"
	"example.com/basic/store"
)

// Handler sweeps stores scheduled for deletion.
type Handler struct {
	Repo store.Repository
}

// HandleStoreDelete finds stores whose deletion is due and deletes them.
// CASE: calls through an interface (Repo.ListDeletionEligible, Repo.HardDelete);
// calls exactly one Error method (on *errs.PermanentError via the error
// interface, which static resolution reports as error.Error); never called
// directly, only registered as a function value in cmd/app.
func (h *Handler) HandleStoreDelete() error {
	ids, err := h.Repo.ListDeletionEligible(store.MaxBatch)
	if err != nil {
		return err
	}
	upper := generic.Map(ids, func(s string) string { return s })
	for _, id := range upper {
		if err := h.Repo.HardDelete(id); err != nil {
			perm := errs.Permanent(err.Error())
			log.Printf("delete store %s failed: %v", id, perm)
		}
	}
	h.purge(len(ids))
	return nil
}

// purge is an unexported helper called directly.
func (h *Handler) purge(n int) {
	var s generic.Stack[int]
	s.Push(n)
	s.Pop()
}
