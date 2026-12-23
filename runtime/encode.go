package runtime

import (
	"context"
	"math"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
	"unsafe"
)

// readMode says how far the encoder may trust the memory it is reading.
//
// Reading memory that another goroutine writes at the same moment is a data
// race. For most values that yields a stale or mixed value, but for a Go map
// it is fatal: the runtime stops the whole process ("concurrent map iteration
// and map write"), and recover cannot catch it. DynLog cannot know which
// values other goroutines share, so by default it never looks inside a map:
// it records only the map's length, which is safe to read. The modes below
// are the cases where looking inside is safe.
type readMode uint8

const (
	// modeOwnedTop: the compiler proved this variable's map was created in
	// the current call and never handed to anything else (generated code
	// calls AddOwned). Only the top-level map; maps inside it may be shared.
	modeOwnedTop readMode = 1 << iota
	// modeGuarded: DynLog holds the lock of the struct these values belong
	// to, so maps here are safe to read. Cleared when following a pointer,
	// because the pointed-to value may be guarded by a different lock.
	modeGuarded
	// modeLockHeld: DynLog holds an application lock somewhere above. While
	// it does, it calls no application code (Error()), which might take the
	// same lock and deadlock.
	modeLockHeld
	// modeBusy: these values belong to a struct whose lock someone else holds
	// right now, so they may be mid-write. Only single-word values are read;
	// strings, slices and maps become their length, pointers are not followed.
	modeBusy
	// modeTrusted: the operator selected this variable with a trailing "!"
	// ("I know it is not shared"). Every map is read, no lock is taken.
	modeTrusted
)

// encodeValue appends value as JSON in one pass, with no intermediate maps
// and no second marshalling step. Output stays valid JSON whatever happens:
// limits and panics produce a quoted placeholder.
//
// Only exported struct fields are encoded. Unexported fields are skipped,
// which keeps service internals (database handles, config, locks) out of the
// event and keeps the walk short.
func encodeValue(buf []byte, value any, limit int, nodes *int, mode readMode) (out []byte) {
	start := len(buf)
	defer func() {
		if recover() != nil {
			out = append(buf[:start], `"<capture-error>"`...)
		}
	}()

	// Common types skip reflection entirely.
	switch v := value.(type) {
	case nil:
		return append(buf, "null"...)
	case string:
		return appendString(buf, v)
	case bool:
		return strconv.AppendBool(buf, v)
	case int:
		return strconv.AppendInt(buf, int64(v), 10)
	case int64:
		return strconv.AppendInt(buf, v, 10)
	case int32:
		return strconv.AppendInt(buf, int64(v), 10)
	case uint64:
		return strconv.AppendUint(buf, v, 10)
	case uint:
		return strconv.AppendUint(buf, uint64(v), 10)
	case float64:
		return appendFloat(buf, v)
	case time.Time:
		return appendTime(buf, v)
	case time.Duration:
		return appendQuoted(buf, v.String())
	case []byte:
		return appendString(buf, string(v))
	case context.Context:
		return append(buf, `"<context>"`...)
	case error:
		return appendQuoted(buf, safeError(v))
	}
	e := encoder{buf: buf, limit: limit, nodes: nodes}
	e.value(reflect.ValueOf(value), 0, mode)
	return e.buf
}

type encoder struct {
	buf       []byte
	limit     int
	nodes     *int
	ancestors [maxDepth + 2]uintptr // pointers on the current path, for cycle detection
	depth     int
}

