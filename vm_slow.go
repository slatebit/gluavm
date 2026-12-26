package lua

import (
	"fmt"
	"math"
	"strings"
)

//go:noinline
func checkCtxSlow(L *LState, cf *callFrame, pc int) bool {
	if L.ctx.Err() != nil {
		cf.Pc = pc
		L.RaiseError(L.ctx.Err().Error())
		return true
	}
	return false
}

//go:noinline
func opInvalidOpcodeV(L *LState, cf *callFrame, pc, op int) {
	cf.Pc = pc
	L.RaiseError("invalid opcode %d", op)
}

func (ls *LState) ensurePrivateIC() *[fieldICSize]fieldIC {
	if ls.ic == &emptyFieldIC {
		ls.ic = new([fieldICSize]fieldIC)
	}
	return ls.ic
}

func (ls *LState) shouldWarmPrivateIC() bool {
	if ls.ic != &emptyFieldIC {
		return true
	}
	if ls.icWarmup < icColdWarmupThreshold-1 {
		ls.icWarmup++
		return false
	}
	return true
}

//go:noinline
func (ls *LState) storeDictFieldIC(icIdx uint64, tbID, protoID uint64, pc uint32, ver uint64, slot uint32) {
	if tbID == 0 || protoID == 0 || (slot&icModeMask) != 0 {
		return
	}
	ic := &ls.ensurePrivateIC()[icIdx]
	ic.protoID = protoID
	ic.a = tbID
	ic.b = ver
	ic.pc = pc
	ic.data = slot
}

//go:noinline
func (ls *LState) storeTransitionFieldIC(icIdx uint64, fromShapeID, toShapeID, protoID uint64, pc uint32, toIdx uint16, newSlot uint32) {
	if fromShapeID == 0 || toShapeID == 0 || protoID == 0 || toIdx == 0 || uint32(toIdx) > icTransIdxMask || newSlot >= maxRecordFields {
		return
	}
	if !ls.shouldWarmPrivateIC() {
		return
	}
	ic := &ls.ensurePrivateIC()[icIdx]
	// Preserve an active inline Shape overwrite IC at mixed sites, but allow a
	// transition-dominated phase shift to take over after 4 misses.
	if ic.protoID == protoID && ic.pc == pc && (ic.data&icFlagShape) != 0 {
		if (ic.data & icShapeTransMask) != icShapeTransMask {
			ic.data += icShapeTransStep
			return
		}
	}
	ic.protoID = protoID
	ic.a = fromShapeID
	ic.b = toShapeID
	ic.pc = pc
	ic.data = icFlagTransition | (uint32(toIdx) << icTransIdxShift) | newSlot
}

//go:noinline
func (ls *LState) storeShapeFieldIC(icIdx uint64, shapeID, protoID uint64, pc uint32, slot uint32) {
	if shapeID == 0 || protoID == 0 || slot >= maxRecordFields {
		return
	}
	ic := &ls.ensurePrivateIC()[icIdx]
	if ic.protoID == protoID && ic.pc == pc && (ic.data&icFlagShape) != 0 {
		if ic.a == shapeID {
			ic.data &^= icWay0LowPrio | icShapeTransMask
			return
		}
		if ic.b == shapeID {
			ic.data &^= icWay1LowPrio | icShapeTransMask
			return
		}
		if ic.b == 0 {
			ic.b = shapeID
			ic.data = (ic.data &^ ((icSlotMask << icSlot1Shift) | icWay1LowPrio | icShapeTransMask)) | (slot << icSlot1Shift)
			return
		}
		// Prefer replacing a low-priority nil/missing way before evicting a positive live way.
		if (ic.data & icWay1LowPrio) != 0 {
			ic.b = shapeID
			ic.data = (ic.data &^ ((icSlotMask << icSlot1Shift) | icWay1LowPrio | icShapeTransMask)) | (slot << icSlot1Shift)
			return
		}
		if (ic.data & icWay0LowPrio) != 0 {
			ic.a = shapeID
			ic.data = (ic.data &^ (icSlotMask | icWay0LowPrio | icShapeTransMask)) | slot
			return
		}
		if (ic.data & icBitToggle) == 0 {
			ic.b = shapeID
			ic.data = (ic.data &^ ((icSlotMask << icSlot1Shift) | icWay1LowPrio | icShapeTransMask)) | (slot << icSlot1Shift) | icBitToggle
		} else {
			ic.a = shapeID
			ic.data = (ic.data &^ (icSlotMask | icWay0LowPrio | icBitToggle | icShapeTransMask)) | slot
		}
		return
	}
	ic.protoID = protoID
	ic.a = shapeID
	ic.b = 0
	ic.pc = pc
	ic.data = icFlagShape | slot
}

