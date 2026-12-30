package lua

import (
	"math"
	"sync/atomic"
	"unsafe"
)

var globalTableICID atomic.Uint64

const defaultArrayCap = 32
const defaultHashCap = 8

// Negative metamethod cache bitmask flags.
const (
	mmIndex uint8 = 1 << iota
	mmNewIndex
	mmEq
	mmLen
	mmCall
	mmToString
	mmAdd
	mmSub
)

var (
	mmHashIndex    = hashString("__index")
	mmHashNewIndex = hashString("__newindex")
	mmHashEq       = hashString("__eq")
	mmHashLen      = hashString("__len")
	mmHashCall     = hashString("__call")
	mmHashToString = hashString("__tostring")
	mmHashAdd      = hashString("__add")
	mmHashSub      = hashString("__sub")
	mmHashMul      = hashString("__mul")
	mmHashDiv      = hashString("__div")
	mmHashMod      = hashString("__mod")
	mmHashPow      = hashString("__pow")
	mmHashUnm      = hashString("__unm")
	mmHashConcat   = hashString("__concat")
	mmHashLt       = hashString("__lt")
	mmHashLe       = hashString("__le")
	mmHashMt       = hashString("__metatable")
)

func hashString(s string) uint32 {
	n := len(s)
	h := uint32(2166136261) ^ uint32(n)
	step := (n >> 5) + 1
	for i := 0; i < n; i += step {
		h ^= uint32(s[i])
		h *= 16777619
	}
	h ^= h >> 16
	h *= 0x85ebca6b
	h ^= h >> 13
	return h
}

func isPosIntKey(k tvalue) bool {
	if k.ptr == nil && k.bits < tagNil {
		f := float64(k.number())
		return f >= 1 && f <= float64(math.MaxInt) && math.Trunc(f) == f
	}
	return false
}

func nextPow2ForLoad(n int) int {
	size := 4
	for size-(size>>2) < n {
		size <<= 1
	}
	return size
}

type valueArraySorter struct {
	L      *LState
	Fn     *LFunction
	Values []tvalue
}

func (lv valueArraySorter) Len() int {
	return len(lv.Values)
}

func (lv valueArraySorter) Swap(i, j int) {
	lv.Values[i], lv.Values[j] = lv.Values[j], lv.Values[i]
}

func (lv valueArraySorter) Less(i, j int) bool {
	if lv.Fn != nil {
		lv.L.reg.PushV(valFunction(lv.Fn))
		lv.L.reg.PushV(lv.Values[i])
		lv.L.reg.PushV(lv.Values[j])
		lv.L.Call(2, 1)
		return lv.L.reg.PopV().asBool()
	}
	return lessThanV(lv.L, lv.Values[i], lv.Values[j])
}

type tableSparseSorter struct {
	L   *LState
	Fn  *LFunction
	Tbl *LTable
	N   int
}

func (ts tableSparseSorter) Len() int {
	return ts.N
}

func (ts tableSparseSorter) Swap(i, j int) {
	tb := ts.Tbl
	if alen := tb.arrLen; uint(i) < uint(alen) && uint(j) < uint(alen) {
		switch tb.arrayKind {
		case arrKindNum:
			s := unsafe.Slice((*uint64)(tb.arrData), alen)
			s[i], s[j] = s[j], s[i]
		case arrKindAny:
			s := unsafe.Slice((*tvalue)(tb.arrData), alen)
			s[i], s[j] = s[j], s[i]
		case arrKindBool:
			s := unsafe.Slice((*uint8)(tb.arrData), alen)
			s[i], s[j] = s[j], s[i]
		}
		return
	}
	vi := tb.rawGetIntV(i + 1)
	vj := tb.rawGetIntV(j + 1)
	tb.rawSetIntV(i+1, vj)
	tb.rawSetIntV(j+1, vi)
}

func (ts tableSparseSorter) Less(i, j int) bool {
	tb := ts.Tbl
	var vi, vj tvalue
	if alen := tb.arrLen; uint(i) < uint(alen) && uint(j) < uint(alen) {
		switch tb.arrayKind {
		case arrKindNum:
			s := unsafe.Slice((*uint64)(tb.arrData), alen)
			vi = tvalue{bits: s[i]}
			vj = tvalue{bits: s[j]}
		case arrKindAny:
			s := unsafe.Slice((*tvalue)(tb.arrData), alen)
			vi = s[i]
			vj = s[j]
		case arrKindBool:
			s := unsafe.Slice((*uint8)(tb.arrData), alen)
			vi = tvalue{bits: tagNil | uint64(s[i])}
			vj = tvalue{bits: tagNil | uint64(s[j])}
		}
	} else {
		vi = tb.rawGetIntV(i + 1)
		vj = tb.rawGetIntV(j + 1)
	}
	if ts.Fn != nil {
		ts.L.reg.PushV(valFunction(ts.Fn))
		ts.L.reg.PushV(vi)
		ts.L.reg.PushV(vj)
		ts.L.Call(2, 1)
		return ts.L.reg.PopV().asBool()
	}
	return lessThanV(ts.L, vi, vj)
}

func newLTable(acap int, hcap int) *LTable {
	return newLTableWithID(acap, hcap, globalTableICID.Add(1))
}

//go:noinline
func (tb *LTable) bumpWatchICID() {
	if tb.icID != 0 {
		tb.icID = globalTableICID.Add(1)
	}
}

// watchedStringNode reports whether a live string node in tb has a stable slot.
func (tb *LTable) watchedStringNode(n *hashNode) bool {
	return (tb.flags&tableFlagWatchedAll) != 0 ||
		((tb.flags&tableFlagWatchedKeys) != 0 && (n.flags&nodeFlagWatched) != 0)
}

// armWatchedKey marks an existing live string key in a Dictionary table as watched,
// clearing any auto-watched marker. If expected != nil, the live value must match it.
func (tb *LTable) armWatchedKey(key string, expected *LTable) bool {
	if tb.record != nil || tb.icID == 0 || len(tb.nodes) == 0 {
		return false
	}
	v, slot, hit := tb.rawGetStringHashIC(key, hashString(key))
	if !hit {
		return false
	}
	if expected != nil && (!v.isTable() || v.table() != expected) {
		return false
	}
	n := &tb.nodes[slot]
	if (n.flags&nodeFlagWatched) != 0 && (n.flags&nodeFlagAutoWatched) == 0 && (tb.flags&tableFlagWatchedKeys) != 0 {
		return false
	}
	n.flags = (n.flags &^ nodeFlagAutoWatched) | nodeFlagWatched
	tb.flags |= tableFlagWatchedKeys
	return true
}

func newLTableWithID(acap int, hcap int, id uint64) *LTable {
	if acap < 0 {
		acap = 0
	}
	if hcap < 0 {
		hcap = 0
	}
	tb := &LTable{
		Metatable: LNil,
		arrCap:    acap,
		ver:       1,
		icID:      id,
		nomm:      0xff,
	}
	if hcap != 0 {
		tb.initNodes(nextPow2ForLoad(hcap))
	}
	return tb
}

func (tb *LTable) arrayLen() int { return tb.arrLen }
func (tb *LTable) arrayCap() int { return tb.arrCap }

