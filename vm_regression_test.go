package lua

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSharedProtoConcurrentLStates(t *testing.T) {
	// Compile once into a shared FunctionProto and run concurrently across goroutines
	// to verify per-LState IC and kvals have zero data races.
	L0 := NewState()
	fn, err := L0.LoadString(`
		local t = { x = 1, y = 2, z = 3 }
		local s = 0
		for i = 1, 500 do
			t.x = t.x + 1
			t.y = t.y + 2
			s = s + t.x + t.y + t.z
		end
		return s
	`)
	if err != nil {
		t.Fatal(err)
	}
	proto := fn.Proto
	L0.Close()

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			L := NewState()
			defer L.Close()
			L.Push(L.NewFunctionFromProto(proto))
			if err := L.PCall(0, 1, nil); err != nil {
				errs <- err
				return
			}
			got, ok := L.GetNumber(-1)
			if !ok || got != 378750 {
				errs <- newApiErrorS(ApiErrorRun, "unexpected result")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestCallStaleRegisterNoLeak(t *testing.T) {
	L := NewState()
	defer L.Close()

	// Pure Lua: outer (high NumUsedRegisters) -> mid (low NumUsedRegisters) -> inner (omitted params)
	code := `
		local function inner(a,b,c,d,e,f,g,h)
			return a,b,c,d,e,f,g,h
		end
		local function mid()
			local x = inner()
			local a,b,c,d,e,f,g,h = inner()
			return x, a, b, c, d, e, f, g, h
		end
		local function midSingle()
			local x = inner()
			return x
		end
		local function innerH(a,b,c,d,e,f,g,h) return h end
		local function midH() local x = innerH(); return x end
		local function outer()
			do
				local z1,z2,z3,z4,z5,z6,z7,z8,z9,z10,z11,z12,z13,z14,z15 =
					'G1','G2','G3','G4','G5','G6','G7','G8','G9','G10','G11','G12','G13','G14','G15'
			end
			assert(midH() == nil, "stale register leaked into omitted param")
			assert(midSingle() == nil)
			local x,a,b,c,d,e,f,g,h = mid()
			assert(x == nil and a == nil and h == nil)
		end
		outer()
	`
	if err := L.DoString(code); err != nil {
		t.Fatal(err)
	}

	// Go callback lowering reg.top then calling L.SetTop(6) must see nil, not caller's dead locals.
	L.SetGlobal("peekPadded", L.NewFunction(func(L *LState) int {
		L.SetTop(6)
		for i := 2; i <= 6; i++ {
			if L.Get(i) != LNil {
				L.RaiseError("slot %d expected nil, got %v", i, L.Get(i))
			}
		}
		L.Push(LTrue)
		return 1
	}))

	// Custom Go TFORLOOP iterator calling L.SetTop(6) must also see nil.
	L.SetGlobal("iterPadded", L.NewFunction(func(L *LState) int {
		L.SetTop(6)
		for i := 3; i <= 6; i++ {
			if L.Get(i) != LNil {
				L.RaiseError("iter slot %d expected nil, got %v", i, L.Get(i))
			}
		}
		return 0
	}))

	code2 := `
		local function outerGo()
			do
				local z1,z2,z3,z4,z5,z6,z7,z8,z9,z10 = 'A','B','C','D','E','F','G','H','I','J'
			end
			assert(peekPadded("arg1") == true)
			for k in iterPadded, nil, nil do
			end
		end
		outerGo()
	`
	if err := L.DoString(code2); err != nil {
		t.Fatal(err)
	}
}

func TestMinimizeStackMemoryPCallShrink(t *testing.T) {
	L := NewState(Options{
		MinimizeStackMemory: true,
		CallStackSize:       128,
		RegistrySize:        256,
		RegistryMaxSize:     2048,
		RegistryGrowStep:    128,
	})
	defer L.Close()

	if err := L.DoString(`
		function deep(n)
			if n <= 0 then return 42 end
			return deep(n - 1) + 1
		end
		function leaf() return 7 end
	`); err != nil {
		t.Fatal(err)
	}

	L.SetGlobal("hostBridge", L.NewFunction(func(L *LState) int {
		L.Push(L.GetGlobal("deep"))
		L.PushNumber(40)
		if err := L.PCall(1, 1, nil); err != nil {
			L.RaiseError("deep failed: %v", err)
		}
		res, _ := L.GetNumber(-1)
		L.Pop(1)
		// After PCall shrink, L.currentFrame must still point into L.stack.array.
		if L.currentFrame != L.stack.Last() {
			L.RaiseError("currentFrame detached after PCall shrink")
		}
		L.Push(L.GetGlobal("leaf"))
		L.Call(0, 1)
		v, _ := L.GetNumber(-1)
		L.Pop(1)
		L.PushNumber(res + v)
		return 1
	}))

	if err := L.DoString(`assert(hostBridge() == 89)`); err != nil {
		t.Fatal(err)
	}
}

func TestConcatEmptyAndLazyIC(t *testing.T) {
	L := NewState()
	defer L.Close()

	if got := L.Concat(); got != "" {
		t.Fatalf("Concat() = %q, want empty", got)
	}

	th, _ := L.NewThread()
	defer th.Close()
	if th.ic != &emptyFieldIC {
		t.Fatalf("expected new thread to start with shared emptyFieldIC")
	}
	if err := th.DoString(`local t = { a = 1 }; t.a = 2; assert(t.a == 2)`); err != nil {
		t.Fatal(err)
	}
	if th.ic == &emptyFieldIC {
		t.Fatalf("expected thread IC to lazily allocate on field access")
	}
}

func TestMinimizeStackMemoryStackLifecycle(t *testing.T) {
	// MinimizeStackMemory plain L.Call must clear popped frame Fn refs and shrink stack.
	{
		L := NewState(Options{MinimizeStackMemory: true})
		var finalized int32
		L.SetGlobal("make_ud", L.NewFunction(func(L *LState) int {
			ud := L.NewUserData()
			obj := new(int)
			runtime.SetFinalizer(obj, func(_ *int) {
				atomic.StoreInt32(&finalized, 1)
			})
			ud.Value = obj
			L.Push(ud)
			return 1
		}))
		var peakStackLen int
		L.SetGlobal("record_stack", L.NewFunction(func(L *LState) int {
			if n := len(L.stack.array); n > peakStackLen {
				peakStackLen = n
			}
			return 0
		}))
		fn, err := L.LoadString(`
			local function rec(n, ud)
				local function clo() return ud end
				if n > 0 then
					local r = rec(n - 1, ud)
					return r
				end
				record_stack()
				return clo()
			end
			rec(80, make_ud())
		`)
		if err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Push(fn)
		L.Call(0, 0)
		if peakStackLen < 64 {
			L.Close()
			t.Fatalf("expected non-tail recursion to grow stack >= 64, got peak=%d", peakStackLen)
		}
		if L.stack.Sp() != 0 {
			L.Close()
			t.Fatalf("expected stack sp 0, got %d", L.stack.Sp())
		}
		if len(L.stack.array) > FramesPerSegment*2 {
			L.Close()
			t.Fatalf("expected stack to shrink after L.Call, got len=%d (peak=%d)", len(L.stack.array), peakStackLen)
		}
		for i := 0; i < 10 && atomic.LoadInt32(&finalized) == 0; i++ {
			runtime.GC()
			time.Sleep(5 * time.Millisecond)
		}
		if atomic.LoadInt32(&finalized) == 0 {
			L.Close()
			t.Fatalf("expected userdata from closed frame to be GC'd after L.Call without collectgarbage()")
		}
		L.Close()
	}

	// Debug handle from L.GetStack survives callFrameStack grow() under MinimizeStackMemory.
	{
		L := NewState(Options{MinimizeStackMemory: true})
		if err := L.DoString(`
			function depth(n)
				if n <= 0 then return 0 end
				return 1 + depth(n - 1)
			end
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.SetGlobal("check_dbg", L.NewFunction(func(L *LState) int {
			d, ok := L.GetStack(0)
			if !ok {
				t.Fatalf("GetStack(0) failed")
			}
			n1, v1 := L.GetLocal(d, 1)
			L.Push(L.GetGlobal("depth"))
			L.Push(LNumber(37))
			L.Call(1, 0)
			n2, v2 := L.GetLocal(d, 1)
			if n1 != n2 || v1 != v2 || v2 != LNumber(42) {
				t.Fatalf("Debug handle broke after stack grow: before=(%q,%v) after=(%q,%v)", n1, v1, n2, v2)
			}
			return 0
		}))
		if err := L.DoString(`check_dbg(42)`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// findLocal / GetLocal / SetLocal must reject no < 1 (no panic, no cross-frame access).
	{
		L := NewState()
		if err := L.DoString(`
			local secret = 777
			local function inner()
				local n1, v1 = debug.getlocal(1, 0)
				local n2, v2 = debug.getlocal(1, -1)
				local s1 = debug.setlocal(1, 0, "X")
				local s2 = debug.setlocal(1, -1, 99)
				assert(n1 == nil and v1 == nil and n2 == nil and v2 == nil)
				assert(s1 == nil and s2 == nil)
			end
			inner()
			assert(secret == 777)
			assert(debug.setlocal(1, -1, 99) == nil)
			assert(debug.setlocal(1, 0, "X") == nil)
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// GetInfo(">Sl", dbg, smallFn) must not panic when dbg.frame has larger Pc.
	{
		L := NewState()
		smallFn, err := L.LoadString(`return 1`)
		if err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.SetGlobal("check_info", L.NewFunction(func(P *LState) int {
			dbg, ok := P.GetStack(1)
			if !ok {
				P.RaiseError("GetStack(1) failed")
			}
			_, err := P.GetInfo(">Sl", dbg, smallFn)
			if err != nil {
				P.RaiseError(err.Error())
			}
			P.Push(LNumber(dbg.CurrentLine))
			return 1
		}))
		if err := L.DoString(`
			local a = 1; a = a + 1; a = a + 1; a = a + 1; a = a + 1; a = a + 1
			a = a + 1; a = a + 1; a = a + 1; a = a + 1; a = a + 1; a = a + 1
			local line = check_info()
			assert(line == -1, "expected CurrentLine == -1, got " .. tostring(line))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// Stale *Debug pointing to returned frame (Fn == nil) must not panic in GetLocal/SetLocal.
	{
		for _, minMem := range []bool{false, true} {
			L := NewState(Options{MinimizeStackMemory: minMem})
			var stale *Debug
			L.SetGlobal("capture", L.NewFunction(func(a *LState) int {
				stale, _ = a.GetStack(1)
				return 0
			}))
			if err := L.DoString(`local function f() local x = "abc"; capture() end; f()`); err != nil {
				L.Close()
				t.Fatal(err)
			}
			if name, val := L.GetLocal(stale, 1); name != "" || val != LNil {
				L.Close()
				t.Fatalf("minMem=%v: expected empty GetLocal on stale Debug, got (%q, %v)", minMem, name, val)
			}
			if name := L.SetLocal(stale, 1, LNumber(9)); name != "" {
				L.Close()
				t.Fatalf("minMem=%v: expected empty SetLocal on stale Debug, got %q", minMem, name)
			}
			// Explicit Fn==nil Debug
			badDbg := &Debug{frame: &callFrame{LocalBase: 1, Pc: 2}}
			if name, val := L.GetLocal(badDbg, 1); name != "" || val != LNil {
				L.Close()
				t.Fatalf("expected empty GetLocal on Fn==nil Debug, got (%q, %v)", name, val)
			}
			L.Close()
		}
	}
}

func TestVMExecutionAndErrorRecovery(t *testing.T) {
	{
		// initVarArgFrame lowering reg.top when nargs < np must not leak grandparent locals.
		L := NewState()
		defer L.Close()
		if err := L.DoString(`
		local function inner(a,b,c,d,e,f,g,h) return h end
		local function midV(p1,p2,...) local x = inner(); return x end
		local function outer()
			do
				local z1,z2,z3,z4,z5,z6,z7,z8,z9,z10,z11,z12,z13,z14,z15,z16,z17,z18 =
					'G1','G2','G3','G4','G5','G6','G7','G8','G9','G10','G11','G12','G13','G14','G15','G16','G17','G18'
			end
			assert(midV() == nil, "vararg frame leaked stale register")
		end
		outer()
	`); err != nil {
			t.Fatal(err)
		}
	}

	// cf.Pc == 0 errors (cancelled ctx, while true timeout, tailcall timeout, registry overflow)
	// must return errors cleanly instead of panicking with index out of range [-1].
	{
		L := NewState()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		L.SetContext(ctx)
		if err := L.DoString(`local x = 1`); err == nil {
			t.Fatalf("expected error on already-cancelled context")
		}
		L.Close()
	}
	for _, script := range []string{
		`while true do end`,
		`local function f() return f() end; f()`,
	} {
		L := NewState()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		L.SetContext(ctx)
		err := L.DoString(script)
		cancel()
		L.Close()
		if err == nil {
			t.Fatalf("expected timeout error for %q", script)
		}
	}
	{
		L := NewState(Options{RegistrySize: 128, RegistryMaxSize: 128})
		err := L.DoString(`
			local function f(n)
				local a1,a2,a3,a4,a5,a6,a7,a8,a9,a10 = 1,2,3,4,5,6,7,8,9,10
				if n > 0 then return f(n - 1) + a1 end
				return a10
			end
			return f(100)
		`)
		L.Close()
		if err == nil {
			t.Fatalf("expected registry overflow error")
		}
	}

	// OP_SELF with >256 constants must not clobber method name register A+1.
	{
		L := NewState()
		var sb strings.Builder
		sb.WriteString("local s = 0\n")
		for i := 1; i <= 270; i++ {
			fmt.Fprintf(&sb, "s = s + %d\n", i*1000+7)
		}
		sb.WriteString(`
			local obj = { method = function(self) return 123 end }
			assert(obj:method() == 123)
			local u = newproxy(true)
			getmetatable(u).__index = { method = function(self) return 456 end }
			assert(u:method() == 456)
		`)
		if err := L.DoString(sb.String()); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// PCall return value overflow must return an error cleanly instead of nil-deref panicking.
	{
		L := NewState(Options{RegistrySize: 128})
		fn, err := L.LoadString("return 42")
		if err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.SetTop(124)
		L.Push(fn)
		err = L.PCall(0, 5, nil)
		L.Close()
		if err == nil || !strings.Contains(err.Error(), "registry overflow") {
			t.Fatalf("expected registry overflow error, got %v", err)
		}
	}

	// pcall error must NOT close outer active upvalues, while still closing inner upvalues.
	{
		L := NewState()
		if err := L.DoString(`
			local x = 1
			local function get() return x end
			local inner_get
			local ok = pcall(function()
				local y = 100
				inner_get = function() return y end
				y = 200
				error("boom")
			end)
			x = 2
			assert(ok == false and x == 2 and get() == 2,
				"outer upvalue broken: ok=" .. tostring(ok) .. " x=" .. tostring(x) .. " get()=" .. tostring(get()))
			assert(inner_get() == 200, "inner upvalue not closed cleanly: " .. tostring(inner_get()))

			-- Same check with xpcall.
			local x2 = 10
			local function get2() return x2 end
			local inner_get2
			local ok2 = xpcall(function()
				local z = 300
				inner_get2 = function() return z end
				z = 400
				error("boom2")
			end, function(e) return e end)
			x2 = 20
			assert(ok2 == false and get2() == 20 and inner_get2() == 400)
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// Empty string function name must not panic in traceback generation.
	{
		L := NewState()
		err := L.DoString(`
			local t = { [""] = error }
			t[""]("oops")
		`)
		L.Close()
		if err == nil || !strings.Contains(err.Error(), "oops") {
			t.Fatalf("expected 'oops' error without panic, got %v", err)
		}
	}

	// Unprotected L.Call error recovered in Go must close captured upvalues (while pcall preserves outer upvalues).
	{
		L := NewState()
		fn, err := L.LoadString(`local x = 42; save = function() return x end; local bad = nil; bad.x = 1`)
		if err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Push(fn)
		func() {
			defer func() { _ = recover() }()
			L.Call(0, 0)
		}()
		g := L.GetGlobal("save").(*LFunction)
		if !g.Upvalues[0].IsClosed() {
			L.Close()
			t.Fatalf("expected upvalue to be closed after unprotected L.Call panic")
		}
		L.SetTop(0)
		if got := g.Upvalues[0].Value(); got != LNumber(42) {
			L.Close()
			t.Fatalf("expected closed upvalue 42 after SetTop(0), got %v", got)
		}
		L.Close()
	}

	// PCall with errfunc when return value overflows fixed RegistrySize must not panic.
	{
		L := NewState(Options{RegistrySize: 128})
		fn, err := L.LoadString(`return 42`)
		if err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.SetTop(124)
		L.Push(fn)
		h := L.NewFunction(func(L *LState) int { return 1 })
		err = L.PCall(0, 5, h)
		if err == nil || !strings.Contains(err.Error(), "registry overflow") {
			L.Close()
			t.Fatalf("expected registry overflow error from PCall with errfunc, got %v", err)
		}
		if gotTop := L.GetTop(); gotTop != 124 {
			L.Close()
			t.Fatalf("expected GetTop()==124 restored after PCall overflow, got %d", gotTop)
		}
		L.Close()
	}

	// Historical #3 (P1): CallByParam with Protect:true (and GPCall) must return registry overflow error
	// instead of panicking when pushing arguments overflows a fixed RegistrySize.
	{
		L := NewState(Options{RegistrySize: 128, MinimizeStackMemory: true})
		f, err := L.LoadString("return 1")
		if err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.SetTop(127)
		err = L.CallByParam(P{Fn: f, NRet: 1, Protect: true}, LNumber(1))
		if err == nil || !strings.Contains(err.Error(), "registry overflow") {
			L.Close()
			t.Fatalf("expected registry overflow error from CallByParam(Protect:true), got %v", err)
		}
		if L.GetTop() != 127 {
			L.Close()
			t.Fatalf("expected GetTop()==127 restored, got %d", L.GetTop())
		}
		err = L.GPCall(func(L *LState) int { return 0 }, LNumber(1))
		if err == nil || !strings.Contains(err.Error(), "registry overflow") {
			L.Close()
			t.Fatalf("expected registry overflow error from GPCall, got %v", err)
		}
		if L.GetTop() != 127 {
			L.Close()
			t.Fatalf("expected GetTop()==127 restored after GPCall, got %d", L.GetTop())
		}
		L.Close()
	}

	// Repeated GPCall / CallByParam(Protect:true) overflows must NOT expand cap(reg.array) past RegistryMaxSize.
	{
		L := NewState(Options{RegistrySize: 128, RegistryMaxSize: 128, CallStackSize: 16})
		for i := 0; i < 128; i++ {
			L.PushNumber(LNumber(i))
		}
		noop := L.NewFunction(func(L *LState) int { return 0 })
		for i := 0; i < 10; i++ {
			if err := L.GPCall(func(L *LState) int { return 0 }, LNil); err == nil || !strings.Contains(err.Error(), "registry overflow") {
				L.Close()
				t.Fatalf("GPCall iter %d: expected registry overflow, got %v", i, err)
			}
			if err := L.CallByParam(P{Fn: noop, NRet: 0, Protect: true}); err == nil || !strings.Contains(err.Error(), "registry overflow") {
				L.Close()
				t.Fatalf("CallByParam iter %d: expected registry overflow, got %v", i, err)
			}
			if cap(L.reg.array) != 128 {
				L.Close()
				t.Fatalf("iter %d: cap(reg.array) crept to %d (max 128)", i, cap(L.reg.array))
			}
		}
		L.Close()
	}

	// luaModulo(-0.0, b) must return +0.0 (not -0.0).
	{
		L := NewState()
		if err := L.DoString(`
			local pz = 0
			local nz = -pz
			assert(1 / (nz % 2) > 0, "(-0 % 2) should be +0")
			assert(1 / (nz % -2) > 0, "(-0 % -2) should be +0")
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// baseXPCall reuses its own frame slots so calling xpcall at tight RegistrySize succeeds.
	{
		L := NewState(Options{RegistrySize: 128})
		fn, err := L.LoadString(`
			local function f() return 42 end
			local function h(e) return e end
			local ok, v = xpcall(f, h)
			assert(ok == true and v == 42)
			local ok2, v2 = xpcall(function() error("boom") end, function(e) return "caught:" .. tostring(e) end)
			assert(ok2 == false and string.find(v2, "caught:"), tostring(v2))
		`)
		if err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.SetTop(110)
		L.Push(fn)
		if err := L.PCall(0, 0, nil); err != nil {
			L.Close()
			t.Fatalf("xpcall near RegistrySize boundary failed: %v", err)
		}
		L.Close()
	}

	// OP_VARARG registry overflow must report the accurate source line of the vararg expansion.
	{
		L := NewState(Options{RegistrySize: 128})
		fn, err := L.LoadString("local function noop() end\nlocal function f(...)\n  noop()\n  return ...\nend\nreturn f\n")
		if err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Push(fn)
		if err := L.PCall(0, 1, nil); err != nil {
			L.Close()
			t.Fatal(err)
		}
		f := L.Get(-1)
		L.Pop(1)
		L.Push(f)
		for i := 0; i < 70; i++ {
			L.Push(LNumber(i))
		}
		err = L.PCall(70, MultRet, nil)
		if err == nil || !strings.Contains(err.Error(), "registry overflow") {
			L.Close()
			t.Fatalf("expected registry overflow error from OP_VARARG, got %v", err)
		}
		if !strings.Contains(err.Error(), ":4:") {
			L.Close()
			t.Fatalf("expected OP_VARARG overflow traceback at line 4, got: %v", err)
		}
		L.Close()
	}
}

func TestFastFuncAndContextCancellation(t *testing.T) {
	// ctx cancellation must interrupt vararg & __call infinite tail recursion.
	for _, script := range []string{
		`local function f(...) return f(...) end; f()`,
		`local t; t = setmetatable({}, { __call = function() return t() end }); t()`,
	} {
		Lctx := NewState()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		Lctx.SetContext(ctx)
		err := Lctx.DoString(script)
		cancel()
		Lctx.Close()
		if err == nil {
			t.Fatalf("expected context cancellation error for %q", script)
		}
	}

	// FastFunc with nret==0 must not leave stale argument registers breaking `for k, v in next, t`.
	{
		L := NewState()
		if err := L.DoString(`
			local t = {a=10, b=5, c=8}
			local n = 0
			math.max(1, 2)
			for k, v in next, t do
				n = n + 1
			end
			assert(n == 3, "expected 3 iterations, got " .. tostring(n))

			local n2 = 0
			math.min(1, 2, 3)
			for k in next, t do
				n2 = n2 + 1
			end
			assert(n2 == 3, "expected 3 iterations for 1-var generic for, got " .. tostring(n2))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// Re-opening stdlib must not overwrite ffid on user-replaced Go function.
	{
		L := NewState()
		mathMod := L.GetGlobal("math").(*LTable)
		mathMod.RawSetString("abs", L.NewFunction(func(L *LState) int {
			L.Push(LNumber(9999))
			return 1
		}))
		OpenMath(L)
		L.Pop(1)
		if err := L.DoString(`assert(math.abs(-5) == 9999, "got " .. tostring(math.abs(-5)))`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// New #3 (P1): table.remove / table.insert FastFunc must honor Context cancellation/timeout.
	{
		L := NewState()
		if err := L.DoString(`
			t = {}
			local k = 33
			for i = 1, 16 do
				t[k] = i
				k = k * 2
			end
			for i = 1, 32 do t[i] = i end
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Millisecond)
		L.SetContext(ctx)
		err := L.DoString(`table.remove(t, 1); completed = true; return 42`)
		cancel()
		if err == nil {
			L.Close()
			t.Fatalf("expected context deadline exceeded error after table.remove")
		}
		if L.GetGlobal("completed") != LNil {
			L.Close()
			t.Fatalf("expected completed == nil after canceled table.remove, got %v", L.GetGlobal("completed"))
		}
		L.Close()
	}
}

func TestCloseUpvaluesDescendingAndGC(t *testing.T) {
	// 1. Verify descending uvcache ordering, shared captures, partial close, tailcalls,
	// pcall unwind, and coroutine upvalues.
	{
		L := NewState()
		defer L.Close()
		L.SetGlobal("check_uv_desc", L.NewFunction(func(L *LState) int {
			prev := int(^uint(0) >> 1)
			count := 0
			for uv := L.uvcache; uv != nil; uv = uv.next {
				if uv.index >= prev {
					L.RaiseError("uvcache not strictly descending: prev=%d cur=%d", prev, uv.index)
				}
				if uv.closed || uv.reg == nil {
					L.RaiseError("closed upvalue still in uvcache")
				}
				prev = uv.index
				count++
			}
			L.Push(LNumber(count))
			return 1
		}))
		err := L.DoString(`
			local a, b, c = 1, 2, 3
			local fa = function() a = a + 1; return a end
			local fc = function() c = c + 10; return c end
			local fb = function() b = b + 100; return b end
			local fa2 = function() return a end
			assert(check_uv_desc() == 3)

			local inner_get, inner_set
			do
				local x, y = 10, 20
				inner_get = function() return x, y, a, b, c end
				inner_set = function(dx, dy) x = x + dx; y = y + dy end
				assert(check_uv_desc() == 5)
			end
			assert(check_uv_desc() == 3)

			inner_set(5, 7)
			local vx, vy, va, vb, vc = inner_get()
			assert(vx == 15 and vy == 27 and va == 1 and vb == 2 and vc == 3)
			assert(fa() == 2 and fa2() == 2)
			assert(fb() == 102 and fc() == 13)

			local function tail_helper(n, f)
				if n <= 0 then return f() end
				local tmp = n
				local g = function() return tmp + f() end
				return tail_helper(n - 1, g)
			end
			assert(tail_helper(5, function() return 0 end) == 15)
			-- a, b, c, and recursive tail_helper are open in the main chunk.
			assert(check_uv_desc() == 4)

			local captured
			local ok = pcall(function()
				local z = 42
				captured = function() return z end
				-- a, b, c, tail_helper, captured, z
				assert(check_uv_desc() == 6)
				error("boom")
			end)
			assert(not ok)
			assert(captured() == 42)
			-- z was closed on pcall unwind; a, b, c, tail_helper, captured remain open.
			assert(check_uv_desc() == 5)
		`)
		if err != nil {
			t.Fatal(err)
		}
	}

	// 2. Verify closed upvalues detach uv.reg so dead coroutine registries can be GC'd
	// even while the returned closure and main LState remain alive.
	{
		L := NewState()
		defer L.Close()
		var arrFreed atomic.Int32
		var retained *LFunction
		func() {
			co, _ := L.NewThread()
			runtime.SetFinalizer(&co.reg.array[0], func(*tvalue) {
				arrFreed.Store(1)
			})
			fn, err := co.LoadString(`
				local x = 123
				local function f() return x end
				return f
			`)
			if err != nil {
				t.Fatal(err)
			}
			st, err, vals := L.Resume(co, fn)
			if err != nil || st != ResumeOK || len(vals) != 1 {
				t.Fatalf("unexpected resume: st=%v err=%v vals=%v", st, err, vals)
			}
			retained = vals[0].(*LFunction)
			if retained.Upvalues[0].reg != nil {
				t.Fatalf("expected closed upvalue to detach uv.reg")
			}
			if !retained.Upvalues[0].IsClosed() || retained.Upvalues[0].Value() != LNumber(123) {
				t.Fatalf("unexpected closed upvalue state: closed=%v val=%v", retained.Upvalues[0].IsClosed(), retained.Upvalues[0].Value())
			}
		}()

		for i := 0; i < 20 && arrFreed.Load() == 0; i++ {
			runtime.GC()
			runtime.Gosched()
			time.Sleep(5 * time.Millisecond)
		}
		runtime.KeepAlive(retained)
		if arrFreed.Load() == 0 {
			t.Fatalf("closed upvalue retained dead coroutine registry backing array across Go GC")
		}
	}
}
