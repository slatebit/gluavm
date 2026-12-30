package lua

import (
	"fmt"
	"math"
	"strings"
	"unsafe"
)

//go:noinline
func checkCtxSlow(L *LState, pc int, ticks *int) bool {
	*ticks = ctxCheckInterval
	if err := L.ctx.Err(); err != nil {
		if cf := L.currentFrame; cf != nil {
			cf.Pc = pc
		}
		L.RaiseError(err.Error())
		return true
	}
	return false
}

//go:noinline
func opInvalidOpcodeV(L *LState, cf *callFrame, pc, op int) {
	cf.Pc = pc
	L.RaiseError("invalid opcode %d", op)
}

func (ls *LState) ensurePrivateIC() *fieldICTable {
	if ls.ic == &emptyFieldIC {
		ls.ic = new(fieldICTable)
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

// icAuxBump advances a per-slot adaptive mode-switch counter.
// Bits [7:6] store backoff level b (0..3 -> threshold = 4 << b: 4, 8, 16, 32);
// bits [5:0] store the miss count (0..63). Returns true on the threshold-th miss,
// resetting the miss count and escalating backoff so periodic mixed workloads
// (1:4, 4:4, 8:8, etc.) damp cleanly instead of thrashing at 0% hit rate.
func icAuxBump(aux *uint8) bool {
	v := *aux
	b := v >> 6
	cnt := (v & 0x3f) + 1
	if cnt < uint8(4)<<b {
		*aux = (b << 6) | cnt
		return false
	}
	if b < 3 {
		b++
	}
	*aux = b << 6
	return true
}

//go:noinline
func (ls *LState) storeGksEntry(icIdx uint64, protoID uint64, pc uint32, a, b uint64, data uint32, auxVal uint8) {
	if protoID == 0 || a == 0 {
		return
	}
	tbl := ls.ensurePrivateIC()
	tbl.aux[icIdx] = auxVal
	tbl.entries[icIdx] = fieldIC{
		protoID: protoID,
		a:       a,
		b:       b,
		pc:      pc,
		data:    data,
	}
}

//go:noinline
func (ls *LState) storeStableSlotFieldIC(icIdx uint64, tbID, protoID uint64, pc uint32, slot uint32) {
	if tbID == 0 || protoID == 0 || (slot&icModeMask) != 0 {
		return
	}
	tbl := ls.ensurePrivateIC()
	tbl.aux[icIdx] = 0
	tbl.entries[icIdx] = fieldIC{
		protoID: protoID,
		a:       tbID,
		b:       0,
		pc:      pc,
		data:    icModeStableSlot | slot,
	}
}

//go:noinline
func (ls *LState) storeDictFieldIC(icIdx uint64, tbID, protoID uint64, pc uint32, ver uint64, slot uint32) {
	if tbID == 0 || protoID == 0 || (slot&icModeMask) != 0 {
		return
	}
	tbl := ls.ensurePrivateIC()
	ic := &tbl.entries[icIdx]
	if ic.protoID == protoID && ic.pc == pc {
		if (ic.data & icModeMask) == icModeProto {
			if !icAuxBump(&tbl.aux[icIdx]) {
				return
			}
		} else {
			// Same PC staying in Dict (or taking over from Shape/Transition): reset miss count, keep backoff.
			tbl.aux[icIdx] &^= 0x3f
		}
	} else {
		tbl.aux[icIdx] = 0
	}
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
	tbl := ls.ensurePrivateIC()
	ic := &tbl.entries[icIdx]
	// Preserve an active inline Shape overwrite IC at mixed sites, but allow a
	// transition-dominated phase shift to take over after 4 misses.
	if ic.protoID == protoID && ic.pc == pc && (ic.data&icModeMask) == icModeShape {
		if (ic.data & icShapeTransMask) != icShapeTransMask {
			ic.data += icShapeTransStep
			return
		}
	} else if ic.protoID != protoID || ic.pc != pc {
		tbl.aux[icIdx] = 0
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
	tbl := ls.ensurePrivateIC()
	ic := &tbl.entries[icIdx]
	if ic.protoID == protoID && ic.pc == pc {
		mode := ic.data & icModeMask
		if mode == icModeProto {
			if !icAuxBump(&tbl.aux[icIdx]) {
				return
			}
		} else if mode == icModeShape {
			if ic.a == shapeID {
				ic.data &^= icWay0LowPrio | icShapeTransMask | icShapeProtoMask | icShapeProtoDemoted
				return
			}
			if ic.b == shapeID {
				ic.data &^= icWay1LowPrio | icShapeTransMask | icShapeProtoMask | icShapeProtoDemoted
				return
			}
			if ic.b == 0 {
				ic.b = shapeID
				ic.data = (ic.data &^ ((icSlotMask << icSlot1Shift) | icWay1LowPrio | icShapeTransMask | icShapeProtoMask | icShapeProtoDemoted)) | (slot << icSlot1Shift)
				return
			}
			// Prefer replacing a low-priority nil/missing way before evicting a positive live way.
			if (ic.data & icWay1LowPrio) != 0 {
				ic.b = shapeID
				ic.data = (ic.data &^ ((icSlotMask << icSlot1Shift) | icWay1LowPrio | icShapeTransMask | icShapeProtoMask | icShapeProtoDemoted)) | (slot << icSlot1Shift)
				return
			}
			if (ic.data & icWay0LowPrio) != 0 {
				ic.a = shapeID
				ic.data = (ic.data &^ (icSlotMask | icWay0LowPrio | icShapeTransMask | icShapeProtoMask | icShapeProtoDemoted)) | slot
				return
			}
			if (ic.data & icBitToggle) == 0 {
				ic.b = shapeID
				ic.data = (ic.data &^ ((icSlotMask << icSlot1Shift) | icWay1LowPrio | icShapeTransMask | icShapeProtoMask | icShapeProtoDemoted)) | (slot << icSlot1Shift) | icBitToggle
			} else {
				ic.a = shapeID
				ic.data = (ic.data &^ (icSlotMask | icWay0LowPrio | icBitToggle | icShapeTransMask | icShapeProtoMask | icShapeProtoDemoted)) | slot
			}
			return
		}
	} else {
		tbl.aux[icIdx] = 0
	}
	ic.protoID = protoID
	ic.a = shapeID
	ic.b = 0
	ic.pc = pc
	ic.data = icModeShape | slot
}

//go:noinline
func (ls *LState) storeShapeLowPrioFieldIC(icIdx uint64, shapeID, protoID uint64, pc uint32, slot uint32) {
	if shapeID == 0 || protoID == 0 || (slot >= maxRecordFields && slot != icSlotMissing) {
		return
	}
	if !ls.shouldWarmPrivateIC() {
		return
	}
	tbl := ls.ensurePrivateIC()
	ic := &tbl.entries[icIdx]
	if ic.protoID == protoID && ic.pc == pc {
		mode := ic.data & icModeMask
		if mode == icModeDict || mode == icModeStableSlot {
			// Do not clobber an active positive Dictionary/StableSlot/GKS IC
			// at the same PC for a nil/missing read.
			return
		}
		if mode == icModeProto {
			// Protect an active Proto IC against occasional missing/nil reads,
			// but downgrade to low-prio Shape after 4 sustained misses (e.g., ID overflow or absent keys).
			if (ic.data & icProtoLowEvictMask) != icProtoLowEvictMask {
				ic.data += icProtoLowEvictStep
				return
			}
		} else if mode == icModeShape {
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
	} else {
		tbl.aux[icIdx] = 0
	}
	ic.protoID = protoID
	ic.a = shapeID
	ic.b = 0
	ic.pc = pc
	ic.data = icModeShape | icWay0LowPrio | slot
}

//go:noinline
func (ls *LState) storeProtoMethodIC(icIdx uint64, recvShapeID, mtShapeID, protoID uint64, pc uint32, mSlot, idxSlot uint32) {
	if recvShapeID == 0 || mtShapeID == 0 || protoID == 0 ||
		(recvShapeID|mtShapeID) > 0xffffffff ||
		mSlot >= maxRecordFields || idxSlot >= maxRecordFields {
		return
	}
	if !ls.shouldWarmPrivateIC() {
		return
	}
	pair := (recvShapeID << 32) | mtShapeID
	tbl := ls.ensurePrivateIC()
	ic := &tbl.entries[icIdx]
	if ic.protoID == protoID && ic.pc == pc {
		mode := ic.data & icModeMask
		if mode == icModeProto {
			if ic.a == pair {
				ic.data &^= icProtoWay0FailMask | icProtoLowEvictMask
				return
			}
			if ic.b == pair {
				ic.data &^= icProtoWay1FailMask | icProtoLowEvictMask
				return
			}
			if ic.b == 0 {
				ic.b = pair
				ic.data = (ic.data &^ ((icSlotMask << icSlot1Shift) | (icProtoIdxMask << icProtoIdx1Shift) | icProtoWay1FailMask | icProtoLowEvictMask)) |
					(mSlot << icSlot1Shift) | (idxSlot << icProtoIdx1Shift)
				return
			}
			if (ic.data & icBitToggle) == 0 {
				ic.b = pair
				ic.data = (ic.data &^ ((icSlotMask << icSlot1Shift) | (icProtoIdxMask << icProtoIdx1Shift) | icProtoWay1FailMask | icProtoLowEvictMask)) |
					(mSlot << icSlot1Shift) | (idxSlot << icProtoIdx1Shift) | icBitToggle
			} else {
				ic.a = pair
				ic.data = (ic.data &^ (icSlotMask | (icProtoIdxMask << icProtoIdx0Shift) | icBitToggle | icProtoWay0FailMask | icProtoLowEvictMask)) |
					mSlot | (idxSlot << icProtoIdx0Shift)
			}
			return
		}
		if mode == icModeShape {
			onlyLow := (ic.data&icWay0LowPrio) != 0 && (ic.b == 0 || (ic.data&icWay1LowPrio) != 0)
			if !onlyLow {
				// Preserve positive own-field + MustBeNil coexistence at mixed sites:
				// populate way 1 as MustBeNil when empty so both shapes skip shape.lookup,
				// and only promote to icModeProto after 64 cumulative Proto accesses.
				if ic.b == 0 && ic.a != recvShapeID {
					ic.b = recvShapeID
					ic.data = (ic.data &^ (icSlotMask << icSlot1Shift)) | (icSlotMissing << icSlot1Shift) | icWay1LowPrio
				}
				if (ic.data & icShapeProtoMask) != icShapeProtoMask {
					ic.data += icShapeProtoStep
					return
				}
			} else if (ic.data & icShapeProtoDemoted) != 0 {
				// MustBeNil was demoted after repeated Proto validation failures (e.g., same-layout
				// mixed __index instances): require adaptive backoff visits before re-promoting.
				if !icAuxBump(&tbl.aux[icIdx]) {
					return
				}
			}
		} else if mode == icModeDict {
			// Per-slot adaptive backoff prevents 0% thrashing on 1:4 and 4:4 Proto:Dict
			// sites with zero cross-PC interference.
			if !icAuxBump(&tbl.aux[icIdx]) {
				return
			}
		}
	} else {
		tbl.aux[icIdx] = 0
	}
	ic.protoID = protoID
	ic.a = pair
	ic.b = 0
	ic.pc = pc
	ic.data = icModeProto | (idxSlot << icProtoIdx0Shift) | mSlot
}

// invalidateProtoICWay handles a validation failure on a cached (recvShapeID, mtShapeID)
// pair in icModeProto using independent per-way 2-bit failure counters so neither way
// nor unrelated missing reads can evict a healthy sibling way.
// On the 4th failure of a sole way, it demotes the entry in place to MustBeNil with
// icShapeProtoDemoted set (preserving per-slot backoff in tbl.aux[icIdx]).
// Returns true if the IC entry was handled/preserved and caller should not overwrite it.
func (ls *LState) invalidateProtoICWay(icIdx uint64, protoID uint64, pc uint32, recvShapeID, mtShapeID uint64) bool {
	if ls.ic == &emptyFieldIC || recvShapeID == 0 || mtShapeID == 0 || (recvShapeID|mtShapeID) > 0xffffffff {
		return false
	}
	tbl := ls.ic
	ic := &tbl.entries[icIdx]
	if ic.protoID != protoID || ic.pc != pc || (ic.data&icModeMask) != icModeProto {
		return false
	}
	pair := (recvShapeID << 32) | mtShapeID
	if ic.a == pair {
		if (ic.data & icProtoWay0FailMask) != icProtoWay0FailMask {
			ic.data += icProtoWay0FailStep
			return true
		}
		if ic.b != 0 {
			mSlot1 := (ic.data >> icSlot1Shift) & icSlotMask
			idxSlot1 := (ic.data >> icProtoIdx1Shift) & icProtoIdxMask
			fail1 := (ic.data & icProtoWay1FailMask) >> icProtoWay1FailShift
			lowPr := ic.data & icProtoLowEvictMask
			ic.a = ic.b
			ic.b = 0
			ic.data = icModeProto | (fail1 << icProtoWay0FailShift) | lowPr | (idxSlot1 << icProtoIdx0Shift) | mSlot1
			return true
		}
		// Demote sole failing way in place to MustBeNil with icShapeProtoDemoted set,
		// keeping ic.protoID/ic.pc and per-slot backoff level in tbl.aux[icIdx].
		tbl.aux[icIdx] &^= 0x3f
		ic.a = recvShapeID
		ic.b = 0
		ic.data = icModeShape | icWay0LowPrio | icShapeProtoDemoted | icSlotMissing
		return true
	}
	if ic.b == pair {
		if (ic.data & icProtoWay1FailMask) != icProtoWay1FailMask {
			ic.data += icProtoWay1FailStep
			return true
		}
		mSlot0 := ic.data & icSlotMask
		idxSlot0 := (ic.data >> icProtoIdx0Shift) & icProtoIdxMask
		fail0 := ic.data & icProtoWay0FailMask
		lowPr := ic.data & icProtoLowEvictMask
		ic.b = 0
		ic.data = icModeProto | fail0 | lowPr | (idxSlot0 << icProtoIdx0Shift) | mSlot0
		return true
	}
	return false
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
func opFinishIndexV(L *LState, lbase, A int, tb *LTable, key string, h uint32, mi tvalue) ([]tvalue, *callFrame) {
	if mi.isFunction() {
		L.reg.PushV(mi)
		L.reg.PushV(valTable(tb))
		L.reg.PushV(valString(key))
		L.Call(2, 1)
		v := L.reg.PopV()
		arr := L.reg.array
		arr[lbase+A] = v
		return arr, L.currentFrame
	}
	v := L.getFieldStringHashV(valTable(tb), key, h)
	arr := L.reg.array
	arr[lbase+A] = v
	return arr, L.currentFrame
}

//go:noinline
func opGetTableKSMetaOnlyV(L *LState, proto *FunctionProto, lbase, A, pc int, icIdx uint64, tb *LTable, C int, allowProto bool) ([]tvalue, *callFrame) {
	kidx := C & ^opBitRk
	key := proto.stringConstants[kidx]
	h := proto.strConstHashes[kidx]
	if MaxTableGetLoop >= 2 {
		if mt, ok := tb.Metatable.(*LTable); ok && mt != nil {
			if (mt.nomm & mmIndex) != 0 {
				setSlotNil(&L.reg.array[lbase+A])
				return L.reg.array, L.currentFrame
			}
			var mi tvalue
			if allowProto {
				if mtRec := mt.record; mtRec != nil {
					iSlot, hasIdx := mtRec.shape.lookup("__index", mmHashIndex)
					if !hasIdx {
						setSlotNil(&L.reg.array[lbase+A])
						return L.reg.array, L.currentFrame
					}
					mi = mtRec.slots[iSlot]
					if mi.isNil() {
						setSlotNil(&L.reg.array[lbase+A])
						return L.reg.array, L.currentFrame
					}
					if mi == valTable(mt) {
						if mSlot, found := mtRec.shape.lookup(key, h); found {
							if mv := mtRec.slots[mSlot]; !mv.isNil() {
								if rec := tb.record; rec != nil && (rec.shapeID|mtRec.shapeID) <= 0xffffffff {
									L.storeProtoMethodIC(icIdx, rec.shapeID, mtRec.shapeID, proto.icID, uint32(pc), uint32(mSlot), uint32(iSlot))
								}
								L.reg.array[lbase+A] = mv
								return L.reg.array, L.currentFrame
							}
						}
						if mt.Metatable == LNil {
							setSlotNil(&L.reg.array[lbase+A])
							return L.reg.array, L.currentFrame
						}
						v := L.getFieldStringHashV(valTable(tb), key, h)
						arr := L.reg.array
						arr[lbase+A] = v
						return arr, L.currentFrame
					}
					goto finishMI
				}
			}
			mi = mt.rawGetStringHashV("__index", mmHashIndex)
			if mi.isNil() {
				setSlotNil(&L.reg.array[lbase+A])
				return L.reg.array, L.currentFrame
			}
		finishMI:
			if mi.isTable() {
				miTb := mi.table()
				if mv := miTb.rawGetStringHashV(key, h); !mv.isNil() {
					L.reg.array[lbase+A] = mv
					return L.reg.array, L.currentFrame
				}
				if miTb.Metatable == LNil {
					setSlotNil(&L.reg.array[lbase+A])
					return L.reg.array, L.currentFrame
				}
			}
			return opFinishIndexV(L, lbase, A, tb, key, h, mi)
		}
	}
	v := L.getFieldStringHashV(valTable(tb), key, h)
	arr := L.reg.array
	arr[lbase+A] = v
	return arr, L.currentFrame
}

//go:noinline
func opGetTableKSMissV(L *LState, proto *FunctionProto, lbase, A, pc int, icIdx uint64, tb *LTable, C int, checkProtoHit bool) ([]tvalue, *callFrame) {
	if checkProtoHit && MaxTableGetLoop >= 2 {
		if rec := tb.record; rec != nil {
			ic := &L.ic.entries[icIdx]
			if ic.protoID == proto.icID && ic.pc == uint32(pc) && (ic.data&icModeMask) == icModeProto {
				if mt, ok := tb.Metatable.(*LTable); ok && mt != nil {
					if mtRec := mt.record; mtRec != nil {
						sid := rec.shapeID
						mtSID := mtRec.shapeID
						if (sid | mtSID) <= 0xffffffff {
							pair := (sid << 32) | mtSID
							var mSlot, idxSlot uint32
							hit := false
							if ic.a == pair {
								mSlot = ic.data & icSlotMask
								idxSlot = (ic.data >> icProtoIdx0Shift) & icProtoIdxMask
								hit = true
							} else if ic.b == pair {
								mSlot = (ic.data >> icSlot1Shift) & icSlotMask
								idxSlot = (ic.data >> icProtoIdx1Shift) & icProtoIdxMask
								hit = true
							}
							if hit && mtRec.slots[idxSlot] == valTable(mt) {
								if v := mtRec.slots[mSlot]; !v.isNil() {
									L.reg.array[lbase+A] = v
									return L.reg.array, L.currentFrame
								}
							}
						}
					}
				}
			}
		}
	}
	kidx := C & ^opBitRk
	key := proto.stringConstants[kidx]
	h := proto.strConstHashes[kidx]
	if rec := tb.record; rec != nil {
		// Capture shapeID and update IC BEFORE any potentially reentrant __index lookup.
		sid := rec.shapeID
		if slot, ok := rec.shape.lookup(key, h); ok {
			if v := rec.slots[slot]; !v.isNil() {
				L.storeShapeFieldIC(icIdx, sid, proto.icID, uint32(pc), uint32(slot))
				if pc >= 2 && opGetOpCode(proto.Code[pc-2]) == OP_GETGLOBALKS &&
					L.ic.aux[((proto.icID<<4)^proto.icID^uint64(pc-1))&fieldICMask] < gksDemoteThreshold {
					L.tryPromotePairedGks(proto, pc, tb, sid, uint32(slot), true)
				}
				L.reg.array[lbase+A] = v
				return L.reg.array, L.currentFrame
			}
			// Own-nil slot: cache real slot (never icModeProto) so subsequent own writes stay visible.
			L.storeShapeLowPrioFieldIC(icIdx, sid, proto.icID, uint32(pc), uint32(slot))
		} else {
			// Structurally absent key on receiver Shape.
			if tb.Metatable == LNil {
				L.storeShapeLowPrioFieldIC(icIdx, sid, proto.icID, uint32(pc), icSlotMissing)
				setSlotNil(&L.reg.array[lbase+A])
				return L.reg.array, L.currentFrame
			}
			if MaxTableGetLoop < 2 {
				v := L.getFieldStringHashV(valTable(tb), key, h)
				arr := L.reg.array
				arr[lbase+A] = v
				return arr, L.currentFrame
			}
			if mt, ok := tb.Metatable.(*LTable); ok && mt != nil {
				if (mt.nomm & mmIndex) != 0 {
					var curMtSID uint64
					if mt.record != nil {
						curMtSID = mt.record.shapeID
					}
					if !L.invalidateProtoICWay(icIdx, proto.icID, uint32(pc), sid, curMtSID) {
						L.storeShapeLowPrioFieldIC(icIdx, sid, proto.icID, uint32(pc), icSlotMissing)
					}
					setSlotNil(&L.reg.array[lbase+A])
					return L.reg.array, L.currentFrame
				}
				var mi tvalue
				if mtRec := mt.record; mtRec != nil {
					mtSID := mtRec.shapeID
					iSlot, hasIdx := mtRec.shape.lookup("__index", mmHashIndex)
					if !hasIdx || mtRec.slots[iSlot].isNil() {
						if !L.invalidateProtoICWay(icIdx, proto.icID, uint32(pc), sid, mtSID) {
							L.storeShapeLowPrioFieldIC(icIdx, sid, proto.icID, uint32(pc), icSlotMissing)
						}
						setSlotNil(&L.reg.array[lbase+A])
						return L.reg.array, L.currentFrame
					}
					mi = mtRec.slots[iSlot]
					if mi == valTable(mt) {
						if mSlot, found := mtRec.shape.lookup(key, h); found {
							if mv := mtRec.slots[mSlot]; !mv.isNil() {
								if (sid | mtSID) <= 0xffffffff {
									L.storeProtoMethodIC(icIdx, sid, mtSID, proto.icID, uint32(pc), uint32(mSlot), uint32(iSlot))
								} else {
									L.storeShapeLowPrioFieldIC(icIdx, sid, proto.icID, uint32(pc), icSlotMissing)
								}
								L.reg.array[lbase+A] = mv
								return L.reg.array, L.currentFrame
							}
						}
						if !L.invalidateProtoICWay(icIdx, proto.icID, uint32(pc), sid, mtSID) {
							L.storeShapeLowPrioFieldIC(icIdx, sid, proto.icID, uint32(pc), icSlotMissing)
						}
						if mt.Metatable == LNil {
							setSlotNil(&L.reg.array[lbase+A])
							return L.reg.array, L.currentFrame
						}
						v := L.getFieldStringHashV(valTable(tb), key, h)
						arr := L.reg.array
						arr[lbase+A] = v
						return arr, L.currentFrame
					}
					if !L.invalidateProtoICWay(icIdx, proto.icID, uint32(pc), sid, mtSID) {
						L.storeShapeLowPrioFieldIC(icIdx, sid, proto.icID, uint32(pc), icSlotMissing)
					}
					goto finishMissMI
				}
				L.storeShapeLowPrioFieldIC(icIdx, sid, proto.icID, uint32(pc), icSlotMissing)
				mi = mt.rawGetStringHashV("__index", mmHashIndex)
				if mi.isNil() {
					setSlotNil(&L.reg.array[lbase+A])
					return L.reg.array, L.currentFrame
				}
			finishMissMI:
				if mi.isTable() {
					miTb := mi.table()
					if mv := miTb.rawGetStringHashV(key, h); !mv.isNil() {
						L.reg.array[lbase+A] = mv
						return L.reg.array, L.currentFrame
					}
					if miTb.Metatable == LNil {
						setSlotNil(&L.reg.array[lbase+A])
						return L.reg.array, L.currentFrame
					}
				}
				return opFinishIndexV(L, lbase, A, tb, key, h, mi)
			}
			L.storeShapeLowPrioFieldIC(icIdx, sid, proto.icID, uint32(pc), icSlotMissing)
			v := L.getFieldStringHashV(valTable(tb), key, h)
			arr := L.reg.array
			arr[lbase+A] = v
			return arr, L.currentFrame
		}
	} else if tb.hashCount > 0 {
		if v, slot, hit := tb.rawGetStringHashIC(key, h); hit {
			L.storeDictFieldIC(icIdx, tb.icID, proto.icID, uint32(pc), tb.ver, slot)
			if (tb.flags&tableFlagWatchedAll) != 0 && pc >= 2 && opGetOpCode(proto.Code[pc-2]) == OP_GETGLOBALKS &&
				L.ic.aux[((proto.icID<<4)^proto.icID^uint64(pc-1))&fieldICMask] < gksDemoteThreshold {
				L.tryPromotePairedGks(proto, pc, tb, tb.icID, slot, false)
			}
			L.reg.array[lbase+A] = v
			return L.reg.array, L.currentFrame
		}
	}
	if tb.Metatable == LNil {
		setSlotNil(&L.reg.array[lbase+A])
		return L.reg.array, L.currentFrame
	}
	if MaxTableGetLoop >= 2 {
		if mt, ok := tb.Metatable.(*LTable); ok && mt != nil {
			mi := mt.fastMetaV(mmIndex, "__index", mmHashIndex)
			if mi.isNil() {
				setSlotNil(&L.reg.array[lbase+A])
				return L.reg.array, L.currentFrame
			}
			if mi.isTable() {
				miTb := mi.table()
				if mv := miTb.rawGetStringHashV(key, h); !mv.isNil() {
					L.reg.array[lbase+A] = mv
					return L.reg.array, L.currentFrame
				}
				if miTb.Metatable == LNil {
					setSlotNil(&L.reg.array[lbase+A])
					return L.reg.array, L.currentFrame
				}
			}
			return opFinishIndexV(L, lbase, A, tb, key, h, mi)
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
			ic := &L.ic.entries[icIdx]
			if ic.protoID == proto.icID && ic.pc == uint32(pc) && (ic.data&icModeMask) == icModeTransition {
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

// tryPromotePairedGks upgrades a preceding 1-hop StableSlot OP_GETGLOBALKS IC entry
// directly into a validated 2-hop entry when its paired OP_GETTABLEKS installs a
// fusable own-field IC, avoiding destructive invalidation thrashing on mixed sites.
//
//go:noinline
func (ls *LState) tryPromotePairedGks(proto *FunctionProto, pc int, tb *LTable, modID uint64, modSlot uint32, isShape bool) {
	if pc < 2 || proto.icID == 0 || modID == 0 || modSlot > icGksModMask {
		return
	}
	if opGetOpCode(proto.Code[pc-2]) != OP_GETGLOBALKS {
		return
	}
	gksKeyPC := pc - 1
	gksIdx := ((proto.icID << 4) ^ proto.icID ^ uint64(gksKeyPC)) & fieldICMask
	gksIC := &ls.ic.entries[gksIdx]
	if gksIC.protoID != proto.icID || gksIC.pc != uint32(gksKeyPC) ||
		(gksIC.data&icModeMask) != icModeStableSlot || gksIC.b != 0 {
		return
	}
	prevAux := ls.ic.aux[gksIdx]
	if prevAux >= gksDemoteThreshold {
		// Site already demoted after persistent hop-2 polymorphism: keep inline 1-hop stable.
		return
	}
	cf := ls.currentFrame
	if cf == nil || cf.Fn == nil {
		return
	}
	env := cf.Fn.Env
	if env == nil || env.record != nil || env.icID == 0 || gksIC.a != env.icID {
		return
	}
	envSlot := gksIC.data & icStableSlotMask
	if envSlot > icGksEnvMask || uint(envSlot) >= uint(len(env.nodes)) {
		return
	}
	n := &env.nodes[envSlot]
	if n.state != nodeLive || !env.watchedStringNode(n) || !n.val.isTable() || n.val.table() != tb {
		return
	}
	data := icModeStableSlot | (envSlot << icGksEnvShift) | modSlot
	if isShape {
		data |= icGksShapeBit
	}
	ls.storeGksEntry(gksIdx, proto.icID, uint32(gksKeyPC), env.icID, modID, data, prevAux)
}

// pairedICHasOtherTarget reports whether the paired OP_GETTABLEKS at pc+1 already
// holds a positive live IC for a target other than modID, indicating that this site
// was already polymorphic before its OP_GETGLOBALKS bucket was evicted.
func (ls *LState) pairedICHasOtherTarget(proto *FunctionProto, pc int, modID uint64, isShape bool) bool {
	pairPC := pc + 1
	pairIdx := ((proto.icID << 4) ^ proto.icID ^ uint64(pairPC)) & fieldICMask
	pair := &ls.ic.entries[pairIdx]
	if pair.protoID != proto.icID || pair.pc != uint32(pairPC) {
		return false
	}
	mode := pair.data & icModeMask
	if mode == icModeDict {
		return pair.a != 0 && (isShape || pair.a != modID)
	}
	if mode == icModeShape {
		pos0 := pair.a != 0 && (pair.data&icWay0LowPrio) == 0 && (pair.data&icSlotMask) != icSlotMissing
		pos1 := pair.b != 0 && (pair.data&icWay1LowPrio) == 0 && ((pair.data>>icSlot1Shift)&icSlotMask) != icSlotMissing
		if !isShape {
			return pos0 || pos1
		}
		return (pos0 && pair.a != modID) || (pos1 && pair.b != modID)
	}
	return false
}

// opGetGlobalKSV executes the out-of-line fallback for OP_GETGLOBALKS after the
// inline fast path confirmed a miss or a hop-2 guard mismatch.
// Return codes: 0 = 1-hop fast fallback (no reload),
// 1 = slow 1-hop (reload regArr/cf), 2 = slow 2-hop (skip GETTABLEKS + reload).
//
//go:noinline
func opGetGlobalKSV(L *LState, proto *FunctionProto, dst, pc, Bx int, env *LTable) int {
	if env.record != nil {
		opGetGlobalMissV(L, proto, dst, pc, Bx, env)
		return 1
	}
	if env.icID == 0 {
		key := proto.stringConstants[Bx]
		h := proto.strConstHashes[Bx]
		if v := env.rawGetStringHashV(key, h); !v.isNil() {
			L.reg.array[dst] = v
			return 0
		}
		if env.Metatable != LNil {
			L.currentFrame.Pc = pc
			v := L.getFieldStringHashV(valTable(env), key, h)
			L.reg.array[dst] = v
			return 1
		}
		setSlotNil(&L.reg.array[dst])
		return 0
	}
	icIdx := ((proto.icID << 4) ^ proto.icID ^ uint64(pc)) & fieldICMask
	ic := &L.ic.entries[icIdx]
	if ic.a == env.icID && ic.protoID == proto.icID && ic.pc == uint32(pc) {
		d := ic.data
		if (d&icModeMask) == icModeStableSlot && ic.b != 0 {
			envSlot := (d >> icGksEnvShift) & icGksEnvMask
			L.reg.array[dst] = env.nodes[envSlot].val
			aux := L.ic.aux[icIdx]
			aux++
			L.ic.aux[icIdx] = aux
			if aux >= gksDemoteThreshold {
				// Monotonic demotion after persistent hop-2 target polymorphism:
				// drop to inline 1-hop StableSlot so paired OP_GETTABLEKS IC handles
				// all batch sizes and target mixes without periodic resonance.
				ic.b = 0
				ic.data = icModeStableSlot | envSlot
				return 0
			}
			if (aux & gksRelearnMask) == 0 {
				if opGetGlobalKSMissV(L, proto, dst, pc, Bx, icIdx, env) {
					return 2
				}
				return 1
			}
			return 0
		}
		if (d & icModeMask) == 0 {
			// Unwatched Dictionary 1-hop IC missed due to env.ver churn: revalidate original slot in-place.
			nodes := env.nodes
			if uint(d) < uint(len(nodes)) {
				n := &nodes[d]
				key := proto.stringConstants[Bx]
				h := proto.strConstHashes[Bx]
				keyBits := tagString | uint64(len(key))
				if n.state == nodeLive && n.hash == h && n.key.ptr != nil && n.key.bits == keyBits &&
					(n.key.ptr == unsafe.Pointer(unsafe.StringData(key)) || len(key) == 0 || unsafe.String((*byte)(n.key.ptr), len(key)) == key) {
					if !env.watchedStringNode(n) {
						ic.b = env.ver
						L.reg.array[dst] = n.val
						return 0
					}
				}
			}
		}
	}
	if opGetGlobalKSMissV(L, proto, dst, pc, Bx, icIdx, env) {
		return 2
	}
	return 1
}

//go:noinline
func opGetGlobalKSMissV(L *LState, proto *FunctionProto, dst, pc, Bx int, icIdx uint64, env *LTable) bool {
	key1 := proto.stringConstants[Bx]
	h1 := proto.strConstHashes[Bx]
	v1, envSlot, envWatched, hit1 := env.rawGetStringHashWatchIC(key1, h1)
	if !hit1 {
		if env.Metatable != LNil {
			L.currentFrame.Pc = pc
			v1 = L.getFieldStringHashV(valTable(env), key1, h1)
			L.reg.array[dst] = v1
			return false
		}
		L.reg.array[dst] = valNil
		return false
	}
	ic := &L.ic.entries[icIdx]
	evicted := ic.protoID != proto.icID || ic.pc != uint32(pc)
	var prevAux uint8
	if !evicted && ic.a == env.icID && (ic.data&icModeMask) == icModeStableSlot && ic.b != 0 {
		prevAux = L.ic.aux[icIdx]
	}
	if envWatched && env.icID != 0 && proto.icID != 0 && envSlot <= icGksEnvMask && v1.isTable() {
		mod := v1.table()
		c := opIndexK(opGetArgC(proto.Code[pc]))
		key2 := proto.stringConstants[c]
		h2 := proto.strConstHashes[c]
		if rec := mod.record; rec != nil {
			if rec.shapeID != 0 {
				if modSlot, ok := rec.shape.lookup(key2, h2); ok && uint32(modSlot) <= icGksModMask {
					v2 := rec.slots[modSlot]
					if !v2.isNil() || mod.Metatable == LNil {
						if evicted && L.pairedICHasOtherTarget(proto, pc, rec.shapeID, true) {
							L.storeGksEntry(icIdx, proto.icID, uint32(pc), env.icID, 0, icModeStableSlot|envSlot, gksDemoteThreshold)
						} else {
							L.storeGksEntry(icIdx, proto.icID, uint32(pc), env.icID, rec.shapeID,
								icModeStableSlot|icGksShapeBit|(envSlot<<icGksEnvShift)|uint32(modSlot), prevAux)
						}
						L.reg.array[dst] = v2
						return true
					}
				}
			}
		} else if (mod.flags&tableFlagWatchedAll) != 0 && mod.icID != 0 {
			if v2, modSlot, hit2 := mod.rawGetStringHashIC(key2, h2); hit2 && modSlot <= icGksModMask {
				if evicted && L.pairedICHasOtherTarget(proto, pc, mod.icID, false) {
					L.storeGksEntry(icIdx, proto.icID, uint32(pc), env.icID, 0, icModeStableSlot|envSlot, gksDemoteThreshold)
				} else {
					L.storeGksEntry(icIdx, proto.icID, uint32(pc), env.icID, mod.icID,
						icModeStableSlot|(envSlot<<icGksEnvShift)|modSlot, prevAux)
				}
				L.reg.array[dst] = v2
				return true
			}
		}
	}
	if env.icID != 0 && proto.icID != 0 {
		if envWatched && envSlot <= icStableSlotMask {
			L.storeGksEntry(icIdx, proto.icID, uint32(pc), env.icID, 0, icModeStableSlot|envSlot, prevAux)
		} else if (envSlot & icModeMask) == 0 {
			L.storeGksEntry(icIdx, proto.icID, uint32(pc), env.icID, env.ver, envSlot, 0)
		}
	}
	L.reg.array[dst] = v1
	return false
}

//go:noinline
func opGetGlobalMissV(L *LState, proto *FunctionProto, dst, pc, Bx int, env *LTable) {
	icIdx := ((proto.icID << 4) ^ proto.icID ^ uint64(pc)) & fieldICMask
	if env.record == nil {
		key := proto.stringConstants[Bx]
		h := proto.strConstHashes[Bx]
		if env.icID != 0 && proto.icID != 0 {
			ic := &L.ic.entries[icIdx]
			if ic.a == env.icID && ic.protoID == proto.icID && ic.pc == uint32(pc) && (ic.data&icModeMask) == 0 {
				slot := ic.data
				nodes := env.nodes
				if uint(slot) < uint(len(nodes)) {
					n := &nodes[slot]
					keyBits := tagString | uint64(len(key))
					if n.state == nodeLive && n.hash == h && n.key.ptr != nil && n.key.bits == keyBits &&
						(n.key.ptr == unsafe.Pointer(unsafe.StringData(key)) || len(key) == 0 || unsafe.String((*byte)(n.key.ptr), len(key)) == key) {
						if env.watchedStringNode(n) {
							ic.b = 0
							ic.data = icModeStableSlot | slot
						} else {
							ic.b = env.ver
						}
						L.reg.array[dst] = n.val
						return
					}
				}
			}
		}
		v, slot, watched, hit := env.rawGetStringHashWatchIC(key, h)
		if hit {
			if watched {
				L.storeStableSlotFieldIC(icIdx, env.icID, proto.icID, uint32(pc), slot)
			} else {
				L.storeDictFieldIC(icIdx, env.icID, proto.icID, uint32(pc), env.ver, slot)
			}
			L.reg.array[dst] = v
			return
		}
		if env.Metatable != LNil {
			L.currentFrame.Pc = pc
			v = L.getFieldStringHashV(valTable(env), key, h)
			L.reg.array[dst] = v
			return
		}
		L.reg.array[dst] = v
		return
	}
	rec := env.record
	L.currentFrame.Pc = pc
	sid := rec.shapeID
	ic := &L.ic.entries[icIdx]
	if ic.protoID == proto.icID && ic.pc == uint32(pc) && (ic.data&icModeMask) == icModeShape {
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
					L.reg.array[dst] = v
					return
				}
			}
			if env.Metatable == LNil {
				setSlotNil(&L.reg.array[dst])
				return
			}
			key := proto.stringConstants[Bx]
			h := proto.strConstHashes[Bx]
			if MaxTableGetLoop >= 2 {
				if mt, ok := env.Metatable.(*LTable); ok && mt != nil {
					mi := mt.fastMetaV(mmIndex, "__index", mmHashIndex)
					if mi.isNil() {
						setSlotNil(&L.reg.array[dst])
						return
					}
					if mi.isTable() {
						if mv := mi.table().rawGetStringHashV(key, h); !mv.isNil() {
							L.reg.array[dst] = mv
							return
						}
					}
				}
			}
			v := L.getFieldStringHashV(valTable(env), key, h)
			L.reg.array[dst] = v
			return
		}
	}
	key := proto.stringConstants[Bx]
	h := proto.strConstHashes[Bx]
	if slot, ok := rec.shape.lookup(key, h); ok {
		if v := rec.slots[slot]; !v.isNil() {
			L.storeShapeFieldIC(icIdx, sid, proto.icID, uint32(pc), uint32(slot))
			L.reg.array[dst] = v
			return
		}
		L.storeShapeLowPrioFieldIC(icIdx, sid, proto.icID, uint32(pc), uint32(slot))
	} else {
		L.storeShapeLowPrioFieldIC(icIdx, sid, proto.icID, uint32(pc), icSlotMissing)
	}
	if env.Metatable == LNil {
		setSlotNil(&L.reg.array[dst])
		return
	}
	v := L.getFieldStringHashV(valTable(env), key, h)
	L.reg.array[dst] = v
}

//go:noinline
func opSetGlobalMissV(L *LState, proto *FunctionProto, pc, Bx int, env *LTable, val tvalue) ([]tvalue, *callFrame) {
	if env.record == nil {
		key := proto.stringConstants[Bx]
		h := proto.strConstHashes[Bx]
		if env.Metatable == LNil {
			slot, existed := env.rawSetStringHashV(key, h, val)
			if existed && !val.isNil() {
				icIdx := ((proto.icID << 4) ^ proto.icID ^ uint64(pc)) & fieldICMask
				L.storeDictFieldIC(icIdx, env.icID, proto.icID, uint32(pc), env.ver, slot)
			}
			return L.reg.array, L.currentFrame
		}
		L.currentFrame.Pc = pc
		L.setFieldStringHashV(valTable(env), key, h, val)
		return L.reg.array, L.currentFrame
	}
	rec := env.record
	icIdx := ((proto.icID << 4) ^ proto.icID ^ uint64(pc)) & fieldICMask
	L.currentFrame.Pc = pc
	if !val.isNil() {
		sid := rec.shapeID
		ic := &L.ic.entries[icIdx]
		if ic.protoID == proto.icID && ic.pc == uint32(pc) && (ic.data&icModeMask) == icModeShape {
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
func opNewTableV(L *LState, dst, B, C int) {
	acap := fb2Int(B)
	tb := L.newTable(acap, fb2Int(C))
	if acap > 0 {
		tb.flags |= tableFlagExplicitArrayCap
	}
	L.reg.array[dst] = valTable(tb)
}

//go:noinline
func opPowV(L *LState, proto *FunctionProto, lbase, A, B, C, pc int) ([]tvalue, *callFrame) {
	regArr := L.reg.array
	var lhs, rhs tvalue
	if (B & opBitRk) != 0 {
		lhs = proto.kvals[B & ^opBitRk]
	} else {
		lhs = regArr[lbase+B]
	}
	if (C & opBitRk) != 0 {
		rhs = proto.kvals[C & ^opBitRk]
	} else {
		rhs = regArr[lbase+C]
	}
	if lhs.isNumber() && rhs.isNumber() {
		setSlotNumber(&regArr[lbase+A], LNumber(math.Pow(float64(lhs.number()), float64(rhs.number()))))
		return regArr, L.currentFrame
	}
	L.currentFrame.Pc = pc
	v := objectArithV(L, OP_POW, lhs, rhs)
	arr := L.reg.array
	arr[lbase+A] = v
	return arr, L.currentFrame
}

//go:noinline
func opGetTableSlowV(L *LState, dst int, obj, key tvalue) ([]tvalue, *callFrame) {
	v := L.getFieldV(obj, key)
	arr := L.reg.array
	arr[dst] = v
	return arr, L.currentFrame
}

//go:noinline
func opGetTableMissingSlowV(L *LState, dst int, tb *LTable, key tvalue) ([]tvalue, *callFrame) {
	v := L.getFieldMissingV(valTable(tb), key)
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
		if isStandardNoMeta(tb.Metatable) {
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
		if MaxTableGetLoop >= 2 {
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
		if isStandardNoMeta(tb.Metatable) {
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
		if MaxTableGetLoop >= 2 {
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
func opLenStoreSlowV(L *LState, dst int, lv tvalue, pc int) ([]tvalue, *callFrame) {
	if lv.isTable() {
		tb := lv.table()
		noMeta := isStandardNoMeta(tb.Metatable)
		if !noMeta {
			if mt, ok := tb.Metatable.(*LTable); ok && mt != nil && (mt.nomm&mmLen) != 0 {
				noMeta = true
			}
		}
		if noMeta {
			n := tb.arrLen
			if n > 0 && tb.arrayLastIsNil() {
				setSlotNumber(&L.reg.array[dst], LNumber(tb.lenArraySparse()))
				return L.reg.array, L.currentFrame
			}
			if tb.intHashCount == 0 {
				setSlotNumber(&L.reg.array[dst], LNumber(n))
				return L.reg.array, L.currentFrame
			}
			setSlotNumber(&L.reg.array[dst], LNumber(tb.Len()))
			return L.reg.array, L.currentFrame
		}
	}
	L.currentFrame.Pc = pc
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
func opTForLoopPairsMissV(L *LState, tb *LTable, ctrl tvalue, ic *iterCursor, RA, C int, arrayExhausted bool) bool {
	var rk, rv tvalue
	var sec uint8
	var nextIdx int
	var found bool
	if arrayExhausted {
		rk, rv, sec, nextIdx, found = tb.firstNonArrayCursorV()
	} else {
		rk, rv, sec, nextIdx, found = tb.nextCursorV(ctrl)
	}
	if !found {
		return false
	}
	regArr := L.reg.array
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

func clearSetListTop(reg *registry, regArr []tvalue, B, lbase int, proto *FunctionProto) {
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

func commitSetListArrLen(table *LTable, newLen int) {
	table.arrLen = newLen
	if newLen >= table.removedHigh {
		table.removedHigh = 0
	}
}

func writeSetListFallback(table *LTable, offset int, src []tvalue) {
	for i, v := range src {
		table.rawSetIntV(offset+i+1, v)
	}
}

//go:noinline
func opSetListSlowV(L *LState, proto *FunctionProto, lbase, RA, B, C, instPC int) {
	reg := L.reg
	regArr := reg.array
	nelem := B
	if B == 0 {
		nelem = reg.top - RA - 1
	}
	if nelem <= 0 {
		clearSetListTop(reg, regArr, B, lbase, proto)
		return
	}
	obj := regArr[RA]
	if !obj.isTable() {
		clearSetListTop(reg, regArr, B, lbase, proto)
		if cf := L.currentFrame; cf != nil {
			cf.Pc = instPC
		}
		L.RaiseError("attempt to index a %s value", safeRawTypeName(obj))
		return
	}
	if FieldsPerFlush <= 0 || C <= 0 || C-1 > math.MaxInt/FieldsPerFlush {
		clearSetListTop(reg, regArr, B, lbase, proto)
		if cf := L.currentFrame; cf != nil {
			cf.Pc = instPC
		}
		L.RaiseError("table constructor index overflow")
		return
	}
	offset := (C - 1) * FieldsPerFlush
	if nelem > math.MaxInt-offset {
		clearSetListTop(reg, regArr, B, lbase, proto)
		if cf := L.currentFrame; cf != nil {
			cf.Pc = instPC
		}
		L.RaiseError("table constructor index overflow")
		return
	}
	table := obj.table()
	src := regArr[RA+1 : RA+1+nelem]
	canTrim := offset >= table.arrLen && table.intHashCount == 0
	if !canTrim {
		writeSetListFallback(table, offset, src)
		clearSetListTop(reg, regArr, B, lbase, proto)
		return
	}

	effLen := nelem
	for effLen > 0 && src[effLen-1].isNil() {
		effLen--
	}
	canRange := MaxArrayIndex > 1 && offset < MaxArrayIndex-1 && effLen <= MaxArrayIndex-1-offset
	switch {
	case effLen == 0:
		// All-nil batch in pure append region: keep table unallocated.
	case canRange && offset == 0 && table.arrayKind == arrKindEmpty:
		limit := defaultArrayCap
		if table.arrCap > limit {
			limit = table.arrCap
		}
		inLimit := effLen <= limit
		// Classify batch using raw tvalue tags (never v.Type()).
		hasNil := false
		kind := arrKindEmpty
		for i := 0; i < effLen; i++ {
			vk := arrayValueKind(src[i])
			if vk == arrKindEmpty {
				hasNil = true
				if !inLimit {
					break
				}
				continue
			}
			if kind == arrKindEmpty {
				kind = vk
				if vk == arrKindAny && inLimit {
					break
				}
			} else if kind != vk {
				kind = arrKindAny
				if inLimit {
					break
				}
			}
		}
		if inLimit || !hasNil {
			newCap := table.initialArrayCap(effLen)
			switch kind {
			case arrKindNum:
				dst := make([]uint64, newCap)
				for i := 0; i < effLen; i++ {
					dst[i] = src[i].bits
				}
				table.arrData = unsafe.Pointer(unsafe.SliceData(dst))
			case arrKindBool:
				dst := make([]uint8, newCap)
				for i := 0; i < effLen; i++ {
					dst[i] = uint8(src[i].bits - tagNil)
				}
				table.arrData = unsafe.Pointer(unsafe.SliceData(dst))
			case arrKindAny:
				dst := make([]tvalue, newCap)
				copy(dst, src[:effLen])
				table.arrData = unsafe.Pointer(unsafe.SliceData(dst))
			}
			table.arrCap = newCap
			table.arrayKind = kind
			commitSetListArrLen(table, effLen)
		} else {
			writeSetListFallback(table, 0, src[:effLen])
		}
	case canRange && offset > 0 && table.arrayKind != arrKindEmpty && offset == table.arrLen &&
		offset <= table.arrCap && effLen <= table.arrCap-offset:
		newLen := offset + effLen
		switch table.arrayKind {
		case arrKindAny:
			dst := unsafe.Slice((*tvalue)(table.arrData), table.arrCap)[offset:newLen]
			copy(dst, src[:effLen])
			commitSetListArrLen(table, newLen)
		case arrKindNum:
			compat := true
			for i := 0; i < effLen; i++ {
				if v := src[i]; v.ptr != nil || v.bits > tagNil {
					compat = false
					break
				}
			}
			if compat {
				dst := unsafe.Slice((*uint64)(table.arrData), table.arrCap)[offset:newLen]
				for i := 0; i < effLen; i++ {
					dst[i] = src[i].bits
				}
				commitSetListArrLen(table, newLen)
			} else {
				writeSetListFallback(table, offset, src[:effLen])
			}
		case arrKindBool:
			compat := true
			for i := 0; i < effLen; i++ {
				if v := src[i]; v.ptr != nil || v.bits < tagNil || v.bits > tagTrue {
					compat = false
					break
				}
			}
			if compat {
				dst := unsafe.Slice((*uint8)(table.arrData), table.arrCap)[offset:newLen]
				for i := 0; i < effLen; i++ {
					dst[i] = uint8(src[i].bits - tagNil)
				}
				commitSetListArrLen(table, newLen)
			} else {
				writeSetListFallback(table, offset, src[:effLen])
			}
		}
	default:
		writeSetListFallback(table, offset, src[:effLen])
	}
	clearSetListTop(reg, regArr, B, lbase, proto)
}

//go:noinline
func opClosureSlowV(L *LState, cf *callFrame, proto *FunctionProto, lbase, A, Bx, pc int) int {
	code := proto.Code
	regArr := L.reg.array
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
	x, y := int32(lhs), int32(rhs)
	if x >= 0 && y > 0 && LNumber(x) == lhs && LNumber(y) == rhs {
		return LNumber(x % y)
	}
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
