package lua

import (
	"math"
)

// Fast function IDs for direct VM dispatch.
const (
	ffNone uint8 = iota
	ffType
	ffRawGet
	ffRawSet
	ffRawEqual
	ffToNumber
	ffSelect
	ffGetMetatable
	ffSetMetatable
	ffPairs
	ffIPairs
	ffNext
	ffPairsAux
	ffIPairsAux

	ffMathAbs
	ffMathFloor
	ffMathCeil
	ffMathSqrt
	ffMathMin
	ffMathMax
	ffMathSin
	ffMathCos
	ffMathTan
	ffMathExp
	ffMathLog
	ffMathPow
	ffMathFmod
	ffMathAtan2

	ffStringLen
	ffStringByte
	ffStringSub

	ffTableInsert
	ffTableRemove
)

func finishFastFunc1(reg *registry, regArr []tvalue, RA, nargs, nret int, res tvalue) bool {
	if nret == 1 {
		regArr[RA] = res
		for i := 1; i <= nargs; i++ {
			setSlotNil(&regArr[RA+i])
		}
		return true
	}
	if nret == 0 {
		for i := 0; i <= nargs; i++ {
			setSlotNil(&regArr[RA+i])
		}
		return true
	}
	if nret == MultRet {
		regArr[RA] = res
		end := reg.top
		if RA+1+nargs > end {
			end = RA + 1 + nargs
		}
		reg.top = RA + 1
		for i := RA + 1; i < end; i++ {
			setSlotNil(&regArr[i])
		}
		return true
	}
	regArr[RA] = res
	end := nret
	if nargs+1 > end {
		end = nargs + 1
	}
	for i := 1; i < end; i++ {
		setSlotNil(&regArr[RA+i])
	}
	return true
}

func finishFastFuncNum(reg *registry, regArr []tvalue, RA, nargs, nret int, n LNumber) bool {
	if nret == 1 {
		setSlotNumber(&regArr[RA], n)
		for i := 1; i <= nargs; i++ {
			setSlotNil(&regArr[RA+i])
		}
		return true
	}
	if nret == 0 {
		for i := 0; i <= nargs; i++ {
			setSlotNil(&regArr[RA+i])
		}
		return true
	}
	if nret == MultRet {
		setSlotNumber(&regArr[RA], n)
		end := reg.top
		if RA+1+nargs > end {
			end = RA + 1 + nargs
		}
		reg.top = RA + 1
		for i := RA + 1; i < end; i++ {
			setSlotNil(&regArr[i])
		}
		return true
	}
	setSlotNumber(&regArr[RA], n)
	end := nret
	if nargs+1 > end {
		end = nargs + 1
	}
	for i := 1; i < end; i++ {
		setSlotNil(&regArr[RA+i])
	}
	return true
}

func finishFastFunc0(reg *registry, regArr []tvalue, RA, nargs, nret int) bool {
	if nret == 0 {
		for i := 0; i <= nargs; i++ {
			setSlotNil(&regArr[RA+i])
		}
		return true
	}
	if nret == MultRet {
		end := reg.top
		if RA+1+nargs > end {
			end = RA + 1 + nargs
		}
		reg.top = RA
		for i := RA; i < end; i++ {
			setSlotNil(&regArr[i])
		}
		return true
	}
	end := nret
	if nargs+1 > end {
		end = nargs + 1
	}
	for i := 0; i < end; i++ {
		setSlotNil(&regArr[RA+i])
	}
	return true
}

