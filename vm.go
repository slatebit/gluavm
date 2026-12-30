package lua

import (
	"math"
	"unsafe"
)

const ctxCheckInterval = 128

func mainLoop(L *LState, baseSp int) {
	if L.stack.sp == 0 {
		return
	}

	if ctx := L.ctx; ctx != nil {
		if err := ctx.Err(); err != nil {
			L.RaiseError(err.Error())
			return
		}
	}

	cf := &L.stack.array[L.stack.sp-1]
	L.currentFrame = cf
	if cf.Fn.IsG {
		callGFunction(L, false)
		return
	}

	regArr := L.reg.array
	proto := cf.Fn.Proto
	code := proto.Code
	lbase := cf.LocalBase
	pc := cf.Pc
	ctxTicks := ctxCheckInterval
	var A, B, C, RA int

	for {
		regArr = regArr[:len(regArr):len(regArr)]
		inst := code[pc]
		pc++
		switch int(inst >> 26) {
		case OP_MOVE:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			regArr[lbase+A] = regArr[lbase+B]

		case OP_MOVEN:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
			regArr[lbase+A] = regArr[lbase+B]
			for i := 0; i < C; i++ {
				inst = code[pc]
				pc++
				regArr[lbase+int(inst>>18)&0xff] = regArr[lbase+int(inst&0x1ff)]
			}

		case OP_LOADK:
			A = int(inst>>18) & 0xff
			Bx := int(inst & 0x3ffff)
			regArr[lbase+A] = proto.kvals[Bx]

		case OP_LOADBOOL:
			A = int(inst>>18) & 0xff
			setSlotBool(&regArr[lbase+A], (inst&0x1ff) != 0)
			if (inst>>9)&0x1ff != 0 {
				pc++
			}

		case OP_LOADNIL:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			for i := lbase + A; i <= lbase+B; i++ {
				setSlotNil(&regArr[i])
			}

		case OP_GETUPVAL:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			uv := cf.Fn.Upvalues[B]
			if uv.closed || uv.reg == nil {
				regArr[lbase+A] = uv.value
			} else {
				regArr[lbase+A] = uv.reg.array[uv.index]
			}

		case OP_SETUPVAL:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			uv := cf.Fn.Upvalues[B]
			v := regArr[lbase+A]
			if uv.closed || uv.reg == nil {
				uv.value = v
			} else {
				uv.reg.array[uv.index] = v
			}

		case OP_SETGLOBAL:
			A = int(inst>>18) & 0xff
			Bx := int(inst & 0x3ffff)
			v := regArr[lbase+A]
			env := cf.Fn.Env
			if !v.isNil() {
				icIdx := ((proto.icID << 4) ^ proto.icID ^ uint64(pc)) & fieldICMask
				ic := &L.ic.entries[icIdx]
				if ic.a == env.icID && ic.b == env.ver && ic.protoID == proto.icID && ic.pc == uint32(pc) && (ic.data&icModeMask) == 0 {
					env.nodes[ic.data].val = v
					continue
				}
			}
			opSetGlobalMissV(L, proto, pc, Bx, env, v)
			goto reloadAfterOp

		case OP_GETTABLE:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
			obj := regArr[lbase+B]
			var key tvalue
			if (C & opBitRk) != 0 {
				key = proto.kvals[C & ^opBitRk]
			} else {
				key = regArr[lbase+C]
			}
			if obj.isTable() {
				tb := obj.table()
				if key.isNumber() {
					n := key.number()
					k := int(n)
					idx := k - 1
					if uint(idx) < uint(tb.arrLen) && LNumber(k) == n {
						if kind := tb.arrayKind; kind == arrKindNum {
							bits := *(*uint64)(unsafe.Add(tb.arrData, uintptr(idx)*unsafe.Sizeof(uint64(0))))
							if bits != tagNil {
								setSlotBits(&regArr[lbase+A], bits)
								continue
							}
							goto getTableNil
						} else if kind == arrKindAny {
							v := *(*tvalue)(unsafe.Add(tb.arrData, uintptr(idx)*tvalueSize))
							if !v.isNil() {
								regArr[lbase+A] = v
								continue
							}
							goto getTableNil
						} else {
							b := *(*uint8)(unsafe.Add(tb.arrData, uintptr(idx)))
							if b != 0 {
								setSlotBits(&regArr[lbase+A], tagNil|uint64(b))
								continue
							}
							goto getTableNil
						}
					}
				}
				if v := tb.rawGetV(key); !v.isNil() {
					regArr[lbase+A] = v
					continue
				}
			getTableNil:
				m, isM := tb.Metatable.(*LNilType)
				nNil, isN := LNil.(*LNilType)
				if (isN && isM && m == nNil) || (!isN && tb.Metatable == LNil) {
					setSlotNil(&regArr[lbase+A])
					continue
				}
				cf.Pc = pc
				opGetTableMissingSlowV(L, lbase+A, tb, key)
				goto reloadAfterOp
			}
			cf.Pc = pc
			opGetTableSlowV(L, lbase+A, obj, key)
			goto reloadAfterOp

		case OP_GETTABLEKS:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
			obj := regArr[lbase+B]
			if obj.isTable() && (C&opBitRk) != 0 {
				tb := obj.table()
				icIdx := ((proto.icID << 4) ^ proto.icID ^ uint64(pc)) & fieldICMask
				ic := &L.ic.entries[icIdx]
				if rec := tb.record; rec != nil {
					sid := rec.shapeID
					if ic.protoID == proto.icID && ic.pc == uint32(pc) && (ic.data&icModeMask) == icModeShape {
						var slot uint32
						if ic.a == sid {
							slot = ic.data & icSlotMask
						} else if ic.b == sid {
							slot = (ic.data >> icSlot1Shift) & icSlotMask
						} else {
							goto getTableKSMiss
						}
						if slot != icSlotMissing {
							if v := rec.slots[slot]; !v.isNil() {
								regArr[lbase+A] = v
								continue
							}
						}
						if tb.Metatable == LNil {
							setSlotNil(&regArr[lbase+A])
							continue
						}
						cf.Pc = pc
						opGetTableKSMetaOnlyV(L, proto, lbase, A, pc, icIdx, tb, C, slot == icSlotMissing)
						goto reloadAfterOp
					}
				getTableKSMiss:
					cf.Pc = pc
					opGetTableKSMissV(L, proto, lbase, A, pc, icIdx, tb, C, true)
					goto reloadAfterOp
				}
				if ic.a == tb.icID && ic.b == tb.ver && ic.protoID == proto.icID && ic.pc == uint32(pc) && (ic.data&icModeMask) == 0 {
					regArr[lbase+A] = tb.nodes[ic.data].val
					continue
				}
				cf.Pc = pc
				opGetTableKSMissV(L, proto, lbase, A, pc, icIdx, tb, C, false)
				goto reloadAfterOp
			}
			cf.Pc = pc
			opGetTableKSSlowV(L, proto, lbase, A, obj, C)
			goto reloadAfterOp

		case OP_SETTABLE:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
			obj := regArr[lbase+A]
			var key, val tvalue
			if (B & opBitRk) != 0 {
				key = proto.kvals[B & ^opBitRk]
			} else {
				key = regArr[lbase+B]
			}
			if (C & opBitRk) != 0 {
				val = proto.kvals[C & ^opBitRk]
			} else {
				val = regArr[lbase+C]
			}
			if obj.isTable() {
				tb := obj.table()
				m, isM := tb.Metatable.(*LNilType)
				nNil, isN := LNil.(*LNilType)
				if (isN && isM && m == nNil) || (!isN && tb.Metatable == LNil) {
					if key.isNumber() {
						n := key.number()
						k := int(n)
						if k > 0 && LNumber(k) == n {
							idx := k - 1
							if uint(idx) < uint(tb.arrLen) {
								if kind := tb.arrayKind; kind == arrKindNum {
									if val.ptr == nil && val.bits <= tagNil {
										*(*uint64)(unsafe.Add(tb.arrData, uintptr(idx)*unsafe.Sizeof(uint64(0)))) = val.bits
										continue
									}
								} else if kind == arrKindAny {
									*(*tvalue)(unsafe.Add(tb.arrData, uintptr(idx)*tvalueSize)) = val
									continue
								} else {
									if val.ptr == nil && val.bits >= tagNil && val.bits <= tagTrue {
										*(*uint8)(unsafe.Add(tb.arrData, uintptr(idx))) = uint8(val.bits - tagNil)
										continue
									}
								}
								tb.setArrayExistingSlow(idx, val)
								continue
							}
							if k < MaxArrayIndex {
								cf.Pc = pc
								tb.setArrayIntV(k, val)
								continue
							}
						}
					} else if key.isString() {
						s := key.str()
						tb.rawSetStringHashV(s, hashString(s), val)
						continue
					}
				}
			}
			cf.Pc = pc
			opSetTableSlowV(L, obj, key, val)
			goto reloadAfterOp

		case OP_SETTABLEKS:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
			obj := regArr[lbase+A]
			var val tvalue
			if (C & opBitRk) != 0 {
				val = proto.kvals[C & ^opBitRk]
			} else {
				val = regArr[lbase+C]
			}
			if obj.isTable() && (B&opBitRk) != 0 {
				tb := obj.table()
				icIdx := ((proto.icID << 4) ^ proto.icID ^ uint64(pc)) & fieldICMask
				if !val.isNil() {
					ic := &L.ic.entries[icIdx]
					if rec := tb.record; rec != nil {
						sid := rec.shapeID
						if ic.protoID == proto.icID && ic.pc == uint32(pc) && (ic.data&icModeMask) == icModeShape {
							if ic.a == sid {
								slot := ic.data & icSlotMask
								if !rec.slots[slot].isNil() {
									rec.slots[slot] = val
									continue
								}
							} else if ic.b == sid {
								slot := (ic.data >> icSlot1Shift) & icSlotMask
								if !rec.slots[slot].isNil() {
									rec.slots[slot] = val
									continue
								}
							}
						}
					} else if ic.a == tb.icID && ic.b == tb.ver && ic.protoID == proto.icID && ic.pc == uint32(pc) && (ic.data&icModeMask) == 0 {
						tb.nodes[ic.data].val = val
						continue
					}
				}
				cf.Pc = pc
				opSetTableKSMissV(L, proto, pc, icIdx, tb, B, val)
				goto reloadAfterOp
			}
			cf.Pc = pc
			opSetTableKSSlowV(L, proto, lbase, obj, B, val)
			goto reloadAfterOp

		case OP_NEWTABLE:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
			opNewTableV(L, lbase+A, B, C)

		case OP_SELF:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
			selfobj := regArr[lbase+B]
			if selfobj.isTable() && (C&opBitRk) != 0 {
				tb := selfobj.table()
				regArr[lbase+A+1] = selfobj
				icIdx := ((proto.icID << 4) ^ proto.icID ^ uint64(pc)) & fieldICMask
				ic := &L.ic.entries[icIdx]
				if rec := tb.record; rec != nil {
					sid := rec.shapeID
					if ic.protoID == proto.icID && ic.pc == uint32(pc) {
						mode := ic.data & icModeMask
						if mode == icModeProto {
							if MaxTableGetLoop >= 2 {
								if mt, ok := tb.Metatable.(*LTable); ok && mt != nil {
									if mtRec := mt.record; mtRec != nil {
										mtSID := mtRec.shapeID
										if (sid | mtSID) <= 0xffffffff {
											pair := (sid << 32) | mtSID
											var mSlot, idxSlot uint32
											if ic.a == pair {
												mSlot = ic.data & icSlotMask
												idxSlot = (ic.data >> icProtoIdx0Shift) & icProtoIdxMask
											} else if ic.b == pair {
												mSlot = (ic.data >> icSlot1Shift) & icSlotMask
												idxSlot = (ic.data >> icProtoIdx1Shift) & icProtoIdxMask
											} else {
												goto selfMiss
											}
											if mtRec.slots[idxSlot] == valTable(mt) {
												if v := mtRec.slots[mSlot]; !v.isNil() {
													regArr[lbase+A] = v
													continue
												}
											}
										}
									}
								}
							}
							goto selfMiss
						}
						if mode == icModeShape {
							var slot uint32
							if ic.a == sid {
								slot = ic.data & icSlotMask
							} else if ic.b == sid {
								slot = (ic.data >> icSlot1Shift) & icSlotMask
							} else {
								goto selfMiss
							}
							if slot != icSlotMissing {
								if v := rec.slots[slot]; !v.isNil() {
									regArr[lbase+A] = v
									continue
								}
							}
							if tb.Metatable == LNil {
								setSlotNil(&regArr[lbase+A])
								continue
							}
							cf.Pc = pc
							opGetTableKSMetaOnlyV(L, proto, lbase, A, pc, icIdx, tb, C, slot == icSlotMissing)
							goto reloadAfterOp
						}
					}
					goto selfMiss
				}
				if ic.a == tb.icID && ic.b == tb.ver && ic.protoID == proto.icID && ic.pc == uint32(pc) && (ic.data&icModeMask) == 0 {
					regArr[lbase+A] = tb.nodes[ic.data].val
					continue
				}
			selfMiss:
				cf.Pc = pc
				opGetTableKSMissV(L, proto, lbase, A, pc, icIdx, tb, C, false)
				goto reloadAfterOp
			}
			cf.Pc = pc
			opSelfSlowV(L, proto, lbase, A, selfobj, C)
			goto reloadAfterOp

		case OP_ADD:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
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
				setSlotNumber(&regArr[lbase+A], lhs.number()+rhs.number())
				continue
			}
			cf.Pc = pc
			opArithSlowV(L, lbase+A, OP_ADD, lhs, rhs)
			goto reloadAfterOp

		case OP_SUB:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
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
				setSlotNumber(&regArr[lbase+A], lhs.number()-rhs.number())
				continue
			}
			cf.Pc = pc
			opArithSlowV(L, lbase+A, OP_SUB, lhs, rhs)
			goto reloadAfterOp

		case OP_MUL:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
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
				setSlotNumber(&regArr[lbase+A], lhs.number()*rhs.number())
				continue
			}
			cf.Pc = pc
			opArithSlowV(L, lbase+A, OP_MUL, lhs, rhs)
			goto reloadAfterOp

		case OP_DIV:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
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
				setSlotNumber(&regArr[lbase+A], lhs.number()/rhs.number())
				continue
			}
			cf.Pc = pc
			opArithSlowV(L, lbase+A, OP_DIV, lhs, rhs)
			goto reloadAfterOp

		case OP_MOD:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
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
				setSlotNumber(&regArr[lbase+A], luaModulo(lhs.number(), rhs.number()))
				continue
			}
			cf.Pc = pc
			opArithSlowV(L, lbase+A, OP_MOD, lhs, rhs)
			goto reloadAfterOp

		case OP_POW:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
			opPowV(L, proto, lbase, A, B, C, pc)
			goto reloadAfterOp

		case OP_UNM:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			var unaryv tvalue
			if (B & opBitRk) != 0 {
				unaryv = proto.kvals[B & ^opBitRk]
			} else {
				unaryv = regArr[lbase+B]
			}
			if unaryv.isNumber() {
				setSlotNumber(&regArr[lbase+A], -unaryv.number())
				continue
			}
			cf.Pc = pc
			opUnmStoreSlowV(L, lbase+A, unaryv)
			goto reloadAfterOp

		case OP_NOT:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			setSlotBool(&regArr[lbase+A], regArr[lbase+B].isFalse())

		case OP_LEN:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			var lv tvalue
			if (B & opBitRk) != 0 {
				lv = proto.kvals[B & ^opBitRk]
			} else {
				lv = regArr[lbase+B]
			}
			if lv.isString() {
				setSlotNumber(&regArr[lbase+A], LNumber(lv.bits&strLenMask))
				continue
			}
			opLenStoreSlowV(L, lbase+A, lv, pc)
			goto reloadAfterOp

		case OP_CONCAT:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
			cf.Pc = pc
			opConcatSlowV(L, lbase+A, C-B+1, lbase+C)
			goto reloadAfterOp

		case OP_JMP:
			sbx := int(inst&0x3ffff) - opMaxArgSbx
			pc += sbx
			if sbx < 0 && L.ctx != nil {
				goto tickCtx
			}

		case OP_EQ:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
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
			var ret bool
			if lhs.isNumber() {
				if rhs.isNumber() {
					ret = lhs.number() == rhs.number()
				}
			} else if lhs.isExternal() || rhs.isExternal() {
				cf.Pc = pc
				ret, regArr, cf = opEqSlowV(L, lhs, rhs)
			} else if lhs.ptr == rhs.ptr && lhs.bits == rhs.bits {
				ret = true
			} else if lhs.ptr != nil && rhs.ptr != nil && lhs.bits == rhs.bits {
				switch lhs.bits >> tagShift {
				case uint64(LTString):
					ret = lhs.str() == rhs.str()
				case uint64(LTTable), uint64(LTUserData):
					cf.Pc = pc
					ret, regArr, cf = opEqSlowV(L, lhs, rhs)
				case uint64(LTChannel):
					ret = lhs.channel() == rhs.channel()
				}
			}
			if ret == (A == 0) {
				pc++
			} else {
				goto condJmp
			}

		case OP_LT:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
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
			var ret bool
			if lhs.isNumber() && rhs.isNumber() {
				ret = lhs.number() < rhs.number()
			} else if lhs.isString() && rhs.isString() {
				ret = lhs.str() < rhs.str()
			} else {
				cf.Pc = pc
				ret, regArr, cf = opLtSlowV(L, lhs, rhs)
			}
			if ret == (A == 0) {
				pc++
			} else {
				goto condJmp
			}

		case OP_LE:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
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
			var ret bool
			if lhs.isNumber() && rhs.isNumber() {
				ret = lhs.number() <= rhs.number()
			} else if lhs.isString() && rhs.isString() {
				ret = lhs.str() <= rhs.str()
			} else {
				cf.Pc = pc
				ret, regArr, cf = opLeCmpSlowV(L, lhs, rhs)
			}
			if ret == (A == 0) {
				pc++
			} else {
				goto condJmp
			}

		case OP_TEST:
			A = int(inst>>18) & 0xff
			C = int(inst>>9) & 0x1ff
			if regArr[lbase+A].asBool() == (C == 0) {
				pc++
			} else {
				goto condJmp
			}

		case OP_TESTSET:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
			v := regArr[lbase+B]
			if v.asBool() != (C == 0) {
				regArr[lbase+A] = v
				goto condJmp
			}
			pc++

		case OP_CALL:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
			RA = lbase + A
			nargs := B - 1
			if B == 0 {
				nargs = L.reg.top - (RA + 1)
			}
			nret := C - 1
			lv := regArr[RA]
			if lv.isFunction() {
				fn := lv.function()
				if fn.IsG && fn.ffid != 0 {
					if execFastFunc(L, fn, L.reg, regArr, RA, nargs, nret) {
						if B == 0 && nret != MultRet {
							callerTop := lbase + int(proto.NumUsedRegisters)
							if L.reg.top > callerTop {
								for i := callerTop; i < L.reg.top; i++ {
									setSlotNil(&regArr[i])
								}
							}
							L.reg.top = callerTop
						}
						continue
					}
				}
				cf.Pc = pc
				sp := L.stack.sp
				if sp >= L.stack.maxSize {
					L.RaiseError("stack overflow")
				}
				if sp >= len(L.stack.array) {
					L.stack.grow()
					cf = &L.stack.array[sp-1]
				}
				newcf := &L.stack.array[sp]
				newcf.Idx = sp
				newcf.Fn = fn
				newcf.Parent = cf
				newcf.Pc = 0
				newcf.Base = RA
				newcf.LocalBase = RA + 1
				newcf.ReturnBase = RA
				newcf.NArgs = nargs
				newcf.NRet = nret
				newcf.TailCall = 0
				L.stack.sp = sp + 1
				L.currentFrame = newcf
				if !fn.IsG {
					calleeProto := fn.Proto
					if (calleeProto.IsVarArg & VarArgIsVarArg) == 0 {
						newLBase := RA + 1
						np := int(calleeProto.NumParameters)
						nregs := int(calleeProto.NumUsedRegisters)
						prevTop := L.reg.top
						clearEnd := nregs
						if nargs > clearEnd {
							clearEnd = nargs
						}
						req := newLBase + clearEnd
						if req > cap(regArr) {
							if L.reg.top < newLBase+nargs {
								L.reg.top = newLBase + nargs
							}
							L.reg.resize(req)
							regArr = L.reg.array
						}
						fillStart := np
						if nargs < np {
							fillStart = nargs
						}
						fillEnd := prevTop
						if newLBase+nargs > fillEnd {
							fillEnd = newLBase + nargs
						}
						for i := newLBase + fillStart; i < fillEnd; i++ {
							setSlotNil(&regArr[i])
						}
						L.reg.top = newLBase + nregs
						cf = newcf
						proto = calleeProto
						code = proto.Code
						lbase = newLBase
						pc = 0
						if L.ctx != nil {
							goto tickCtx
						}
						continue
					}
					L.initVarArgFrame(newcf)
					regArr = L.reg.array
					cf = newcf
					proto = calleeProto
					code = proto.Code
					lbase = cf.LocalBase
					pc = 0
					if L.ctx != nil {
						goto tickCtx
					}
					continue
				}
				// Go function call
				reqTop := RA + 1 + nargs
				if reqTop > cap(regArr) {
					L.reg.resize(reqTop)
					regArr = L.reg.array
				}
				oldTop := L.reg.top
				L.reg.top = reqTop
				for i := reqTop; i < oldTop; i++ {
					setSlotNil(&regArr[i])
				}
				if callGFunction(L, false) {
					return
				}
				cf = L.currentFrame
				regArr = L.reg.array
				if nret != MultRet {
					callerTop := lbase + int(proto.NumUsedRegisters)
					if L.reg.top < callerTop {
						L.reg.top = callerTop
					}
				}
				continue
			}
			cf.Pc = pc
			if opCallMetaV(L, lv, RA, nargs, nret) {
				return
			}
			cf = L.currentFrame
			regArr = L.reg.array
			proto = cf.Fn.Proto
			code = proto.Code
			lbase = cf.LocalBase
			pc = cf.Pc

		case OP_TAILCALL:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			RA = lbase + A
			nargs := B - 1
			if B == 0 {
				nargs = L.reg.top - (RA + 1)
			}
			lv := regArr[RA]
			cf.Pc = pc
			if L.uvcache != nil && L.uvcache.index >= lbase {
				L.closeUpvalues(lbase)
			}
			if lv.isFunction() {
				fn := lv.function()
				if !fn.IsG && (fn.Proto.IsVarArg&VarArgIsVarArg) == 0 {
					base := cf.Base
					newLBase := base + 1
					calleeProto := fn.Proto
					np := int(calleeProto.NumParameters)
					nregs := int(calleeProto.NumUsedRegisters)
					oldTop := L.reg.top
					req := newLBase + nregs
					if newLBase+nargs > req {
						req = newLBase + nargs
					}
					if req > cap(regArr) {
						if L.reg.top < RA+1+nargs {
							L.reg.top = RA + 1 + nargs
						}
						L.reg.resize(req)
						regArr = L.reg.array
					}
					regArr[base] = lv
					for i := 0; i < nargs; i++ {
						regArr[newLBase+i] = regArr[RA+1+i]
					}
					fillStart := np
					if nargs < np {
						fillStart = nargs
					}
					newTop := newLBase + nregs
					clearEnd := oldTop
					if newTop > clearEnd {
						clearEnd = newTop
					}
					for i := newLBase + fillStart; i < clearEnd; i++ {
						setSlotNil(&regArr[i])
					}
					L.reg.top = newTop
					cf.Fn = fn
					cf.Pc = 0
					cf.LocalBase = newLBase
					cf.NArgs = nargs
					cf.TailCall++
					proto = calleeProto
					code = proto.Code
					lbase = newLBase
					pc = 0
					if L.ctx != nil {
						goto tickCtx
					}
					continue
				}
			}
			if opTailCallSlowV(L, lv, RA, nargs, baseSp) {
				return
			}
			cf = L.currentFrame
			regArr = L.reg.array
			proto = cf.Fn.Proto
			code = proto.Code
			lbase = cf.LocalBase
			pc = cf.Pc

		case OP_RETURN:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			RA = lbase + A
			if L.uvcache != nil && L.uvcache.index >= lbase {
				L.closeUpvalues(lbase)
			}
			if L.Parent != nil && L.stack.sp == 1 {
				cf.Pc = pc
				opReturnCoroutine(L, cf, RA, B)
				return
			}
			retBase := cf.ReturnBase
			wantRet := cf.NRet
			oldTop := L.reg.top
			popIdx := L.stack.sp - 1
			isLast := popIdx == baseSp || popIdx == 0

			if wantRet == 1 && B == 2 {
				L.stack.array[popIdx].Fn = nil
				L.stack.array[popIdx].Parent = nil
				L.stack.sp = popIdx
				regArr[retBase] = regArr[RA]
				for i := retBase + 1; i < oldTop; i++ {
					setSlotNil(&regArr[i])
				}
				if !isLast {
					caller := &L.stack.array[popIdx-1]
					if !caller.Fn.IsG {
						callerProto := caller.Fn.Proto
						L.reg.top = caller.LocalBase + int(callerProto.NumUsedRegisters)
						L.currentFrame = caller
						cf = caller
						proto = callerProto
						code = proto.Code
						lbase = caller.LocalBase
						pc = caller.Pc
						continue
					}
				}
				L.reg.top = retBase + 1
				if popIdx == 0 {
					L.currentFrame = nil
				} else {
					L.currentFrame = &L.stack.array[popIdx-1]
				}
				return
			}

			if wantRet == 0 && !isLast {
				caller := &L.stack.array[popIdx-1]
				if !caller.Fn.IsG {
					L.stack.array[popIdx].Fn = nil
					L.stack.array[popIdx].Parent = nil
					L.stack.sp = popIdx
					for i := retBase; i < oldTop; i++ {
						setSlotNil(&regArr[i])
					}
					callerProto := caller.Fn.Proto
					L.reg.top = caller.LocalBase + int(callerProto.NumUsedRegisters)
					L.currentFrame = caller
					cf = caller
					proto = callerProto
					code = proto.Code
					lbase = caller.LocalBase
					pc = caller.Pc
					continue
				}
			}

			cf.Pc = pc
			var done bool
			done, regArr, cf = opReturnSlowV(L, cf, RA, B, baseSp)
			if done {
				return
			}
			proto = cf.Fn.Proto
			code = proto.Code
			lbase = cf.LocalBase
			pc = cf.Pc

		case OP_FORLOOP:
			RA = lbase + int(inst>>18)&0xff
			s := regArr[RA : RA+4 : RA+4]
			r0, r1, r2 := s[0], s[1], s[2]
			if r0.ptr == nil && r1.ptr == nil && r2.ptr == nil && r0.bits < tagNil && r1.bits < tagNil && r2.bits < tagNil {
				step := LNumber(math.Float64frombits(r2.bits))
				init := LNumber(math.Float64frombits(r0.bits)) + step
				limit := LNumber(math.Float64frombits(r1.bits))
				bits := math.Float64bits(float64(init))
				s[0].bits = bits
				if (step > 0 && init <= limit) || (step <= 0 && init >= limit) {
					pc += int(inst&0x3ffff) - opMaxArgSbx
					s[3].bits = bits
					if s[3].ptr != nil {
						s[3].ptr = nil
					}
					if L.ctx != nil {
						goto tickCtx
					}
				} else {
					s[1].bits = tagNil
					s[2].bits = tagNil
					setSlotNil(&s[3])
				}
				continue
			}
			cf.Pc = pc
			opForLoopErrorV(L, r0, r1)

		case OP_FORPREP:
			RA = lbase + int(inst>>18)&0xff
			if regArr[RA].isNumber() && regArr[RA+2].isNumber() {
				setSlotNumber(&regArr[RA], regArr[RA].number()-regArr[RA+2].number())
				pc += int(inst&0x3ffff) - opMaxArgSbx
				continue
			}
			cf.Pc = pc
			opForPrepErrorV(L, regArr[RA])

		case OP_TFORLOOP:
			A = int(inst>>18) & 0xff
			C = int(inst>>9) & 0x1ff
			RA = lbase + A
			if regArr[RA].isFunction() {
				fn := regArr[RA].function()
				if fn.ffid == ffIPairsAux {
					if regArr[RA+1].isTable() && regArr[RA+2].isNumber() {
						tb := regArr[RA+1].table()
						nextIdx := int(regArr[RA+2].number()) + 1
						idx := nextIdx - 1
						if uint(idx) < uint(tb.arrLen) {
							var v tvalue
							if kind := tb.arrayKind; kind == arrKindNum {
								bits := *(*uint64)(unsafe.Add(tb.arrData, uintptr(idx)*unsafe.Sizeof(uint64(0))))
								if bits == tagNil {
									pc++
									continue
								}
								v = tvalue{bits: bits}
							} else if kind == arrKindAny {
								v = *(*tvalue)(unsafe.Add(tb.arrData, uintptr(idx)*tvalueSize))
								if v.isNil() {
									pc++
									continue
								}
							} else {
								b := *(*uint8)(unsafe.Add(tb.arrData, uintptr(idx)))
								if b == 0 {
									pc++
									continue
								}
								v = tvalue{bits: tagNil | uint64(b)}
							}
							setSlotNumber(&regArr[RA+2], LNumber(nextIdx))
							setSlotNumber(&regArr[RA+3], LNumber(nextIdx))
							if C >= 2 {
								regArr[RA+4] = v
								for j := 2; j < C; j++ {
									setSlotNil(&regArr[RA+3+j])
								}
							}
							goto tforJump
						} else if tb.intHashCount == 0 && nextIdx > tb.arrLen {
							pc++
							continue
						}
					}
				} else if fn.ffid == ffPairsAux || fn.ffid == ffNext {
					if regArr[RA+1].isTable() {
						tb := regArr[RA+1].table()
						ctrl := regArr[RA+2]
						ic := &L.iterCache[RA&3]
						var rk, rv tvalue
						arrayExhausted := false
						if !ctrl.isNil() && ic.regIdx == RA && ic.tbID == tb.icID && ic.ver == tb.ver && ic.tbID != 0 {
							if ic.sec == iterSecHash {
								nodes := tb.nodes
								pos := ic.idx - 1
								if uint(pos) < uint(len(nodes)) && nodes[pos].state == nodeLive &&
									((!ctrl.isExternal() && nodes[pos].key.ptr == ctrl.ptr && nodes[pos].key.bits == ctrl.bits) || valRawEqual(nodes[pos].key, ctrl)) {
									slen := len(nodes)
									for i := ic.idx; i < slen; i++ {
										if nodes[i].state == nodeLive {
											rk = nodes[i].key
											rv = nodes[i].val
											ic.idx = i + 1
											goto emitPair
										}
									}
									pc++
									continue
								}
							} else if ic.sec == iterSecShape {
								if rec := tb.record; rec != nil {
									pos := ic.idx - 1
									slots := rec.slots
									keyVals := rec.shape.keyVals
									if uint(pos) < uint(len(slots)) && !slots[pos].isNil() &&
										((keyVals[pos].ptr == ctrl.ptr && keyVals[pos].bits == ctrl.bits) ||
											(ctrl.isString() && ctrl.str() == rec.shape.keys[pos])) {
										slen := len(slots)
										for i := ic.idx; i < slen; i++ {
											if v := slots[i]; !v.isNil() {
												rk = keyVals[i]
												rv = v
												ic.idx = i + 1
												goto emitPair
											}
										}
										pc++
										continue
									}
								}
							} else if ic.sec == iterSecArray {
								if ctrl.isNumber() && ctrl.number() == LNumber(ic.idx) {
									alen := tb.arrLen
									if i := ic.idx; uint(i) < uint(alen) {
										data := tb.arrData
										if kind := tb.arrayKind; kind == arrKindNum {
											for ; i < alen; i++ {
												if bits := *(*uint64)(unsafe.Add(data, uintptr(i)*unsafe.Sizeof(uint64(0)))); bits != tagNil {
													rk = valNumber(LNumber(i + 1))
													rv = tvalue{bits: bits}
													ic.idx = i + 1
													goto emitPair
												}
											}
										} else if kind == arrKindAny {
											for ; i < alen; i++ {
												if v := *(*tvalue)(unsafe.Add(data, uintptr(i)*tvalueSize)); !v.isNil() {
													rk = valNumber(LNumber(i + 1))
													rv = v
													ic.idx = i + 1
													goto emitPair
												}
											}
										} else {
											for ; i < alen; i++ {
												if b := *(*uint8)(unsafe.Add(data, uintptr(i))); b != 0 {
													rk = valNumber(LNumber(i + 1))
													rv = tvalue{bits: tagNil | uint64(b)}
													ic.idx = i + 1
													goto emitPair
												}
											}
										}
										if tb.hashCount == 0 {
											pc++
											continue
										}
										arrayExhausted = true
									} else if i >= alen {
										if tb.hashCount == 0 {
											pc++
											continue
										}
										arrayExhausted = true
									}
								}
							}
						}
						if opTForLoopPairsMissV(L, tb, ctrl, ic, RA, C, arrayExhausted) {
							goto tforJump
						}
						pc++
						continue
					emitPair:
						regArr[RA+2] = rk
						regArr[RA+3] = rk
						if C >= 2 {
							regArr[RA+4] = rv
							for j := 2; j < C; j++ {
								setSlotNil(&regArr[RA+3+j])
							}
						}
						goto tforJump
					}
				}
			}
			{
				cf.Pc = pc
				var jumped bool
				jumped, regArr, cf = opTForLoopCallSlowV(L, proto, lbase, RA, C)
				if jumped {
					goto tforJump
				}
				pc++
			}

		case OP_SETLIST:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
			instPC := pc
			if C == 0 {
				C = int(code[pc])
				pc++
			}
			opSetListSlowV(L, proto, lbase, lbase+A, B, C, instPC)

		case OP_CLOSE:
			closeIdx := lbase + int(inst>>18)&0xff
			if L.uvcache != nil && L.uvcache.index >= closeIdx {
				L.closeUpvalues(closeIdx)
			}

		case OP_CLOSURE:
			A = int(inst>>18) & 0xff
			Bx := int(inst & 0x3ffff)
			pc = opClosureSlowV(L, cf, proto, lbase, A, Bx, pc)

		case OP_VARARG:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			cf.Pc = pc
			regArr = opVarArgSlowV(L.reg, cf, proto, lbase+A, B)

		case OP_NOP:

		case OP_ADDVV:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
			lhs := regArr[lbase+B]
			rhs := regArr[lbase+C]
			if lhs.isNumber() && rhs.isNumber() {
				setSlotNumber(&regArr[lbase+A], lhs.number()+rhs.number())
				continue
			}
			cf.Pc = pc
			opArithSlowV(L, lbase+A, OP_ADD, lhs, rhs)
			goto reloadAfterOp

		case OP_ADDVN:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
			lhs := regArr[lbase+B]
			if lhs.isNumber() {
				setSlotNumber(&regArr[lbase+A], lhs.number()+proto.numConstants[C])
				continue
			}
			cf.Pc = pc
			opArithSlowV(L, lbase+A, OP_ADD, lhs, proto.kvals[C])
			goto reloadAfterOp

		case OP_SUBVV:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
			lhs := regArr[lbase+B]
			rhs := regArr[lbase+C]
			if lhs.isNumber() && rhs.isNumber() {
				setSlotNumber(&regArr[lbase+A], lhs.number()-rhs.number())
				continue
			}
			cf.Pc = pc
			opArithSlowV(L, lbase+A, OP_SUB, lhs, rhs)
			goto reloadAfterOp

		case OP_SUBVN:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
			lhs := regArr[lbase+B]
			if lhs.isNumber() {
				setSlotNumber(&regArr[lbase+A], lhs.number()-proto.numConstants[C])
				continue
			}
			cf.Pc = pc
			opArithSlowV(L, lbase+A, OP_SUB, lhs, proto.kvals[C])
			goto reloadAfterOp

		case OP_MULVV:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
			lhs := regArr[lbase+B]
			rhs := regArr[lbase+C]
			if lhs.isNumber() && rhs.isNumber() {
				setSlotNumber(&regArr[lbase+A], lhs.number()*rhs.number())
				continue
			}
			cf.Pc = pc
			opArithSlowV(L, lbase+A, OP_MUL, lhs, rhs)
			goto reloadAfterOp

		case OP_MULVN:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
			lhs := regArr[lbase+B]
			if lhs.isNumber() {
				setSlotNumber(&regArr[lbase+A], lhs.number()*proto.numConstants[C])
				continue
			}
			cf.Pc = pc
			opArithSlowV(L, lbase+A, OP_MUL, lhs, proto.kvals[C])
			goto reloadAfterOp

		case OP_DIVVV:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
			lhs := regArr[lbase+B]
			rhs := regArr[lbase+C]
			if lhs.isNumber() && rhs.isNumber() {
				setSlotNumber(&regArr[lbase+A], lhs.number()/rhs.number())
				continue
			}
			cf.Pc = pc
			opArithSlowV(L, lbase+A, OP_DIV, lhs, rhs)
			goto reloadAfterOp

		case OP_DIVVN:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
			lhs := regArr[lbase+B]
			if lhs.isNumber() {
				setSlotNumber(&regArr[lbase+A], lhs.number()/proto.numConstants[C])
				continue
			}
			cf.Pc = pc
			opArithSlowV(L, lbase+A, OP_DIV, lhs, proto.kvals[C])
			goto reloadAfterOp

		case OP_LTVN:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
			lhs := regArr[lbase+B]
			var ret bool
			if lhs.isNumber() {
				ret = lhs.number() < proto.numConstants[C]
			} else {
				cf.Pc = pc
				ret, regArr, cf = opLtSlowV(L, lhs, proto.kvals[C])
			}
			if ret == (A == 0) {
				pc++
			} else {
				goto condJmp
			}

		case OP_LEVN:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
			lhs := regArr[lbase+B]
			var ret bool
			if lhs.isNumber() {
				ret = lhs.number() <= proto.numConstants[C]
			} else {
				cf.Pc = pc
				ret, regArr, cf = opLeCmpSlowV(L, lhs, proto.kvals[C])
			}
			if ret == (A == 0) {
				pc++
			} else {
				goto condJmp
			}

		case OP_GETTABLEI:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff // 1..255
			obj := regArr[lbase+B]
			if obj.isTable() {
				tb := obj.table()
				idx := C - 1
				if uint(idx) < uint(tb.arrLen) {
					if kind := tb.arrayKind; kind == arrKindNum {
						bits := *(*uint64)(unsafe.Add(tb.arrData, uintptr(idx)*unsafe.Sizeof(uint64(0))))
						if bits != tagNil {
							setSlotBits(&regArr[lbase+A], bits)
							continue
						}
						goto getTableINil
					} else if kind == arrKindAny {
						v := *(*tvalue)(unsafe.Add(tb.arrData, uintptr(idx)*tvalueSize))
						if !v.isNil() {
							regArr[lbase+A] = v
							continue
						}
						goto getTableINil
					} else {
						b := *(*uint8)(unsafe.Add(tb.arrData, uintptr(idx)))
						if b != 0 {
							setSlotBits(&regArr[lbase+A], tagNil|uint64(b))
							continue
						}
						goto getTableINil
					}
				} else if idx >= 0 && tb.intHashCount == 0 {
					goto getTableINil
				}
				goto getTableISlow
			getTableINil:
				m, isM := tb.Metatable.(*LNilType)
				nNil, isN := LNil.(*LNilType)
				if (isN && isM && m == nNil) || (!isN && tb.Metatable == LNil) {
					setSlotNil(&regArr[lbase+A])
					continue
				}
				cf.Pc = pc
				opGetTableMissingSlowV(L, lbase+A, tb, valNumber(LNumber(C)))
				goto reloadAfterOp
			}
		getTableISlow:
			cf.Pc = pc
			opGetTableSlowV(L, lbase+A, obj, valNumber(LNumber(C)))
			goto reloadAfterOp

		case OP_SETTABLEI:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff) // 1..255
			C = int(inst>>9) & 0x1ff
			obj := regArr[lbase+A]
			var val tvalue
			if (C & opBitRk) != 0 {
				val = proto.kvals[C & ^opBitRk]
			} else {
				val = regArr[lbase+C]
			}
			if obj.isTable() {
				tb := obj.table()
				m, isM := tb.Metatable.(*LNilType)
				nNil, isN := LNil.(*LNilType)
				if (isN && isM && m == nNil) || (!isN && tb.Metatable == LNil) {
					idx := B - 1
					if uint(idx) < uint(tb.arrLen) {
						if kind := tb.arrayKind; kind == arrKindNum {
							if val.ptr == nil && val.bits <= tagNil {
								*(*uint64)(unsafe.Add(tb.arrData, uintptr(idx)*unsafe.Sizeof(uint64(0)))) = val.bits
								continue
							}
						} else if kind == arrKindAny {
							*(*tvalue)(unsafe.Add(tb.arrData, uintptr(idx)*tvalueSize)) = val
							continue
						} else {
							if val.ptr == nil && val.bits >= tagNil && val.bits <= tagTrue {
								*(*uint8)(unsafe.Add(tb.arrData, uintptr(idx))) = uint8(val.bits - tagNil)
								continue
							}
						}
						tb.setArrayExistingSlow(idx, val)
						continue
					}
					tb.rawSetIntV(B, val)
					continue
				}
			}
			cf.Pc = pc
			opSetFieldSlowV(L, obj, valNumber(LNumber(B)), val)
			goto reloadAfterOp

		case OP_NEWRECORD:
			A = int(inst>>18) & 0xff
			Bx := int(inst & 0x3ffff)
			opNewRecordV(L, proto, regArr, lbase, A, Bx)

		case OP_INITRECORD:
			A = int(inst>>18) & 0xff
			B = int(inst & 0x1ff)
			C = int(inst>>9) & 0x1ff
			cf.Pc = pc
			opInitRecordV(L, proto, regArr, lbase, A, B, C)
			goto reloadAfterOp

		case OP_GETGLOBAL:
			A = int(inst>>18) & 0xff
			env := cf.Fn.Env
			ic := &L.ic.entries[((proto.icID<<4)^proto.icID^uint64(pc))&fieldICMask]
			if ic.a == env.icID && ic.protoID == proto.icID && ic.pc == uint32(pc) {
				d := ic.data
				if (d&icModeMask) == icModeStableSlot || ((d&icModeMask) == 0 && ic.b == env.ver) {
					regArr[lbase+A] = env.nodes[d&icStableSlotMask].val
					continue
				}
			}
			opGetGlobalMissV(L, proto, lbase+A, pc, int(inst&0x3ffff), env)
			goto reloadAfterOp

		case OP_GETGLOBALKS:
			A = int(inst>>18) & 0xff
			env := cf.Fn.Env
			ic := &L.ic.entries[((proto.icID<<4)^proto.icID^uint64(pc))&fieldICMask]
			if ic.a == env.icID && ic.protoID == proto.icID && ic.pc == uint32(pc) {
				d := ic.data
				if (d&icModeMask) == icModeStableSlot && ic.b != 0 {
					v1 := env.nodes[(d>>icGksEnvShift)&icGksEnvMask].val
					if v1.isTable() {
						mod := v1.table()
						if (d & icGksShapeBit) == 0 {
							if mod.icID == ic.b {
								regArr[lbase+A] = mod.nodes[d&icGksModMask].val
								pc++
								continue
							}
						} else if rec := mod.record; rec != nil && rec.shapeID == ic.b {
							gv := rec.slots[d&icGksModMask]
							if !gv.isNil() || mod.Metatable == LNil {
								regArr[lbase+A] = gv
								pc++
								continue
							}
						}
					}
				} else if (d&icModeMask) == icModeStableSlot || ((d&icModeMask) == 0 && ic.b == env.ver) {
					regArr[lbase+A] = env.nodes[d&icStableSlotMask].val
					continue
				}
			}
			if r := opGetGlobalKSV(L, proto, lbase+A, pc, int(inst&0x3ffff), env); r != 0 {
				if r == 2 {
					pc++
				}
				goto reloadAfterOp
			}
			continue

		default:
			opInvalidOpcodeV(L, cf, pc, int(inst>>26))
		}
		continue

		// Shared reload tail for non-frame-switching helpers whose return values
		// are guaranteed identical to (L.reg.array, L.currentFrame).
	reloadAfterOp:
		regArr = L.reg.array
		cf = L.currentFrame
		continue

	tforJump:
		pc += int(code[pc]&0x3ffff) - opMaxArgSbx + 1
		if L.ctx != nil {
			goto tickCtx
		}
		continue

	condJmp:
		if jmpInst := code[pc]; int(jmpInst>>26) == OP_JMP {
			sbx := int(jmpInst&0x3ffff) - opMaxArgSbx
			pc += sbx + 1
			if sbx < 0 && L.ctx != nil {
				goto tickCtx
			}
		}
		continue

	tickCtx:
		ctxTicks--
		if ctxTicks == 0 {
			if checkCtxSlow(L, pc, &ctxTicks) {
				return
			}
			regArr = L.reg.array
			cf = L.currentFrame
		}
	}
}