//go:noinline
func (ls *LState) storeShapeLowPrioFieldIC(icIdx uint64, shapeID, protoID uint64, pc uint32, slot uint32) {
	if shapeID == 0 || protoID == 0 || (slot >= maxRecordFields && slot != icSlotMissing) {
		return
	}
	if !ls.shouldWarmPrivateIC() {
		return
	}
	ic := &ls.ensurePrivateIC()[icIdx]
	if ic.protoID == protoID && ic.pc == pc {
		if (ic.data & icModeMask) == 0 {
			// Do not clobber an active positive Dictionary IC at the same PC for a nil/missing read.
			return
		}
		if (ic.data & icFlagShape) != 0 {
			if ic.a == shapeID || ic.b == shapeID {
				return
			}
			if ic.b == 0 {
				ic.b = shapeID
				ic.data = (ic.data &^ (icSlotMask << icSlot1Shift)) | (slot << icSlot1Shift) | icWay1LowPrio
				return
			}
			low0 := (ic.data & icWay0LowPrio) != 0
			low1 := (ic.data & icWay1LowPrio) != 0
			if !low0 && !low1 {
				// Preserve both positive live ways instead of evicting them for a nil/missing read.
				return
			}
			if !low0 && low1 {
				ic.b = shapeID
				ic.data = (ic.data &^ (icSlotMask << icSlot1Shift)) | (slot << icSlot1Shift) | icWay1LowPrio
				return
			}
			if low0 && !low1 {
				ic.a = shapeID
				ic.data = (ic.data &^ icSlotMask) | slot | icWay0LowPrio
				return
			}
			if (ic.data & icBitToggle) == 0 {
				ic.b = shapeID
				ic.data = (ic.data &^ (icSlotMask << icSlot1Shift)) | (slot << icSlot1Shift) | icWay1LowPrio | icBitToggle
			} else {
				ic.a = shapeID
				ic.data = (ic.data &^ (icSlotMask | icBitToggle)) | slot | icWay0LowPrio
			}
			return
		}
	}
	ic.protoID = protoID
	ic.a = shapeID
	ic.b = 0
	ic.pc = pc
	ic.data = icFlagShape | icWay0LowPrio | slot
}

//go:noinline
func opNewRecordV(L *LState, proto *FunctionProto, regArr []tvalue, lbase, A, Bx int) {
	spec := &proto.recordSpecs[Bx]
	switch spec.mode {
	case recModeConst, recModePartialConst:
		regArr[lbase+A] = valTable(L.newRecordTableConst(spec))
	case recModeEmpty, recModeInitEmpty:
		regArr[lbase+A] = valTable(L.newRecordTableEmpty(spec))
	case recModeBatch:
		depth := int(spec.shape.depth)
		srcBase := lbase + A + 1
		tb := L.newRecordTableBatch(spec, regArr[srcBase:srcBase+depth])
		// Clear temporary value slots so object references are not pinned across yields.
		for i := 0; i < depth; i++ {
			setSlotNil(&regArr[srcBase+i])
		}
		regArr[lbase+A] = valTable(tb)
	default:
		panic("invalid OP_NEWRECORD mode")
	}
}

//go:noinline
func opInitRecordV(L *LState, proto *FunctionProto, regArr []tvalue, lbase, A, B, C int) ([]tvalue, *callFrame) {
	var val tvalue
	if (C & opBitRk) != 0 {
		val = proto.kvals[C & ^opBitRk]
	} else {
		val = regArr[lbase+C]
	}
	obj := regArr[lbase+A]
	initSpec := &proto.recordInitSpecs[B]
	if obj.isTable() {
		tb := obj.table()
		if rec := tb.record; rec != nil && rec.shapeID == initSpec.shapeID && tb.Metatable == LNil {
			slot := initSpec.slot
			if !val.isNil() && rec.slots[slot].isNil() {
				rec.slots[slot] = val
				rec.everLive |= uint32(1) << slot
				tb.hashCount++
				tb.ver++
				tb.removedHigh = 0
				if initSpec.mmFlag != 0 {
					tb.nomm &^= initSpec.mmFlag
				}
				return regArr, L.currentFrame
			}
		}
	}
	key := proto.stringConstants[initSpec.keyIdx]
	h := proto.strConstHashes[initSpec.keyIdx]
	L.setFieldStringHashV(obj, key, h, val)
	return L.reg.array, L.currentFrame
}

//go:noinline
func opGetTableKSMetaOnlyV(L *LState, proto *FunctionProto, lbase, A int, tb *LTable, C int) ([]tvalue, *callFrame) {
	kidx := C & ^opBitRk
	key := proto.stringConstants[kidx]
	h := proto.strConstHashes[kidx]
	if mt, ok := tb.Metatable.(*LTable); ok && mt != nil {
		mi := mt.fastMetaV(mmIndex, "__index", mmHashIndex)
		if mi.isNil() {
			setSlotNil(&L.reg.array[lbase+A])
			return L.reg.array, L.currentFrame
		}
		if mi.isTable() {
			if mv := mi.table().rawGetStringHashV(key, h); !mv.isNil() {
				L.reg.array[lbase+A] = mv
				return L.reg.array, L.currentFrame
			}
		}
	}
	v := L.getFieldStringHashV(valTable(tb), key, h)
	arr := L.reg.array
	arr[lbase+A] = v
	return arr, L.currentFrame
}

