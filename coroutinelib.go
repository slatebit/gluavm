package lua

func OpenCoroutine(L *LState) int {
	// TODO: Tie module name to contents of linit.go?
	mod := L.RegisterModule(CoroutineLibName, coFuncs)
	L.Push(mod)
	return 1
}

var coFuncs = map[string]LGFunction{
	"create":  coCreate,
	"yield":   coYield,
	"resume":  coResume,
	"running": coRunning,
	"status":  coStatus,
	"wrap":    coWrap,
}

func coCreate(L *LState) int {
	fn := L.CheckFunction(1)
	newthread, _ := L.NewThread()
	base := 0
	newthread.stack.Push(callFrame{
		Fn:         fn,
		Pc:         0,
		Base:       base,
		LocalBase:  base + 1,
		ReturnBase: base,
		NArgs:      0,
		NRet:       MultRet,
		Parent:     nil,
		TailCall:   0,
	})
	L.Push(newthread)
	return 1
}

func coYield(L *LState) int {
	return -1
}

func coResume(L *LState) int {
	return coResumeAux(L, false)
}

func coResumeAux(L *LState, wrapped bool) int {
	th := L.CheckThread(1)
	if L.IsClosed() || (L.G != nil && L.G.MainThread != nil && L.G.MainThread.IsClosed()) {
		msg := "can not resume from a closed state"
		if wrapped {
			L.RaiseError(msg)
			return 0
		}
		L.Push(LFalse)
		L.Push(LString(msg))
		return 2
	}
	if L.G == nil || th.G == nil || th.G != L.G {
		msg := "can not resume a thread from a different state"
		if wrapped {
			L.RaiseError(msg)
			return 0
		}
		L.Push(LFalse)
		L.Push(LString(msg))
		return 2
	}
	if L.G.CurrentThread == th || L == th {
		msg := "can not resume a running thread"
		if wrapped {
			L.RaiseError(msg)
			return 0
		}
		L.Push(LFalse)
		L.Push(LString(msg))
		return 2
	}
	if L.isNormalThread(th) {
		msg := "can not resume a normal thread"
		if wrapped {
			L.RaiseError(msg)
			return 0
		}
		L.Push(LFalse)
		L.Push(LString(msg))
		return 2
	}
	if th.Dead || th.IsClosed() || (!th.isStarted() && th.stack.IsEmpty()) {
		msg := "can not resume a dead thread"
		if wrapped {
			L.RaiseError(msg)
			return 0
		}
		L.Push(LFalse)
		L.Push(LString(msg))
		return 2
	}
	th.Parent = L
	L.G.CurrentThread = th
	oldWrapped := th.wrapped
	th.wrapped = wrapped
	defer func() {
		th.wrapped = oldWrapped
	}()
	nargs := L.GetTop() - 1
	top := L.GetTop()
	threadRunWithSetup(th, func() {
		if !th.isStarted() {
			cf := th.stack.Last()
			th.currentFrame = cf
			th.Panic = panicWithoutTraceback
			th.SetTop(0)
			L.XMoveTo(th, nargs)
			top = L.GetTop()
			cf.NArgs = nargs
			th.initCallFrame(cf)
		} else {
			L.XMoveTo(th, nargs)
			top = L.GetTop()
			th.adjustResumeTop()
		}
	})
	return L.GetTop() - top
}

func coRunning(L *LState) int {
	if L.G.MainThread == L {
		L.Push(LNil)
		return 1
	}
	L.Push(L.G.CurrentThread)
	return 1
}

func coStatus(L *LState) int {
	L.Push(LString(L.Status(L.CheckThread(1))))
	return 1
}

func wrapaux(L *LState) int {
	thVal := valNil
	if uvs := L.currentFrame.Fn.Upvalues; len(uvs) > 0 && uvs[0] != nil {
		v := uvs[0].valueV()
		if v.isThread() {
			thVal = v
		}
	}
	L.reg.InsertV(thVal, L.currentLocalBase())
	return coResumeAux(L, true)
}

func coWrap(L *LState) int {
	coCreate(L)
	v := L.Get(L.GetTop())
	L.Pop(1)
	L.Push(L.NewClosure(wrapaux, v))
	return 1
}

//