// arrayGetAt reads array slot idx. Caller must ensure uint(idx) < uint(tb.arrLen).
func (tb *LTable) arrayGetAt(idx int) tvalue {
	switch tb.arrayKind {
	case arrKindNum:
		return tvalue{bits: *(*uint64)(unsafe.Add(tb.arrData, uintptr(idx)*unsafe.Sizeof(uint64(0))))}
	case arrKindAny:
		return *(*tvalue)(unsafe.Add(tb.arrData, uintptr(idx)*tvalueSize))
	default: // arrKindBool
		return tvalue{bits: tagNil | uint64(*(*uint8)(unsafe.Add(tb.arrData, uintptr(idx))))}
	}
}

// arrayIsNilAt reports whether array slot idx holds nil. Caller must ensure uint(idx) < uint(tb.arrLen).
func (tb *LTable) arrayIsNilAt(idx int) bool {
	switch tb.arrayKind {
	case arrKindNum:
		return *(*uint64)(unsafe.Add(tb.arrData, uintptr(idx)*unsafe.Sizeof(uint64(0)))) == tagNil
	case arrKindAny:
		return (*(*tvalue)(unsafe.Add(tb.arrData, uintptr(idx)*tvalueSize))).isNil()
	default: // arrKindBool
		return *(*uint8)(unsafe.Add(tb.arrData, uintptr(idx))) == 0
	}
}

func (tb *LTable) arrayLastIsNil() bool {
	return tb.arrayIsNilAt(tb.arrLen - 1)
}

// arrayWriteRaw stores a type-compatible value into materialized slot idx (uint(idx) < uint(tb.arrCap)).
func (tb *LTable) arrayWriteRaw(idx int, value tvalue) {
	switch tb.arrayKind {
	case arrKindNum:
		*(*uint64)(unsafe.Add(tb.arrData, uintptr(idx)*unsafe.Sizeof(uint64(0)))) = value.bits
	case arrKindAny:
		*(*tvalue)(unsafe.Add(tb.arrData, uintptr(idx)*tvalueSize)) = value
	default: // arrKindBool
		*(*uint8)(unsafe.Add(tb.arrData, uintptr(idx))) = uint8(value.bits - tagNil)
	}
}

// arrayWriteHole writes a nil hole into materialized slot idx (uint(idx) < uint(tb.arrCap)).
func (tb *LTable) arrayWriteHole(idx int) {
	switch tb.arrayKind {
	case arrKindNum:
		*(*uint64)(unsafe.Add(tb.arrData, uintptr(idx)*unsafe.Sizeof(uint64(0)))) = tagNil
	case arrKindAny:
		*(*tvalue)(unsafe.Add(tb.arrData, uintptr(idx)*tvalueSize)) = valNil
	default: // arrKindBool
		*(*uint8)(unsafe.Add(tb.arrData, uintptr(idx))) = 0
	}
}

func arrayValCompatible(kind uint8, value tvalue) bool {
	switch kind {
	case arrKindNum:
		return value.ptr == nil && value.bits <= tagNil
	case arrKindBool:
		return value.ptr == nil && value.bits >= tagNil && value.bits <= tagTrue
	case arrKindAny:
		return true
	default:
		return false
	}
}

func (tb *LTable) initialArrayCap(minLen int) int {
	newCap := tb.arrCap
	if newCap == 0 {
		newCap = defaultArrayCap
	}
	if minLen > newCap {
		newCap = minLen
		tb.flags &^= tableFlagExplicitArrayCap
	}
	maxCap := minLen
	if MaxArrayIndex > 1 {
		if limit := MaxArrayIndex - 1; limit > maxCap {
			maxCap = limit
		}
	}
	if newCap > maxCap {
		newCap = maxCap
	}
	return newCap
}

// ensureArrayStorage allocates, grows, or upgrades the array backing storage in a single
// allocation/copy pass. targetKind must be a concrete storage kind (Num, Bool, or Any).
// Existing elements in [0, tb.arrLen) are never truncated even if MaxArrayIndex was lowered.
//
//go:noinline
func (tb *LTable) ensureArrayStorage(minLen int, targetKind uint8) {
	if targetKind != arrKindNum && targetKind != arrKindBool && targetKind != arrKindAny {
		panic("invalid array storage kind")
	}
	oldKind := tb.arrayKind
	finalKind := oldKind
	if oldKind == arrKindEmpty {
		finalKind = targetKind
	} else if oldKind != targetKind {
		finalKind = arrKindAny
	}

	alen := tb.arrLen
	needLen := alen
	if minLen > needLen {
		needLen = minLen
	}
	if oldKind != arrKindEmpty && finalKind == oldKind && needLen <= tb.arrCap {
		return
	}

	// Physical cap ceiling: respect MaxArrayIndex-1 when MaxArrayIndex > 1, never truncate needLen,
	// and never open up to math.MaxInt when MaxArrayIndex <= 1.
	maxCap := needLen
	if MaxArrayIndex > 1 {
		if limit := MaxArrayIndex - 1; limit > maxCap {
			maxCap = limit
		}
	}
	growDouble := func(base int) int {
		if base >= maxCap || base > maxCap-base {
			return maxCap
		}
		return base * 2
	}

	oldCap := tb.arrCap
	var newCap int
	switch {
	case oldKind == arrKindEmpty:
		newCap = tb.initialArrayCap(needLen)
	case finalKind == oldKind:
		tb.flags &^= tableFlagExplicitArrayCap
		newCap = growDouble(oldCap)
		if newCap < 4 {
			newCap = 4
		}
		if needLen > newCap {
			newCap = needLen
		}
	default:
		// Upgrade (Num/Bool -> Any), optionally combined with growth.
		if needLen <= oldCap {
			if (tb.flags & tableFlagExplicitArrayCap) != 0 {
				newCap = oldCap
			} else if oldCap >= 1024 {
				add := needLen >> 2
				var reserve int
				if needLen > maxCap-add {
					reserve = maxCap
				} else {
					reserve = needLen + add
				}
				if reserve < defaultArrayCap {
					reserve = defaultArrayCap
				}
				if reserve < oldCap {
					newCap = reserve
				} else {
					newCap = oldCap
				}
			} else {
				newCap = oldCap
			}
		} else {
			tb.flags &^= tableFlagExplicitArrayCap
			if oldKind == arrKindBool && oldCap >= 1024 {
				add := needLen >> 1
				if needLen > maxCap-add {
					newCap = maxCap
				} else {
					newCap = needLen + add
				}
			} else {
				newCap = growDouble(oldCap)
			}
			if newCap < needLen {
				newCap = needLen
			}
		}
	}

	if newCap > maxCap {
		newCap = maxCap
	}
	if newCap < needLen {
		newCap = needLen
	}

	switch finalKind {
	case arrKindNum:
		dst := make([]uint64, newCap)
		if oldKind == arrKindNum && alen > 0 {
			copy(dst[:alen], unsafe.Slice((*uint64)(tb.arrData), alen))
		}
		tb.arrData = unsafe.Pointer(unsafe.SliceData(dst))
	case arrKindBool:
		dst := make([]uint8, newCap)
		if oldKind == arrKindBool && alen > 0 {
			copy(dst[:alen], unsafe.Slice((*uint8)(tb.arrData), alen))
		}
		tb.arrData = unsafe.Pointer(unsafe.SliceData(dst))
	case arrKindAny:
		dst := make([]tvalue, newCap)
		if alen > 0 {
			switch oldKind {
			case arrKindNum:
				src := unsafe.Slice((*uint64)(tb.arrData), alen)
				for i, bits := range src {
					dst[i] = tvalue{bits: bits}
				}
			case arrKindBool:
				src := unsafe.Slice((*uint8)(tb.arrData), alen)
				for i, b := range src {
					dst[i] = tvalue{bits: tagNil | uint64(b)}
				}
			case arrKindAny:
				copy(dst[:alen], unsafe.Slice((*tvalue)(tb.arrData), alen))
			}
		}
		tb.arrData = unsafe.Pointer(unsafe.SliceData(dst))
	}
	tb.arrCap = newCap
	tb.arrayKind = finalKind
}

