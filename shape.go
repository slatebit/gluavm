package lua

import (
	"strconv"
	"strings"
	"sync/atomic"
)

var globalShapeID uint64

const (
	maxRecordFields      = 32 // fits in everLive uint32 bitmask
	maxBatchRecordFields = 8  // limits per-function frame growth from batch temp slots
	maxRecordKeyLen      = 64

	recConstNil   = -1
	recConstFalse = -2
	recConstTrue  = -3
)

// RecordMode specifies how OP_NEWRECORD initializes a Shape-backed record table.
// Zero (recModeInvalid) is reserved to reject uninitialized or incompatible gob payloads.
type RecordMode uint8

const (
	recModeInvalid RecordMode = iota
	recModeBatch              // copy R(A+1..A+depth) from provably non-reentrant expressions
	recModeConst              // copy immutable constant template values in one shot
	recModeEmpty              // allocate Shape table with valNil slots before evaluating dynamic fields
)

// RecordLayout describes a compile-time constant-string record table literal.
// Exported fields preserve gob serialization compatibility on FunctionProto.
// Callers decoding a gob-encoded FunctionProto must decode into a fresh zero-value FunctionProto.
type RecordLayout struct {
	Keys      []string
	ConstIdxs []int // populated only when Mode == recModeConst
	Mode      RecordMode
}

// tableShape is an immutable field layout shared by record tables compiled
// within the same compilation unit (or deserialized FunctionProto tree).
type tableShape struct {
	id      uint64
	depth   uint16
	mmMask  uint8    // bitmask of fast metamethod keys present in keys
	keys    []string // cloned immutable strings; index is slot
	keyVals []tvalue // precomputed valString(keys[i]) for zero-overhead iteration & migration
	hashes  []uint32 // precomputed hashString(keys[i])
	slotMap []uint8  // non-nil when depth > 4; len = nextPow2ForLoad(depth); 0=empty, v=slot+1
}

// shapeStorage holds the compact field values for a table in Shape mode.
// shapeID is immutable and non-zero for the lifetime of the storage; per-slot
// nil values are checked directly on access so objects with optional nil fields
// retain full Shape IC hits on all live fields.
type shapeStorage struct {
	shape    *tableShape
	shapeID  uint64
	slots    []tvalue
	everLive uint32 // bit i is set iff slot i has ever held a non-nil value
}

// Single-allocation wrappers combining shapeStorage header and fixed-capacity slots.
type shapeStorage4 struct {
	shapeStorage
	buf [4]tvalue
}

type shapeStorage8 struct {
	shapeStorage
	buf [8]tvalue
}

type shapeStorage16 struct {
	shapeStorage
	buf [16]tvalue
}

type shapeStorage32 struct {
	shapeStorage
	buf [32]tvalue
}

// recordSpec is the runtime-cached descriptor for an OP_NEWRECORD site.
type recordSpec struct {
	shape    *tableShape
	values   []tvalue // non-nil only when mode == recModeConst
	liveMask uint32
	liveCnt  uint32
	nomm     uint8
	mode     RecordMode
}

// shapeInterner deduplicates identical key-sequence layouts within a single
// compilation unit or gob-decoded FunctionProto tree. Its map is allocated
// lazily on first use so scripts without record literals pay zero overhead.
type shapeInterner struct {
	shapes map[string]*tableShape
	buf    []byte
}

func newShapeInterner() *shapeInterner {
	return &shapeInterner{}
}

func (si *shapeInterner) keyFor(keys []string) string {
	si.buf = si.buf[:0]
	for _, k := range keys {
		si.buf = strconv.AppendInt(si.buf, int64(len(k)), 10)
		si.buf = append(si.buf, ':')
		si.buf = append(si.buf, k...)
	}
	return string(si.buf)
}

func (si *shapeInterner) registerExisting(sh *tableShape) {
	if sh == nil {
		return
	}
	if si.shapes == nil {
		si.shapes = make(map[string]*tableShape, 8)
	}
	k := si.keyFor(sh.keys)
	if _, exists := si.shapes[k]; !exists {
		si.shapes[k] = sh
	}
}

