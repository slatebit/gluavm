package lua

import (
	"math"
	"sync/atomic"
	"unsafe"
)

var globalTableICID uint64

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
	vi := ts.Tbl.rawGetIntV(i + 1)
	vj := ts.Tbl.rawGetIntV(j + 1)
	ts.Tbl.rawSetIntV(i+1, vj)
	ts.Tbl.rawSetIntV(j+1, vi)
}

func (ts tableSparseSorter) Less(i, j int) bool {
	vi := ts.Tbl.rawGetIntV(i + 1)
	vj := ts.Tbl.rawGetIntV(j + 1)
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
	return newLTableWithID(acap, hcap, atomic.AddUint64(&globalTableICID, 1))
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
		ver:       1,
		icID:      id,
		nomm:      0xff,
	}
	if acap != 0 {
		tb.array = make([]tvalue, 0, acap)
	}
	if hcap != 0 {
		tb.initNodes(nextPow2ForLoad(hcap))
	}
	return tb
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
					n.state = nodeDead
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
				tb.hashCount++
				tb.ver++
				tb.removedHigh = 0
				return uint32(firstTomb), false
			}
			if int(tb.hashUsed)+1 > len(nodes)-(len(nodes)>>2) {
				tb.rehashNodes()
				return tb.rawSetStringHashV(key, h, value)
			}
			n.key = valString(key)
			n.val = value
			n.hash = h
			n.state = nodeLive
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
				tb.rawSetHashV(key, value)
				return
			}
			n.key = key
			n.val = value
			n.hash = h
			n.state = nodeLive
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
	alen := len(tb.array)
	if index < alen {
		tb.array[index] = value
		return
	}
	if value.isNil() {
		if tb.intHashCount > 0 {
			tb.rawSetHashV(valNumber(LNumber(key)), valNil)
		}
		return
	}
	// If key already lives in tb.nodes, update in place so active pairs()/next()
	// cursors are never invalidated by migrating the key into tb.array.
	if tb.intHashCount > 0 && tb.updateExistingHashIntV(key, value) {
		return
	}
	limit := alen * 2
	if limit < defaultArrayCap {
		limit = defaultArrayCap
	}
	if cap(tb.array) > limit {
		limit = cap(tb.array)
	}
	if key > limit {
		tb.rawSetHashV(valNumber(LNumber(key)), value)
		return
	}
	if tb.array == nil {
		initCap := defaultArrayCap
		if key > initCap {
			initCap = key
		}
		tb.array = make([]tvalue, 0, initCap)
	}
	if tb.intHashCount > 0 {
		for i := alen; i < index; i++ {
			if dv, ok := tb.rawPopHashV(valNumber(LNumber(i + 1))); ok {
				tb.array = append(tb.array, dv)
			} else {
				tb.array = append(tb.array, valNil)
			}
		}
		tb.rawPopHashV(valNumber(LNumber(key)))
		tb.array = append(tb.array, value)
		if len(tb.array) >= tb.removedHigh {
			tb.removedHigh = 0
		}
		return
	}
	if index == alen {
		tb.array = append(tb.array, value)
	} else {
		for i := alen; i < index; i++ {
			tb.array = append(tb.array, valNil)
		}
		tb.array = append(tb.array, value)
	}
	if len(tb.array) >= tb.removedHigh {
		tb.removedHigh = 0
	}
}