//go:noinline
func opGetTableKSMissV(L *LState, proto *FunctionProto, lbase, A, pc int, icIdx uint64, tb *LTable, C int) ([]tvalue, *callFrame) {
	kidx := C & ^opBitRk
	key := proto.stringConstants[kidx]
	h := proto.strConstHashes[kidx]
	if rec := tb.record; rec != nil {
		// Capture shapeID and install IC BEFORE any potentially reentrant __index lookup.
		sid := rec.shapeID
		if slot, ok := rec.shape.lookup(key, h); ok {
			if v := rec.slots[slot]; !v.isNil() {
				L.storeShapeFieldIC(icIdx, sid, proto.icID, uint32(pc), uint32(slot))
				L.reg.array[lbase+A] = v
				return L.reg.array, L.currentFrame
			}
			L.storeShapeLowPrioFieldIC(icIdx, sid, proto.icID, uint32(pc), uint32(slot))
		} else {
			L.storeShapeLowPrioFieldIC(icIdx, sid, proto.icID, uint32(pc), icSlotMissing)
		}
	} else if tb.hashCount > 0 {
		if v, slot, hit := tb.rawGetStringHashIC(key, h); hit {
			L.storeDictFieldIC(icIdx, tb.icID, proto.icID, uint32(pc), tb.ver, slot)
			L.reg.array[lbase+A] = v
			return L.reg.array, L.currentFrame
		}
	}
	if tb.Metatable == LNil {
		setSlotNil(&L.reg.array[lbase+A])
		return L.reg.array, L.currentFrame
	}
	if mt, ok := tb.Metatable.(*LTable); ok && mt != nil {
		mi := mt.fastMetaV(mmIndex, "__index", mmHashIndex)
		if mi.isNil() {
			setSlotNil(&L.reg.array[lbase+A])
			return L.reg.array, L.currentFrame
		}
		if mi.isTable() {
			if mv := mi.table().rawGetStringHashV(key, h); !mv.isNil() {
				L.reg.array[lbase+A] = mv
				return L.reg.array, L.currentFrame
			}
		}
	}
	v := L.getFieldStringHashV(valTable(tb), key, h)
	arr := L.reg.array
	arr[lbase+A] = v
	return arr, L.currentFrame
}

//go:noinline
func opSetTableKSMissV(L *LState, proto *FunctionProto, pc int, icIdx uint64, tb *LTable, B int, val tvalue) ([]tvalue, *callFrame) {
	kidx := B & ^opBitRk
	key := proto.stringConstants[kidx]
	h := proto.strConstHashes[kidx]
	noNewIndex := tb.Metatable == LNil
	if !noNewIndex {
		if mt, ok := tb.Metatable.(*LTable); ok && mt != nil && (mt.nomm&mmNewIndex) != 0 {
			noNewIndex = true
		}
	}
	if noNewIndex {
		if !val.isNil() {
			ic := &L.ic[icIdx]
			if ic.protoID == proto.icID && ic.pc == uint32(pc) && (ic.data&icFlagTransition) != 0 {
				if pool := L.G.shapePool; pool != nil {
					toIdx := (ic.data >> icTransIdxShift) & icTransIdxMask
					if int(toIdx) < len(pool.nodes) {
						if toShape := pool.nodes[toIdx].shape; toShape != nil && toShape.id == ic.b {
							newSlot := int(ic.data & icSlotMask)
							if rec := tb.record; rec != nil {
								if rec.shapeID == ic.a {
									applyShapeTransition(tb, rec, toShape, newSlot, val)
									return L.reg.array, L.currentFrame
								}
							} else if ic.a == pool.rootShapeID && L.canPromoteEmptyToShape(tb) {
								applyEmptyToShape(tb, toShape, val)
								return L.reg.array, L.currentFrame
							}
						}
					}
				}
			}
		}
		if rec := tb.record; rec != nil {
			if slot, exists := rec.shape.lookup(key, h); exists {
				s, existed := tb.rawSetShapeSlotV(rec, slot, key, val)
				if existed && !val.isNil() {
					L.storeShapeFieldIC(icIdx, rec.shapeID, proto.icID, uint32(pc), s)
				}
				return L.reg.array, L.currentFrame
			}
			// Structurally absent key on a Shape table.
			if val.isNil() {
				return L.reg.array, L.currentFrame
			}
			if len(key) <= maxRecordKeyLen && int(rec.shape.depth) < maxRecordFields {
				pool := L.ensureShapePool()
				if toIdx, toShape, ok := pool.resolveTransition(rec.shape, key, h); ok {
					// Capture fromShapeID and newSlot BEFORE applyShapeTransition mutates rec in-place.
					fromShapeID := rec.shapeID
					newSlot := int(rec.shape.depth)
					applyShapeTransition(tb, rec, toShape, newSlot, val)
					L.storeTransitionFieldIC(icIdx, fromShapeID, toShape.id, proto.icID, uint32(pc), toIdx, uint32(newSlot))
					return L.reg.array, L.currentFrame
				}
			}
			tb.rawSetStringHashV(key, h, val)
			return L.reg.array, L.currentFrame
		}
		if !val.isNil() && len(key) <= maxRecordKeyLen && L.canPromoteEmptyToShape(tb) {
			pool := L.ensureShapePool()
			if toIdx, toShape, ok := pool.resolveTransition(nil, key, h); ok {
				applyEmptyToShape(tb, toShape, val)
				L.storeTransitionFieldIC(icIdx, pool.rootShapeID, toShape.id, proto.icID, uint32(pc), toIdx, 0)
				return L.reg.array, L.currentFrame
			}
		}
		slot, existed := tb.rawSetStringHashV(key, h, val)
		if existed && !val.isNil() {
			L.storeDictFieldIC(icIdx, tb.icID, proto.icID, uint32(pc), tb.ver, slot)
		}
		return L.reg.array, L.currentFrame
	}
	if rec := tb.record; rec != nil {
		if slot, ok := rec.shape.lookup(key, h); ok && !rec.slots[slot].isNil() {
			tb.rawSetShapeSlotV(rec, slot, key, val)
			if !val.isNil() {
				L.storeShapeFieldIC(icIdx, rec.shapeID, proto.icID, uint32(pc), uint32(slot))
			}
			return L.reg.array, L.currentFrame
		}
	}
	L.setFieldStringHashV(valTable(tb), key, h, val)
	return L.reg.array, L.currentFrame
}