func (si *shapeInterner) intern(keys []string) *tableShape {
	k := si.keyFor(keys)
	if si.shapes != nil {
		if sh, ok := si.shapes[k]; ok {
			return sh
		}
	} else {
		si.shapes = make(map[string]*tableShape, 8)
	}
	sh := buildTableShape(keys)
	si.shapes[k] = sh
	return sh
}

func recordLayoutDedupKey(buf []byte, mode RecordMode, keys []string, constIdxs []int) []byte {
	buf = buf[:0]
	buf = append(buf, byte(mode))
	for _, k := range keys {
		buf = strconv.AppendInt(buf, int64(len(k)), 10)
		buf = append(buf, ':')
		buf = append(buf, k...)
	}
	if mode == recModeConst {
		buf = append(buf, '|')
		for _, cidx := range constIdxs {
			buf = strconv.AppendInt(buf, int64(cidx), 10)
			buf = append(buf, ',')
		}
	}
	return buf
}

func buildTableShape(keys []string) *tableShape {
	depth := len(keys)
	cloned := make([]string, depth)
	keyVals := make([]tvalue, depth)
	hashes := make([]uint32, depth)
	var mmMask uint8
	for i, k := range keys {
		ck := strings.Clone(k)
		cloned[i] = ck
		keyVals[i] = valString(ck)
		hashes[i] = hashString(ck)
		if len(ck) >= 4 && ck[0] == '_' && ck[1] == '_' {
			mmMask |= fastMMFlag(ck)
		}
	}
	var slotMap []uint8
	if depth > 4 {
		size := nextPow2ForLoad(depth)
		slotMap = make([]uint8, size)
		mask := uint32(size - 1)
		for i := 0; i < depth; i++ {
			idx := hashes[i] & mask
			for slotMap[idx] != 0 {
				idx = (idx + 1) & mask
			}
			slotMap[idx] = uint8(i + 1)
		}
	}
	return &tableShape{
		id:      atomic.AddUint64(&globalShapeID, 1),
		depth:   uint16(depth),
		mmMask:  mmMask,
		keys:    cloned,
		keyVals: keyVals,
		hashes:  hashes,
		slotMap: slotMap,
	}
}

func (sh *tableShape) lookup(key string, h uint32) (int, bool) {
	if sh.slotMap == nil {
		hashes := sh.hashes
		keys := sh.keys
		for i, kh := range hashes {
			if kh == h && keys[i] == key {
				return i, true
			}
		}
		return 0, false
	}
	slotMap := sh.slotMap
	mask := uint32(len(slotMap) - 1)
	idx := h & mask
	for {
		v := slotMap[idx]
		if v == 0 {
			return 0, false
		}
		slot := int(v - 1)
		if sh.hashes[slot] == h && sh.keys[slot] == key {
			return slot, true
		}
		idx = (idx + 1) & mask
	}
}

func newShapeStorage(sh *tableShape) *shapeStorage {
	depth := int(sh.depth)
	switch {
	case depth <= 4:
		s := &shapeStorage4{}
		s.shape = sh
		s.shapeID = sh.id
		s.slots = s.buf[:depth]
		return &s.shapeStorage
	case depth <= 8:
		s := &shapeStorage8{}
		s.shape = sh
		s.shapeID = sh.id
		s.slots = s.buf[:depth]
		return &s.shapeStorage
	case depth <= 16:
		s := &shapeStorage16{}
		s.shape = sh
		s.shapeID = sh.id
		s.slots = s.buf[:depth]
		return &s.shapeStorage
	default:
		s := &shapeStorage32{}
		s.shape = sh
		s.shapeID = sh.id
		s.slots = s.buf[:depth]
		return &s.shapeStorage
	}
}

func (ls *LState) newRecordTableEmpty(spec *recordSpec) *LTable {
	rec := newShapeStorage(spec.shape)
	slots := rec.slots
	for i := range slots {
		slots[i] = valNil
	}
	return &LTable{
		Metatable: LNil,
		record:    rec,
		hashCount: 0,
		nomm:      0xff,
		ver:       1,
		icID:      ls.nextTableICID(),
	}
}

