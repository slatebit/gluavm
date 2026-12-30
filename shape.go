package lua

import (
	"math"
	"strconv"
	"strings"
	"sync/atomic"
)

var globalShapeID uint64

const (
	maxRecordFields      = 32 // fits in everLive uint32 bitmask
	maxBatchRecordFields = 8  // limits per-function frame growth from batch temp slots
	maxRecordKeyLen      = 64

	maxDynShapes         = 4096 // 12-bit localIdx limit (nodes[0] is virtual root; 1..4095 are shapes)
	maxLayoutCache       = 4096 // cap on canonical layout cache in shapePool
	maxShapeIDAliases    = 8192 // cap on shapeID -> canonical nodeIdx aliases in shapePool
	maxRootTransitions   = 64   // max outgoing transitions from virtual empty-table root
	maxShapeTransitions  = 16   // max outgoing transitions from non-root shapes
	inlineTransCap       = 4    // inline target indices per dynShapeNode (<=4 fan-out avoids map alloc)
	maxProtoSeedVisit    = 64   // bounded proto-tree visit cap when seeding shapePool
	maxProtoSeedSpecs    = 128  // bounded recordSpec scan cap per seedProtoShapes call
	seededProtoCacheSize = 128  // power-of-2 replaceable direct-mapped cache of seeded proto icIDs
	seededProtoCacheMask = seededProtoCacheSize - 1

	recConstNil     = -1
	recConstFalse   = -2
	recConstTrue    = -3
	recConstDynamic = -4 // valid only in recModePartialConst; initialized explicitly to valNil
)

// RecordMode specifies how OP_NEWRECORD initializes a Shape-backed record table.
// Zero (recModeInvalid) is reserved to reject uninitialized or incompatible gob payloads.
type RecordMode uint8

const (
	recModeInvalid      RecordMode = iota
	recModeBatch                   // copy R(A+1..A+depth) from provably non-reentrant expressions
	recModeConst                   // copy immutable constant template values in one shot
	recModeEmpty                   // allocate Shape table with valNil slots (OP_SETTABLEKS path)
	recModeInitEmpty               // allocate Shape table with valNil slots (OP_INITRECORD-capable)
	recModePartialConst            // copy partial constant template; dynamic slots left valNil
)

// RecordLayout describes a compile-time constant-string record table literal.
// Exported fields preserve gob serialization compatibility on FunctionProto.
// Callers decoding a gob-encoded FunctionProto must decode into a fresh zero-value FunctionProto.
type RecordLayout struct {
	Keys      []string
	ConstIdxs []int // populated when Mode == recModeConst or recModePartialConst
	Mode      RecordMode
}

// RecordInit describes a compile-time known-slot initialization site for OP_INITRECORD.
// Exported fields preserve gob serialization compatibility on FunctionProto.
type RecordInit struct {
	LayoutIdx uint32
	KeyIdx    uint32
	Slot      uint8
}

// recordInitSpec is the runtime-cached descriptor for an OP_INITRECORD site.
type recordInitSpec struct {
	shapeID uint64
	keyIdx  uint32
	slot    uint8
	mmFlag  uint8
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
// shapeID is always non-zero and equals shape.id; in-place dynamic transitions
// may advance shape and shapeID within the storage capacity tier. Per-slot nil
// values are checked directly on access so objects with optional nil fields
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
	values   []tvalue // non-nil when mode == recModeConst or recModePartialConst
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
	if mode == recModeConst || mode == recModePartialConst {
		buf = append(buf, '|')
		for _, cidx := range constIdxs {
			buf = strconv.AppendInt(buf, int64(cidx), 10)
			buf = append(buf, ',')
		}
	}
	return buf
}