//go:noinline
func opGetGlobalShapeV(L *LState, proto *FunctionProto, lbase, A, pc, Bx int, env *LTable) ([]tvalue, *callFrame) {
	icIdx := ((proto.icID << 4) ^ proto.icID ^ uint64(pc)) & fieldICMask
	rec := env.record
	sid := rec.shapeID
	ic := &L.ic[icIdx]
	if ic.protoID == proto.icID && ic.pc == uint32(pc) && (ic.data&icFlagShape) != 0 {
		var slot uint32
		hit := false
		if ic.a == sid {
			slot = ic.data & icSlotMask
			hit = true
		} else if ic.b == sid {
			slot = (ic.data >> icSlot1Shift) & icSlotMask
			hit = true
		}
		if hit {
			if slot != icSlotMissing {
				if v := rec.slots[slot]; !v.isNil() {
					L.reg.array[lbase+A] = v
					return L.reg.array, L.currentFrame
				}
			}
			if env.Metatable == LNil {
				setSlotNil(&L.reg.array[lbase+A])
				return L.reg.array, L.currentFrame
			}
			key := proto.stringConstants[Bx]
			h := proto.strConstHashes[Bx]
			if mt, ok := env.Metatable.(*LTable); ok && mt != nil {
				mi := mt.fastMetaV(mmIndex, "__index", mmHashIndex)
				if mi.isNil() {
					setSlotNil(&L.reg.array[lbase+A])
					return L.reg.array, L.currentFrame
				}
				if mi.isTable() {
					if mv := mi.table().rawGetStringHashV(key, h); !mv.isNil() {
						L.reg.array[lbase+A] = mv
						return L.reg.array, L.currentFrame
					}
				}
			}
			v := L.getFieldStringHashV(valTable(env), key, h)
			arr := L.reg.array
			arr[lbase+A] = v
			return arr, L.currentFrame
		}
	}
	key := proto.stringConstants[Bx]
	h := proto.strConstHashes[Bx]
	if slot, ok := rec.shape.lookup(key, h); ok {
		if v := rec.slots[slot]; !v.isNil() {
			L.storeShapeFieldIC(icIdx, sid, proto.icID, uint32(pc), uint32(slot))
			L.reg.array[lbase+A] = v
			return L.reg.array, L.currentFrame
		}
		L.storeShapeLowPrioFieldIC(icIdx, sid, proto.icID, uint32(pc), uint32(slot))
	} else {
		L.storeShapeLowPrioFieldIC(icIdx, sid, proto.icID, uint32(pc), icSlotMissing)
	}
	if env.Metatable == LNil {
		setSlotNil(&L.reg.array[lbase+A])
		return L.reg.array, L.currentFrame
	}
	v := L.getFieldStringHashV(valTable(env), key, h)
	arr := L.reg.array
	arr[lbase+A] = v
	return arr, L.currentFrame
}

//go:noinline
func opSetGlobalShapeV(L *LState, proto *FunctionProto, pc, Bx int, env *LTable, val tvalue) ([]tvalue, *callFrame) {
	icIdx := ((proto.icID << 4) ^ proto.icID ^ uint64(pc)) & fieldICMask
	rec := env.record
	if !val.isNil() {
		sid := rec.shapeID
		ic := &L.ic[icIdx]
		if ic.protoID == proto.icID && ic.pc == uint32(pc) && (ic.data&icFlagShape) != 0 {
			if ic.a == sid {
				slot := ic.data & icSlotMask
				if !rec.slots[slot].isNil() {
					rec.slots[slot] = val
					return L.reg.array, L.currentFrame
				}
			} else if ic.b == sid {
				slot := (ic.data >> icSlot1Shift) & icSlotMask
				if !rec.slots[slot].isNil() {
					rec.slots[slot] = val
					return L.reg.array, L.currentFrame
				}
			}
		}
	}
	key := proto.stringConstants[Bx]
	h := proto.strConstHashes[Bx]
	noNewIndex := env.Metatable == LNil
	if !noNewIndex {
		if mt, ok := env.Metatable.(*LTable); ok && mt != nil && (mt.nomm&mmNewIndex) != 0 {
			noNewIndex = true
		}
	}
	if noNewIndex {
		slot, existed := env.rawSetStringHashV(key, h, val)
		if existed && !val.isNil() && env.record != nil {
			L.storeShapeFieldIC(icIdx, env.record.shapeID, proto.icID, uint32(pc), slot)
		}
		return L.reg.array, L.currentFrame
	}
	if slot, ok := rec.shape.lookup(key, h); ok && !rec.slots[slot].isNil() {
		env.rawSetStringHashV(key, h, val)
		if !val.isNil() {
			L.storeShapeFieldIC(icIdx, rec.shapeID, proto.icID, uint32(pc), uint32(slot))
		}
		return L.reg.array, L.currentFrame
	}
	L.setFieldStringHashV(valTable(env), key, h, val)
	return L.reg.array, L.currentFrame
}