// setArrayExistingSlow upgrades an already-allocated Num or Bool array to Any and
// overwrites existing slot idx (0 <= idx < tb.arrLen). This is a pure storage-layer
// helper; callers handle metamethods or invoke it from raw operations.
//
//go:noinline
func (tb *LTable) setArrayExistingSlow(idx int, value tvalue) {
	tb.ensureArrayStorage(tb.arrLen, arrKindAny)
	*(*tvalue)(unsafe.Add(tb.arrData, uintptr(idx)*tvalueSize)) = value
}

func (tb *LTable) arraySetInBounds(idx int, value tvalue) {
	if k := tb.arrayKind; k == arrKindNum {
		if value.ptr == nil && value.bits <= tagNil {
			*(*uint64)(unsafe.Add(tb.arrData, uintptr(idx)*unsafe.Sizeof(uint64(0)))) = value.bits
			return
		}
	} else if k == arrKindAny {
		*(*tvalue)(unsafe.Add(tb.arrData, uintptr(idx)*tvalueSize)) = value
		return
	} else {
		if value.ptr == nil && value.bits >= tagNil && value.bits <= tagTrue {
			*(*uint8)(unsafe.Add(tb.arrData, uintptr(idx))) = uint8(value.bits - tagNil)
			return
		}
	}
	tb.setArrayExistingSlow(idx, value)
}

func (tb *LTable) initNodes(size int) {
	tb.nodes = make([]hashNode, size)
	tb.hashCount = 0
	tb.hashUsed = 0
	tb.intHashCount = 0
	tb.flags |= tableFlagEverDict
	tb.ver++
}

// toDictionary migrates a Shape-backed table to Dictionary storage (tb.nodes)
// without disturbing tb.hashCount, tb.nomm, or tb.removedHigh, and without
// clearing the old shapeStorage (so active ForEach snapshots remain valid).
//go:noinline
func (tb *LTable) toDictionary() {
	rec := tb.record
	if rec == nil {
		return
	}
	sh := rec.shape
	size := nextPow2ForLoad(int(tb.hashCount) + 1)
	nodes := make([]hashNode, size)
	mask := uint32(size - 1)
	var migrated uint32
	for i, v := range rec.slots {
		if !v.isNil() {
			h := sh.hashes[i]
			idx := h & mask
			for nodes[idx].state != nodeEmpty {
				idx = (idx + 1) & mask
			}
			nodes[idx] = hashNode{
				key:   sh.keyVals[i],
				val:   v,
				hash:  h,
				state: nodeLive,
			}
			migrated++
		}
	}
	tb.nodes = nodes
	tb.hashCount = migrated
	tb.hashUsed = migrated
	tb.intHashCount = 0
	tb.record = nil
	tb.flags |= tableFlagEverDict
	tb.ver++
}

//go:noinline
func (tb *LTable) rehashNodes() {
	old := tb.nodes
	newCap := len(old) * 2
	if newCap < 4 {
		newCap = 4
	} else if int(tb.hashCount)*2 < len(old) {
		newCap = len(old)
	}
	tb.initNodes(newCap)
	nodes := tb.nodes
	mask := uint32(len(nodes) - 1)
	if (tb.flags & tableFlagWatchedMask) == 0 {
		for i := range old {
			on := &old[i]
			if on.state == nodeLive {
				idx := on.hash & mask
				for nodes[idx].state != nodeEmpty {
					idx = (idx + 1) & mask
				}
				nodes[idx] = *on
				tb.hashCount++
				tb.hashUsed++
				if isPosIntKey(on.key) {
					tb.intHashCount++
				}
			}
		}
		return
	}
	watchedMoved := false
	for i := range old {
		on := &old[i]
		if on.state == nodeLive {
			idx := on.hash & mask
			for nodes[idx].state != nodeEmpty {
				idx = (idx + 1) & mask
			}
			nodes[idx] = *on
			if !watchedMoved && int(idx) != i && on.key.isString() && tb.watchedStringNode(on) {
				watchedMoved = true
			}
			tb.hashCount++
			tb.hashUsed++
			if isPosIntKey(on.key) {
				tb.intHashCount++
			}
		}
	}
	if watchedMoved {
		tb.bumpWatchICID()
	}
}

func fastMMFlag(key string) uint8 {
	switch key {
	case "__index":
		return mmIndex
	case "__newindex":
		return mmNewIndex
	case "__eq":
		return mmEq
	case "__len":
		return mmLen
	case "__call":
		return mmCall
	case "__tostring":
		return mmToString
	case "__add":
		return mmAdd
	case "__sub":
		return mmSub
	}
	return 0
}

// fastMetaV looks up a fast metamethod in a metatable using write-maintained
// negative caching (pure read-only, safe for concurrent read-only metatable sharing).
func (mt *LTable) fastMetaV(flag uint8, name string, hash uint32) tvalue {
	if (mt.nomm & flag) != 0 {
		return valNil
	}
	return mt.rawGetStringHashV(name, hash)
}

func (tb *LTable) rawGetStringHashV(key string, h uint32) tvalue {
	if rec := tb.record; rec != nil {
		if slot, ok := rec.shape.lookup(key, h); ok {
			return rec.slots[slot]
		}
		return valNil
	}
	nodes := tb.nodes
	if len(nodes) == 0 {
		return valNil
	}
	keyBits := tagString | uint64(len(key))
	keyPtr := unsafe.Pointer(unsafe.StringData(key))
	mask := uint32(len(nodes) - 1)
	idx := h & mask
	for {
		n := &nodes[idx]
		st := n.state
		if st == nodeEmpty {
			return valNil
		}
		if n.hash == h && n.key.ptr != nil && n.key.bits == keyBits &&
			(n.key.ptr == keyPtr || len(key) == 0 || unsafe.String((*byte)(n.key.ptr), len(key)) == key) {
			if st == nodeLive {
				return n.val
			}
			return valNil
		}
		idx = (idx + 1) & mask
	}
}

