package lua

import (
	"math"
	"sync/atomic"
	"unsafe"
)

var globalTableICID uint64

const defaultArrayCap = 32
const defaultHashCap = 8

// Negative metamethod cache bitmask flags (inspired by LuaJIT's GCtab.nomm).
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

func strEqFast(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 || unsafe.StringData(a) == unsafe.StringData(b) {
		return true
	}
	return a == b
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
		tb.initStrNodes(nextPow2ForLoad(hcap))
	}
	return tb
}

func (tb *LTable) initStrNodes(size int) {
	tb.strNodes = make([]strNode, size)
	tb.strMask = uint32(size - 1)
	tb.strCount = 0
	tb.strUsed = 0
	tb.ver++
}

func (tb *LTable) initAnyNodes(size int) {
	tb.anyNodes = make([]anyNode, size)
	tb.anyMask = uint32(size - 1)
	tb.anyCount = 0
	tb.anyUsed = 0
	tb.ver++
}

//go:noinline
func (tb *LTable) rehashStr() {
	old := tb.strNodes
	newCap := len(old) * 2
	if newCap < 4 {
		newCap = 4
	} else if int(tb.strCount)*2 < len(old) {
		newCap = len(old)
	}
	tb.initStrNodes(newCap)
	nodes := tb.strNodes
	mask := tb.strMask
	for i := range old {
		on := &old[i]
		if on.state == nodeLive {
			idx := on.hash & mask
			for nodes[idx].state != nodeEmpty {
				idx = (idx + 1) & mask
			}
			nodes[idx] = *on
			tb.strCount++
			tb.strUsed++
		}
	}
}