//go:noinline
func opGetFieldStringSlowV(L *LState, dst int, obj tvalue, key string, hash uint32) ([]tvalue, *callFrame) {
	v := L.getFieldStringHashV(obj, key, hash)
	arr := L.reg.array
	arr[dst] = v
	return arr, L.currentFrame
}

//go:noinline
func opSetFieldStringSlowV(L *LState, obj tvalue, key string, hash uint32, val tvalue) ([]tvalue, *callFrame) {
	L.setFieldStringHashV(obj, key, hash, val)
	return L.reg.array, L.currentFrame
}

//go:noinline
func opGetTableSlowV(L *LState, dst int, obj, key tvalue) ([]tvalue, *callFrame) {
	v := L.getFieldV(obj, key)
	arr := L.reg.array
	arr[dst] = v
	return arr, L.currentFrame
}

//go:noinline
func opSetFieldSlowV(L *LState, obj, key, val tvalue) ([]tvalue, *callFrame) {
	L.setFieldV(obj, key, val)
	return L.reg.array, L.currentFrame
}

//go:noinline
func opSetTableSlowV(L *LState, obj, key, val tvalue) ([]tvalue, *callFrame) {
	if obj.isTable() {
		tb := obj.table()
		if tb.Metatable == LNil {
			if key.isNumber() {
				n := key.number()
				if math.IsNaN(float64(n)) {
					L.RaiseError("table index is NaN")
				}
				if isArrayKey(n) {
					tb.setArrayIntV(int(n), val)
					return L.reg.array, L.currentFrame
				}
				tb.rawSetHashV(key, val)
				return L.reg.array, L.currentFrame
			}
			if key.isNil() {
				L.RaiseError("table index is nil")
			}
			tb.rawSetV(key, val)
			return L.reg.array, L.currentFrame
		}
	}
	L.setFieldV(obj, key, val)
	return L.reg.array, L.currentFrame
}

//go:noinline
func opGetTableKSSlowV(L *LState, proto *FunctionProto, lbase, A int, obj tvalue, C int) ([]tvalue, *callFrame) {
	isConst := (C & opBitRk) != 0
	var key string
	var h uint32
	if isConst {
		kidx := C & ^opBitRk
		key = proto.stringConstants[kidx]
		h = proto.strConstHashes[kidx]
	} else {
		key = L.reg.array[lbase+C].str()
		h = hashString(key)
	}
	if obj.isTable() {
		tb := obj.table()
		if tb.hashCount > 0 {
			if v := tb.rawGetStringHashV(key, h); !v.isNil() {
				L.reg.array[lbase+A] = v
				return L.reg.array, L.currentFrame
			}
		}
		if tb.Metatable == LNil {
			setSlotNil(&L.reg.array[lbase+A])
			return L.reg.array, L.currentFrame
		}
		if mt, ok := tb.Metatable.(*LTable); ok && mt != nil {
			mi := mt.fastMetaV(mmIndex, "__index", mmHashIndex)
			if mi.isNil() {
				setSlotNil(&L.reg.array[lbase+A])
				return L.reg.array, L.currentFrame
			}
			if mi.isTable() {
				if mv := mi.table().rawGetStringHashV(key, h); !mv.isNil() {
					L.reg.array[lbase+A] = mv
					return L.reg.array, L.currentFrame
				}
			}
		}
	}
	v := L.getFieldStringHashV(obj, key, h)
	arr := L.reg.array
	arr[lbase+A] = v
	return arr, L.currentFrame
}

//go:noinline
func opSetTableKSSlowV(L *LState, proto *FunctionProto, lbase int, obj tvalue, B int, val tvalue) ([]tvalue, *callFrame) {
	var key string
	var h uint32
	if (B & opBitRk) != 0 {
		kidx := B & ^opBitRk
		key = proto.stringConstants[kidx]
		h = proto.strConstHashes[kidx]
	} else {
		key = L.reg.array[lbase+B].str()
		h = hashString(key)
	}
	if obj.isTable() {
		tb := obj.table()
		if tb.Metatable == LNil {
			tb.rawSetStringHashV(key, h, val)
			return L.reg.array, L.currentFrame
		}
		if mt, ok := tb.Metatable.(*LTable); ok && mt != nil && (mt.nomm&mmNewIndex) != 0 {
			tb.rawSetStringHashV(key, h, val)
			return L.reg.array, L.currentFrame
		}
	}
	L.setFieldStringHashV(obj, key, h, val)
	return L.reg.array, L.currentFrame
}