// rawGetStringHashWatchIC looks up key in a Dictionary-mode table and returns
// (val, slot, watched, hit). Callers must only use the returned slot with Dictionary IC.
func (tb *LTable) rawGetStringHashWatchIC(key string, h uint32) (tvalue, uint32, bool, bool) {
	if tb.record != nil {
		return valNil, 0, false, false
	}
	nodes := tb.nodes
	if len(nodes) == 0 {
		return valNil, 0, false, false
	}
	keyBits := tagString | uint64(len(key))
	keyPtr := unsafe.Pointer(unsafe.StringData(key))
	mask := uint32(len(nodes) - 1)
	idx := h & mask
	for {
		n := &nodes[idx]
		st := n.state
		if st == nodeEmpty {
			return valNil, 0, false, false
		}
		if n.hash == h && n.key.ptr != nil && n.key.bits == keyBits &&
			(n.key.ptr == keyPtr || len(key) == 0 || unsafe.String((*byte)(n.key.ptr), len(key)) == key) {
			if st == nodeLive {
				return n.val, idx, tb.watchedStringNode(n), true
			}
			return valNil, 0, false, false
		}
		idx = (idx + 1) & mask
	}
}

// rawGetStringHashIC looks up key in a Dictionary-mode table and returns (val, slot, hit).
// Callers must only use the returned slot with Dictionary IC (tb.record == nil).
func (tb *LTable) rawGetStringHashIC(key string, h uint32) (tvalue, uint32, bool) {
	if tb.record != nil {
		return valNil, 0, false
	}
	nodes := tb.nodes
	if len(nodes) == 0 {
		return valNil, 0, false
	}
	keyBits := tagString | uint64(len(key))
	keyPtr := unsafe.Pointer(unsafe.StringData(key))
	mask := uint32(len(nodes) - 1)
	idx := h & mask
	for {
		n := &nodes[idx]
		st := n.state
		if st == nodeEmpty {
			return valNil, 0, false
		}
		if n.hash == h && n.key.ptr != nil && n.key.bits == keyBits &&
			(n.key.ptr == keyPtr || len(key) == 0 || unsafe.String((*byte)(n.key.ptr), len(key)) == key) {
			if st == nodeLive {
				return n.val, idx, true
			}
			return valNil, 0, false
		}
		idx = (idx + 1) & mask
	}
}

// rawSetShapeSlotV updates a known existing slot in a Shape-backed table and
// returns (slot, existed), where existed is true iff an already-live slot was
// updated in-place without changing tb.ver.
func (tb *LTable) rawSetShapeSlotV(rec *shapeStorage, slot int, key string, value tvalue) (uint32, bool) {
	if len(key) >= 4 && key[0] == '_' && key[1] == '_' {
		if flag := fastMMFlag(key); flag != 0 {
			if value.isNil() {
				tb.nomm |= flag
			} else {
				tb.nomm &^= flag
			}
		}
	}
	old := rec.slots[slot]
	if value.isNil() {
		if !old.isNil() {
			rec.slots[slot] = valNil
			tb.hashCount--
			tb.ver++
		}
		return 0, false
	}
	rec.slots[slot] = value
	if old.isNil() {
		rec.everLive |= uint32(1) << uint(slot)
		tb.hashCount++
		tb.ver++
		tb.removedHigh = 0
		return uint32(slot), false
	}
	return uint32(slot), true
}

// rawSetStringHashV writes value and returns (slot, existed), where existed is
// true only when updating an already-live slot in-place without changing tb.ver.
func (tb *LTable) rawSetStringHashV(key string, h uint32, value tvalue) (uint32, bool) {
	if rec := tb.record; rec != nil {
		if slot, ok := rec.shape.lookup(key, h); ok {
			return tb.rawSetShapeSlotV(rec, slot, key, value)
		}
		// Writing nil to an absent key must not degrade Shape storage.
		if value.isNil() {
			return 0, false
		}
		tb.toDictionary()
	}
	if len(key) >= 4 && key[0] == '_' && key[1] == '_' {
		if flag := fastMMFlag(key); flag != 0 {
			if value.isNil() {
				tb.nomm |= flag
			} else {
				tb.nomm &^= flag
			}
		}
	}
	keyBits := tagString | uint64(len(key))
	keyPtr := unsafe.Pointer(unsafe.StringData(key))
	if value.isNil() {
		nodes := tb.nodes
		if len(nodes) == 0 {
			return 0, false
		}
		mask := uint32(len(nodes) - 1)
		idx := h & mask
		for {
			n := &nodes[idx]
			st := n.state
			if st == nodeEmpty {
				return 0, false
			}
			if n.hash == h && n.key.ptr != nil && n.key.bits == keyBits &&
				(n.key.ptr == keyPtr || len(key) == 0 || unsafe.String((*byte)(n.key.ptr), len(key)) == key) {
				if st == nodeLive {
					var bump bool
					if (tb.flags & tableFlagWatchedAll) != 0 {
						tb.flags &^= tableFlagWatchedAll
						bump = true
					}
					if (tb.flags&tableFlagWatchedKeys) != 0 && (n.flags&nodeFlagWatched) != 0 {
						if (n.flags & nodeFlagAutoWatched) != 0 {
							tb.flags |= tableFlagAutoWatchDisabled
						}
						bump = true
					}
					if bump {
						tb.bumpWatchICID()
					}
					n.state = nodeDead
					n.flags = 0
					n.val = valNil
					tb.hashCount--
					tb.ver++
					if tb.hashCount == 0 {
						tb.nodes = nil
						tb.hashUsed = 0
						tb.intHashCount = 0
					}
				}
				return 0, false
			}
			idx = (idx + 1) & mask
		}
	}
	nodes := tb.nodes
	if len(nodes) == 0 {
		tb.initNodes(4)
		nodes = tb.nodes
	}
	mask := uint32(len(nodes) - 1)
	idx := h & mask
	firstTomb := -1
	for {
		n := &nodes[idx]
		st := n.state
		if st == nodeEmpty {
			if firstTomb >= 0 {
				t := &nodes[firstTomb]
				t.key = valString(key)
				t.val = value
				t.hash = h
				t.state = nodeLive
				t.flags = 0
				tb.hashCount++
				tb.ver++
				tb.removedHigh = 0
				return uint32(firstTomb), false
			}
			if int(tb.hashUsed)+1 > len(nodes)-(len(nodes)>>2) {
				tb.rehashNodes()
				return tb.rawSetStringHashV(key, h, value)
			}
			var nflags uint8
			if (tb.flags&(tableFlagWatchedKeys|tableFlagAutoWatchDisabled)) == tableFlagWatchedKeys &&
				value.isTable() && (len(key) != 2 || key != "_G") && (len(key) != 7 || key != LoadLibName) {
				nflags = nodeFlagWatched | nodeFlagAutoWatched
			}
			n.key = valString(key)
			n.val = value
			n.hash = h
			n.state = nodeLive
			n.flags = nflags
			tb.hashCount++
			tb.hashUsed++
			tb.ver++
			tb.removedHigh = 0
			return idx, false
		}
		if n.hash == h && n.key.ptr != nil && n.key.bits == keyBits &&
			(n.key.ptr == keyPtr || len(key) == 0 || unsafe.String((*byte)(n.key.ptr), len(key)) == key) {
			existed := st == nodeLive
			if !existed {
				n.state = nodeLive
				n.flags = 0
				tb.hashCount++
				tb.ver++
				tb.removedHigh = 0
			}
			n.val = value
			return idx, existed
		}
		if st == nodeDead && firstTomb < 0 {
			firstTomb = int(idx)
		}
		idx = (idx + 1) & mask
	}
}

