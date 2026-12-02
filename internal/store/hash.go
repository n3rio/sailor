package store

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"strconv"
)

// unitHash fingerprints everything Apply stores for u except IndexedAt.
// Two units with the same hash produce identical rows, so a unit whose
// hash matches the stored one can be skipped. Every string is length
// prefixed so field boundaries cannot be forged by content.
func unitHash(u Unit) string {
	h := sha256.New()
	w := hashWriter{h: h}
	w.str("v1")
	w.bool(u.Detached)
	w.str(u.Meta.Owner)
	w.str(u.Meta.Dir)
	w.list(u.Meta.Files)
	w.list(u.Meta.Imports)
	w.str(u.Meta.APIHash)
	w.str(u.Graph.Owner)
	w.int(len(u.Graph.Nodes))
	for _, n := range u.Graph.Nodes {
		w.str(n.ID)
		w.str(string(n.Kind))
		w.str(n.Name)
		w.str(n.Package)
		w.str(n.File)
		w.int(n.Line)
		w.int(n.EndLine)
		w.str(n.Signature)
		w.str(n.Doc)
		w.bool(n.Exported)
		w.str(n.BodyHash)
		w.list(n.Literals)
		w.list(n.MethodSet)
		w.str(n.Owner)
	}
	w.int(len(u.Graph.Edges))
	for _, e := range u.Graph.Edges {
		w.str(e.Src)
		w.str(e.Dst)
		w.str(string(e.Kind))
		w.str(e.File)
		w.int(e.Line)
		w.str(e.Owner)
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

type hashWriter struct {
	h   hash.Hash
	buf [binary.MaxVarintLen64]byte
}

func (w *hashWriter) int(n int) {
	k := binary.PutVarint(w.buf[:], int64(n))
	w.h.Write(w.buf[:k])
}

func (w *hashWriter) str(s string) {
	w.int(len(s))
	w.h.Write([]byte(s))
}

func (w *hashWriter) bool(b bool) { w.str(strconv.FormatBool(b)) }

func (w *hashWriter) list(l []string) {
	w.int(len(l))
	for _, s := range l {
		w.str(s)
	}
}