//go:noinline
func opSelfSlowV(L *LState, proto *FunctionProto, lbase, A int, selfobj tvalue, C int) ([]tvalue, *callFrame) {
	isConst := (C & opBitRk) != 0
	if isConst {
		L.reg.array[lbase+A+1] = selfobj
		kidx := C & ^opBitRk
		key := proto.stringConstants[kidx]
		h := proto.strConstHashes[kidx]
		v := L.getFieldStringHashV(selfobj, key, h)
		arr := L.reg.array
		arr[lbase+A] = v
		return arr, L.currentFrame
	}
	// Read key from register C BEFORE overwriting A+1 (C can equal A+1 when >256 constants).
	keyVal := L.reg.array[lbase+C]
	L.reg.array[lbase+A+1] = selfobj
	if selfobj.isTable() && keyVal.isString() {
		tb := selfobj.table()
		key := keyVal.str()
		h := hashString(key)
		if tb.hashCount > 0 {
			if v := tb.rawGetStringHashV(key, h); !v.isNil() {
				L.reg.array[lbase+A] = v
				return L.reg.array, L.currentFrame
			}
		}
		if tb.Metatable == LNil {
			setSlotNil(&L.reg.array[lbase+A])
			return L.reg.array, L.currentFrame
		}
		if mt, ok := tb.Metatable.(*LTable); ok && mt != nil {
			mi := mt.fastMetaV(mmIndex, "__index", mmHashIndex)
			if mi.isNil() {
				setSlotNil(&L.reg.array[lbase+A])
				return L.reg.array, L.currentFrame
			}
			if mi.isTable() {
				if mv := mi.table().rawGetStringHashV(key, h); !mv.isNil() {
					L.reg.array[lbase+A] = mv
					return L.reg.array, L.currentFrame
				}
			}
		}
		v := L.getFieldStringHashV(selfobj, key, h)
		arr := L.reg.array
		arr[lbase+A] = v
		return arr, L.currentFrame
	}
	var v tvalue
	if keyVal.isString() {
		key := keyVal.str()
		v = L.getFieldStringHashV(selfobj, key, hashString(key))
	} else {
		v = L.getFieldV(selfobj, keyVal)
	}
	arr := L.reg.array
	arr[lbase+A] = v
	return arr, L.currentFrame
}

//go:noinline
func opArithSlowV(L *LState, dst, opcode int, lhs, rhs tvalue) ([]tvalue, *callFrame) {
	v := objectArithV(L, opcode, lhs, rhs)
	arr := L.reg.array
	arr[dst] = v
	return arr, L.currentFrame
}

//go:noinline
func opUnmStoreSlowV(L *LState, dst int, unaryv tvalue) ([]tvalue, *callFrame) {
	v := opUnmSlowV(L, unaryv)
	arr := L.reg.array
	arr[dst] = v
	return arr, L.currentFrame
}

//go:noinline
func opLenStoreSlowV(L *LState, dst int, lv tvalue) ([]tvalue, *callFrame) {
	v := opLenSlowV(L, lv)
	arr := L.reg.array
	arr[dst] = v
	return arr, L.currentFrame
}

//go:noinline
func opConcatSlowV(L *LState, dst, total, last int) ([]tvalue, *callFrame) {
	v := stringConcatV(L, total, last)
	arr := L.reg.array
	arr[dst] = v
	return arr, L.currentFrame
}

//go:noinline
func opEqSlowV(L *LState, lhs, rhs tvalue) (bool, []tvalue, *callFrame) {
	ret := equalsV(L, lhs, rhs, false)
	return ret, L.reg.array, L.currentFrame
}

//go:noinline
func opLtSlowV(L *LState, lhs, rhs tvalue) (bool, []tvalue, *callFrame) {
	ret := lessThanV(L, lhs, rhs)
	return ret, L.reg.array, L.currentFrame
}

//go:noinline
func opLeCmpSlowV(L *LState, lhs, rhs tvalue) (bool, []tvalue, *callFrame) {
	ret := opLeSlowV(L, lhs, rhs)
	return ret, L.reg.array, L.currentFrame
}

//go:noinline
func opForLoopErrorV(L *LState, r0, r1 tvalue) {
	if !r0.isNumber() {
		L.RaiseError("for statement init must be a number")
	}
	if !r1.isNumber() {
		L.RaiseError("for statement limit must be a number")
	}
	L.RaiseError("for statement step must be a number")
}

//go:noinline
func opForPrepErrorV(L *LState, r0 tvalue) {
	if r0.isNumber() {
		L.RaiseError("for statement step must be a number")
	}
	L.RaiseError("for statement init must be a number")
}

//go:noinline
func opTForLoopPairsMissV(regArr []tvalue, tb *LTable, ctrl tvalue, ic *iterCursor, RA, C int) bool {
	rk, rv, sec, nextIdx, found := tb.nextCursorV(ctrl)
	if !found {
		return false
	}
	regArr[RA+2] = rk
	regArr[RA+3] = rk
	if C >= 2 {
		regArr[RA+4] = rv
		for j := 2; j < C; j++ {
			setSlotNil(&regArr[RA+3+j])
		}
	}
	ic.tbID = tb.icID
	ic.ver = tb.ver
	ic.regIdx = RA
	ic.sec = sec
	ic.idx = nextIdx
	return true
}

//go:noinline
func opTForLoopCallSlowV(L *LState, proto *FunctionProto, lbase, RA, C int) (bool, []tvalue, *callFrame) {
	reg := L.reg
	regArr := reg.array
	regArr[RA+5] = regArr[RA+2]
	regArr[RA+4] = regArr[RA+1]
	regArr[RA+3] = regArr[RA]
	oldTop := reg.top
	reg.top = RA + 6
	for i := RA + 6; i < oldTop; i++ {
		setSlotNil(&regArr[i])
	}
	L.callR(2, C, RA+3)
	regArr = reg.array
	cf := L.currentFrame
	frameTop := lbase + int(proto.NumUsedRegisters)
	if reg.top < frameTop {
		reg.top = frameTop
	}
	if value := regArr[RA+3]; !value.isNil() {
		regArr[RA+2] = value
		return true, regArr, cf
	}
	return false, regArr, cf
}