func (tb *LTable) rawGetHashV(key tvalue) tvalue {
	nodes := tb.nodes
	if len(nodes) == 0 {
		return valNil
	}
	h := hashValue(key)
	mask := uint32(len(nodes) - 1)
	idx := h & mask
	for {
		n := &nodes[idx]
		st := n.state
		if st == nodeEmpty {
			return valNil
		}
		if n.hash == h && valRawEqual(n.key, key) {
			if st == nodeLive {
				return n.val
			}
			return valNil
		}
		idx = (idx + 1) & mask
	}
}

func (tb *LTable) rawPopHashV(key tvalue) (tvalue, bool) {
	nodes := tb.nodes
	if len(nodes) == 0 {
		return valNil, false
	}
	h := hashValue(key)
	mask := uint32(len(nodes) - 1)
	idx := h & mask
	for {
		n := &nodes[idx]
		st := n.state
		if st == nodeEmpty {
			return valNil, false
		}
		if n.hash == h && valRawEqual(n.key, key) {
			if st != nodeLive {
				n.key = valNil
				n.hash = 0
				return valNil, false
			}
			v := n.val
			if isPosIntKey(n.key) {
				tb.intHashCount--
			}
			n.state = nodeDead
			n.flags = 0
			n.key = valNil
			n.hash = 0
			n.val = valNil
			tb.hashCount--
			tb.ver++
			if tb.hashCount == 0 {
				tb.nodes = nil
				tb.hashUsed = 0
				tb.intHashCount = 0
			}
			return v, true
		}
		idx = (idx + 1) & mask
	}
}

// rawSetHashV inserts, updates, or deletes a non-string key in tb.nodes.
// String keys must go through rawSetStringHashV so metamethod negative caching stays accurate.
func (tb *LTable) rawSetHashV(key tvalue, value tvalue) {
	tb.rawSetHashFlagsV(key, value, 0)
}

func (tb *LTable) rawSetHashFlagsV(key tvalue, value tvalue, flags uint8) {
	if key.ptr == nil && key.bits == 0x8000000000000000 {
		key.bits = 0
	}
	h := hashValue(key)
	if value.isNil() {
		nodes := tb.nodes
		if len(nodes) == 0 {
			return
		}
		mask := uint32(len(nodes) - 1)
		idx := h & mask
		for {
			n := &nodes[idx]
			st := n.state
			if st == nodeEmpty {
				return
			}
			if n.hash == h && valRawEqual(n.key, key) {
				if st == nodeLive {
					if isPosIntKey(n.key) {
						tb.intHashCount--
					}
					n.state = nodeDead
					n.flags = 0
					n.val = valNil
					tb.hashCount--
					tb.ver++
					if tb.hashCount == 0 {
						tb.nodes = nil
						tb.hashUsed = 0
						tb.intHashCount = 0
					}
				}
				return
			}
			idx = (idx + 1) & mask
		}
	}
	if tb.record != nil {
		tb.toDictionary()
	}
	nodes := tb.nodes
	if len(nodes) == 0 {
		tb.initNodes(4)
		nodes = tb.nodes
	}
	mask := uint32(len(nodes) - 1)
	idx := h & mask
	firstTomb := -1
	for {
		n := &nodes[idx]
		st := n.state
		if st == nodeEmpty {
			if firstTomb >= 0 {
				t := &nodes[firstTomb]
				t.key = key
				t.val = value
				t.hash = h
				t.state = nodeLive
				t.flags = flags
				tb.hashCount++
				if isPosIntKey(key) {
					tb.intHashCount++
				}
				tb.ver++
				tb.removedHigh = 0
				return
			}
			if int(tb.hashUsed)+1 > len(nodes)-(len(nodes)>>2) {
				tb.rehashNodes()
				tb.rawSetHashFlagsV(key, value, flags)
				return
			}
			n.key = key
			n.val = value
			n.hash = h
			n.state = nodeLive
			n.flags = flags
			tb.hashCount++
			tb.hashUsed++
			if isPosIntKey(key) {
				tb.intHashCount++
			}
			tb.ver++
			tb.removedHigh = 0
			return
		}
		if n.hash == h && valRawEqual(n.key, key) {
			if st != nodeLive {
				n.state = nodeLive
				n.flags = flags
				tb.hashCount++
				if isPosIntKey(key) {
					tb.intHashCount++
				}
				tb.ver++
				tb.removedHigh = 0
			}
			n.val = value
			return
		}
		if st == nodeDead && firstTomb < 0 {
			firstTomb = int(idx)
		}
		idx = (idx + 1) & mask
	}
}

func (tb *LTable) updateExistingHashIntV(key int, value tvalue) bool {
	nodes := tb.nodes
	if len(nodes) == 0 {
		return false
	}
	k := valNumber(LNumber(key))
	h := hashValue(k)
	mask := uint32(len(nodes) - 1)
	idx := h & mask
	for {
		n := &nodes[idx]
		st := n.state
		if st == nodeEmpty {
			return false
		}
		if n.hash == h && valRawEqual(n.key, k) {
			if st == nodeLive {
				n.val = value
				return true
			}
			return false
		}
		idx = (idx + 1) & mask
	}
}

func (tb *LTable) setArrayIntV(key int, value tvalue) {
	index := key - 1
	alen := tb.arrLen
	if uint(index) < uint(alen) {
		tb.arraySetInBounds(index, value)
		return
	}
	if value.isNil() {
		if tb.intHashCount > 0 {
			tb.rawSetHashV(valNumber(LNumber(key)), valNil)
		}
		return
	}
	// If key already lives in tb.nodes, update in place so active pairs()/next()
	// cursors are never invalidated by migrating the key into the array.
	if tb.intHashCount > 0 && tb.updateExistingHashIntV(key, value) {
		return
	}
	// Fast sequential append when materialized with spare capacity and no sparse int keys.
	if index == alen && tb.arrayKind != arrKindEmpty && alen < tb.arrCap && tb.intHashCount == 0 {
		if arrayValCompatible(tb.arrayKind, value) {
			tb.arrayWriteRaw(index, value)
			tb.arrLen = key
			if key >= tb.removedHigh {
				tb.removedHigh = 0
			}
			return
		}
		tb.ensureArrayStorage(key, arrKindAny)
		*(*tvalue)(unsafe.Add(tb.arrData, uintptr(index)*tvalueSize)) = value
		tb.arrLen = key
		if key >= tb.removedHigh {
			tb.removedHigh = 0
		}
		return
	}
	limit := defaultArrayCap
	if alen > math.MaxInt/2 {
		limit = math.MaxInt
	} else if alen*2 > limit {
		limit = alen * 2
	}
	if tb.arrCap > limit {
		limit = tb.arrCap
	}
	if key > limit {
		tb.rawSetHashFlagsV(valNumber(LNumber(key)), value, nodeFlagArrayEligible)
		return
	}
	tb.ensureArrayStorage(key, arrayValueKind(value))
	if tb.intHashCount > 0 {
		for i := alen; i < index; i++ {
			if dv, ok := tb.rawPopHashV(valNumber(LNumber(i + 1))); ok {
				if !arrayValCompatible(tb.arrayKind, dv) {
					tb.arrLen = i
					tb.ensureArrayStorage(key, arrKindAny)
				}
				tb.arrayWriteRaw(i, dv)
			} else {
				tb.arrayWriteHole(i)
			}
		}
		tb.rawPopHashV(valNumber(LNumber(key)))
		if !arrayValCompatible(tb.arrayKind, value) {
			tb.arrLen = index
			tb.ensureArrayStorage(key, arrKindAny)
		}
		tb.arrayWriteRaw(index, value)
		tb.arrLen = key
		if key >= tb.removedHigh {
			tb.removedHigh = 0
		}
		return
	}
	for i := alen; i < index; i++ {
		tb.arrayWriteHole(i)
	}
	tb.arrayWriteRaw(index, value)
	tb.arrLen = key
	if key >= tb.removedHigh {
		tb.removedHigh = 0
	}
}