//go:noinline
func (tb *LTable) rehashAny() {
	old := tb.anyNodes
	newCap := len(old) * 2
	if newCap < 4 {
		newCap = 4
	} else if int(tb.anyCount)*2 < len(old) {
		newCap = len(old)
	}
	tb.initAnyNodes(newCap)
	nodes := tb.anyNodes
	mask := tb.anyMask
	for i := range old {
		on := &old[i]
		if on.state == nodeLive {
			idx := on.hash & mask
			for nodes[idx].state != nodeEmpty {
				idx = (idx + 1) & mask
			}
			nodes[idx] = *on
			tb.anyCount++
			tb.anyUsed++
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
	nodes := tb.strNodes
	if len(nodes) == 0 {
		return valNil
	}
	mask := tb.strMask
	idx := h & mask
	for {
		n := &nodes[idx]
		st := n.state
		if st == nodeEmpty {
			return valNil
		}
		if n.hash == h && strEqFast(n.key, key) {
			if st == nodeLive {
				return n.val
			}
			return valNil
		}
		idx = (idx + 1) & mask
	}
}

// rawGetStringHashIC looks up key and returns (val, slot, hit).
func (tb *LTable) rawGetStringHashIC(key string, h uint32) (tvalue, uint32, bool) {
	nodes := tb.strNodes
	if len(nodes) == 0 {
		return valNil, 0, false
	}
	mask := tb.strMask
	idx := h & mask
	for {
		n := &nodes[idx]
		st := n.state
		if st == nodeEmpty {
			return valNil, 0, false
		}
		if n.hash == h && strEqFast(n.key, key) {
			if st == nodeLive {
				return n.val, idx, true
			}
			return valNil, 0, false
		}
		idx = (idx + 1) & mask
	}
}

// rawSetStringHashV writes value and returns (slot, existed), where existed is
// true only when updating an already-live slot in-place without changing tb.ver.
func (tb *LTable) rawSetStringHashV(key string, h uint32, value tvalue) (uint32, bool) {
	if len(key) >= 4 && key[0] == '_' && key[1] == '_' {
		if flag := fastMMFlag(key); flag != 0 {
			if value.isNil() {
				tb.nomm |= flag
			} else {
				tb.nomm &^= flag
			}
		}
	}
	if value.isNil() {
		nodes := tb.strNodes
		if len(nodes) == 0 {
			return 0, false
		}
		mask := tb.strMask
		idx := h & mask
		for {
			n := &nodes[idx]
			st := n.state
			if st == nodeEmpty {
				return 0, false
			}
			if n.hash == h && strEqFast(n.key, key) {
				if st == nodeLive {
					n.state = nodeDead
					n.val = valNil
					tb.strCount--
					tb.ver++
					if tb.strCount == 0 {
						if tb.strUsed == 1 {
							tb.strCleared = 1
							tb.strDelHash = h
						} else {
							tb.strCleared = 2
							tb.strDelHash = 0
						}
						tb.strNodes = nil
						tb.strMask = 0
						tb.strUsed = 0
					}
				}
				return 0, false
			}
			idx = (idx + 1) & mask
		}
	}
	nodes := tb.strNodes
	if len(nodes) == 0 {
		tb.initStrNodes(4)
		nodes = tb.strNodes
	}
	tb.strCleared = 0
	mask := tb.strMask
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
				tb.strCount++
				tb.ver++
				tb.removedHigh = 0
				return uint32(firstTomb), false
			}
			if int(tb.strUsed)+1 > len(nodes)-(len(nodes)>>2) {
				tb.rehashStr()
				return tb.rawSetStringHashV(key, h, value)
			}
			n.key = key
			n.val = value
			n.hash = h
			n.state = nodeLive
			tb.strCount++
			tb.strUsed++
			tb.ver++
			tb.removedHigh = 0
			return idx, false
		}
		if n.hash == h && strEqFast(n.key, key) {
			existed := st == nodeLive
			if !existed {
				n.state = nodeLive
				tb.strCount++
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

func (tb *LTable) rawGetAnyV(key tvalue) tvalue {
	nodes := tb.anyNodes
	if len(nodes) == 0 {
		return valNil
	}
	h := hashValue(key)
	mask := tb.anyMask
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

func (tb *LTable) rawPopAnyV(key tvalue) (tvalue, bool) {
	nodes := tb.anyNodes
	if len(nodes) == 0 {
		return valNil, false
	}
	h := hashValue(key)
	mask := tb.anyMask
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
			n.state = nodeDead
			n.key = valNil
			n.hash = 0
			n.val = valNil
			tb.anyCount--
			tb.ver++
			if tb.anyCount == 0 {
				tb.anyNodes = nil
				tb.anyMask = 0
				tb.anyUsed = 0
			}
			return v, true
		}
		idx = (idx + 1) & mask
	}
}

func (tb *LTable) rawSetAnyV(key tvalue, value tvalue) {
	if key.ptr == nil && key.bits == 0x8000000000000000 {
		key.bits = 0
	}
	h := hashValue(key)
	if value.isNil() {
		nodes := tb.anyNodes
		if len(nodes) == 0 {
			return
		}
		mask := tb.anyMask
		idx := h & mask
		for {
			n := &nodes[idx]
			st := n.state
			if st == nodeEmpty {
				return
			}
			if n.hash == h && valRawEqual(n.key, key) {
				if st == nodeLive {
					n.state = nodeDead
					n.val = valNil
					tb.anyCount--
					tb.ver++
					if tb.anyCount == 0 {
						hasScalarNumTomb := false
						for i := range nodes {
							if nodes[i].state == nodeDead {
								if nodes[i].key.ptr != nil {
									nodes[i].key = valNil
									nodes[i].hash = 0
								} else if nodes[i].key.isNumber() && isInteger(nodes[i].key.number()) {
									hasScalarNumTomb = true
								}
							}
						}
						if !hasScalarNumTomb {
							tb.anyNodes = nil
							tb.anyMask = 0
							tb.anyUsed = 0
						}
					}
				}
				return
			}
			idx = (idx + 1) & mask
		}
	}
	nodes := tb.anyNodes
	if len(nodes) == 0 {
		tb.initAnyNodes(4)
		nodes = tb.anyNodes
	}
	mask := tb.anyMask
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
				tb.anyCount++
				tb.ver++
				tb.removedHigh = 0
				tb.strCleared = 0
				return
			}
			if int(tb.anyUsed)+1 > len(nodes)-(len(nodes)>>2) {
				tb.rehashAny()
				tb.rawSetAnyV(key, value)
				return
			}
			n.key = key
			n.val = value
			n.hash = h
			n.state = nodeLive
			tb.anyCount++
			tb.anyUsed++
			tb.ver++
			tb.removedHigh = 0
			tb.strCleared = 0
			return
		}
		if n.hash == h && valRawEqual(n.key, key) {
			if st != nodeLive {
				n.state = nodeLive
				tb.anyCount++
				tb.ver++
				tb.removedHigh = 0
				tb.strCleared = 0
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

func (tb *LTable) updateExistingAnyIntV(key int, value tvalue) bool {
	nodes := tb.anyNodes
	if len(nodes) == 0 {
		return false
	}
	k := valNumber(LNumber(key))
	h := hashValue(k)
	mask := tb.anyMask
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
		if tb.anyCount > 0 {
			tb.rawSetAnyV(valNumber(LNumber(key)), valNil)
		}
		return
	}
	// If key already lives in anyNodes, update in place so active pairs()/next()
	// cursors are never invalidated by migrating the key into tb.array.
	if tb.anyCount > 0 && tb.updateExistingAnyIntV(key, value) {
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
		tb.rawSetAnyV(valNumber(LNumber(key)), value)
		return
	}
	if tb.array == nil {
		initCap := defaultArrayCap
		if key > initCap {
			initCap = key
		}
		tb.array = make([]tvalue, 0, initCap)
	}
	if tb.anyCount > 0 {
		for i := alen; i < index; i++ {
			if dv, ok := tb.rawPopAnyV(valNumber(LNumber(i + 1))); ok {
				tb.array = append(tb.array, dv)
			} else {
				tb.array = append(tb.array, valNil)
			}
		}
		tb.rawPopAnyV(valNumber(LNumber(key)))
		tb.array = append(tb.array, value)
		if len(tb.array) >= tb.removedHigh {
			tb.removedHigh = 0
		}
		return
	}
	if len(tb.anyNodes) > 0 {
		tb.anyNodes = nil
		tb.anyMask = 0
		tb.anyUsed = 0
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
		return tb.rawGetAnyV(key)
	}
	if (key.bits & tagPtrMask) == tagString {
		s := key.str()
		return tb.rawGetStringHashV(s, hashString(s))
	}
	return tb.rawGetAnyV(key)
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
		tb.rawSetAnyV(key, value)
		return
	}
	if (key.bits & tagPtrMask) == tagString {
		s := key.str()
		tb.rawSetStringHashV(s, hashString(s), value)
		return
	}
	tb.rawSetAnyV(key, value)
}

func (tb *LTable) rawGetIntV(key int) tvalue {
	index := key - 1
	if uint(index) < uint(len(tb.array)) {
		return tb.array[index]
	}
	if tb.anyCount > 0 {
		return tb.rawGetAnyV(valNumber(LNumber(key)))
	}
	return valNil
}

func (tb *LTable) rawSetIntV(key int, value tvalue) {
	if index := key - 1; uint(index) < uint(len(tb.array)) {
		tb.array[index] = value
		return
	}
	if key < 1 || key >= MaxArrayIndex {
		tb.rawSetAnyV(valNumber(LNumber(key)), value)
		return
	}
	tb.setArrayIntV(key, value)
}

func (tb *LTable) appendV(value tvalue) {
	if value.isNil() {
		return
	}
	if tb.anyCount > 0 || len(tb.array)+1 >= MaxArrayIndex {
		tb.rawSetIntV(tb.Len()+1, value)
		return
	}
	if tb.array == nil {
		tb.array = make([]tvalue, 0, defaultArrayCap)
	}
	if len(tb.anyNodes) > 0 {
		tb.anyNodes = nil
		tb.anyMask = 0
		tb.anyUsed = 0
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
	if tb.anyCount > 0 || len(tb.array)+1 >= MaxArrayIndex || (len(tb.array) > 0 && tb.array[len(tb.array)-1].isNil()) {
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
	if len(tb.anyNodes) > 0 {
		tb.anyNodes = nil
		tb.anyMask = 0
		tb.anyUsed = 0
	}
	i -= 1
	tb.array = append(tb.array, valNil)
	copy(tb.array[i+1:], tb.array[i:])
	tb.array[i] = value
	if len(tb.array) >= tb.removedHigh {
		tb.removedHigh = 0
	}
}

func (tb *LTable) removeV(pos int) tvalue {
	if tb.anyCount > 0 {
		n := tb.Len()
		if n == 0 || pos > n {
			return valNil
		}
		if pos <= 0 || pos == n {
			oldval := tb.rawGetIntV(n)
			tb.rawSetIntV(n, valNil)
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
		tb.rawSetIntV(n, valNil)
		if n == len(tb.array) {
			tb.array = tb.array[:n-1]
			if n > tb.removedHigh {
				tb.removedHigh = n
			}
			tb.ver++
		}
		return oldval
	}
	if tb.array == nil {
		return valNil
	}
	larray := len(tb.array)
	if larray == 0 {
		return valNil
	}
	if tb.array[larray-1].isNil() {
		n := tb.Len()
		if n == 0 || pos > n {
			return valNil
		}
		if pos <= 0 || pos == n {
			oldval := tb.array[n-1]
			tb.array[n-1] = valNil
			return oldval
		}
		oldval := tb.array[pos-1]
		copy(tb.array[pos-1:n-1], tb.array[pos:n])
		tb.array[n-1] = valNil
		return oldval
	}
	i := pos - 1
	oldval := valNil
	switch {
	case i >= larray:
		// nothing to do
	case i == larray-1 || i < 0:
		oldval = tb.array[larray-1]
		tb.array[larray-1] = valNil
		tb.array = tb.array[:larray-1]
		if larray > tb.removedHigh {
			tb.removedHigh = larray
		}
		tb.ver++
	default:
		oldval = tb.array[i]
		copy(tb.array[i:], tb.array[i+1:])
		tb.array[larray-1] = valNil
		tb.array = tb.array[:larray-1]
		if larray > tb.removedHigh {
			tb.removedHigh = larray
		}
		tb.ver++
	}
	return oldval
}

//go:noinline
func (tb *LTable) nextCursorV(key tvalue) (tvalue, tvalue, uint8, int, bool) {
	if key.isNil() {
		for i := 0; i < len(tb.array); i++ {
			if v := tb.array[i]; !v.isNil() {
				return valNumber(LNumber(i + 1)), v, iterSecArray, i + 1, true
			}
		}
		if tb.strCount > 0 {
			for i := range tb.strNodes {
				if tb.strNodes[i].state == nodeLive {
					return valString(tb.strNodes[i].key), tb.strNodes[i].val, iterSecStr, i + 1, true
				}
			}
		}
		if tb.anyCount > 0 {
			for i := range tb.anyNodes {
				if tb.anyNodes[i].state == nodeLive {
					return tb.anyNodes[i].key, tb.anyNodes[i].val, iterSecAny, i + 1, true
				}
			}
		}
		return valNil, valNil, 0, 0, false
	}

	if key.isString() {
		nodes := tb.strNodes
		if len(nodes) > 0 {
			s := key.str()
			h := hashString(s)
			mask := tb.strMask
			idx := h & mask
			for {
				n := &nodes[idx]
				if n.state == nodeEmpty {
					break
				}
				if n.hash == h && strEqFast(n.key, s) {
					if tb.strCount > 0 {
						for i := int(idx) + 1; i < len(nodes); i++ {
							if nodes[i].state == nodeLive {
								return valString(nodes[i].key), nodes[i].val, iterSecStr, i + 1, true
							}
						}
					}
					if tb.anyCount > 0 {
						for i := range tb.anyNodes {
							if tb.anyNodes[i].state == nodeLive {
								return tb.anyNodes[i].key, tb.anyNodes[i].val, iterSecAny, i + 1, true
							}
						}
					}
					return valNil, valNil, 0, 0, false
				}
				idx = (idx + 1) & mask
			}
		} else if tb.strCleared != 0 && tb.anyCount > 0 {
			if tb.strCleared == 2 || hashString(key.str()) == tb.strDelHash {
				for i := range tb.anyNodes {
					if tb.anyNodes[i].state == nodeLive {
						return tb.anyNodes[i].key, tb.anyNodes[i].val, iterSecAny, i + 1, true
					}
				}
			}
		}
		return valNil, valNil, 0, 0, false
	}

	if key.isNumber() {
		kv := key.number()
		if isInteger(kv) {
			index := int(kv)
			if index >= 1 && index <= len(tb.array) {
				for ; index < len(tb.array); index++ {
					if v := tb.array[index]; !v.isNil() {
						return valNumber(LNumber(index + 1)), v, iterSecArray, index + 1, true
					}
				}
				if tb.strCount > 0 {
					for i := range tb.strNodes {
						if tb.strNodes[i].state == nodeLive {
							return valString(tb.strNodes[i].key), tb.strNodes[i].val, iterSecStr, i + 1, true
						}
					}
				}
				if tb.anyCount > 0 {
					for i := range tb.anyNodes {
						if tb.anyNodes[i].state == nodeLive {
							return tb.anyNodes[i].key, tb.anyNodes[i].val, iterSecAny, i + 1, true
						}
					}
				}
				return valNil, valNil, 0, 0, false
			}
		}
	}

	if len(tb.anyNodes) > 0 {
		nodes := tb.anyNodes
		h := hashValue(key)
		mask := tb.anyMask
		idx := h & mask
		for {
			n := &nodes[idx]
			if n.state == nodeEmpty {
				break
			}
			if n.hash == h && valRawEqual(n.key, key) {
				if tb.anyCount > 0 {
					for i := int(idx) + 1; i < len(nodes); i++ {
						if nodes[i].state == nodeLive {
							return nodes[i].key, nodes[i].val, iterSecAny, i + 1, true
						}
					}
				}
				return valNil, valNil, 0, 0, false
			}
			idx = (idx + 1) & mask
		}
	}
	// If key was an array key removed via table.remove (shrinking len(tb.array) below key),
	// continue traversal into strNodes and anyNodes rather than terminating early.
	if tb.removedHigh > len(tb.array) && key.isNumber() {
		kv := key.number()
		if isInteger(kv) {
			index := int(kv)
			if index > len(tb.array) && index <= tb.removedHigh {
				if tb.strCount > 0 {
					for i := range tb.strNodes {
						if tb.strNodes[i].state == nodeLive {
							return valString(tb.strNodes[i].key), tb.strNodes[i].val, iterSecStr, i + 1, true
						}
					}
				}
				if tb.anyCount > 0 {
					for i := range tb.anyNodes {
						if tb.anyNodes[i].state == nodeLive {
							return tb.anyNodes[i].key, tb.anyNodes[i].val, iterSecAny, i + 1, true
						}
					}
				}
			}
		}
	}
	return valNil, valNil, 0, 0, false
}

func (tb *LTable) nextV(key tvalue) (tvalue, tvalue) {
	rk, rv, _, _, _ := tb.nextCursorV(key)
	return rk, rv
}

// --- Public drop-in LTable API ---

// Len returns length of this LTable without using __len.
func (tb *LTable) Len() int {
	j := len(tb.array)
	if j > 0 && tb.array[j-1].isNil() {
		i := 0
		for j-i > 1 {
			m := int(uint(i+j) >> 1)
			if tb.array[m-1].isNil() {
				j = m
			} else {
				i = m
			}
		}
		return i
	}
	if tb.anyCount == 0 {
		return j
	}
	i := j
	j++
	for !tb.rawGetAnyV(valNumber(LNumber(j))).isNil() {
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
		if tb.rawGetAnyV(valNumber(LNumber(m))).isNil() {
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
	if tb.anyCount > 0 {
		for i := range tb.anyNodes {
			n := &tb.anyNodes[i]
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
	if tb.strCount > 0 {
		snodes := tb.strNodes
		for i := range snodes {
			n := &snodes[i]
			if n.state == nodeLive {
				cb(LString(n.key), valToLValue(n.val))
			}
		}
	}
	if tb.anyCount > 0 {
		anodes := tb.anyNodes
		for i := range anodes {
			n := &anodes[i]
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

// Ensure math import used when needed
var _ = math.IsNaN