func (ls *LState) newRecordTableConst(spec *recordSpec) *LTable {
	rec := newShapeStorage(spec.shape)
	copy(rec.slots, spec.values)
	rec.everLive = spec.liveMask
	return &LTable{
		Metatable: LNil,
		record:    rec,
		hashCount: spec.liveCnt,
		nomm:      spec.nomm,
		ver:       1,
		icID:      ls.nextTableICID(),
	}
}

func (ls *LState) newRecordTableBatch(spec *recordSpec, src []tvalue) *LTable {
	sh := spec.shape
	depth := int(sh.depth)
	rec := newShapeStorage(sh)
	slots := rec.slots
	var liveMask uint32
	var liveCnt uint32
	for i := 0; i < depth; i++ {
		v := src[i]
		slots[i] = v
		if !v.isNil() {
			liveMask |= uint32(1) << uint(i)
			liveCnt++
		}
	}
	nomm := uint8(0xff)
	if sh.mmMask != 0 {
		if liveCnt == uint32(depth) {
			nomm &^= sh.mmMask
		} else {
			for i := 0; i < depth; i++ {
				if (liveMask & (uint32(1) << uint(i))) != 0 {
					k := sh.keys[i]
					if len(k) >= 4 && k[0] == '_' && k[1] == '_' {
						nomm &^= fastMMFlag(k)
					}
				}
			}
		}
	}
	rec.everLive = liveMask
	return &LTable{
		Metatable: LNil,
		record:    rec,
		hashCount: liveCnt,
		nomm:      nomm,
		ver:       1,
		icID:      ls.nextTableICID(),
	}
}

func (fp *FunctionProto) initRecordSpecs(intern *shapeInterner) {
	if len(fp.RecordLayouts) == 0 {
		fp.recordSpecs = nil
		return
	}
	if intern == nil {
		intern = newShapeInterner()
	}
	specs := make([]recordSpec, len(fp.RecordLayouts))
	for i := range fp.RecordLayouts {
		// Read-only access to exported RecordLayouts: never mutate exported fields
		// during lazy cache initialization (concurrent readers may inspect them).
		layout := &fp.RecordLayouts[i]
		depth := len(layout.Keys)
		if depth == 0 || depth > maxRecordFields {
			panic("invalid RecordLayout depth")
		}
		for j, k := range layout.Keys {
			if len(k) > maxRecordKeyLen {
				panic("invalid RecordLayout key length")
			}
			for p := 0; p < j; p++ {
				if layout.Keys[p] == k {
					panic("duplicate key in RecordLayout")
				}
			}
		}
		switch layout.Mode {
		case recModeBatch, recModeEmpty:
			if len(layout.ConstIdxs) != 0 {
				panic("unexpected RecordLayout ConstIdxs for non-const mode")
			}
		case recModeConst:
			if len(layout.ConstIdxs) != depth {
				panic("invalid RecordLayout constant template")
			}
		default:
			panic("invalid RecordLayout mode")
		}
		sh := intern.intern(layout.Keys)
		spec := recordSpec{
			shape: sh,
			mode:  layout.Mode,
		}
		if layout.Mode == recModeConst {
			vals := make([]tvalue, depth)
			var liveMask uint32
			var liveCnt uint32
			nomm := uint8(0xff)
			for j, cidx := range layout.ConstIdxs {
				var v tvalue
				switch cidx {
				case recConstNil:
					v = valNil
				case recConstFalse:
					v = valFalse
				case recConstTrue:
					v = valTrue
				default:
					if cidx < 0 || cidx >= len(fp.kvals) {
						panic("RecordLayout constant index out of range")
					}
					v = fp.kvals[cidx]
					if v.ptr != nil && !v.isString() {
						panic("RecordLayout constant template contains non-immutable value")
					}
				}
				vals[j] = v
				if !v.isNil() {
					liveMask |= uint32(1) << uint(j)
					liveCnt++
					if sh.mmMask != 0 {
						k := sh.keys[j]
						if len(k) >= 4 && k[0] == '_' && k[1] == '_' {
							nomm &^= fastMMFlag(k)
						}
					}
				}
			}
			spec.values = vals
			spec.liveMask = liveMask
			spec.liveCnt = liveCnt
			spec.nomm = nomm
		}
		specs[i] = spec
	}
	fp.recordSpecs = specs
}