func (tb *LTable) rawGetV(key tvalue) tvalue {
	if key.ptr == nil {
		if key.bits < tagNil {
			n := key.number()
			k := int(n)
			idx := k - 1
			if uint(idx) < uint(tb.arrLen) && LNumber(k) == n {
				return tb.arrayGetAt(idx)
			}
		}
		return tb.rawGetHashV(key)
	}
	if (key.bits & tagPtrMask) == tagString {
		s := key.str()
		return tb.rawGetStringHashV(s, hashString(s))
	}
	return tb.rawGetHashV(key)
}

func (tb *LTable) rawSetV(key tvalue, value tvalue) {
	if key.ptr == nil {
		if key.bits < tagNil {
			n := key.number()
			k := int(n)
			if k > 0 && LNumber(k) == n {
				idx := k - 1
				if uint(idx) < uint(tb.arrLen) {
					tb.arraySetInBounds(idx, value)
					return
				}
				if k < MaxArrayIndex {
					tb.setArrayIntV(k, value)
					return
				}
			}
		}
		tb.rawSetHashV(key, value)
		return
	}
	if (key.bits & tagPtrMask) == tagString {
		s := key.str()
		tb.rawSetStringHashV(s, hashString(s), value)
		return
	}
	tb.rawSetHashV(key, value)
}

func (tb *LTable) rawGetIntV(key int) tvalue {
	index := key - 1
	if uint(index) < uint(tb.arrLen) {
		return tb.arrayGetAt(index)
	}
	if tb.intHashCount > 0 || (key < 1 && tb.hashCount > 0) {
		return tb.rawGetHashV(valNumber(LNumber(key)))
	}
	return valNil
}

func (tb *LTable) rawSetIntV(key int, value tvalue) {
	if index := key - 1; uint(index) < uint(tb.arrLen) {
		if k := tb.arrayKind; k == arrKindNum {
			if value.ptr == nil && value.bits <= tagNil {
				*(*uint64)(unsafe.Add(tb.arrData, uintptr(index)*unsafe.Sizeof(uint64(0)))) = value.bits
				return
			}
		} else if k == arrKindAny {
			*(*tvalue)(unsafe.Add(tb.arrData, uintptr(index)*tvalueSize)) = value
			return
		} else if value.ptr == nil && value.bits >= tagNil && value.bits <= tagTrue {
			*(*uint8)(unsafe.Add(tb.arrData, uintptr(index))) = uint8(value.bits - tagNil)
			return
		}
		tb.setArrayExistingSlow(index, value)
		return
	}
	tb.rawSetIntSlowV(key, value)
}

//go:noinline
func (tb *LTable) rawSetIntSlowV(key int, value tvalue) {
	if key < 1 || key >= MaxArrayIndex {
		tb.rawSetHashV(valNumber(LNumber(key)), value)
		return
	}
	tb.setArrayIntV(key, value)
}

func (tb *LTable) appendV(value tvalue) {
	if value.isNil() {
		return
	}
	alen := tb.arrLen
	if tb.intHashCount > 0 || alen+1 >= MaxArrayIndex {
		tb.rawSetIntV(tb.Len()+1, value)
		return
	}
	if tb.arrayKind == arrKindEmpty {
		tb.setArrayIntV(1, value)
		return
	}
	if alen == 0 || !tb.arrayLastIsNil() {
		if alen < tb.arrCap && arrayValCompatible(tb.arrayKind, value) {
			tb.arrayWriteRaw(alen, value)
			tb.arrLen = alen + 1
			if tb.arrLen >= tb.removedHigh {
				tb.removedHigh = 0
			}
			return
		}
		tb.ensureArrayStorage(alen+1, arrayValueKind(value))
		tb.arrayWriteRaw(alen, value)
		tb.arrLen = alen + 1
		if tb.arrLen >= tb.removedHigh {
			tb.removedHigh = 0
		}
		return
	}
	tb.arraySetInBounds(tb.Len(), value)
}

func (tb *LTable) insertV(i int, value tvalue) {
	alen := tb.arrLen
	if tb.intHashCount > 0 || alen+1 >= MaxArrayIndex || (alen > 0 && tb.arrayLastIsNil()) {
		n := tb.Len()
		if i > n {
			tb.rawSetIntV(i, value)
			return
		}
		if i <= 0 {
			tb.rawSetV(valNumber(LNumber(i)), value)
			return
		}
		for pos := n; pos >= i; pos-- {
			tb.rawSetIntV(pos+1, tb.rawGetIntV(pos))
		}
		tb.rawSetIntV(i, value)
		return
	}
	if i > alen {
		tb.rawSetIntV(i, value)
		return
	}
	if i <= 0 {
		tb.rawSetV(valNumber(LNumber(i)), value)
		return
	}
	// Here 1 <= i <= alen, so alen >= 1 and tb.arrayKind != arrKindEmpty.
	targetKind := arrayValueKind(value)
	if targetKind == arrKindEmpty {
		targetKind = tb.arrayKind // nil is neutral: preserve Num or Bool storage.
	}
	if alen >= tb.arrCap || !arrayValCompatible(tb.arrayKind, value) {
		tb.ensureArrayStorage(alen+1, targetKind)
	}
	idx := i - 1
	newLen := alen + 1
	switch tb.arrayKind {
	case arrKindNum:
		s := unsafe.Slice((*uint64)(tb.arrData), tb.arrCap)[:newLen]
		copy(s[idx+1:], s[idx:alen])
		s[idx] = value.bits
	case arrKindBool:
		s := unsafe.Slice((*uint8)(tb.arrData), tb.arrCap)[:newLen]
		copy(s[idx+1:], s[idx:alen])
		s[idx] = uint8(value.bits - tagNil)
	case arrKindAny:
		s := unsafe.Slice((*tvalue)(tb.arrData), tb.arrCap)[:newLen]
		copy(s[idx+1:], s[idx:alen])
		s[idx] = value
	}
	tb.arrLen = newLen
	if newLen >= tb.removedHigh {
		tb.removedHigh = 0
	}
}