//go:noinline
func opSetListSlowV(reg *registry, regArr []tvalue, proto *FunctionProto, lbase, RA, B, C int) {
	offset := (C - 1) * FieldsPerFlush
	table := regArr[RA].table()
	nelem := B
	if B == 0 {
		nelem = reg.top - RA - 1
	}
	for i := 1; i <= nelem; i++ {
		table.rawSetIntV(offset+i, regArr[RA+i])
	}
	if B == 0 {
		frameTop := lbase + int(proto.NumUsedRegisters)
		if reg.top > frameTop {
			for i := frameTop; i < reg.top; i++ {
				setSlotNil(&regArr[i])
			}
		}
		reg.top = frameTop
	}
}

//go:noinline
func opClosureSlowV(L *LState, cf *callFrame, proto *FunctionProto, code []uint32, regArr []tvalue, lbase, A, Bx, pc int) int {
	subProto := proto.FunctionPrototypes[Bx]
	nup := int(subProto.NumUpvalues)
	closure := newLFunctionL(subProto, cf.Fn.Env, nup)
	regArr[lbase+A] = valFunction(closure)
	for i := 0; i < nup; i++ {
		uinst := code[pc]
		pc++
		B := int(uinst & 0x1ff)
		switch int(uinst >> 26) {
		case OP_MOVE:
			closure.Upvalues[i] = L.findUpvalue(lbase + B)
		case OP_GETUPVAL:
			closure.Upvalues[i] = cf.Fn.Upvalues[B]
		}
	}
	return pc
}

//go:noinline
func opVarArgSlowV(reg *registry, cf *callFrame, proto *FunctionProto, RA, B int) []tvalue {
	nparams := int(proto.NumParameters)
	nvarargs := cf.NArgs - nparams
	if nvarargs < 0 {
		nvarargs = 0
	}
	if B == 0 {
		reg.CopyRange(RA, cf.Base+nparams+1, cf.LocalBase, nvarargs)
		return reg.array
	}
	nwant := B - 1
	regArr := reg.array
	if RA+nwant > cap(regArr) {
		reg.resize(RA + nwant)
		regArr = reg.array
	}
	srcBase := cf.Base + nparams + 1
	limit := cf.LocalBase
	for i := 0; i < nwant; i++ {
		srcIdx := srcBase + i
		if srcIdx < limit {
			regArr[RA+i] = regArr[srcIdx]
		} else {
			setSlotNil(&regArr[RA+i])
		}
	}
	return regArr
}

//go:noinline
func opUnmSlowV(L *LState, unaryv tvalue) tvalue {
	op := L.metaOp1FastV(unaryv, 0, "__unm", mmHashUnm)
	if op.isFunction() {
		L.reg.PushV(op)
		L.reg.PushV(unaryv)
		L.Call(1, 1)
		return L.reg.PopV()
	}
	if unaryv.isString() {
		if num, err := parseNumber(unaryv.str()); err == nil {
			return valNumberSafe(-num)
		}
	}
	L.RaiseError("__unm undefined")
	return valNil
}

//go:noinline
func opLenSlowV(L *LState, lv tvalue) tvalue {
	op := L.metaOp1FastV(lv, mmLen, "__len", mmHashLen)
	if op.isFunction() {
		L.reg.PushV(op)
		L.reg.PushV(lv)
		L.Call(1, 1)
		return L.reg.PopV()
	}
	if lv.isTable() {
		return valNumber(LNumber(lv.table().Len()))
	}
	L.RaiseError("__len undefined")
	return valNil
}

//go:noinline
func opLeSlowV(L *LState, lhs, rhs tvalue) bool {
	if lhs.isNumber() && rhs.isNumber() {
		return lhs.number() <= rhs.number()
	}
	if lhs.isString() && rhs.isString() {
		return lhs.str() <= rhs.str()
	}
	if lhs.Type() != rhs.Type() {
		L.RaiseError("attempt to compare %v with %v", lhs.Type().String(), rhs.Type().String())
		return false
	}
	switch objectRationalV(L, lhs, rhs, "__le") {
	case 1:
		return true
	case 0:
		return false
	default:
		return !objectRationalWithErrorV(L, rhs, lhs, "__lt")
	}
}

func luaModulo(lhs, rhs LNumber) LNumber {
	flhs := float64(lhs)
	frhs := float64(rhs)
	v := math.Mod(flhs, frhs)
	if frhs > 0 && v < 0 || frhs < 0 && v > 0 {
		v += frhs
	}
	if v == 0 {
		return 0
	}
	return LNumber(v)
}

func numberArith(L *LState, opcode int, lhs, rhs LNumber) LNumber {
	switch opcode {
	case OP_ADD:
		return lhs + rhs
	case OP_SUB:
		return lhs - rhs
	case OP_MUL:
		return lhs * rhs
	case OP_DIV:
		return lhs / rhs
	case OP_MOD:
		return luaModulo(lhs, rhs)
	case OP_POW:
		flhs := float64(lhs)
		frhs := float64(rhs)
		return LNumber(math.Pow(flhs, frhs))
	}
	panic("should not reach here")
}