func recordInitDedupKey(buf []byte, keys []string, slot uint8) []byte {
	buf = buf[:0]
	for _, k := range keys {
		buf = strconv.AppendInt(buf, int64(len(k)), 10)
		buf = append(buf, ':')
		buf = append(buf, k...)
	}
	buf = append(buf, '#')
	buf = strconv.AppendInt(buf, int64(slot), 10)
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
		case recModeBatch, recModeEmpty, recModeInitEmpty:
			if len(layout.ConstIdxs) != 0 {
				panic("unexpected RecordLayout ConstIdxs for non-const mode")
			}
		case recModeConst, recModePartialConst:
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
		if layout.Mode == recModeConst || layout.Mode == recModePartialConst {
			vals := make([]tvalue, depth)
			var liveMask uint32
			var liveCnt uint32
			nomm := uint8(0xff)
			for j, cidx := range layout.ConstIdxs {
				var v tvalue
				switch cidx {
				case recConstNil:
					v = valNil
				case recConstDynamic:
					if layout.Mode != recModePartialConst {
						panic("invalid recConstDynamic in non-partial RecordLayout")
					}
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

func (fp *FunctionProto) initRecordInits() {
	if len(fp.RecordInits) == 0 {
		fp.recordInitSpecs = nil
		return
	}
	specs := make([]recordInitSpec, len(fp.RecordInits))
	for i := range fp.RecordInits {
		// Read-only access to exported RecordInits and RecordLayouts.
		init := &fp.RecordInits[i]
		if init.LayoutIdx >= uint32(len(fp.recordSpecs)) || init.LayoutIdx >= uint32(len(fp.RecordLayouts)) {
			panic("RecordInit layout index out of range")
		}
		layout := &fp.RecordLayouts[init.LayoutIdx]
		if layout.Mode != recModeInitEmpty && layout.Mode != recModePartialConst {
			panic("RecordInit references incompatible RecordLayout mode")
		}
		recSpec := &fp.recordSpecs[init.LayoutIdx]
		if int(init.Slot) >= int(recSpec.shape.depth) {
			panic("RecordInit slot out of range")
		}
		if layout.Mode == recModePartialConst && layout.ConstIdxs[init.Slot] != recConstDynamic {
			panic("RecordInit targets non-dynamic slot in partial RecordLayout")
		}
		if init.KeyIdx >= uint32(len(fp.Constants)) || init.KeyIdx >= uint32(len(fp.stringConstants)) {
			panic("RecordInit key index out of range")
		}
		ls, ok := fp.Constants[init.KeyIdx].(LString)
		if !ok || string(ls) != recSpec.shape.keys[init.Slot] {
			panic("RecordInit key mismatch")
		}
		var mmFlag uint8
		k := recSpec.shape.keys[init.Slot]
		if len(k) >= 4 && k[0] == '_' && k[1] == '_' {
			mmFlag = fastMMFlag(k)
		}
		specs[i] = recordInitSpec{
			shapeID: recSpec.shape.id,
			keyIdx:  init.KeyIdx,
			slot:    init.Slot,
			mmFlag:  mmFlag,
		}
	}
	fp.recordInitSpecs = specs
}

func (fp *FunctionProto) validateRecordInitsCode() {
	code := fp.Code
	nCode := len(code)
	numRegs := int(fp.NumUsedRegisters)
	numK := len(fp.kvals)
	numInits := len(fp.recordInitSpecs)
	for pc := 0; pc < nCode; pc++ {
		inst := code[pc]
		switch opGetOpCode(inst) {
		case OP_GETTABLEI:
			a := opGetArgA(inst)
			b := opGetArgB(inst)
			c := opGetArgC(inst)
			if a >= numRegs || b >= numRegs {
				panic("OP_GETTABLEI register out of range")
			}
			if c < 1 || c > 255 {
				panic("OP_GETTABLEI immediate index out of range")
			}
		case OP_SETTABLEI:
			a := opGetArgA(inst)
			b := opGetArgB(inst)
			c := opGetArgC(inst)
			if a >= numRegs {
				panic("OP_SETTABLEI table register out of range")
			}
			if b < 1 || b > 255 {
				panic("OP_SETTABLEI immediate index out of range")
			}
			if opIsK(c) {
				if opIndexK(c) >= numK {
					panic("OP_SETTABLEI constant index out of range")
				}
			} else if c >= numRegs {
				panic("OP_SETTABLEI value register out of range")
			}
		case OP_SETLIST:
			a := opGetArgA(inst)
			b := opGetArgB(inst)
			c := opGetArgC(inst)
			if a >= numRegs {
				panic("OP_SETLIST table register out of range")
			}
			if b > 0 && a+b >= numRegs {
				panic("OP_SETLIST source registers out of range")
			}
			var batch uint64
			if c == 0 {
				if pc+1 >= nCode {
					panic("truncated OP_SETLIST extended word")
				}
				ext := code[pc+1]
				if ext == 0 {
					panic("OP_SETLIST extended batch index must be positive")
				}
				batch = uint64(ext)
				pc++
			} else {
				batch = uint64(c)
			}
			if FieldsPerFlush <= 0 || batch > uint64(math.MaxInt) || batch-1 > uint64(math.MaxInt/FieldsPerFlush) {
				panic("OP_SETLIST batch offset overflow")
			}
			offset := int(batch-1) * FieldsPerFlush
			if b > 0 && b > math.MaxInt-offset {
				panic("OP_SETLIST element index overflow")
			}
		case OP_CLOSURE:
			bx := opGetArgBx(inst)
			if bx >= len(fp.FunctionPrototypes) || fp.FunctionPrototypes[bx] == nil {
				panic("OP_CLOSURE prototype index out of range")
			}
			nuv := int(fp.FunctionPrototypes[bx].NumUpvalues)
			if pc+nuv >= nCode {
				panic("truncated OP_CLOSURE upvalue descriptors")
			}
			pc += nuv
		case OP_NEWRECORD:
			a := opGetArgA(inst)
			bx := opGetArgBx(inst)
			if bx >= len(fp.recordSpecs) {
				panic("OP_NEWRECORD layout index out of range")
			}
			if a >= numRegs {
				panic("OP_NEWRECORD table register out of range")
			}
			if fp.recordSpecs[bx].mode == recModeBatch && a+int(fp.recordSpecs[bx].shape.depth) >= numRegs {
				panic("OP_NEWRECORD batch registers out of range")
			}
		case OP_INITRECORD:
			a := opGetArgA(inst)
			b := opGetArgB(inst)
			c := opGetArgC(inst)
			if b >= numInits {
				panic("OP_INITRECORD descriptor index out of range")
			}
			if a >= numRegs {
				panic("OP_INITRECORD table register out of range")
			}
			if opIsK(c) {
				if opIndexK(c) >= numK {
					panic("OP_INITRECORD constant index out of range")
				}
			} else if c >= numRegs {
				panic("OP_INITRECORD value register out of range")
			}
		case OP_GETGLOBALKS:
			a := opGetArgA(inst)
			bx := opGetArgBx(inst)
			if a >= numRegs {
				panic("OP_GETGLOBALKS register out of range")
			}
			if bx >= numK {
				panic("OP_GETGLOBALKS global constant index out of range")
			}
			if _, ok := fp.Constants[bx].(LString); !ok {
				panic("OP_GETGLOBALKS global key constant must be string")
			}
			if pc+2 >= nCode {
				panic("truncated OP_GETGLOBALKS pair or missing successor")
			}
			next := code[pc+1]
			if opGetOpCode(next) != OP_GETTABLEKS ||
				opGetArgA(next) != a ||
				opGetArgB(next) != a ||
				!opIsK(opGetArgC(next)) {
				panic("OP_GETGLOBALKS must be followed by matching OP_GETTABLEKS")
			}
			ck := opIndexK(opGetArgC(next))
			if ck >= numK {
				panic("OP_GETGLOBALKS paired field constant index out of range")
			}
			if _, ok := fp.Constants[ck].(LString); !ok {
				panic("OP_GETGLOBALKS paired field constant must be string")
			}
		}
	}
}

// dynShapeNode is a compact 32B transition-tree node owned by Global.shapePool.
// tableShape remains 100% immutable with zero back-pointers to shapePool so
// returned tables never pin shapePool after its owning Global becomes unreachable.
type dynShapeNode struct {
	shape      *tableShape
	mapTrans   map[string]uint16
	inlineTo   [inlineTransCap]uint16
	transCount uint8
	overflowed bool
}

// shapePool is a per-Global, lock-free dynamic Shape transition tree lazily
// allocated on the first runtime property addition or empty-table promotion.
type shapePool struct {
	rootShapeID  uint64
	nodes        []dynShapeNode
	byShapeID    map[uint64]uint16
	byLayoutKey  map[string]*tableShape
	byLayoutNode map[string]uint16
	seededProtos [seededProtoCacheSize]uint64
	keyBuf       []byte
}

func (ls *LState) ensureShapePool() *shapePool {
	if p := ls.G.shapePool; p != nil {
		return p
	}
	p := &shapePool{
		rootShapeID:  atomic.AddUint64(&globalShapeID, 1),
		nodes:        make([]dynShapeNode, 1, 16), // nodes[0] is virtual empty-table root
		byShapeID:    make(map[uint64]uint16, 16),
		byLayoutKey:  make(map[string]*tableShape, 16),
		byLayoutNode: make(map[string]uint16, 16),
	}
	ls.G.shapePool = p
	if cf := ls.currentFrame; cf != nil && cf.Fn != nil && !cf.Fn.IsG && cf.Fn.Proto != nil {
		p.seedProtoShapes(cf.Fn.Proto)
	}
	return p
}

func (p *shapePool) encodeLayoutKey(keys []string, extra string, hasExtra bool) []byte {
	buf := p.keyBuf[:0]
	for _, k := range keys {
		buf = strconv.AppendInt(buf, int64(len(k)), 10)
		buf = append(buf, ':')
		buf = append(buf, k...)
	}
	if hasExtra {
		buf = strconv.AppendInt(buf, int64(len(extra)), 10)
		buf = append(buf, ':')
		buf = append(buf, extra...)
	}
	p.keyBuf = buf
	return buf
}

func (p *shapePool) seedProtoShapes(root *FunctionProto) {
	if root == nil || len(p.byLayoutKey) >= maxLayoutCache {
		return
	}
	if len(root.recordSpecs) == 0 && len(root.FunctionPrototypes) == 0 {
		return
	}
	if root.icID != 0 && p.seededProtos[root.icID&seededProtoCacheMask] == root.icID {
		return
	}
	var stack [maxProtoSeedVisit]*FunctionProto
	sp := 0
	stack[sp] = root
	sp++
	visited := make(map[*FunctionProto]struct{}, 8)
	visits := 0
	specsScanned := 0
	for sp > 0 && visits < maxProtoSeedVisit && specsScanned < maxProtoSeedSpecs && len(p.byLayoutKey) < maxLayoutCache {
		sp--
		fp := stack[sp]
		if fp == nil {
			continue
		}
		if _, seen := visited[fp]; seen {
			continue
		}
		visited[fp] = struct{}{}
		visits++
		for i := range fp.recordSpecs {
			if specsScanned >= maxProtoSeedSpecs || len(p.byLayoutKey) >= maxLayoutCache {
				break
			}
			specsScanned++
			sh := fp.recordSpecs[i].shape
			if sh == nil {
				continue
			}
			keyBytes := p.encodeLayoutKey(sh.keys, "", false)
			if _, exists := p.byLayoutKey[string(keyBytes)]; !exists {
				p.byLayoutKey[string(keyBytes)] = sh
			}
		}
		for i := len(fp.FunctionPrototypes) - 1; i >= 0 && sp < maxProtoSeedVisit; i-- {
			if child := fp.FunctionPrototypes[i]; child != nil {
				stack[sp] = child
				sp++
			}
		}
	}
	if root.icID != 0 {
		p.seededProtos[root.icID&seededProtoCacheMask] = root.icID
	}
}

func (p *shapePool) lookupEdge(fromIdx uint16, depth int, key string, h uint32) (uint16, bool) {
	node := &p.nodes[fromIdx]
	if node.mapTrans != nil {
		toIdx, ok := node.mapTrans[key]
		return toIdx, ok
	}
	for i := uint8(0); i < node.transCount; i++ {
		toIdx := node.inlineTo[i]
		toShape := p.nodes[toIdx].shape
		if toShape.hashes[depth] == h && toShape.keys[depth] == key {
			return toIdx, true
		}
	}
	return 0, false
}

func (p *shapePool) addEdge(fromIdx uint16, depth int, toIdx uint16) {
	// Always re-index pool.nodes[fromIdx] after any append to pool.nodes.
	node := &p.nodes[fromIdx]
	maxOut := maxShapeTransitions
	if fromIdx == 0 {
		maxOut = maxRootTransitions
	}
	if node.mapTrans == nil {
		if int(node.transCount) < inlineTransCap {
			node.inlineTo[node.transCount] = toIdx
			node.transCount++
			return
		}
		m := make(map[string]uint16, 8)
		for i := 0; i < inlineTransCap; i++ {
			existingIdx := node.inlineTo[i]
			esh := p.nodes[existingIdx].shape
			m[esh.keys[depth]] = existingIdx
		}
		node.inlineTo = [inlineTransCap]uint16{}
		node.mapTrans = m
	}
	toShape := p.nodes[toIdx].shape
	node.mapTrans[toShape.keys[depth]] = toIdx
	if len(node.mapTrans) >= maxOut {
		node.overflowed = true
	}
}

// resolveTransition finds or creates the AddProperty transition from fromShape
// (or the virtual empty-table root when fromShape == nil) on structurally absent key.
// Precondition: len(key) <= maxRecordKeyLen, depth < maxRecordFields, and key is
// NOT present in fromShape.
func (p *shapePool) resolveTransition(fromShape *tableShape, key string, h uint32) (uint16, *tableShape, bool) {
	var fromIdx uint16
	var depth int
	var fromKeys []string
	haveFrom := false

	if fromShape == nil {
		fromIdx = 0
		depth = 0
		haveFrom = true
	} else {
		depth = int(fromShape.depth)
		fromKeys = fromShape.keys
		if idx, ok := p.byShapeID[fromShape.id]; ok {
			fromIdx = idx
			haveFrom = true
		} else {
			fromKeyBytes := p.encodeLayoutKey(fromKeys, "", false)
			if idx, ok := p.byLayoutNode[string(fromKeyBytes)]; ok {
				fromIdx = idx
				haveFrom = true
				if len(p.byShapeID) < maxShapeIDAliases {
					p.byShapeID[fromShape.id] = idx
				}
			}
		}
	}

	// Existing edges always succeed even when source is overflowed or pool is full.
	if haveFrom {
		if toIdx, found := p.lookupEdge(fromIdx, depth, key, h); found {
			return toIdx, p.nodes[toIdx].shape, true
		}
		if p.nodes[fromIdx].overflowed {
			return 0, nil, false
		}
	}

	// Check whether the target canonical layout already exists in pool.nodes.
	targetKeyBytes := p.encodeLayoutKey(fromKeys, key, true)
	existingToIdx, haveTo := p.byLayoutNode[string(targetKeyBytes)]

	// Atomically verify capacity for all required new nodes (0, 1, or 2) before appending.
	required := 0
	if !haveFrom {
		required++
	}
	if !haveTo {
		required++
	}
	if len(p.nodes)+required > maxDynShapes {
		return 0, nil, false
	}

	if !haveFrom {
		fromKeyStr := string(p.encodeLayoutKey(fromKeys, "", false))
		canonicalFrom := p.byLayoutKey[fromKeyStr]
		if canonicalFrom == nil {
			canonicalFrom = fromShape
			if len(p.byLayoutKey) < maxLayoutCache {
				p.byLayoutKey[fromKeyStr] = fromShape
			}
		}
		fromIdx = uint16(len(p.nodes))
		p.nodes = append(p.nodes, dynShapeNode{shape: canonicalFrom})
		p.byLayoutNode[fromKeyStr] = fromIdx
		if len(p.byShapeID) < maxShapeIDAliases {
			p.byShapeID[fromShape.id] = fromIdx
			if canonicalFrom.id != fromShape.id && len(p.byShapeID) < maxShapeIDAliases {
				p.byShapeID[canonicalFrom.id] = fromIdx
			}
		}
	}

	var toIdx uint16
	var toShape *tableShape
	if haveTo {
		toIdx = existingToIdx
		toShape = p.nodes[toIdx].shape
	} else {
		// Re-encode target key because !haveFrom above may have overwritten p.keyBuf.
		targetKeyBytes = p.encodeLayoutKey(fromKeys, key, true)
		toShape = p.byLayoutKey[string(targetKeyBytes)]
		if toShape == nil {
			var keysBuf [maxRecordFields]string
			copy(keysBuf[:], fromKeys)
			keysBuf[depth] = key
			toShape = buildTableShape(keysBuf[:depth+1])
		}
		toIdx = uint16(len(p.nodes))
		p.nodes = append(p.nodes, dynShapeNode{shape: toShape})
		targetKeyStr := string(targetKeyBytes)
		p.byLayoutNode[targetKeyStr] = toIdx
		if len(p.byLayoutKey) < maxLayoutCache {
			if _, exists := p.byLayoutKey[targetKeyStr]; !exists {
				p.byLayoutKey[targetKeyStr] = toShape
			}
		}
		if len(p.byShapeID) < maxShapeIDAliases {
			p.byShapeID[toShape.id] = toIdx
		}
	}

	p.addEdge(fromIdx, depth, toIdx)
	return toIdx, toShape, true
}

func (ls *LState) canPromoteEmptyToShape(tb *LTable) bool {
	return tb.record == nil && tb.nodes == nil && tb.hashCount == 0 &&
		(tb.flags&tableFlagEverDict) == 0 && tb.icID != 0 &&
		tb != ls.G.Global && tb != ls.G.Registry
}

func applyEmptyToShape(tb *LTable, toShape *tableShape, val tvalue) {
	s := &shapeStorage4{}
	s.slots = s.buf[:1]
	commitShapeTransition(tb, &s.shapeStorage, toShape, 0, val)
}

func applyShapeTransition(tb *LTable, rec *shapeStorage, toShape *tableShape, newSlot int, val tvalue) {
	if newSlot < cap(rec.slots) {
		rec.slots = rec.slots[:newSlot+1]
		commitShapeTransition(tb, rec, toShape, newSlot, val)
		return
	}
	// Cross-tier growth (4->8->16->32): never clear old rec.slots so active ForEach snapshots stay valid.
	newRec := newShapeStorage(toShape)
	copy(newRec.slots[:newSlot], rec.slots)
	newRec.everLive = rec.everLive
	commitShapeTransition(tb, newRec, toShape, newSlot, val)
}

func commitShapeTransition(tb *LTable, rec *shapeStorage, toShape *tableShape, newSlot int, val tvalue) {
	rec.slots[newSlot] = val
	rec.everLive |= uint32(1) << uint(newSlot)
	rec.shape = toShape
	rec.shapeID = toShape.id
	tb.record = rec
	tb.hashCount++
	tb.ver++
	tb.removedHigh = 0
	if toShape.mmMask != 0 {
		if k := toShape.keys[newSlot]; len(k) >= 4 && k[0] == '_' && k[1] == '_' {
			tb.nomm &^= fastMMFlag(k)
		}
	}
}
