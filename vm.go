package lua

import (
	"fmt"
	"math"
	"strings"
)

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
			ic := &L.ic[icIdx]
			if ic.tbID == env.icID && ic.ver == env.ver && ic.protoID == proto.icID && ic.pc == uint32(pc) {
				regArr[lbase+A] = env.strNodes[ic.slot].val
				continue
			}
			key := proto.stringConstants[Bx]
			h := proto.strConstHashes[Bx]
			v, slot, hit := env.rawGetStringHashIC(key, h)
			if hit {
				if env.icID != 0 && proto.icID != 0 {
					if L.ic == &emptyFieldIC {
						L.ic = new([fieldICSize]fieldIC)
						ic = &L.ic[icIdx]
					}
					ic.tbID = env.icID
					ic.protoID = proto.icID
					ic.pc = uint32(pc)
					ic.ver = env.ver
					ic.slot = slot
				}
				regArr[lbase+A] = v
				continue
			}
			if env.Metatable != LNil {
				cf.Pc = pc
				v = L.getFieldStringHashV(valTable(env), key, h)
				regArr = reg.array
				cf = L.currentFrame
			}
			regArr[lbase+A] = v

		case OP_SETGLOBAL:
			A := int(inst>>18) & 0xff
			Bx := int(inst & 0x3ffff)
			v := regArr[lbase+A]
			env := cf.Fn.Env
			if !v.isNil() {
				icIdx := ((proto.icID << 4) ^ proto.icID ^ uint64(pc)) & fieldICMask
				ic := &L.ic[icIdx]
				if ic.tbID == env.icID && ic.ver == env.ver && ic.protoID == proto.icID && ic.pc == uint32(pc) {
					env.strNodes[ic.slot].val = v
					continue
				}
			}
			key := proto.stringConstants[Bx]
			h := proto.strConstHashes[Bx]
			if env.Metatable == LNil {
				slot, existed := env.rawSetStringHashV(key, h, v)
				if existed && env.icID != 0 && proto.icID != 0 {
					if L.ic == &emptyFieldIC {
						L.ic = new([fieldICSize]fieldIC)
					}
					icIdx := ((proto.icID << 4) ^ proto.icID ^ uint64(pc)) & fieldICMask
					ic := &L.ic[icIdx]
					ic.tbID = env.icID
					ic.protoID = proto.icID
					ic.pc = uint32(pc)
					ic.ver = env.ver
					ic.slot = slot
				}
			} else {
				cf.Pc = pc
				L.setFieldStringHashV(valTable(env), key, h, v)
				regArr = reg.array
				cf = L.currentFrame
			}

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
			v := L.getFieldV(obj, key)
			regArr = reg.array
			cf = L.currentFrame
			regArr[lbase+A] = v

		case OP_GETTABLEKS:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
			obj := regArr[lbase+B]
			isConst := (C & opBitRk) != 0
			if obj.isTable() {
				tb := obj.table()
				if isConst {
					icIdx := ((proto.icID << 4) ^ proto.icID ^ uint64(pc)) & fieldICMask
					ic := &L.ic[icIdx]
					if ic.tbID == tb.icID && ic.ver == tb.ver && ic.protoID == proto.icID && ic.pc == uint32(pc) {
						regArr[lbase+A] = tb.strNodes[ic.slot].val
						continue
					}
					kidx := C & ^opBitRk
					key := proto.stringConstants[kidx]
					h := proto.strConstHashes[kidx]
					if tb.strCount > 0 {
						v, slot, hit := tb.rawGetStringHashIC(key, h)
						if hit {
							if tb.icID != 0 && proto.icID != 0 {
								if L.ic == &emptyFieldIC {
									L.ic = new([fieldICSize]fieldIC)
									ic = &L.ic[icIdx]
								}
								ic.tbID = tb.icID
								ic.protoID = proto.icID
								ic.pc = uint32(pc)
								ic.ver = tb.ver
								ic.slot = slot
							}
							regArr[lbase+A] = v
							continue
						}
					}
					if tb.Metatable == LNil {
						setSlotNil(&regArr[lbase+A])
						continue
					}
					if mt, ok := tb.Metatable.(*LTable); ok {
						mi := mt.fastMetaV(mmIndex, "__index", mmHashIndex)
						if mi.isNil() {
							setSlotNil(&regArr[lbase+A])
							continue
						}
						if mi.isTable() {
							if mv := mi.table().rawGetStringHashV(key, h); !mv.isNil() {
								regArr[lbase+A] = mv
								continue
							}
						}
					}
					cf.Pc = pc
					v := L.getFieldStringHashV(obj, key, h)
					regArr = reg.array
					cf = L.currentFrame
					regArr[lbase+A] = v
					continue
				}
				key := regArr[lbase+C].str()
				h := hashString(key)
				if tb.strCount > 0 {
					v := tb.rawGetStringHashV(key, h)
					if !v.isNil() {
						regArr[lbase+A] = v
						continue
					}
				}
				if tb.Metatable == LNil {
					setSlotNil(&regArr[lbase+A])
					continue
				}
				if mt, ok := tb.Metatable.(*LTable); ok {
					mi := mt.fastMetaV(mmIndex, "__index", mmHashIndex)
					if mi.isNil() {
						setSlotNil(&regArr[lbase+A])
						continue
					}
					if mi.isTable() {
						if mv := mi.table().rawGetStringHashV(key, h); !mv.isNil() {
							regArr[lbase+A] = mv
							continue
						}
					}
				}
				cf.Pc = pc
				v := L.getFieldStringHashV(obj, key, h)
				regArr = reg.array
				cf = L.currentFrame
				regArr[lbase+A] = v
				continue
			}
			var key string
			var h uint32
			if isConst {
				kidx := C & ^opBitRk
				key = proto.stringConstants[kidx]
				h = proto.strConstHashes[kidx]
			} else {
				key = regArr[lbase+C].str()
				h = hashString(key)
			}
			cf.Pc = pc
			v := L.getFieldStringHashV(obj, key, h)
			regArr = reg.array
			cf = L.currentFrame
			regArr[lbase+A] = v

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
						if math.IsNaN(float64(n)) {
							cf.Pc = pc
							L.RaiseError("table index is NaN")
						}
						if isArrayKey(n) {
							tb.setArrayIntV(int(n), val)
							continue
						}
						tb.rawSetAnyV(key, val)
						continue
					}
					if key.isNil() {
						cf.Pc = pc
						L.RaiseError("table index is nil")
					}
					tb.rawSetV(key, val)
					continue
				}
			}
			cf.Pc = pc
			L.setFieldV(obj, key, val)
			regArr = reg.array
			cf = L.currentFrame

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
			isConst := (B & opBitRk) != 0
			if obj.isTable() {
				tb := obj.table()
				if isConst && !val.isNil() {
					icIdx := ((proto.icID << 4) ^ proto.icID ^ uint64(pc)) & fieldICMask
					ic := &L.ic[icIdx]
					if ic.tbID == tb.icID && ic.ver == tb.ver && ic.protoID == proto.icID && ic.pc == uint32(pc) {
						tb.strNodes[ic.slot].val = val
						continue
					}
				}
				var key string
				var h uint32
				if isConst {
					kidx := B & ^opBitRk
					key = proto.stringConstants[kidx]
					h = proto.strConstHashes[kidx]
				} else {
					key = regArr[lbase+B].str()
					h = hashString(key)
				}
				if tb.Metatable == LNil {
					slot, existed := tb.rawSetStringHashV(key, h, val)
					if isConst && existed && tb.icID != 0 && proto.icID != 0 {
						if L.ic == &emptyFieldIC {
							L.ic = new([fieldICSize]fieldIC)
						}
						icIdx := ((proto.icID << 4) ^ proto.icID ^ uint64(pc)) & fieldICMask
						ic := &L.ic[icIdx]
						ic.tbID = tb.icID
						ic.protoID = proto.icID
						ic.pc = uint32(pc)
						ic.ver = tb.ver
						ic.slot = slot
					}
					continue
				}
				if mt, ok := tb.Metatable.(*LTable); ok && (mt.nomm&mmNewIndex) != 0 {
					slot, existed := tb.rawSetStringHashV(key, h, val)
					if isConst && existed && tb.icID != 0 && proto.icID != 0 {
						if L.ic == &emptyFieldIC {
							L.ic = new([fieldICSize]fieldIC)
						}
						icIdx := ((proto.icID << 4) ^ proto.icID ^ uint64(pc)) & fieldICMask
						ic := &L.ic[icIdx]
						ic.tbID = tb.icID
						ic.protoID = proto.icID
						ic.pc = uint32(pc)
						ic.ver = tb.ver
						ic.slot = slot
					}
					continue
				}
				cf.Pc = pc
				L.setFieldStringHashV(obj, key, h, val)
				regArr = reg.array
				cf = L.currentFrame
				continue
			}
			var key string
			var h uint32
			if isConst {
				kidx := B & ^opBitRk
				key = proto.stringConstants[kidx]
				h = proto.strConstHashes[kidx]
			} else {
				key = regArr[lbase+B].str()
				h = hashString(key)
			}
			cf.Pc = pc
			L.setFieldStringHashV(obj, key, h, val)
			regArr = reg.array
			cf = L.currentFrame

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
			isConst := (C & opBitRk) != 0
			if selfobj.isTable() {
				tb := selfobj.table()
				if isConst {
					regArr[lbase+A+1] = selfobj
					icIdx := ((proto.icID << 4) ^ proto.icID ^ uint64(pc)) & fieldICMask
					ic := &L.ic[icIdx]
					if ic.tbID == tb.icID && ic.ver == tb.ver && ic.protoID == proto.icID && ic.pc == uint32(pc) {
						regArr[lbase+A] = tb.strNodes[ic.slot].val
						continue
					}
					kidx := C & ^opBitRk
					key := proto.stringConstants[kidx]
					h := proto.strConstHashes[kidx]
					if tb.strCount > 0 {
						v, slot, hit := tb.rawGetStringHashIC(key, h)
						if hit {
							if tb.icID != 0 && proto.icID != 0 {
								if L.ic == &emptyFieldIC {
									L.ic = new([fieldICSize]fieldIC)
									ic = &L.ic[icIdx]
								}
								ic.tbID = tb.icID
								ic.protoID = proto.icID
								ic.pc = uint32(pc)
								ic.ver = tb.ver
								ic.slot = slot
							}
							regArr[lbase+A] = v
							continue
						}
					}
					if tb.Metatable == LNil {
						setSlotNil(&regArr[lbase+A])
						continue
					}
					if mt, ok := tb.Metatable.(*LTable); ok {
						mi := mt.fastMetaV(mmIndex, "__index", mmHashIndex)
						if mi.isNil() {
							setSlotNil(&regArr[lbase+A])
							continue
						}
						if mi.isTable() {
							if mv := mi.table().rawGetStringHashV(key, h); !mv.isNil() {
								regArr[lbase+A] = mv
								continue
							}
						}
					}
					cf.Pc = pc
					v := L.getFieldStringHashV(selfobj, key, h)
					regArr = reg.array
					cf = L.currentFrame
					regArr[lbase+A] = v
					continue
				}
				// Read key from register C BEFORE overwriting A+1 (C can equal A+1 when >256 constants).
				keyVal := regArr[lbase+C]
				regArr[lbase+A+1] = selfobj
				if keyVal.isString() {
					key := keyVal.str()
					h := hashString(key)
					if tb.strCount > 0 {
						v := tb.rawGetStringHashV(key, h)
						if !v.isNil() {
							regArr[lbase+A] = v
							continue
						}
					}
					if tb.Metatable == LNil {
						setSlotNil(&regArr[lbase+A])
						continue
					}
					if mt, ok := tb.Metatable.(*LTable); ok {
						mi := mt.fastMetaV(mmIndex, "__index", mmHashIndex)
						if mi.isNil() {
							setSlotNil(&regArr[lbase+A])
							continue
						}
						if mi.isTable() {
							if mv := mi.table().rawGetStringHashV(key, h); !mv.isNil() {
								regArr[lbase+A] = mv
								continue
							}
						}
					}
					cf.Pc = pc
					v := L.getFieldStringHashV(selfobj, key, h)
					regArr = reg.array
					cf = L.currentFrame
					regArr[lbase+A] = v
					continue
				}
				cf.Pc = pc
				v := L.getFieldV(selfobj, keyVal)
				regArr = reg.array
				cf = L.currentFrame
				regArr[lbase+A] = v
				continue
			}
			if isConst {
				regArr[lbase+A+1] = selfobj
				kidx := C & ^opBitRk
				key := proto.stringConstants[kidx]
				h := proto.strConstHashes[kidx]
				cf.Pc = pc
				v := L.getFieldStringHashV(selfobj, key, h)
				regArr = reg.array
				cf = L.currentFrame
				regArr[lbase+A] = v
				continue
			}
			keyVal := regArr[lbase+C]
			regArr[lbase+A+1] = selfobj
			cf.Pc = pc
			var v tvalue
			if keyVal.isString() {
				key := keyVal.str()
				h := hashString(key)
				v = L.getFieldStringHashV(selfobj, key, h)
			} else {
				v = L.getFieldV(selfobj, keyVal)
			}
			regArr = reg.array
			cf = L.currentFrame
			regArr[lbase+A] = v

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
			v := objectArithV(L, OP_ADD, lhs, rhs)
			regArr = reg.array
			cf = L.currentFrame
			regArr[lbase+A] = v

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
			v := objectArithV(L, OP_SUB, lhs, rhs)
			regArr = reg.array
			cf = L.currentFrame
			regArr[lbase+A] = v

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
			v := objectArithV(L, OP_MUL, lhs, rhs)
			regArr = reg.array
			cf = L.currentFrame
			regArr[lbase+A] = v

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
			v := objectArithV(L, OP_DIV, lhs, rhs)
			regArr = reg.array
			cf = L.currentFrame
			regArr[lbase+A] = v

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
			v := objectArithV(L, OP_MOD, lhs, rhs)
			regArr = reg.array
			cf = L.currentFrame
			regArr[lbase+A] = v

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
			v := objectArithV(L, OP_POW, lhs, rhs)
			regArr = reg.array
			cf = L.currentFrame
			regArr[lbase+A] = v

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
			v := opUnmSlowV(L, unaryv)
			regArr = reg.array
			cf = L.currentFrame
			regArr[lbase+A] = v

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
				if mt, ok := tb.Metatable.(*LTable); ok && (mt.nomm&mmLen) != 0 {
					setSlotNumber(&regArr[lbase+A], LNumber(tb.Len()))
					continue
				}
			}
			cf.Pc = pc
			v := opLenSlowV(L, lv)
			regArr = reg.array
			cf = L.currentFrame
			regArr[lbase+A] = v

		case OP_CONCAT:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
			cf.Pc = pc
			v := stringConcatV(L, C-B+1, lbase+C)
			regArr = reg.array
			cf = L.currentFrame
			regArr[lbase+A] = v

		case OP_JMP:
			sbx := int(inst&0x3ffff) - opMaxArgSbx
			pc += sbx
			if sbx < 0 && L.ctx != nil {
				ctxTicks--
				if ctxTicks == 0 {
					ctxTicks = ctxCheckInterval
					if L.ctx.Err() != nil {
						cf.Pc = pc
						L.RaiseError(L.ctx.Err().Error())
						return
					}
				}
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
				ret = equalsV(L, lhs, rhs, false)
				regArr = reg.array
				cf = L.currentFrame
			} else if lhs.ptr == rhs.ptr && lhs.bits == rhs.bits {
				ret = true
			} else if lhs.ptr != nil && rhs.ptr != nil && lhs.bits == rhs.bits {
				switch lhs.bits >> tagShift {
				case uint64(LTString):
					ret = lhs.str() == rhs.str()
				case uint64(LTTable), uint64(LTUserData):
					cf.Pc = pc
					ret = equalsV(L, lhs, rhs, false)
					regArr = reg.array
					cf = L.currentFrame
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
					ctxTicks--
					if ctxTicks == 0 {
						ctxTicks = ctxCheckInterval
						if L.ctx.Err() != nil {
							cf.Pc = pc
							L.RaiseError(L.ctx.Err().Error())
							return
						}
					}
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
			if lhs.isNumber() {
				if rhs.isNumber() {
					ret = lhs.number() < rhs.number()
				} else {
					cf.Pc = pc
					L.RaiseError("attempt to compare %v with %v", lhs.Type().String(), rhs.Type().String())
				}
			} else if lhs.isString() {
				if rhs.isString() {
					ret = lhs.str() < rhs.str()
				} else {
					cf.Pc = pc
					L.RaiseError("attempt to compare %v with %v", lhs.Type().String(), rhs.Type().String())
				}
			} else {
				cf.Pc = pc
				ret = lessThanV(L, lhs, rhs)
				regArr = reg.array
				cf = L.currentFrame
			}
			if ret == (A == 0) {
				pc++
			} else if jmpInst := code[pc]; int(jmpInst>>26) == OP_JMP {
				sbx := int(jmpInst&0x3ffff) - opMaxArgSbx
				pc += sbx + 1
				if sbx < 0 && L.ctx != nil {
					ctxTicks--
					if ctxTicks == 0 {
						ctxTicks = ctxCheckInterval
						if L.ctx.Err() != nil {
							cf.Pc = pc
							L.RaiseError(L.ctx.Err().Error())
							return
						}
					}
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
			if lhs.isNumber() {
				if rhs.isNumber() {
					ret = lhs.number() <= rhs.number()
				} else {
					cf.Pc = pc
					L.RaiseError("attempt to compare %v with %v", lhs.Type().String(), rhs.Type().String())
				}
			} else if lhs.isString() {
				if rhs.isString() {
					ret = lhs.str() <= rhs.str()
				} else {
					cf.Pc = pc
					L.RaiseError("attempt to compare %v with %v", lhs.Type().String(), rhs.Type().String())
				}
			} else {
				cf.Pc = pc
				ret = opLeSlowV(L, lhs, rhs)
				regArr = reg.array
				cf = L.currentFrame
			}
			if ret == (A == 0) {
				pc++
			} else if jmpInst := code[pc]; int(jmpInst>>26) == OP_JMP {
				sbx := int(jmpInst&0x3ffff) - opMaxArgSbx
				pc += sbx + 1
				if sbx < 0 && L.ctx != nil {
					ctxTicks--
					if ctxTicks == 0 {
						ctxTicks = ctxCheckInterval
						if L.ctx.Err() != nil {
							cf.Pc = pc
							L.RaiseError(L.ctx.Err().Error())
							return
						}
					}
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
					ctxTicks--
					if ctxTicks == 0 {
						ctxTicks = ctxCheckInterval
						if L.ctx.Err() != nil {
							cf.Pc = pc
							L.RaiseError(L.ctx.Err().Error())
							return
						}
					}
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
						ctxTicks--
						if ctxTicks == 0 {
							ctxTicks = ctxCheckInterval
							if L.ctx.Err() != nil {
								cf.Pc = pc
								L.RaiseError(L.ctx.Err().Error())
								return
							}
						}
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
							ctxTicks--
							if ctxTicks == 0 {
								ctxTicks = ctxCheckInterval
								if L.ctx.Err() != nil {
									L.RaiseError(L.ctx.Err().Error())
									return
								}
							}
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
						ctxTicks--
						if ctxTicks == 0 {
							ctxTicks = ctxCheckInterval
							if L.ctx.Err() != nil {
								L.RaiseError(L.ctx.Err().Error())
								return
							}
						}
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
			// __call metamethod slow path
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
			if L.uvcache != nil {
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
						ctxTicks--
						if ctxTicks == 0 {
							ctxTicks = ctxCheckInterval
							if L.ctx.Err() != nil {
								L.RaiseError(L.ctx.Err().Error())
								return
							}
						}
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
			if L.uvcache != nil {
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

			nret := B - 1
			if B == 0 {
				nret = oldTop - RA
			}
			n := wantRet
			if wantRet == MultRet {
				n = nret
			}
			// Keep frame intact while copyReturnValues runs because reg.resize may raise
			// a registry overflow error whose traceback inspects L.currentFrame.
			cf.Pc = pc
			copyReturnValues(L, retBase, RA, n, B)
			regArr = reg.array
			stack.array[popIdx].Fn = nil
			stack.array[popIdx].Parent = nil
			stack.sp = popIdx
			if popIdx == 0 {
				L.currentFrame = nil
				return
			}
			caller := &stack.array[popIdx-1]
			L.currentFrame = caller
			if isLast || caller.Fn.IsG {
				return
			}
			callerProto := caller.Fn.Proto
			if wantRet != MultRet {
				callerTop := caller.LocalBase + int(callerProto.NumUsedRegisters)
				if reg.top < callerTop {
					reg.top = callerTop
				}
			}
			cf = caller
			proto = callerProto
			code = proto.Code
			lbase = caller.LocalBase
			pc = caller.Pc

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
						ctxTicks--
						if ctxTicks == 0 {
							ctxTicks = ctxCheckInterval
							if L.ctx.Err() != nil {
								cf.Pc = pc
								L.RaiseError(L.ctx.Err().Error())
								return
							}
						}
					}
				} else {
					s[1].bits = tagNil
					s[2].bits = tagNil
					setSlotNil(&s[3])
				}
				continue
			}
			cf.Pc = pc
			if !r0.isNumber() {
				L.RaiseError("for statement init must be a number")
			}
			if !r1.isNumber() {
				L.RaiseError("for statement limit must be a number")
			}
			L.RaiseError("for statement step must be a number")

		case OP_FORPREP:
			RA := lbase + int(inst>>18)&0xff
			if regArr[RA].isNumber() {
				if regArr[RA+2].isNumber() {
					setSlotNumber(&regArr[RA], regArr[RA].number()-regArr[RA+2].number())
					pc += int(inst&0x3ffff) - opMaxArgSbx
					continue
				}
				cf.Pc = pc
				L.RaiseError("for statement step must be a number")
			}
			cf.Pc = pc
			L.RaiseError("for statement init must be a number")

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
									ctxTicks--
									if ctxTicks == 0 {
										ctxTicks = ctxCheckInterval
										if L.ctx.Err() != nil {
											cf.Pc = pc
											L.RaiseError(L.ctx.Err().Error())
											return
										}
									}
								}
								continue
							}
							pc++
							continue
						} else if tb.anyCount == 0 && nextIdx > len(tb.array) {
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
							if ic.sec == iterSecStr {
								nodes := tb.strNodes
								pos := ic.idx - 1
								if ctrl.isString() && uint(pos) < uint(len(nodes)) &&
									nodes[pos].state == nodeLive && strEqFast(nodes[pos].key, ctrl.str()) {
									slen := len(nodes)
									hitNext := false
									for i := ic.idx; i < slen; i++ {
										if nodes[i].state == nodeLive {
											rk := valString(nodes[i].key)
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
											ctxTicks--
											if ctxTicks == 0 {
												ctxTicks = ctxCheckInterval
												if L.ctx.Err() != nil {
													cf.Pc = pc
													L.RaiseError(L.ctx.Err().Error())
													return
												}
											}
										}
										continue
									}
									if tb.anyCount == 0 {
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
											ctxTicks--
											if ctxTicks == 0 {
												ctxTicks = ctxCheckInterval
												if L.ctx.Err() != nil {
													cf.Pc = pc
													L.RaiseError(L.ctx.Err().Error())
													return
												}
											}
										}
										continue
									}
									if tb.strCount == 0 && tb.anyCount == 0 {
										pc++
										continue
									}
								}
							}
						}
						rk, rv, sec, nextIdx, found := tb.nextCursorV(ctrl)
						if found {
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
							jmpInst := code[pc]
							pc += int(jmpInst&0x3ffff) - opMaxArgSbx + 1
							if L.ctx != nil {
								ctxTicks--
								if ctxTicks == 0 {
									ctxTicks = ctxCheckInterval
									if L.ctx.Err() != nil {
										cf.Pc = pc
										L.RaiseError(L.ctx.Err().Error())
										return
									}
								}
							}
							continue
						}
						pc++
						continue
					}
				}
			}
			cf.Pc = pc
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
			cf = L.currentFrame
			if value := regArr[RA+3]; !value.isNil() {
				regArr[RA+2] = value
				jmpInst := code[pc]
				pc += int(jmpInst&0x3ffff) - opMaxArgSbx
				if L.ctx != nil {
					ctxTicks--
					if ctxTicks == 0 {
						ctxTicks = ctxCheckInterval
						if L.ctx.Err() != nil {
							cf.Pc = pc
							L.RaiseError(L.ctx.Err().Error())
							return
						}
					}
				}
			}
			pc++
			frameTop := lbase + int(proto.NumUsedRegisters)
			if reg.top < frameTop {
				reg.top = frameTop
			}

		case OP_SETLIST:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			C := int(inst>>9) & 0x1ff
			RA := lbase + A
			if C == 0 {
				C = int(code[pc])
				pc++
			}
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

		case OP_CLOSE:
			if L.uvcache != nil {
				L.closeUpvalues(lbase + int(inst>>18)&0xff)
			}

		case OP_CLOSURE:
			A := int(inst>>18) & 0xff
			Bx := int(inst & 0x3ffff)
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

		case OP_VARARG:
			A := int(inst>>18) & 0xff
			B := int(inst & 0x1ff)
			RA := lbase + A
			nparams := int(proto.NumParameters)
			nvarargs := cf.NArgs - nparams
			if nvarargs < 0 {
				nvarargs = 0
			}
			if B == 0 {
				reg.CopyRange(RA, cf.Base+nparams+1, cf.LocalBase, nvarargs)
				regArr = reg.array
			} else {
				nwant := B - 1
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
			}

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
			v := objectArithV(L, OP_ADD, lhs, rhs)
			regArr = reg.array
			cf = L.currentFrame
			regArr[lbase+A] = v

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
			v := objectArithV(L, OP_ADD, lhs, proto.kvals[C])
			regArr = reg.array
			cf = L.currentFrame
			regArr[lbase+A] = v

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
			v := objectArithV(L, OP_SUB, lhs, rhs)
			regArr = reg.array
			cf = L.currentFrame
			regArr[lbase+A] = v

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
			v := objectArithV(L, OP_SUB, lhs, proto.kvals[C])
			regArr = reg.array
			cf = L.currentFrame
			regArr[lbase+A] = v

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
			v := objectArithV(L, OP_MUL, lhs, rhs)
			regArr = reg.array
			cf = L.currentFrame
			regArr[lbase+A] = v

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
			v := objectArithV(L, OP_MUL, lhs, proto.kvals[C])
			regArr = reg.array
			cf = L.currentFrame
			regArr[lbase+A] = v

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
			v := objectArithV(L, OP_DIV, lhs, rhs)
			regArr = reg.array
			cf = L.currentFrame
			regArr[lbase+A] = v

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
			v := objectArithV(L, OP_DIV, lhs, proto.kvals[C])
			regArr = reg.array
			cf = L.currentFrame
			regArr[lbase+A] = v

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
				ret = lessThanV(L, lhs, proto.kvals[C])
				regArr = reg.array
				cf = L.currentFrame
			}
			if ret == (A == 0) {
				pc++
			} else if jmpInst := code[pc]; int(jmpInst>>26) == OP_JMP {
				sbx := int(jmpInst&0x3ffff) - opMaxArgSbx
				pc += sbx + 1
				if sbx < 0 && L.ctx != nil {
					ctxTicks--
					if ctxTicks == 0 {
						ctxTicks = ctxCheckInterval
						if L.ctx.Err() != nil {
							cf.Pc = pc
							L.RaiseError(L.ctx.Err().Error())
							return
						}
					}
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
				ret = opLeSlowV(L, lhs, proto.kvals[C])
				regArr = reg.array
				cf = L.currentFrame
			}
			if ret == (A == 0) {
				pc++
			} else if jmpInst := code[pc]; int(jmpInst>>26) == OP_JMP {
				sbx := int(jmpInst&0x3ffff) - opMaxArgSbx
				pc += sbx + 1
				if sbx < 0 && L.ctx != nil {
					ctxTicks--
					if ctxTicks == 0 {
						ctxTicks = ctxCheckInterval
						if L.ctx.Err() != nil {
							cf.Pc = pc
							L.RaiseError(L.ctx.Err().Error())
							return
						}
					}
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
				} else if tb.anyCount == 0 && tb.Metatable == LNil {
					setSlotNil(&regArr[lbase+A])
					continue
				}
			}
			cf.Pc = pc
			v := L.getFieldV(obj, valNumber(LNumber(C)))
			regArr = reg.array
			cf = L.currentFrame
			regArr[lbase+A] = v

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
			L.setFieldV(obj, valNumber(LNumber(B)), val)
			regArr = reg.array
			cf = L.currentFrame
		}
	}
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
	if lhs.Type() != rhs.Type() {
		L.RaiseError("attempt to compare %v with %v", lhs.Type().String(), rhs.Type().String())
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

//go:noinline
func opCallMetaV(L *LState, lv tvalue, RA, nargs, nret int) bool {
	if L.ctx != nil && L.ctx.Err() != nil {
		L.RaiseError(L.ctx.Err().Error())
		return true
	}
	callable, meta := L.metaCallV(lv)
	caller := L.currentFrame
	L.pushCallFrameV(callFrame{
		Fn:         callable,
		Pc:         0,
		Base:       RA,
		LocalBase:  RA + 1,
		ReturnBase: RA,
		NArgs:      nargs,
		NRet:       nret,
		Parent:     caller,
		TailCall:   0,
	}, lv, meta)
	if callable.IsG {
		if callGFunction(L, false) {
			return true
		}
		if nret != MultRet {
			cur := L.currentFrame
			callerTop := cur.LocalBase + int(cur.Fn.Proto.NumUsedRegisters)
			if L.reg.top < callerTop {
				L.reg.top = callerTop
			}
		}
	}
	return false
}

//go:noinline
func opTailCallSlowV(L *LState, cf *callFrame, lv tvalue, RA, nargs, baseSp int) bool {
	if L.ctx != nil && L.ctx.Err() != nil {
		L.RaiseError(L.ctx.Err().Error())
		return true
	}
	var callable *LFunction
	var meta bool
	if lv.isFunction() {
		callable = lv.function()
		meta = false
		if callable.IsG && callable.ffid != 0 && !(L.Parent != nil && L.stack.sp == 1) {
			wantRet := cf.NRet
			if wantRet == 1 || wantRet == 0 {
				reg := L.reg
				regArr := reg.array
				if execFastFunc(L, callable, reg, regArr, RA, nargs, wantRet) {
					retBase := cf.ReturnBase
					oldTop := reg.top
					popIdx := L.stack.sp - 1
					L.stack.array[popIdx].Fn = nil
					L.stack.array[popIdx].Parent = nil
					L.stack.sp = popIdx
					isLast := popIdx == baseSp || popIdx == 0
					if wantRet == 1 {
						regArr[retBase] = regArr[RA]
						for i := retBase + 1; i < oldTop; i++ {
							setSlotNil(&regArr[i])
						}
					} else {
						for i := retBase; i < oldTop; i++ {
							setSlotNil(&regArr[i])
						}
					}
					if !isLast {
						caller := &L.stack.array[popIdx-1]
						if !caller.Fn.IsG {
							reg.top = caller.LocalBase + int(caller.Fn.Proto.NumUsedRegisters)
							L.currentFrame = caller
							return false
						}
					}
					reg.top = retBase + wantRet
					if popIdx == 0 {
						L.currentFrame = nil
					} else {
						L.currentFrame = &L.stack.array[popIdx-1]
					}
					return true
				}
			}
		}
	} else {
		callable, meta = L.metaCallV(lv)
	}
	if callable == nil {
		L.RaiseError("attempt to call a non-function object")
	}
	if callable.IsG {
		luaIdx := cf.Idx
		wantRet := cf.NRet
		L.pushCallFrameV(callFrame{
			Fn:         callable,
			Pc:         0,
			Base:       RA,
			LocalBase:  RA + 1,
			ReturnBase: cf.ReturnBase,
			NArgs:      nargs,
			NRet:       wantRet,
			Parent:     cf,
			TailCall:   0,
		}, lv, meta)
		if callGFunction(L, true) {
			return true
		}
		if L.currentFrame == nil || L.currentFrame.Fn.IsG || luaIdx == baseSp {
			return true
		}
		caller := L.currentFrame
		if wantRet != MultRet {
			callerTop := caller.LocalBase + int(caller.Fn.Proto.NumUsedRegisters)
			if L.reg.top < callerTop {
				L.reg.top = callerTop
			}
		}
		return false
	}
	base := cf.Base
	cf.Fn = callable
	cf.Pc = 0
	cf.Base = RA
	cf.LocalBase = RA + 1
	cf.NArgs = nargs
	cf.TailCall++
	oldLBase := cf.LocalBase
	if meta {
		cf.NArgs++
		L.reg.InsertV(lv, cf.LocalBase)
	}
	L.initCallFrame(cf)
	L.reg.CopyRange(base, RA, -1, L.reg.Top()-RA)
	cf.Base = base
	cf.LocalBase = base + (cf.LocalBase - oldLBase + 1)
	return false
}

//go:noinline
func opReturnCoroutine(L *LState, cf *callFrame, RA, B int) {
	nret := B - 1
	if B == 0 {
		nret = L.reg.top - RA
	}
	n := cf.NRet
	if cf.NRet == MultRet {
		n = nret
	}
	copyReturnValues(L, L.reg.top, RA, n, B)
	switchToParentThread(L, n, false, true)
}

func copyReturnValues(L *LState, regv, start, n, b int) {
	if b == 1 {
		L.reg.FillNil(regv, n)
	} else {
		limit := -1
		if b > 1 {
			limit = start + b - 1
		}
		L.reg.CopyRange(regv, start, limit, n)
		if b > 1 && n > (b-1) {
			L.reg.FillNil(regv+b-1, n-(b-1))
		}
	}
}

func (ls *LState) adjustResumeTop() {
	cf := ls.currentFrame
	if cf == nil || cf.Fn.IsG || cf.Pc <= 0 {
		return
	}
	inst := cf.Fn.Proto.Code[cf.Pc-1]
	if opGetOpCode(inst) == OP_CALL {
		c := opGetArgC(inst)
		if c != 0 {
			nwant := c - 1
			retEnd := cf.LocalBase + opGetArgA(inst) + nwant
			frameTop := cf.LocalBase + int(cf.Fn.Proto.NumUsedRegisters)
			reg := ls.reg
			if frameTop > cap(reg.array) {
				reg.resize(frameTop)
			}
			oldTop := reg.top
			if retEnd < oldTop {
				arr := reg.array
				for i := retEnd; i < oldTop; i++ {
					setSlotNil(&arr[i])
				}
			}
			reg.top = frameTop
		}
	}
}

func switchToParentThread(L *LState, nargs int, haserror bool, kill bool) {
	parent := L.Parent
	if parent == nil {
		L.RaiseError("can not yield from outside of a coroutine")
	}
	if !kill && L.cCallDepth > 0 {
		L.RaiseError("attempt to yield across metamethod/C-call boundary")
	}
	L.G.CurrentThread = parent
	L.Parent = nil
	offset := L.currentFrame.LocalBase - L.currentFrame.Base
	completed := false
	defer func() {
		popped := L.stack.Pop()
		popped.Fn = nil
		popped.Parent = nil
		L.currentFrame = L.stack.Last()
		if kill || !completed {
			L.closeUpvalues(0)
			if !completed {
				L.stack.SetSp(0)
				L.currentFrame = nil
			}
			L.SetTop(0)
			L.kill()
		} else {
			L.reg.SetTop(L.reg.Top() - offset) // remove 'yield' function
		}
	}()
	if !L.wrapped {
		if haserror {
			parent.reg.PushV(valFalse)
		} else {
			parent.reg.PushV(valTrue)
		}
	}
	L.XMoveTo(parent, nargs)
	completed = true
}

func callGFunction(L *LState, tailcall bool) bool {
	frame := L.currentFrame
	gfnret := frame.Fn.GFunction(L)
	if L.ctx != nil && L.ctx.Err() != nil {
		L.RaiseError(L.ctx.Err().Error())
		return true
	}

	if gfnret < 0 {
		switchToParentThread(L, L.GetTop(), false, false)
		return true
	}

	if tailcall {
		L.currentFrame = L.RemoveCallerFrame()
		frame = L.currentFrame
	}

	wantret := frame.NRet
	if wantret == MultRet {
		wantret = gfnret
	}

	if L.Parent != nil && L.stack.sp == 1 {
		switchToParentThread(L, wantret, false, true)
		return true
	}

	reg := L.reg
	retBase := frame.ReturnBase
	if wantret == 1 && gfnret >= 1 {
		oldtop := reg.top
		arr := reg.array
		arr[retBase] = arr[oldtop-gfnret]
		reg.top = retBase + 1
		for i := reg.top; i < oldtop; i++ {
			setSlotNil(&arr[i])
		}
	} else if wantret == 0 {
		oldtop := reg.top
		arr := reg.array
		reg.top = retBase
		for i := retBase; i < oldtop; i++ {
			setSlotNil(&arr[i])
		}
	} else {
		reg.CopyRange(retBase, reg.top-gfnret, -1, wantret)
	}
	popped := L.stack.Pop()
	popped.Fn = nil
	popped.Parent = nil
	L.currentFrame = L.stack.Last()
	return false
}

func threadRun(L *LState) {
	threadRunWithSetup(L, nil)
}

func threadRunWithSetup(L *LState, setup func()) {
	if L.stack.IsEmpty() {
		return
	}

	defer func() {
		if rcv := recover(); rcv != nil {
			var lv LValue
			if v, ok := rcv.(*ApiError); ok {
				lv = v.Object
			} else {
				lv = LString(fmt.Sprint(rcv))
			}
			if parent := L.Parent; parent != nil {
				if L.wrapped {
					L.G.CurrentThread = parent
					L.Parent = nil
					L.closeUpvalues(0)
					L.SetTop(0)
					L.kill()
					parent.Push(lv)
					parent.Panic(parent)
				} else {
					L.closeUpvalues(0)
					L.SetTop(0)
					L.Push(lv)
					switchToParentThread(L, 1, true, true)
				}
			} else {
				panic(rcv)
			}
		}
	}()
	if setup != nil {
		setup()
	}
	mainLoop(L, -1)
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
	if lhs.isNumber() {
		if rhs.isNumber() {
			return lhs.number() < rhs.number()
		}
		L.RaiseError("attempt to compare %v with %v", lhs.Type().String(), rhs.Type().String())
	}
	if lhs.Type() != rhs.Type() {
		L.RaiseError("attempt to compare %v with %v", lhs.Type().String(), rhs.Type().String())
		return false
	}
	if lhs.isString() {
		return lhs.str() < rhs.str()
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
