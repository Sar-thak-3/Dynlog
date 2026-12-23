//go:build !goexperiment.synchashtriemap

package runtime

// Before Go 1.24 (or with GOEXPERIMENT=nosynchashtriemap), sync.Map.Range may
// take the map's lock and promote its dirty map, after which the
// application's next Store copies every entry. DynLog does not read it.
const syncMapRangeSafe = false