func (tb *LTable) rawGetV(key tvalue) tvalue {
	if key.ptr == nil {
		if key.bits < tagNil {
			n := key.number()
			idx := int(n) - 1
			if LNumber(idx+1) == n && uint(idx) < uint(len(tb.array)) {
				return tb.array[idx]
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
			idx := int(n) - 1
			if LNumber(idx+1) == n && uint(idx) < uint(len(tb.array)) {
				tb.array[idx] = value
				return
			}
			if isArrayKey(n) {
				tb.setArrayIntV(int(n), value)
				return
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
	if uint(index) < uint(len(tb.array)) {
		return tb.array[index]
	}
	if tb.intHashCount > 0 || (key < 1 && tb.hashCount > 0) {
		return tb.rawGetHashV(valNumber(LNumber(key)))
	}
	return valNil
}

func (tb *LTable) rawSetIntV(key int, value tvalue) {
	if index := key - 1; uint(index) < uint(len(tb.array)) {
		tb.array[index] = value
		return
	}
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
	if tb.intHashCount > 0 || len(tb.array)+1 >= MaxArrayIndex {
		tb.rawSetIntV(tb.Len()+1, value)
		return
	}
	if tb.array == nil {
		tb.array = make([]tvalue, 0, defaultArrayCap)
	}
	if len(tb.array) == 0 || !tb.array[len(tb.array)-1].isNil() {
		tb.array = append(tb.array, value)
		if len(tb.array) >= tb.removedHigh {
			tb.removedHigh = 0
		}
	} else {
		tb.array[tb.Len()] = value
	}
}

func (tb *LTable) insertV(i int, value tvalue) {
	if tb.intHashCount > 0 || len(tb.array)+1 >= MaxArrayIndex || (len(tb.array) > 0 && tb.array[len(tb.array)-1].isNil()) {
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
	if tb.array == nil {
		tb.array = make([]tvalue, 0, defaultArrayCap)
	}
	if i > len(tb.array) {
		tb.rawSetIntV(i, value)
		return
	}
	if i <= 0 {
		tb.rawSetV(valNumber(LNumber(i)), value)
		return
	}
	i--
	tb.array = append(tb.array, valNil)
	copy(tb.array[i+1:], tb.array[i:])
	tb.array[i] = value
	if len(tb.array) >= tb.removedHigh {
		tb.removedHigh = 0
	}
}

func (tb *LTable) removeV(pos int) tvalue {
	n := tb.Len()
	if n == 0 || pos > n {
		return valNil
	}
	if pos <= 0 || pos == n {
		if n == len(tb.array) {
			oldval := tb.array[n-1]
			tb.array[n-1] = valNil
			tb.array = tb.array[:n-1]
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
	if tb.intHashCount == 0 && n <= len(tb.array) {
		oldval := tb.array[pos-1]
		copy(tb.array[pos-1:n-1], tb.array[pos:n])
		tb.array[n-1] = valNil
		if n == len(tb.array) {
			tb.array = tb.array[:n-1]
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
	if n == len(tb.array) {
		tb.array[n-1] = valNil
		tb.array = tb.array[:n-1]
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

//go:noinline
func (tb *LTable) nextCursorV(key tvalue) (tvalue, tvalue, uint8, int, bool) {
	if key.isNil() {
		for i := 0; i < len(tb.array); i++ {
			if v := tb.array[i]; !v.isNil() {
				return valNumber(LNumber(i + 1)), v, iterSecArray, i + 1, true
			}
		}
		return tb.firstNonArrayCursorV()
	}

	if key.isNumber() {
		kv := key.number()
		if kv >= 1 && kv <= LNumber(len(tb.array)) {
			index := int(kv)
			if LNumber(index) == kv {
				for ; index < len(tb.array); index++ {
					if v := tb.array[index]; !v.isNil() {
						return valNumber(LNumber(index + 1)), v, iterSecArray, index + 1, true
					}
				}
				return tb.firstNonArrayCursorV()
			}
		} else if tb.removedHigh > len(tb.array) && kv >= 1 && kv <= LNumber(tb.removedHigh) {
			// Continue traversal into hash/shape entries after table.remove shrinks tb.array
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
	arr := tb.array
	i, j := 0, len(arr)
	for j-i > 1 {
		m := int(uint(i+j) >> 1)
		if arr[m-1].isNil() {
			j = m
		} else {
			i = m
		}
	}
	return i
}

// Len returns length of this LTable without using __len.
func (tb *LTable) Len() int {
	j := len(tb.array)
	if j > 0 && tb.array[j-1].isNil() {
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
	if tb.array != nil {
		for i := len(tb.array) - 1; i >= 0; i-- {
			if !tb.array[i].isNil() {
				max = i + 1
				break
			}
		}
	}
	if tb.intHashCount > 0 {
		for i := range tb.nodes {
			n := &tb.nodes[i]
			if n.state == nodeLive && n.key.isNumber() {
				num := n.key.number()
				if isArrayKey(num) {
					if iv := int(num); iv > max {
						max = iv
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
	return valToLValue(tb.rawGetIntV(key))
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
	arr := tb.array
	for i := 0; i < len(arr); i++ {
		if v := arr[i]; !v.isNil() {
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
		for i := range nodes {
			n := &nodes[i]
			if n.state == nodeLive {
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