func (e *encoder) value(v reflect.Value, depth int, mode readMode) {
	if !v.IsValid() {
		e.buf = append(e.buf, "null"...)
		return
	}
	if *e.nodes <= 0 {
		e.buf = append(e.buf, `"<max-items>"`...)
		return
	}
	*e.nodes--
	if len(e.buf) > e.limit {
		e.buf = append(e.buf, `"<max-bytes>"`...)
		return
	}
	if depth > maxDepth {
		e.buf = append(e.buf, `"<max-depth>"`...)
		return
	}

	info := typeInfoFor(v.Type())
	if info.special == specialSyncMap {
		e.syncMap(v, depth, mode)
		return
	}
	if info.special != specialNone && v.CanInterface() {
		switch info.special {
		case specialTime:
			e.buf = appendTime(e.buf, v.Interface().(time.Time))
			return
		case specialDuration:
			e.buf = appendQuoted(e.buf, time.Duration(v.Int()).String())
			return
		case specialContext:
			e.buf = append(e.buf, `"<context>"`...)
			return
		case specialError:
			if (v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface) && v.IsNil() {
				e.buf = append(e.buf, "null"...)
				return
			}
			if mode&(modeLockHeld|modeBusy) != 0 {
				// Error() is application code. It could take the lock DynLog
				// holds, or the lock this goroutine already holds: a deadlock.
				e.buf = appendQuoted(e.buf, "<"+info.name+">")
				return
			}
			e.buf = appendQuoted(e.buf, safeError(v.Interface().(error)))
			return
		case specialOpaque:
			e.buf = appendQuoted(e.buf, "<"+info.name+">")
			return
		}
	}

	if mode&modeBusy != 0 {
		// Someone holds this struct's lock and may be writing these fields.
		// Values that span several machine words can be read half-updated,
		// so record only what a single-word read gives.
		switch v.Kind() {
		case reflect.Map:
			if v.IsNil() {
				e.buf = append(e.buf, "null"...)
			} else {
				e.lockedLen(`{"$map":`, v.Len())
			}
			return
		case reflect.String, reflect.Slice:
			e.lockedLen(`{"$len":`, v.Len())
			return
		case reflect.Interface, reflect.Pointer:
			if v.IsNil() {
				e.buf = append(e.buf, "null"...)
			} else {
				e.buf = append(e.buf, `"<locked>"`...)
			}
			return
		}
	}

	child := mode &^ modeOwnedTop // "owned" covers only the variable's own top-level map
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			e.buf = append(e.buf, "null"...)
			return
		}
		e.value(v.Elem(), depth+1, child)
	case reflect.Pointer:
		if v.IsNil() {
			e.buf = append(e.buf, "null"...)
			return
		}
		ptr := v.Pointer()
		for i := 0; i < e.depth; i++ {
			if e.ancestors[i] == ptr {
				e.buf = append(e.buf, `"<cycle>"`...)
				return
			}
		}
		if e.depth < len(e.ancestors) {
			e.ancestors[e.depth] = ptr
			e.depth++
			defer func() { e.depth-- }()
		}
		// The pointed-to value may be guarded by a different lock (or none),
		// so a lock taken above no longer makes its maps safe to read.
		e.value(v.Elem(), depth+1, child&^modeGuarded)
	case reflect.Struct:
		if len(info.fields) == 0 {
			e.buf = appendQuoted(e.buf, "<"+info.name+">")
			return
		}
		if info.lockField > 0 && mode&modeTrusted == 0 && v.CanAddr() {
			// By Go convention a struct with a mutex is shared, and the mutex
			// guards its other fields. Take it without waiting: if it is free,
			// the fields (maps included) cannot change while they are read.
			// If it is busy (another goroutine, or this one, holds it), read
			// only what is safe. Never wait: waiting could deadlock a probe
			// that sits inside the locked section.
			if unlock := tryLock(v.Field(info.lockField-1), info.lockRW); unlock != nil {
				defer unlock()
				child |= modeGuarded | modeLockHeld
			} else {
				child |= modeBusy
			}
		}
		e.buf = append(e.buf, '{')
		for i, field := range info.fields {
			if i == maxCollection {
				e.buf = append(e.buf, `,"...":"<truncated>"`...)
				break
			}
			if i > 0 {
				e.buf = append(e.buf, ',')
			}
			e.buf = append(e.buf, field.key...)
			e.value(v.Field(field.index), depth+1, child)
		}
		e.buf = append(e.buf, '}')
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && v.IsNil() {
			e.buf = append(e.buf, "null"...)
			return
		}
		if v.Type().Elem().Kind() == reflect.Uint8 && v.Kind() == reflect.Slice {
			e.buf = appendString(e.buf, string(v.Bytes()))
			return
		}
		e.buf = append(e.buf, '[')
		n := v.Len()
		for i := 0; i < n; i++ {
			if i == maxCollection {
				e.buf = append(e.buf, `,"<truncated>"`...)
				break
			}
			if i > 0 {
				e.buf = append(e.buf, ',')
			}
			e.value(v.Index(i), depth+1, child)
		}
		e.buf = append(e.buf, ']')
	case reflect.Map:
		if v.IsNil() {
			e.buf = append(e.buf, "null"...)
			return
		}
		if mode&(modeOwnedTop|modeGuarded|modeTrusted) == 0 {
			// Not known to be safe: another goroutine may be writing this map,
			// and reading its contents then would crash the process. Its
			// length is a single read that cannot crash.
			e.buf = append(e.buf, `{"$map":`...)
			e.buf = strconv.AppendInt(e.buf, int64(v.Len()), 10)
			e.buf = append(e.buf, '}')
			return
		}
		e.buf = append(e.buf, '{')
		iter := v.MapRange()
		for i := 0; iter.Next(); i++ {
			if i == maxCollection {
				e.buf = append(e.buf, `,"...":"<truncated>"`...)
				break
			}
			if i > 0 {
				e.buf = append(e.buf, ',')
			}
			e.mapKey(iter.Key())
			e.buf = append(e.buf, ':')
			e.value(iter.Value(), depth+1, child)
		}
		e.buf = append(e.buf, '}')
	case reflect.String:
		e.buf = appendString(e.buf, v.String())
	case reflect.Bool:
		e.buf = strconv.AppendBool(e.buf, v.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		e.buf = strconv.AppendInt(e.buf, v.Int(), 10)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		e.buf = strconv.AppendUint(e.buf, v.Uint(), 10)
	case reflect.Float32, reflect.Float64:
		e.buf = appendFloat(e.buf, v.Float())
	case reflect.Complex64, reflect.Complex128:
		e.buf = appendQuoted(e.buf, strconv.FormatComplex(v.Complex(), 'g', -1, 128))
	case reflect.Func:
		e.placeholder(v, "<func>")
	case reflect.Chan:
		e.placeholder(v, "<chan>")
	case reflect.UnsafePointer:
		e.buf = appendQuoted(e.buf, "0x"+strconv.FormatUint(uint64(v.Pointer()), 16))
	default:
		e.buf = appendQuoted(e.buf, "<"+v.Type().String()+">")
	}
}