//go:noinline
func objectArithV(L *LState, opcode int, lhs, rhs tvalue) tvalue {
	var event string
	var flag uint8
	var h uint32
	switch opcode {
	case OP_ADD:
		event, flag, h = "__add", mmAdd, mmHashAdd
	case OP_SUB:
		event, flag, h = "__sub", mmSub, mmHashSub
	case OP_MUL:
		event, h = "__mul", mmHashMul
	case OP_DIV:
		event, h = "__div", mmHashDiv
	case OP_MOD:
		event, h = "__mod", mmHashMod
	case OP_POW:
		event, h = "__pow", mmHashPow
	}
	op := L.metaOp2FastV(lhs, rhs, flag, event, h)
	if op.isFunction() {
		L.reg.PushV(op)
		L.reg.PushV(lhs)
		L.reg.PushV(rhs)
		L.Call(2, 1)
		return L.reg.PopV()
	}
	if lhs.isString() {
		if lnum, err := parseNumber(lhs.str()); err == nil {
			lhs = valNumberSafe(lnum)
		}
	}
	if rhs.isString() {
		if rnum, err := parseNumber(rhs.str()); err == nil {
			rhs = valNumberSafe(rnum)
		}
	}
	if lhs.isNumber() && rhs.isNumber() {
		return valNumber(numberArith(L, opcode, lhs.number(), rhs.number()))
	}
	L.RaiseError(fmt.Sprintf("cannot perform %v operation between %v and %v",
		strings.TrimLeft(event, "_"), lhs.Type().String(), rhs.Type().String()))

	return valNil
}

//go:noinline
func stringConcatV(L *LState, total, last int) tvalue {
	rhs := L.reg.array[last]
	total--
	if total == 1 {
		lhs := L.reg.array[last-1]
		if valCanConvToString(lhs) && valCanConvToString(rhs) {
			return valString(valAsString(lhs) + valAsString(rhs))
		}
	}
	for i := last - 1; total > 0; {
		lhs := L.reg.array[i]
		if !(valCanConvToString(lhs) && valCanConvToString(rhs)) {
			op := L.metaOp2FastV(lhs, rhs, 0, "__concat", mmHashConcat)
			if op.isFunction() {
				L.reg.PushV(op)
				L.reg.PushV(lhs)
				L.reg.PushV(rhs)
				L.Call(2, 1)
				rhs = L.reg.PopV()
				total--
				i--
			} else {
				L.RaiseError("cannot perform concat operation between %v and %v", lhs.Type().String(), rhs.Type().String())
				return valNil
			}
		} else {
			buf := make([]string, total+1)
			buf[total] = valAsString(rhs)
			for total > 0 {
				lhs = L.reg.array[i]
				if !valCanConvToString(lhs) {
					break
				}
				buf[total-1] = valAsString(lhs)
				i--
				total--
			}
			rhs = valString(strings.Join(buf, ""))
		}
	}
	return rhs
}

func lessThanV(L *LState, lhs, rhs tvalue) bool {
	if lhs.isNumber() && rhs.isNumber() {
		return lhs.number() < rhs.number()
	}
	if lhs.isString() && rhs.isString() {
		return lhs.str() < rhs.str()
	}
	if lhs.Type() != rhs.Type() {
		L.RaiseError("attempt to compare %v with %v", lhs.Type().String(), rhs.Type().String())
		return false
	}
	return objectRationalWithErrorV(L, lhs, rhs, "__lt")
}

func equalsV(L *LState, lhs, rhs tvalue, raw bool) bool {
	if lhs.isExternal() || rhs.isExternal() {
		if lhs.isExternal() && rhs.isExternal() {
			if (*externalBox)(lhs.ptr).v == (*externalBox)(rhs.ptr).v {
				return true
			}
		}
		if !raw && lhs.Type() == rhs.Type() && (lhs.Type() == LTTable || lhs.Type() == LTUserData) {
			return objectRationalV(L, lhs, rhs, "__eq") == 1
		}
		return false
	}
	lt := lhs.Type()
	if lt != rhs.Type() {
		return false
	}

	switch lt {
	case LTNil:
		return true
	case LTNumber:
		return lhs.number() == rhs.number()
	case LTBool:
		return lhs.bits == rhs.bits
	case LTString:
		return lhs.bits == rhs.bits && (lhs.ptr == rhs.ptr || lhs.str() == rhs.str())
	case LTUserData, LTTable:
		if lhs.ptr == rhs.ptr {
			return true
		}
		if !raw {
			return objectRationalV(L, lhs, rhs, "__eq") == 1
		}
		return false
	default:
		return valRawEqual(lhs, rhs)
	}
}

func objectRationalWithErrorV(L *LState, lhs, rhs tvalue, event string) bool {
	switch objectRationalV(L, lhs, rhs, event) {
	case 1:
		return true
	case 0:
		return false
	}
	L.RaiseError("attempt to compare %v with %v", lhs.Type().String(), rhs.Type().String())
	return false
}

func objectRationalV(L *LState, lhs, rhs tvalue, event string) int {
	var flag uint8
	var h uint32
	switch event {
	case "__eq":
		flag, h = mmEq, mmHashEq
	case "__lt":
		h = mmHashLt
	case "__le":
		h = mmHashLe
	default:
		h = hashString(event)
	}
	m1 := L.metaOp1FastV(lhs, flag, event, h)
	m2 := L.metaOp1FastV(rhs, flag, event, h)
	if m1.isFunction() && m1.ptr == m2.ptr {
		L.reg.PushV(m1)
		L.reg.PushV(lhs)
		L.reg.PushV(rhs)
		L.Call(2, 1)
		if L.reg.PopV().asBool() {
			return 1
		}
		return 0
	}
	return -1
}