func execFastFunc(L *LState, fn *LFunction, reg *registry, regArr []tvalue, RA, nargs, nret int) bool {
	switch fn.ffid {
	case ffType:
		if nargs < 1 || regArr[RA+1].isExternal() {
			return false
		}
		return finishFastFunc1(reg, regArr, RA, nargs, nret, valTypeStrs[regArr[RA+1].Type()])

	case ffRawGet:
		if nargs < 2 || !regArr[RA+1].isTable() {
			return false
		}
		return finishFastFunc1(reg, regArr, RA, nargs, nret, regArr[RA+1].table().rawGetV(regArr[RA+2]))

	case ffRawSet:
		if nargs < 3 || !regArr[RA+1].isTable() {
			return false
		}
		key := regArr[RA+2]
		if key.isNil() {
			return false
		}
		if key.isNumber() && math.IsNaN(float64(key.number())) {
			return false
		}
		regArr[RA+1].table().rawSetV(key, regArr[RA+3])
		return finishFastFunc0(reg, regArr, RA, nargs, nret)

	case ffRawEqual:
		if nargs < 2 {
			return false
		}
		return finishFastFunc1(reg, regArr, RA, nargs, nret, valBool(valRawEqual(regArr[RA+1], regArr[RA+2])))

	case ffToNumber:
		if nargs != 1 {
			return false
		}
		if regArr[RA+1].isNumber() {
			return finishFastFunc1(reg, regArr, RA, nargs, nret, regArr[RA+1])
		}
		return false

	case ffSelect:
		if nargs < 1 {
			return false
		}
		if v := regArr[RA+1]; v.isString() && v.str() == "#" {
			return finishFastFuncNum(reg, regArr, RA, nargs, nret, LNumber(nargs-1))
		}
		return false

	case ffGetMetatable:
		if nargs < 1 {
			return false
		}
		v := regArr[RA+1]
		if v.isTable() {
			if isStandardNoMeta(v.table().Metatable) {
				return finishFastFunc1(reg, regArr, RA, nargs, nret, valNil)
			}
		} else if v.isUserData() {
			if isStandardNoMeta(v.userData().Metatable) {
				return finishFastFunc1(reg, regArr, RA, nargs, nret, valNil)
			}
		}
		return false

	case ffSetMetatable:
		if nargs < 2 || !regArr[RA+1].isTable() {
			return false
		}
		tb := regArr[RA+1].table()
		if !isStandardNoMeta(tb.Metatable) {
			return false
		}
		mt := regArr[RA+2]
		if mt.isNil() {
			tb.Metatable = LNil
		} else if mt.isTable() {
			tb.Metatable = mt.table()
		} else {
			return false
		}
		return finishFastFunc1(reg, regArr, RA, nargs, nret, regArr[RA+1])

	case ffPairs:
		if nargs < 1 || nret != 3 || !regArr[RA+1].isTable() {
			return false
		}
		regArr[RA] = fn.Upvalues[0].valueV()
		// regArr[RA+1] is already tb
		setSlotNil(&regArr[RA+2])
		for i := 3; i <= nargs; i++ {
			setSlotNil(&regArr[RA+i])
		}
		return true

	case ffIPairs:
		if nargs < 1 || nret != 3 || !regArr[RA+1].isTable() {
			return false
		}
		regArr[RA] = fn.Upvalues[0].valueV()
		// regArr[RA+1] is already tb
		setSlotNumber(&regArr[RA+2], 0)
		for i := 3; i <= nargs; i++ {
			setSlotNil(&regArr[RA+i])
		}
		return true

	case ffMathAbs:
		if nargs < 1 || !regArr[RA+1].isNumber() {
			return false
		}
		return finishFastFuncNum(reg, regArr, RA, nargs, nret, LNumber(math.Abs(float64(regArr[RA+1].number()))))

	case ffMathFloor:
		if nargs < 1 || !regArr[RA+1].isNumber() {
			return false
		}
		return finishFastFuncNum(reg, regArr, RA, nargs, nret, LNumber(math.Floor(float64(regArr[RA+1].number()))))

	case ffMathCeil:
		if nargs < 1 || !regArr[RA+1].isNumber() {
			return false
		}
		return finishFastFuncNum(reg, regArr, RA, nargs, nret, LNumber(math.Ceil(float64(regArr[RA+1].number()))))

	case ffMathSqrt:
		if nargs < 1 || !regArr[RA+1].isNumber() {
			return false
		}
		return finishFastFuncNum(reg, regArr, RA, nargs, nret, LNumber(math.Sqrt(float64(regArr[RA+1].number()))))

	case ffMathMin:
		if nargs < 1 || !regArr[RA+1].isNumber() {
			return false
		}
		best := regArr[RA+1].number()
		for i := 2; i <= nargs; i++ {
			v := regArr[RA+i]
			if !v.isNumber() {
				return false
			}
			n := v.number()
			if n < best {
				best = n
			}
		}
		return finishFastFuncNum(reg, regArr, RA, nargs, nret, best)

	case ffMathMax:
		if nargs < 1 || !regArr[RA+1].isNumber() {
			return false
		}
		best := regArr[RA+1].number()
		for i := 2; i <= nargs; i++ {
			v := regArr[RA+i]
			if !v.isNumber() {
				return false
			}
			n := v.number()
			if n > best {
				best = n
			}
		}
		return finishFastFuncNum(reg, regArr, RA, nargs, nret, best)

	case ffMathSin:
		if nargs < 1 || !regArr[RA+1].isNumber() {
			return false
		}
		return finishFastFuncNum(reg, regArr, RA, nargs, nret, LNumber(math.Sin(float64(regArr[RA+1].number()))))

	case ffMathCos:
		if nargs < 1 || !regArr[RA+1].isNumber() {
			return false
		}
		return finishFastFuncNum(reg, regArr, RA, nargs, nret, LNumber(math.Cos(float64(regArr[RA+1].number()))))

	case ffMathTan:
		if nargs < 1 || !regArr[RA+1].isNumber() {
			return false
		}
		return finishFastFuncNum(reg, regArr, RA, nargs, nret, LNumber(math.Tan(float64(regArr[RA+1].number()))))

	case ffMathExp:
		if nargs < 1 || !regArr[RA+1].isNumber() {
			return false
		}
		return finishFastFuncNum(reg, regArr, RA, nargs, nret, LNumber(math.Exp(float64(regArr[RA+1].number()))))

	case ffMathLog:
		if nargs < 1 || !regArr[RA+1].isNumber() {
			return false
		}
		return finishFastFuncNum(reg, regArr, RA, nargs, nret, LNumber(math.Log(float64(regArr[RA+1].number()))))

	case ffMathPow:
		if nargs < 2 || !regArr[RA+1].isNumber() || !regArr[RA+2].isNumber() {
			return false
		}
		return finishFastFuncNum(reg, regArr, RA, nargs, nret, LNumber(math.Pow(float64(regArr[RA+1].number()), float64(regArr[RA+2].number()))))

	case ffMathFmod:
		if nargs < 2 || !regArr[RA+1].isNumber() || !regArr[RA+2].isNumber() {
			return false
		}
		return finishFastFuncNum(reg, regArr, RA, nargs, nret, LNumber(math.Mod(float64(regArr[RA+1].number()), float64(regArr[RA+2].number()))))

	case ffMathAtan2:
		if nargs < 2 || !regArr[RA+1].isNumber() || !regArr[RA+2].isNumber() {
			return false
		}
		return finishFastFuncNum(reg, regArr, RA, nargs, nret, LNumber(math.Atan2(float64(regArr[RA+1].number()), float64(regArr[RA+2].number()))))

	case ffStringLen:
		if nargs < 1 || !regArr[RA+1].isString() {
			return false
		}
		return finishFastFuncNum(reg, regArr, RA, nargs, nret, LNumber(regArr[RA+1].bits&strLenMask))

	case ffStringByte:
		if nargs != 2 || !regArr[RA+1].isString() || !regArr[RA+2].isNumber() {
			return false
		}
		s := regArr[RA+1].str()
		l := len(s)
		start := int(regArr[RA+2].number()) - 1
		if start < 0 {
			start = l + start + 1
		}
		if start < 0 || start >= l {
			return finishFastFunc0(reg, regArr, RA, nargs, nret)
		}
		return finishFastFuncNum(reg, regArr, RA, nargs, nret, LNumber(s[start]))

	case ffStringSub:
		if nargs < 2 || nargs > 3 || !regArr[RA+1].isString() || !regArr[RA+2].isNumber() {
			return false
		}
		str := regArr[RA+1].str()
		l := len(str)
		start := luaIndex2StringIndex(str, int(regArr[RA+2].number()), true)
		end := l
		if nargs == 3 {
			v3 := regArr[RA+3]
			if !v3.isNil() {
				if !v3.isNumber() {
					return false
				}
				end = luaIndex2StringIndex(str, int(v3.number()), false)
			}
		}
		if start >= l || end < start {
			return finishFastFunc1(reg, regArr, RA, nargs, nret, valString(""))
		}
		return finishFastFunc1(reg, regArr, RA, nargs, nret, valString(str[start:end]))

	case ffTableInsert:
		if L.ctx != nil {
			return false
		}
		if nargs == 2 {
			if !regArr[RA+1].isTable() {
				return false
			}
			regArr[RA+1].table().appendV(regArr[RA+2])
			return finishFastFunc0(reg, regArr, RA, nargs, nret)
		}
		if nargs == 3 {
			if !regArr[RA+1].isTable() || !regArr[RA+2].isNumber() {
				return false
			}
			regArr[RA+1].table().insertV(int(regArr[RA+2].number()), regArr[RA+3])
			return finishFastFunc0(reg, regArr, RA, nargs, nret)
		}
		return false

	case ffTableRemove:
		if L.ctx != nil {
			return false
		}
		if nargs == 1 {
			if !regArr[RA+1].isTable() {
				return false
			}
			return finishFastFunc1(reg, regArr, RA, nargs, nret, regArr[RA+1].table().removeV(-1))
		}
		if nargs == 2 {
			if !regArr[RA+1].isTable() || !regArr[RA+2].isNumber() {
				return false
			}
			return finishFastFunc1(reg, regArr, RA, nargs, nret, regArr[RA+1].table().removeV(int(regArr[RA+2].number())))
		}
		return false
	}
	return false
}