func (e *encoder) placeholder(v reflect.Value, text string) {
	if v.IsNil() {
		e.buf = append(e.buf, "null"...)
		return
	}
	e.buf = append(e.buf, '"')
	e.buf = append(e.buf, text...)
	e.buf = append(e.buf, '"')
}

// lockedLen writes {"<prefix>N,"locked":true} for a value read while its
// struct's lock was busy.
func (e *encoder) lockedLen(prefix string, n int) {
	e.buf = append(e.buf, prefix...)
	e.buf = strconv.AppendInt(e.buf, int64(n), 10)
	e.buf = append(e.buf, `,"locked":true}`...)
}

// syncMap writes a sync.Map's entries. sync.Map is built for concurrent use,
// so reading it while others write is safe. Values inside it are ordinary
// values, and a plain map stored in it is summarized like any other.
func (e *encoder) syncMap(v reflect.Value, depth int, mode readMode) {
	if !syncMapRangeSafe || !v.CanAddr() {
		// Before Go 1.24, Range can take the map's lock and reset its read
		// cache, making the application's next write copy the whole map.
		// An unaddressable sync.Map is a copy, which go vet already rejects.
		e.buf = append(e.buf, `{"$sync_map":true}`...)
		return
	}
	m := (*sync.Map)(unsafe.Pointer(v.UnsafeAddr()))
	child := mode &^ (modeOwnedTop | modeGuarded)
	e.buf = append(e.buf, '{')
	i := 0
	m.Range(func(key, value any) bool {
		if i == maxCollection {
			e.buf = append(e.buf, `,"...":"<truncated>"`...)
			return false
		}
		if i > 0 {
			e.buf = append(e.buf, ',')
		}
		i++
		if key == nil {
			e.buf = append(e.buf, `"<nil>"`...)
		} else {
			e.mapKey(reflect.ValueOf(key))
		}
		e.buf = append(e.buf, ':')
		e.value(reflect.ValueOf(value), depth+1, child)
		return len(e.buf) <= e.limit
	})
	e.buf = append(e.buf, '}')
}

// tryLock takes a struct's sync.Mutex (or the read side of its RWMutex)
// without waiting, and returns its unlock, or nil if the lock is busy.
// field may be unexported; it is addressable because the struct is.
func tryLock(field reflect.Value, readWrite bool) func() {
	p := unsafe.Pointer(field.UnsafeAddr())
	if readWrite {
		if m := (*sync.RWMutex)(p); m.TryRLock() {
			return m.RUnlock
		}
		return nil
	}
	if m := (*sync.Mutex)(p); m.TryLock() {
		return m.Unlock
	}
	return nil
}

func (e *encoder) mapKey(k reflect.Value) {
	switch k.Kind() {
	case reflect.String:
		e.buf = appendString(e.buf, k.String())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		e.buf = append(e.buf, '"')
		e.buf = strconv.AppendInt(e.buf, k.Int(), 10)
		e.buf = append(e.buf, '"')
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		e.buf = append(e.buf, '"')
		e.buf = strconv.AppendUint(e.buf, k.Uint(), 10)
		e.buf = append(e.buf, '"')
	case reflect.Bool:
		e.buf = append(e.buf, '"')
		e.buf = strconv.AppendBool(e.buf, k.Bool())
		e.buf = append(e.buf, '"')
	default:
		e.buf = appendQuoted(e.buf, "<"+k.Type().String()+">")
	}
}

// Per-type facts are computed once and cached, so encoding a struct does not
// re-inspect its fields or method sets on every event.
type special uint8

const (
	specialNone special = iota
	specialTime
	specialDuration
	specialContext
	specialError
	specialOpaque  // types whose internals are never useful to log
	specialSyncMap // sync.Map: safe to read concurrently
)