func (tb *LTable) removeV(pos int) tvalue {
	n := tb.Len()
	if n == 0 || pos > n {
		return valNil
	}
	alen := tb.arrLen
	if pos <= 0 || pos == n {
		if n == alen {
			oldval := tb.arrayGetAt(n - 1)
			tb.arrayWriteHole(n - 1)
			tb.arrLen = n - 1
			if n > tb.removedHigh {
				tb.removedHigh = n
			}
			tb.ver++
			return oldval
		}
		oldval := tb.rawGetIntV(n)
		tb.rawSetIntV(n, valNil)
		return oldval
	}
	if tb.intHashCount == 0 && n <= alen {
		oldval := tb.arrayGetAt(pos - 1)
		switch tb.arrayKind {
		case arrKindNum:
			s := unsafe.Slice((*uint64)(tb.arrData), alen)
			copy(s[pos-1:n-1], s[pos:n])
			s[n-1] = tagNil
		case arrKindBool:
			s := unsafe.Slice((*uint8)(tb.arrData), alen)
			copy(s[pos-1:n-1], s[pos:n])
			s[n-1] = 0
		case arrKindAny:
			s := unsafe.Slice((*tvalue)(tb.arrData), alen)
			copy(s[pos-1:n-1], s[pos:n])
			s[n-1] = valNil
		}
		if n == alen {
			tb.arrLen = n - 1
			if n > tb.removedHigh {
				tb.removedHigh = n
			}
			tb.ver++
		}
		return oldval
	}
	oldval := tb.rawGetIntV(pos)
	for k := pos; k < n; k++ {
		tb.rawSetIntV(k, tb.rawGetIntV(k+1))
	}
	if n == tb.arrLen {
		tb.arrayWriteHole(n - 1)
		tb.arrLen = n - 1
		if n > tb.removedHigh {
			tb.removedHigh = n
		}
		tb.ver++
	} else {
		tb.rawSetIntV(n, valNil)
	}
	return oldval
}

func (tb *LTable) firstNonArrayCursorV() (tvalue, tvalue, uint8, int, bool) {
	if tb.hashCount == 0 {
		return valNil, valNil, 0, 0, false
	}
	if rec := tb.record; rec != nil {
		for i, v := range rec.slots {
			if !v.isNil() {
				return rec.shape.keyVals[i], v, iterSecShape, i + 1, true
			}
		}
		return valNil, valNil, 0, 0, false
	}
	for i := range tb.nodes {
		if tb.nodes[i].state == nodeLive {
			return tb.nodes[i].key, tb.nodes[i].val, iterSecHash, i + 1, true
		}
	}
	return valNil, valNil, 0, 0, false
}

// scanArrayHoleV scans the materialized array starting at start (0-based) for the
// next non-nil entry and returns (1-based index, value, found).
//
//go:noinline
func (tb *LTable) scanArrayHoleV(start int) (int, tvalue, bool) {
	alen := tb.arrLen
	if uint(start) >= uint(alen) {
		return 0, valNil, false
	}
	switch tb.arrayKind {
	case arrKindNum:
		for off, bits := range unsafe.Slice((*uint64)(tb.arrData), alen)[start:] {
			if bits != tagNil {
				return start + off + 1, tvalue{bits: bits}, true
			}
		}
	case arrKindAny:
		for off, v := range unsafe.Slice((*tvalue)(tb.arrData), alen)[start:] {
			if !v.isNil() {
				return start + off + 1, v, true
			}
		}
	case arrKindBool:
		for off, b := range unsafe.Slice((*uint8)(tb.arrData), alen)[start:] {
			if b != 0 {
				return start + off + 1, tvalue{bits: tagNil | uint64(b)}, true
			}
		}
	}
	return 0, valNil, false
}

func (tb *LTable) scanArrayFrom(start int) (tvalue, tvalue, uint8, int, bool) {
	if idx, v, ok := tb.scanArrayHoleV(start); ok {
		return valNumber(LNumber(idx)), v, iterSecArray, idx, true
	}
	return valNil, valNil, 0, 0, false
}

//go:noinline
func (tb *LTable) nextCursorV(key tvalue) (tvalue, tvalue, uint8, int, bool) {
	if key.isNil() {
		if rk, rv, sec, nextIdx, ok := tb.scanArrayFrom(0); ok {
			return rk, rv, sec, nextIdx, true
		}
		return tb.firstNonArrayCursorV()
	}

	if key.isNumber() {
		kv := key.number()
		if kv >= 1 && kv <= LNumber(tb.arrLen) {
			index := int(kv)
			if LNumber(index) == kv {
				if rk, rv, sec, nextIdx, ok := tb.scanArrayFrom(index); ok {
					return rk, rv, sec, nextIdx, true
				}
				return tb.firstNonArrayCursorV()
			}
		} else if tb.removedHigh > tb.arrLen && kv >= 1 && kv <= LNumber(tb.removedHigh) {
			// Continue traversal into hash/shape entries after table.remove shrinks arrLen
			// below the active key, ignoring any stale tombstones from before array growth.
			index := int(kv)
			if LNumber(index) == kv {
				return tb.firstNonArrayCursorV()
			}
		}
	}

	if rec := tb.record; rec != nil {
		if key.isString() {
			s := key.str()
			if slot, ok := rec.shape.lookup(s, hashString(s)); ok && (rec.everLive&(uint32(1)<<uint(slot))) != 0 {
				if tb.hashCount > 0 {
					slots := rec.slots
					for i := slot + 1; i < len(slots); i++ {
						if v := slots[i]; !v.isNil() {
							return rec.shape.keyVals[i], v, iterSecShape, i + 1, true
						}
					}
				}
				return valNil, valNil, 0, 0, false
			}
		}
		return valNil, valNil, 0, 0, false
	}

	if len(tb.nodes) > 0 {
		nodes := tb.nodes
		h := hashValue(key)
		mask := uint32(len(nodes) - 1)
		idx := h & mask
		for {
			n := &nodes[idx]
			if n.state == nodeEmpty {
				break
			}
			if n.hash == h && valRawEqual(n.key, key) {
				if tb.hashCount > 0 {
					for i := int(idx) + 1; i < len(nodes); i++ {
						if nodes[i].state == nodeLive {
							return nodes[i].key, nodes[i].val, iterSecHash, i + 1, true
						}
					}
				}
				return valNil, valNil, 0, 0, false
			}
			idx = (idx + 1) & mask
		}
	}
	return valNil, valNil, 0, 0, false
}

func (tb *LTable) nextV(key tvalue) (tvalue, tvalue) {
	rk, rv, _, _, _ := tb.nextCursorV(key)
	return rk, rv
}

// --- Public drop-in LTable API ---

func (tb *LTable) lenArraySparse() int {
	i, j := 0, tb.arrLen
	switch tb.arrayKind {
	case arrKindNum:
		arr := unsafe.Slice((*uint64)(tb.arrData), j)
		for j-i > 1 {
			m := int(uint(i+j) >> 1)
			if arr[m-1] == tagNil {
				j = m
			} else {
				i = m
			}
		}
	case arrKindAny:
		arr := unsafe.Slice((*tvalue)(tb.arrData), j)
		for j-i > 1 {
			m := int(uint(i+j) >> 1)
			if arr[m-1].isNil() {
				j = m
			} else {
				i = m
			}
		}
	case arrKindBool:
		arr := unsafe.Slice((*uint8)(tb.arrData), j)
		for j-i > 1 {
			m := int(uint(i+j) >> 1)
			if arr[m-1] == 0 {
				j = m
			} else {
				i = m
			}
		}
	}
	return i
}

