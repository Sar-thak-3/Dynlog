//go:build goexperiment.synchashtriemap

package runtime

// Since Go 1.24, sync.Map is a concurrent hash-trie: Range takes no lock and
// changes nothing, so DynLog may read it while the application writes.
const syncMapRangeSafe = true
