// Package broken does not compile. The indexer must still produce a
// partial graph and report the type errors.
package broken

// Good is fine and must still be indexed.
func Good() int { return helper() }

func helper() int { return 1 }

// Bad references an undefined identifier.
// CASE: type error; Bad itself must still appear as a symbol.
func Bad() int { return undefinedThing() + Good() }
