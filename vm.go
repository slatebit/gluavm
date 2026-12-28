package lua

import "math"

const ctxCheckInterval = 128

func mainLoop(L *LState, baseSp int) {
	stack := L.stack
	if stack.sp == 0 {
		return
	}

	if L.ctx != nil && L.ctx.Err() != nil {
		L.RaiseError(L.ctx.Err().Error())
		return
	}

	cf := &stack.array[stack.sp-1]
	L.currentFrame = cf
	if cf.Fn.IsG {
		callGFunction(L, false)
		return
	}

	reg := L.reg
	regArr := reg.array
	proto := cf.Fn.Proto
	code := proto.Code
	lbase := cf.LocalBase
	pc := cf.Pc
	ctxTicks := ctxCheckInterval

	for {
		inst := code[pc]
		pc++
		switch int(inst >> 26) {
		case OP_MOVE:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			regArr[lbase+A] = regArr[lbase+B]

		case OP_MOVEN:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
			regArr[lbase+A] = regArr[lbase+B]
			for i := 0; i < C; i++ {
				inst = code[pc]
				pc++
				regArr[lbase+int(inst>>18)&0xff] = regArr[lbase+int(inst&0x1ff)]
			}

		case OP_LOADK:
			A := int(inst>>18) & 0xff
			Bx := int(inst & 0x3ffff)
			regArr[lbase+A] = proto.kvals[Bx]

		case OP_LOADBOOL:
			A := int(inst>>18) & 0xff
			setSlotBool(&regArr[lbase+A], (inst&0x1ff) != 0)
			if (inst>>9)&0x1ff != 0 {
				pc++
			}

		case OP_LOADNIL:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			for i := lbase + A; i <= lbase+B; i++ {
				setSlotNil(&regArr[i])
			}

		case OP_GETUPVAL:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			uv := cf.Fn.Upvalues[B]
			if uv.closed || uv.reg == nil {
				regArr[lbase+A] = uv.value
			} else {
				regArr[lbase+A] = uv.reg.array[uv.index]
			}

		case OP_SETUPVAL:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			uv := cf.Fn.Upvalues[B]
			v := regArr[lbase+A]
			if uv.closed || uv.reg == nil {
				uv.value = v
			} else {
				uv.reg.array[uv.index] = v
			}

		case OP_GETGLOBAL:
			A := int(inst>>18) & 0xff
			Bx := int(inst & 0x3ffff)
			env := cf.Fn.Env
			icIdx := ((proto.icID << 4) ^ proto.icID ^ uint64(pc)) & fieldICMask
			ic := &L.ic.entries[icIdx]
			if ic.a == env.icID && ic.b == env.ver && ic.protoID == proto.icID && ic.pc == uint32(pc) && (ic.data&icModeMask) == 0 {
				regArr[lbase+A] = env.nodes[ic.data].val
				continue
			}
			if env.record != nil {
				cf.Pc = pc
				regArr, cf = opGetGlobalShapeV(L, proto, lbase, A, pc, Bx, env)
				continue
			}
			key := proto.stringConstants[Bx]
			h := proto.strConstHashes[Bx]
			v, slot, hit := env.rawGetStringHashIC(key, h)
			if hit {
				L.storeDictFieldIC(icIdx, env.icID, proto.icID, uint32(pc), env.ver, slot)
				regArr[lbase+A] = v
				continue
			}
			if env.Metatable != LNil {
				cf.Pc = pc
				regArr, cf = opGetFieldStringSlowV(L, lbase+A, valTable(env), key, h)
				continue
			}
			regArr[lbase+A] = v

		case OP_SETGLOBAL:
			A := int(inst>>18) & 0xff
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
			if env.record != nil {
				cf.Pc = pc
				regArr, cf = opSetGlobalShapeV(L, proto, pc, Bx, env, v)
				continue
			}
			key := proto.stringConstants[Bx]
			h := proto.strConstHashes[Bx]
			if env.Metatable == LNil {
				slot, existed := env.rawSetStringHashV(key, h, v)
				if existed && !v.isNil() {
					icIdx := ((proto.icID << 4) ^ proto.icID ^ uint64(pc)) & fieldICMask
					L.storeDictFieldIC(icIdx, env.icID, proto.icID, uint32(pc), env.ver, slot)
				}
				continue
			}
			cf.Pc = pc
			regArr, cf = opSetFieldStringSlowV(L, valTable(env), key, h, v)

		case OP_GETTABLE:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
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
					idx := int(n) - 1
					if LNumber(idx+1) == n && uint(idx) < uint(len(tb.array)) {
						v := tb.array[idx]
						if !v.isNil() || tb.Metatable == LNil {
							regArr[lbase+A] = v
							continue
						}
					}
				}
				v := tb.rawGetV(key)
				if !v.isNil() || tb.Metatable == LNil {
					regArr[lbase+A] = v
					continue
				}
			}
			cf.Pc = pc
			regArr, cf = opGetTableSlowV(L, lbase+A, obj, key)

		case OP_GETTABLEKS:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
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
						regArr, cf = opGetTableKSMetaOnlyV(L, proto, lbase, A, pc, icIdx, tb, C, slot == icSlotMissing)
						continue
					}
				getTableKSMiss:
					cf.Pc = pc
					regArr, cf = opGetTableKSMissV(L, proto, lbase, A, pc, icIdx, tb, C, true)
					continue
				}
				if ic.a == tb.icID && ic.b == tb.ver && ic.protoID == proto.icID && ic.pc == uint32(pc) && (ic.data&icModeMask) == 0 {
					regArr[lbase+A] = tb.nodes[ic.data].val
					continue
				}
				cf.Pc = pc
				regArr, cf = opGetTableKSMissV(L, proto, lbase, A, pc, icIdx, tb, C, false)
				continue
			}
			cf.Pc = pc
			regArr, cf = opGetTableKSSlowV(L, proto, lbase, A, obj, C)

		case OP_SETTABLE:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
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
				if tb.Metatable == LNil {
					if key.isNumber() {
						n := key.number()
						idx := int(n) - 1
						if LNumber(idx+1) == n && uint(idx) < uint(len(tb.array)) {
							tb.array[idx] = val
							continue
						}
					} else if key.isString() {
						s := key.str()
						tb.rawSetStringHashV(s, hashString(s), val)
						continue
					}
				}
			}
			cf.Pc = pc
			regArr, cf = opSetTableSlowV(L, obj, key, val)

		case OP_SETTABLEKS:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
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
				regArr, cf = opSetTableKSMissV(L, proto, pc, icIdx, tb, B, val)
				continue
			}
			cf.Pc = pc
			regArr, cf = opSetTableKSSlowV(L, proto, lbase, obj, B, val)

		case OP_NEWTABLE:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
			regArr[lbase+A] = valTable(L.newTable(fb2Int(B), fb2Int(C)))

		case OP_SELF:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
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
							regArr, cf = opGetTableKSMetaOnlyV(L, proto, lbase, A, pc, icIdx, tb, C, slot == icSlotMissing)
							continue
						}
					}
				selfMiss:
					cf.Pc = pc
					regArr, cf = opGetTableKSMissV(L, proto, lbase, A, pc, icIdx, tb, C, false)
					continue
				}
				if ic.a == tb.icID && ic.b == tb.ver && ic.protoID == proto.icID && ic.pc == uint32(pc) && (ic.data&icModeMask) == 0 {
					regArr[lbase+A] = tb.nodes[ic.data].val
					continue
				}
				cf.Pc = pc
				regArr, cf = opGetTableKSMissV(L, proto, lbase, A, pc, icIdx, tb, C, false)
				continue
			}
			cf.Pc = pc
			regArr, cf = opSelfSlowV(L, proto, lbase, A, selfobj, C)

		case OP_ADD:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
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
			regArr, cf = opArithSlowV(L, lbase+A, OP_ADD, lhs, rhs)

		case OP_SUB:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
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
			regArr, cf = opArithSlowV(L, lbase+A, OP_SUB, lhs, rhs)

		case OP_MUL:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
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
			regArr, cf = opArithSlowV(L, lbase+A, OP_MUL, lhs, rhs)

		case OP_DIV:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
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
			regArr, cf = opArithSlowV(L, lbase+A, OP_DIV, lhs, rhs)

		case OP_MOD:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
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
			regArr, cf = opArithSlowV(L, lbase+A, OP_MOD, lhs, rhs)

		case OP_POW:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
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
				continue
			}
			cf.Pc = pc
			regArr, cf = opArithSlowV(L, lbase+A, OP_POW, lhs, rhs)

		case OP_UNM:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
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
			regArr, cf = opUnmStoreSlowV(L, lbase+A, unaryv)

		case OP_NOT:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			setSlotBool(&regArr[lbase+A], regArr[lbase+B].isFalse())

		case OP_LEN:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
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
			if lv.isTable() {
				tb := lv.table()
				if tb.Metatable == LNil {
					setSlotNumber(&regArr[lbase+A], LNumber(tb.Len()))
					continue
				}
				if mt, ok := tb.Metatable.(*LTable); ok && mt != nil && (mt.nomm&mmLen) != 0 {
					setSlotNumber(&regArr[lbase+A], LNumber(tb.Len()))
					continue
				}
			}
			cf.Pc = pc
			regArr, cf = opLenStoreSlowV(L, lbase+A, lv)

		case OP_CONCAT:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
			cf.Pc = pc
			regArr, cf = opConcatSlowV(L, lbase+A, C-B+1, lbase+C)

		case OP_JMP:
			sbx := int(inst&0x3ffff) - opMaxArgSbx
			pc += sbx
			if sbx < 0 && L.ctx != nil {
				goto tickCtx
			}

		case OP_EQ:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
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
			} else if jmpInst := code[pc]; int(jmpInst>>26) == OP_JMP {
				sbx := int(jmpInst&0x3ffff) - opMaxArgSbx
				pc += sbx + 1
				if sbx < 0 && L.ctx != nil {
					goto tickCtx
				}
			}

		case OP_LT:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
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
			} else if jmpInst := code[pc]; int(jmpInst>>26) == OP_JMP {
				sbx := int(jmpInst&0x3ffff) - opMaxArgSbx
				pc += sbx + 1
				if sbx < 0 && L.ctx != nil {
					goto tickCtx
				}
			}

		case OP_LE:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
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
			} else if jmpInst := code[pc]; int(jmpInst>>26) == OP_JMP {
				sbx := int(jmpInst&0x3ffff) - opMaxArgSbx
				pc += sbx + 1
				if sbx < 0 && L.ctx != nil {
					goto tickCtx
				}
			}

		case OP_TEST:
			A := int(inst>>18) & 0xff
			C := int(inst>>9) & 0x1ff
			if regArr[lbase+A].asBool() == (C == 0) {
				pc++
			} else if jmpInst := code[pc]; int(jmpInst>>26) == OP_JMP {
				sbx := int(jmpInst&0x3ffff) - opMaxArgSbx
				pc += sbx + 1
				if sbx < 0 && L.ctx != nil {
					goto tickCtx
				}
			}

		case OP_TESTSET:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
			v := regArr[lbase+B]
			if v.asBool() != (C == 0) {
				regArr[lbase+A] = v
				if jmpInst := code[pc]; int(jmpInst>>26) == OP_JMP {
					sbx := int(jmpInst&0x3ffff) - opMaxArgSbx
					pc += sbx + 1
					if sbx < 0 && L.ctx != nil {
						goto tickCtx
					}
				}
			} else {
				pc++
			}

		case OP_CALL:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
			RA := lbase + A
			nargs := B - 1
			if B == 0 {
				nargs = reg.top - (RA + 1)
			}
			nret := C - 1
			lv := regArr[RA]
			if lv.isFunction() {
				fn := lv.function()
				if fn.IsG && fn.ffid != 0 {
					if execFastFunc(L, fn, reg, regArr, RA, nargs, nret) {
						if B == 0 && nret != MultRet {
							callerTop := lbase + int(proto.NumUsedRegisters)
							if reg.top > callerTop {
								for i := callerTop; i < reg.top; i++ {
									setSlotNil(&regArr[i])
								}
							}
							reg.top = callerTop
						}
						continue
					}
				}
				cf.Pc = pc
				sp := stack.sp
				if sp >= stack.maxSize {
					L.RaiseError("stack overflow")
				}
				if sp >= len(stack.array) {
					stack.grow()
					cf = &stack.array[sp-1]
				}
				newcf := &stack.array[sp]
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
				stack.sp = sp + 1
				L.currentFrame = newcf
				if !fn.IsG {
					calleeProto := fn.Proto
					if (calleeProto.IsVarArg & VarArgIsVarArg) == 0 {
						newLBase := RA + 1
						np := int(calleeProto.NumParameters)
						nregs := int(calleeProto.NumUsedRegisters)
						prevTop := reg.top
						clearEnd := nregs
						if nargs > clearEnd {
							clearEnd = nargs
						}
						req := newLBase + clearEnd
						if req > cap(regArr) {
							if reg.top < newLBase+nargs {
								reg.top = newLBase + nargs
							}
							reg.resize(req)
							regArr = reg.array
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
						reg.top = newLBase + nregs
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
					regArr = reg.array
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
					reg.resize(reqTop)
					regArr = reg.array
				}
				oldTop := reg.top
				reg.top = reqTop
				for i := reqTop; i < oldTop; i++ {
					setSlotNil(&regArr[i])
				}
				if callGFunction(L, false) {
					return
				}
				cf = L.currentFrame
				regArr = reg.array
				if nret != MultRet {
					callerTop := lbase + int(proto.NumUsedRegisters)
					if reg.top < callerTop {
						reg.top = callerTop
					}
				}
				continue
			}
			cf.Pc = pc
			if opCallMetaV(L, lv, RA, nargs, nret) {
				return
			}
			cf = L.currentFrame
			regArr = reg.array
			proto = cf.Fn.Proto
			code = proto.Code
			lbase = cf.LocalBase
			pc = cf.Pc

		case OP_TAILCALL:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			RA := lbase + A
			nargs := B - 1
			if B == 0 {
				nargs = reg.top - (RA + 1)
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
					oldTop := reg.top
					req := newLBase + nregs
					if newLBase+nargs > req {
						req = newLBase + nargs
					}
					if req > cap(regArr) {
						if reg.top < RA+1+nargs {
							reg.top = RA + 1 + nargs
						}
						reg.resize(req)
						regArr = reg.array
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
					reg.top = newTop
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
			if opTailCallSlowV(L, cf, lv, RA, nargs, baseSp) {
				return
			}
			cf = L.currentFrame
			regArr = reg.array
			proto = cf.Fn.Proto
			code = proto.Code
			lbase = cf.LocalBase
			pc = cf.Pc

		case OP_RETURN:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			RA := lbase + A
			if L.uvcache != nil && L.uvcache.index >= lbase {
				L.closeUpvalues(lbase)
			}
			if L.Parent != nil && stack.sp == 1 {
				cf.Pc = pc
				opReturnCoroutine(L, cf, RA, B)
				return
			}
			retBase := cf.ReturnBase
			wantRet := cf.NRet
			oldTop := reg.top
			popIdx := stack.sp - 1
			isLast := popIdx == baseSp || popIdx == 0

			if wantRet == 1 && B == 2 {
				stack.array[popIdx].Fn = nil
				stack.array[popIdx].Parent = nil
				stack.sp = popIdx
				regArr[retBase] = regArr[RA]
				for i := retBase + 1; i < oldTop; i++ {
					setSlotNil(&regArr[i])
				}
				if !isLast {
					caller := &stack.array[popIdx-1]
					if !caller.Fn.IsG {
						callerProto := caller.Fn.Proto
						reg.top = caller.LocalBase + int(callerProto.NumUsedRegisters)
						L.currentFrame = caller
						cf = caller
						proto = callerProto
						code = proto.Code
						lbase = caller.LocalBase
						pc = caller.Pc
						continue
					}
				}
				reg.top = retBase + 1
				if popIdx == 0 {
					L.currentFrame = nil
				} else {
					L.currentFrame = &stack.array[popIdx-1]
				}
				return
			}

			if wantRet == 0 && !isLast {
				caller := &stack.array[popIdx-1]
				if !caller.Fn.IsG {
					stack.array[popIdx].Fn = nil
					stack.array[popIdx].Parent = nil
					stack.sp = popIdx
					for i := retBase; i < oldTop; i++ {
						setSlotNil(&regArr[i])
					}
					callerProto := caller.Fn.Proto
					reg.top = caller.LocalBase + int(callerProto.NumUsedRegisters)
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
			RA := lbase + int(inst>>18)&0xff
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
					if s[3].ptr != nil {
						s[3].ptr = nil
					}
					s[3].bits = bits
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
			RA := lbase + int(inst>>18)&0xff
			if regArr[RA].isNumber() && regArr[RA+2].isNumber() {
				setSlotNumber(&regArr[RA], regArr[RA].number()-regArr[RA+2].number())
				pc += int(inst&0x3ffff) - opMaxArgSbx
				continue
			}
			cf.Pc = pc
			opForPrepErrorV(L, regArr[RA])

		case OP_TFORLOOP:
			A := int(inst>>18) & 0xff
			C := int(inst>>9) & 0x1ff
			RA := lbase + A
			if regArr[RA].isFunction() {
				fn := regArr[RA].function()
				if fn.ffid == ffIPairsAux {
					if regArr[RA+1].isTable() && regArr[RA+2].isNumber() {
						tb := regArr[RA+1].table()
						nextIdx := int(regArr[RA+2].number()) + 1
						if nextIdx >= 1 && nextIdx <= len(tb.array) {
							if v := tb.array[nextIdx-1]; !v.isNil() {
								setSlotNumber(&regArr[RA+2], LNumber(nextIdx))
								setSlotNumber(&regArr[RA+3], LNumber(nextIdx))
								if C >= 2 {
									regArr[RA+4] = v
									for j := 2; j < C; j++ {
										setSlotNil(&regArr[RA+3+j])
									}
								}
								jmpInst := code[pc]
								pc += int(jmpInst&0x3ffff) - opMaxArgSbx + 1
								if L.ctx != nil {
									goto tickCtx
								}
								continue
							}
							pc++
							continue
						} else if tb.intHashCount == 0 && nextIdx > len(tb.array) {
							pc++
							continue
						}
					}
				} else if fn.ffid == ffPairsAux || fn.ffid == ffNext {
					if regArr[RA+1].isTable() {
						tb := regArr[RA+1].table()
						ctrl := regArr[RA+2]
						ic := &L.iterCache[RA&3]
						if !ctrl.isNil() && ic.regIdx == RA && ic.tbID == tb.icID && ic.ver == tb.ver && ic.tbID != 0 {
							if ic.sec == iterSecHash {
								nodes := tb.nodes
								pos := ic.idx - 1
								if uint(pos) < uint(len(nodes)) && nodes[pos].state == nodeLive &&
									((!ctrl.isExternal() && nodes[pos].key.ptr == ctrl.ptr && nodes[pos].key.bits == ctrl.bits) || valRawEqual(nodes[pos].key, ctrl)) {
									slen := len(nodes)
									hitNext := false
									for i := ic.idx; i < slen; i++ {
										if nodes[i].state == nodeLive {
											rk := nodes[i].key
											regArr[RA+2] = rk
											regArr[RA+3] = rk
											if C >= 2 {
												regArr[RA+4] = nodes[i].val
												for j := 2; j < C; j++ {
													setSlotNil(&regArr[RA+3+j])
												}
											}
											ic.idx = i + 1
											hitNext = true
											break
										}
									}
									if hitNext {
										jmpInst := code[pc]
										pc += int(jmpInst&0x3ffff) - opMaxArgSbx + 1
										if L.ctx != nil {
											goto tickCtx
										}
										continue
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
										hitNext := false
										for i := ic.idx; i < slen; i++ {
											if v := slots[i]; !v.isNil() {
												rk := keyVals[i]
												regArr[RA+2] = rk
												regArr[RA+3] = rk
												if C >= 2 {
													regArr[RA+4] = v
													for j := 2; j < C; j++ {
														setSlotNil(&regArr[RA+3+j])
													}
												}
												ic.idx = i + 1
												hitNext = true
												break
											}
										}
										if hitNext {
											jmpInst := code[pc]
											pc += int(jmpInst&0x3ffff) - opMaxArgSbx + 1
											if L.ctx != nil {
												goto tickCtx
											}
											continue
										}
										pc++
										continue
									}
								}
							} else if ic.sec == iterSecArray {
								if ctrl.isNumber() && ctrl.number() == LNumber(ic.idx) {
									arr := tb.array
									alen := len(arr)
									hitNext := false
									for i := ic.idx; i < alen; i++ {
										if v := arr[i]; !v.isNil() {
											rk := valNumber(LNumber(i + 1))
											regArr[RA+2] = rk
											regArr[RA+3] = rk
											if C >= 2 {
												regArr[RA+4] = v
												for j := 2; j < C; j++ {
													setSlotNil(&regArr[RA+3+j])
												}
											}
											ic.idx = i + 1
											hitNext = true
											break
										}
									}
									if hitNext {
										jmpInst := code[pc]
										pc += int(jmpInst&0x3ffff) - opMaxArgSbx + 1
										if L.ctx != nil {
											goto tickCtx
										}
										continue
									}
									if tb.hashCount == 0 {
										pc++
										continue
									}
								}
							}
						}
						if opTForLoopPairsMissV(regArr, tb, ctrl, ic, RA, C) {
							jmpInst := code[pc]
							pc += int(jmpInst&0x3ffff) - opMaxArgSbx + 1
							if L.ctx != nil {
								goto tickCtx
							}
							continue
						}
						pc++
						continue
					}
				}
			}
			cf.Pc = pc
			var jumped bool
			jumped, regArr, cf = opTForLoopCallSlowV(L, proto, lbase, RA, C)
			if jumped {
				jmpInst := code[pc]
				pc += int(jmpInst&0x3ffff) - opMaxArgSbx + 1
				if L.ctx != nil {
					goto tickCtx
				}
				continue
			}
			pc++

		case OP_SETLIST:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
			if C == 0 {
				C = int(code[pc])
				pc++
			}
			opSetListSlowV(reg, regArr, proto, lbase, lbase+A, B, C)

		case OP_CLOSE:
			closeIdx := lbase + int(inst>>18)&0xff
			if L.uvcache != nil && L.uvcache.index >= closeIdx {
				L.closeUpvalues(closeIdx)
			}

		case OP_CLOSURE:
			A := int(inst>>18) & 0xff
			Bx := int(inst & 0x3ffff)
			pc = opClosureSlowV(L, cf, proto, code, regArr, lbase, A, Bx, pc)

		case OP_VARARG:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			cf.Pc = pc
			regArr = opVarArgSlowV(reg, cf, proto, lbase+A, B)

		case OP_NOP:

		case OP_ADDVV:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
			lhs := regArr[lbase+B]
			rhs := regArr[lbase+C]
			if lhs.isNumber() && rhs.isNumber() {
				setSlotNumber(&regArr[lbase+A], lhs.number()+rhs.number())
				continue
			}
			cf.Pc = pc
			regArr, cf = opArithSlowV(L, lbase+A, OP_ADD, lhs, rhs)

		case OP_ADDVN:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
			lhs := regArr[lbase+B]
			if lhs.isNumber() {
				setSlotNumber(&regArr[lbase+A], lhs.number()+proto.numConstants[C])
				continue
			}
			cf.Pc = pc
			regArr, cf = opArithSlowV(L, lbase+A, OP_ADD, lhs, proto.kvals[C])

		case OP_SUBVV:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
			lhs := regArr[lbase+B]
			rhs := regArr[lbase+C]
			if lhs.isNumber() && rhs.isNumber() {
				setSlotNumber(&regArr[lbase+A], lhs.number()-rhs.number())
				continue
			}
			cf.Pc = pc
			regArr, cf = opArithSlowV(L, lbase+A, OP_SUB, lhs, rhs)

		case OP_SUBVN:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
			lhs := regArr[lbase+B]
			if lhs.isNumber() {
				setSlotNumber(&regArr[lbase+A], lhs.number()-proto.numConstants[C])
				continue
			}
			cf.Pc = pc
			regArr, cf = opArithSlowV(L, lbase+A, OP_SUB, lhs, proto.kvals[C])

		case OP_MULVV:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
			lhs := regArr[lbase+B]
			rhs := regArr[lbase+C]
			if lhs.isNumber() && rhs.isNumber() {
				setSlotNumber(&regArr[lbase+A], lhs.number()*rhs.number())
				continue
			}
			cf.Pc = pc
			regArr, cf = opArithSlowV(L, lbase+A, OP_MUL, lhs, rhs)

		case OP_MULVN:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
			lhs := regArr[lbase+B]
			if lhs.isNumber() {
				setSlotNumber(&regArr[lbase+A], lhs.number()*proto.numConstants[C])
				continue
			}
			cf.Pc = pc
			regArr, cf = opArithSlowV(L, lbase+A, OP_MUL, lhs, proto.kvals[C])

		case OP_DIVVV:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
			lhs := regArr[lbase+B]
			rhs := regArr[lbase+C]
			if lhs.isNumber() && rhs.isNumber() {
				setSlotNumber(&regArr[lbase+A], lhs.number()/rhs.number())
				continue
			}
			cf.Pc = pc
			regArr, cf = opArithSlowV(L, lbase+A, OP_DIV, lhs, rhs)

		case OP_DIVVN:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
			lhs := regArr[lbase+B]
			if lhs.isNumber() {
				setSlotNumber(&regArr[lbase+A], lhs.number()/proto.numConstants[C])
				continue
			}
			cf.Pc = pc
			regArr, cf = opArithSlowV(L, lbase+A, OP_DIV, lhs, proto.kvals[C])

		case OP_LTVN:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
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
			} else if jmpInst := code[pc]; int(jmpInst>>26) == OP_JMP {
				sbx := int(jmpInst&0x3ffff) - opMaxArgSbx
				pc += sbx + 1
				if sbx < 0 && L.ctx != nil {
					goto tickCtx
				}
			}

		case OP_LEVN:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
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
			} else if jmpInst := code[pc]; int(jmpInst>>26) == OP_JMP {
				sbx := int(jmpInst&0x3ffff) - opMaxArgSbx
				pc += sbx + 1
				if sbx < 0 && L.ctx != nil {
					goto tickCtx
				}
			}

		case OP_GETTABLEI:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff // 1..255
			obj := regArr[lbase+B]
			if obj.isTable() {
				tb := obj.table()
				idx := C - 1
				if idx < len(tb.array) {
					v := tb.array[idx]
					if !v.isNil() || tb.Metatable == LNil {
						regArr[lbase+A] = v
						continue
					}
				} else if tb.intHashCount == 0 && tb.Metatable == LNil {
					setSlotNil(&regArr[lbase+A])
					continue
				}
			}
			cf.Pc = pc
			regArr, cf = opGetTableSlowV(L, lbase+A, obj, valNumber(LNumber(C)))

		case OP_SETTABLEI:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff) // 1..255
			C := int(inst>>9) & 0x1ff
			obj := regArr[lbase+A]
			var val tvalue
			if (C & opBitRk) != 0 {
				val = proto.kvals[C & ^opBitRk]
			} else {
				val = regArr[lbase+C]
			}
			if obj.isTable() {
				tb := obj.table()
				if tb.Metatable == LNil {
					idx := B - 1
					if idx < len(tb.array) {
						tb.array[idx] = val
						continue
					}
					tb.rawSetIntV(B, val)
					continue
				}
			}
			cf.Pc = pc
			regArr, cf = opSetFieldSlowV(L, obj, valNumber(LNumber(B)), val)

		case OP_NEWRECORD:
			A := int(inst>>18) & 0xff
			Bx := int(inst & 0x3ffff)
			opNewRecordV(L, proto, regArr, lbase, A, Bx)

		case OP_INITRECORD:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
			cf.Pc = pc
			regArr, cf = opInitRecordV(L, proto, regArr, lbase, A, B, C)

		default:
			opInvalidOpcodeV(L, cf, pc, int(inst>>26))
		}
		continue

	tickCtx:
		ctxTicks--
		if ctxTicks == 0 {
			ctxTicks = ctxCheckInterval
			if checkCtxSlow(L, cf, pc) {
				return
			}
		}
	}
}
