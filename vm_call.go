package lua

import "fmt"

//go:noinline
func opCallMetaV(L *LState, lv tvalue, RA, nargs, nret int) bool {
	if ctx := L.ctx; ctx != nil {
		if err := ctx.Err(); err != nil {
			L.RaiseError(err.Error())
			return true
		}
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
func opTailCallSlowV(L *LState, lv tvalue, RA, nargs, baseSp int) bool {
	if ctx := L.ctx; ctx != nil {
		if err := ctx.Err(); err != nil {
			L.RaiseError(err.Error())
			return true
		}
	}
	cf := L.currentFrame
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
		cf = L.currentFrame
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
func opReturnSlowV(L *LState, cf *callFrame, RA, B, baseSp int) (bool, []tvalue, *callFrame) {
	reg := L.reg
	stack := L.stack
	retBase := cf.ReturnBase
	wantRet := cf.NRet
	oldTop := reg.top
	popIdx := stack.sp - 1
	isLast := popIdx == baseSp || popIdx == 0

	// Fast path for exact-match fixed multi-return (e.g. local x, y = f(); local vx, vy, vz = vsub(...)).
	if wantRet >= 2 && B == wantRet+1 && retBase <= RA && RA+wantRet <= oldTop && oldTop <= len(reg.array) {
		regArr := reg.array
		for i := 0; i < wantRet; i++ {
			regArr[retBase+i] = regArr[RA+i]
		}
		for i := retBase + wantRet; i < oldTop; i++ {
			setSlotNil(&regArr[i])
		}
		reg.top = retBase + wantRet
	} else {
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
		copyReturnValues(L, retBase, RA, n, B)
	}
	regArr := reg.array
	popped := &stack.array[popIdx]
	popped.Fn = nil
	popped.Parent = nil
	stack.sp = popIdx
	if popIdx == 0 {
		L.currentFrame = nil
		return true, regArr, nil
	}
	caller := &stack.array[popIdx-1]
	L.currentFrame = caller
	if isLast || caller.Fn.IsG {
		return true, regArr, caller
	}
	if wantRet != MultRet {
		callerTop := caller.LocalBase + int(caller.Fn.Proto.NumUsedRegisters)
		if reg.top < callerTop {
			reg.top = callerTop
		}
	}
	return false, regArr, caller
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
	if ctx := L.ctx; ctx != nil {
		if err := ctx.Err(); err != nil {
			L.RaiseError(err.Error())
			return true
		}
	}

	if gfnret < 0 {
		switchToParentThread(L, L.GetTop(), false, false)
		return true
	}

	if tailcall {
		L.currentFrame = L.RemoveCallerFrame()
	}
	frame = L.currentFrame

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
	} else if wantret == 2 && gfnret >= 2 && gfnret <= reg.top && retBase+2 <= cap(reg.array) {
		oldtop := reg.top
		arr := reg.array
		src := oldtop - gfnret
		v0, v1 := arr[src], arr[src+1]
		arr[retBase] = v0
		arr[retBase+1] = v1
		reg.top = retBase + 2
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