type fieldInfo struct {
	index int
	key   []byte // pre-encoded `"Name":`
}

type typeInfo struct {
	special special
	name    string
	fields  []fieldInfo
	// lockField is 1 + the index of the struct's first sync.Mutex or
	// sync.RWMutex field (exported or not), or 0 if it has none.
	lockField int
	lockRW    bool
}

var (
	typeCache    sync.Map // reflect.Type → *typeInfo
	timeType     = reflect.TypeFor[time.Time]()
	durationType = reflect.TypeFor[time.Duration]()
	contextType  = reflect.TypeFor[context.Context]()
	errorType    = reflect.TypeFor[error]()
	syncMapType  = reflect.TypeFor[sync.Map]()
	mutexType    = reflect.TypeFor[sync.Mutex]()
	rwMutexType  = reflect.TypeFor[sync.RWMutex]()
)

func typeInfoFor(t reflect.Type) *typeInfo {
	if cached, ok := typeCache.Load(t); ok {
		return cached.(*typeInfo)
	}
	info := &typeInfo{name: t.String()}
	switch {
	case t == timeType:
		info.special = specialTime
	case t == durationType:
		info.special = specialDuration
	case t == syncMapType:
		info.special = specialSyncMap
	case t.Kind() != reflect.Interface && t.Implements(contextType):
		info.special = specialContext
	case t.Kind() != reflect.Interface && t.Implements(errorType):
		info.special = specialError
	case t.PkgPath() == "sync" || t.PkgPath() == "sync/atomic" || t.PkgPath() == "reflect" || t.PkgPath() == "unsafe":
		info.special = specialOpaque
	}
	if t.Kind() == reflect.Struct {
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			if info.lockField == 0 && (field.Type == mutexType || field.Type == rwMutexType) {
				info.lockField = i + 1
				info.lockRW = field.Type == rwMutexType
			}
			if !field.IsExported() {
				continue
			}
			key := appendQuoted(nil, field.Name)
			info.fields = append(info.fields, fieldInfo{index: i, key: append(key, ':')})
		}
	}
	actual, _ := typeCache.LoadOrStore(t, info)
	return actual.(*typeInfo)
}

// inUserCode counts goroutines currently running an application method on
// DynLog's behalf. While it is non-zero, probes do not fire.
//
// Without this guard, a probe inside an instrumented Error() method would
// capture its own receiver, call Error() again to encode it, fire again, and
// recurse until the stack overflows. Go has no goroutine-local state, so the
// guard is process-wide: probes on other goroutines are skipped for the
// duration of the call. Error() calls are short and happen only for admitted
// events (bounded by the rate limits), so the skipped window is tiny.
var inUserCode atomic.Int32

func safeError(err error) (text string) {
	inUserCode.Add(1)
	defer func() {
		inUserCode.Add(-1)
		if recover() != nil {
			text = "<error: Error() panicked>"
		}
	}()
	return err.Error()
}

func appendTime(buf []byte, t time.Time) []byte {
	buf = append(buf, '"')
	buf = t.AppendFormat(buf, time.RFC3339Nano)
	return append(buf, '"')
}

func appendFloat(buf []byte, f float64) []byte {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return appendQuoted(buf, strconv.FormatFloat(f, 'g', -1, 64))
	}
	return strconv.AppendFloat(buf, f, 'g', -1, 64)
}

// appendString quotes s, cutting it at maxStringLength.
func appendString(buf []byte, s string) []byte {
	if len(s) <= maxStringLength {
		return appendQuoted(buf, s)
	}
	cut := maxStringLength
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	buf = appendQuoted(buf, s[:cut])
	return append(buf[:len(buf)-1], `<truncated>"`...)
}

const hexDigits = "0123456789abcdef"

// appendQuoted writes s as a JSON string. Invalid UTF-8 becomes U+FFFD.
func appendQuoted(buf []byte, s string) []byte {
	buf = append(buf, '"')
	start := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b >= 0x20 && b != '"' && b != '\\' {
				i++
				continue
			}
			buf = append(buf, s[start:i]...)
			switch b {
			case '"', '\\':
				buf = append(buf, '\\', b)
			case '\n':
				buf = append(buf, '\\', 'n')
			case '\r':
				buf = append(buf, '\\', 'r')
			case '\t':
				buf = append(buf, '\\', 't')
			default:
				buf = append(buf, '\\', 'u', '0', '0', hexDigits[b>>4], hexDigits[b&0xF])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			buf = append(buf, s[start:i]...)
			buf = append(buf, `\ufffd`...)
			i++
			start = i
			continue
		}
		i += size
	}
	buf = append(buf, s[start:]...)
	return append(buf, '"')
}