// Len returns length of this LTable without using __len.
func (tb *LTable) Len() int {
	j := tb.arrLen
	if j > 0 && tb.arrayLastIsNil() {
		return tb.lenArraySparse()
	}
	if tb.intHashCount == 0 {
		return j
	}
	i := j
	j++
	for !tb.rawGetHashV(valNumber(LNumber(j))).isNil() {
		i = j
		j *= 2
		if j < 0 {
			i = 1
			for !tb.rawGetV(valNumber(LNumber(i))).isNil() {
				i++
			}
			return i - 1
		}
	}
	for j-i > 1 {
		m := int(uint(i+j) >> 1)
		if tb.rawGetHashV(valNumber(LNumber(m))).isNil() {
			j = m
		} else {
			i = m
		}
	}
	return i
}

// Append appends a given LValue to this LTable.
func (tb *LTable) Append(value LValue) {
	tb.appendV(valFromLValue(value))
}

// Insert inserts a given LValue at position `i` in this table.
func (tb *LTable) Insert(i int, value LValue) {
	tb.insertV(i, valFromLValue(value))
}

// MaxN returns a maximum number key that nil value does not exist before it.
func (tb *LTable) MaxN() int {
	max := 0
	if alen := tb.arrLen; alen > 0 {
		switch tb.arrayKind {
		case arrKindNum:
			arr := unsafe.Slice((*uint64)(tb.arrData), alen)
			for i := alen - 1; i >= 0; i-- {
				if arr[i] != tagNil {
					max = i + 1
					break
				}
			}
		case arrKindAny:
			arr := unsafe.Slice((*tvalue)(tb.arrData), alen)
			for i := alen - 1; i >= 0; i-- {
				if !arr[i].isNil() {
					max = i + 1
					break
				}
			}
		case arrKindBool:
			arr := unsafe.Slice((*uint8)(tb.arrData), alen)
			for i := alen - 1; i >= 0; i-- {
				if arr[i] != 0 {
					max = i + 1
					break
				}
			}
		}
	}
	if tb.intHashCount > 0 {
		for i := range tb.nodes {
			n := &tb.nodes[i]
			if n.state == nodeLive && n.key.isNumber() {
				num := n.key.number()
				if (n.flags&nodeFlagArrayEligible) != 0 || isArrayKey(num) {
					if num >= 1 && num < 9223372036854775808.0 && num <= LNumber(math.MaxInt) {
						if iv := int(num); iv > max && LNumber(iv) == num {
							max = iv
						}
					}
				}
			}
		}
	}
	return max
}

// Remove removes from this table the element at a given position.
func (tb *LTable) Remove(pos int) LValue {
	return valToLValue(tb.removeV(pos))
}

// RawSet sets a given LValue to a given index without the __newindex metamethod.
func (tb *LTable) RawSet(key LValue, value LValue) {
	tb.rawSetV(valFromLValue(key), valFromLValue(value))
}

// RawSetInt sets a given LValue at a position `key` without the __newindex metamethod.
func (tb *LTable) RawSetInt(key int, value LValue) {
	tb.rawSetIntV(key, valFromLValue(value))
}

// RawSetString sets a given LValue to a given string index without the __newindex metamethod.
func (tb *LTable) RawSetString(key string, value LValue) {
	tb.rawSetStringHashV(key, hashString(key), valFromLValue(value))
}

// RawSetH sets a given LValue to a given index without the __newindex metamethod.
func (tb *LTable) RawSetH(key LValue, value LValue) {
	if s, ok := key.(LString); ok {
		ks := string(s)
		tb.rawSetStringHashV(ks, hashString(ks), valFromLValue(value))
		return
	}
	tb.rawSetV(valFromLValue(key), valFromLValue(value))
}

// RawGet returns an LValue associated with a given key without __index metamethod.
func (tb *LTable) RawGet(key LValue) LValue {
	return valToLValue(tb.rawGetV(valFromLValue(key)))
}

// RawGetInt returns an LValue at position `key` without __index metamethod.
func (tb *LTable) RawGetInt(key int) LValue {
	if index := key - 1; uint(index) < uint(tb.arrLen) {
		switch tb.arrayKind {
		case arrKindNum:
			if bits := *(*uint64)(unsafe.Add(tb.arrData, uintptr(index)*unsafe.Sizeof(uint64(0)))); bits != tagNil {
				return LNumber(math.Float64frombits(bits))
			}
			return LNil
		case arrKindAny:
			return valToLValue(*(*tvalue)(unsafe.Add(tb.arrData, uintptr(index)*tvalueSize)))
		case arrKindBool:
			b := *(*uint8)(unsafe.Add(tb.arrData, uintptr(index)))
			if b == 2 {
				return LTrue
			}
			if b == 1 {
				return LFalse
			}
			return LNil
		}
	}
	if tb.intHashCount > 0 || (key < 1 && tb.hashCount > 0) {
		return valToLValue(tb.rawGetHashV(valNumber(LNumber(key))))
	}
	return LNil
}

// RawGetH returns an LValue associated with a given key without __index metamethod.
func (tb *LTable) RawGetH(key LValue) LValue {
	if s, sok := key.(LString); sok {
		ks := string(s)
		return valToLValue(tb.rawGetStringHashV(ks, hashString(ks)))
	}
	return valToLValue(tb.rawGetV(valFromLValue(key)))
}

// RawGetString returns an LValue associated with a given key without __index metamethod.
func (tb *LTable) RawGetString(key string) LValue {
	return valToLValue(tb.rawGetStringHashV(key, hashString(key)))
}

// ForEach iterates over this table of elements, yielding each in turn to a given function.
func (tb *LTable) ForEach(cb func(LValue, LValue)) {
	limit := tb.arrLen
	scanned := 0
	for i := 0; i < limit && i < tb.arrLen; i++ {
		scanned = i + 1
		if v := tb.arrayGetAt(i); !v.isNil() {
			cb(LNumber(i+1), valToLValue(v))
		}
	}
	if tb.hashCount > 0 {
		if rec := tb.record; rec != nil {
			keys := rec.shape.keys
			slots := rec.slots
			for i := 0; i < len(slots); i++ {
				if v := slots[i]; !v.isNil() {
					cb(LString(keys[i]), valToLValue(v))
				}
			}
			return
		}
		nodes := tb.nodes
		checkDup := scanned > 0 && tb.intHashCount > 0
		for i := range nodes {
			n := &nodes[i]
			if n.state == nodeLive {
				if checkDup && n.key.isNumber() {
					kv := n.key.number()
					if kv >= 1 && kv <= LNumber(scanned) && LNumber(int(kv)) == kv {
						continue
					}
				}
				cb(valToLValue(n.key), valToLValue(n.val))
			}
		}
	}
}

// Next is equivalent to lua_next ( http://www.lua.org/manual/5.1/manual.html#lua_next ).
func (tb *LTable) Next(key LValue) (LValue, LValue) {
	k, v := tb.nextV(valFromLValue(key))
	return valToLValue(k), valToLValue(v)
}
