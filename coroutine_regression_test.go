package lua

import (
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCoroutineLifecycleAndErrors(t *testing.T) {
	{
		L := NewState()
		defer L.Close()
		// coroutine.create(goFunc) must return values to parent and mark thread dead.
		if err := L.DoString(`
		local co = coroutine.create(tostring)
		local ok, res = coroutine.resume(co, 123)
		assert(ok == true and res == "123", "got: " .. tostring(ok) .. ", " .. tostring(res))
		assert(coroutine.status(co) == "dead", "status: " .. coroutine.status(co))
		local ok2, err2 = coroutine.resume(co, 456)
		assert(ok2 == false and type(err2) == "string")
	`); err != nil {
			t.Fatal(err)
		}
	}

	// Direct NewThread + Resume on fresh LState (with __index) must not panic,
	// and subthread DoString must not hijack MainThread.
	{
		L := NewState()
		co, _ := L.NewThread()
		fn, err := L.LoadString(`
			local t = setmetatable({}, {
				__index = function() return 42 end
			})
			return t.x
		`)
		if err != nil {
			L.Close()
			t.Fatal(err)
		}
		st, err, vals := L.Resume(co, fn)
		if st != ResumeOK || err != nil || len(vals) != 1 || vals[0] != LNumber(42) {
			L.Close()
			t.Fatalf("unexpected Resume result: st=%v err=%v vals=%v", st, err, vals)
		}
		L.Close()
	}
	{
		L := NewState()
		co, _ := L.NewThread()
		if err := co.DoString(`local x = 1`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		if L.G.MainThread != L {
			L.Close()
			t.Fatalf("subthread hijacked MainThread")
		}
		if err := L.DoString(`assert(coroutine.running() == nil)`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// Coroutine tail-calling coroutine.yield must resume cleanly without nil deref panic.
	{
		L := NewState()
		if err := L.DoString(`
			local co = coroutine.create(function()
				return coroutine.yield("x")
			end)
			local ok1, v1 = coroutine.resume(co)
			assert(ok1 == true and v1 == "x")
			local ok2, v2 = coroutine.resume(co, 42)
			assert(ok2 == true and v2 == 42, "got: " .. tostring(ok2) .. "," .. tostring(v2))
			assert(coroutine.status(co) == "dead")

			local function inner()
				return coroutine.yield("y")
			end
			local co2 = coroutine.create(function()
				local a, b = inner()
				return a + 10, b + 20
			end)
			local ok3, v3 = coroutine.resume(co2)
			assert(ok3 == true and v3 == "y")
			local ok4, r1, r2 = coroutine.resume(co2, 5, 6)
			assert(ok4 == true and r1 == 15 and r2 == 26)
			assert(coroutine.status(co2) == "dead")
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// Coroutine tail-calling a Go function must clear local userdata on normal completion.
	{
		L := NewState()
		var finalized int32
		L.SetGlobal("tracked", L.NewFunction(func(L *LState) int {
			ud := L.NewUserData()
			obj := new(int)
			runtime.SetFinalizer(obj, func(_ *int) {
				atomic.StoreInt32(&finalized, 1)
			})
			ud.Value = obj
			L.Push(ud)
			return 1
		}))
		co, _ := L.NewThread()
		fn, err := L.LoadString(`
			local v = tracked()
			return math.abs(-3)
		`)
		if err != nil {
			L.Close()
			t.Fatal(err)
		}
		st, rerr, vals := L.Resume(co, fn)
		if st != ResumeOK || rerr != nil || len(vals) != 1 || vals[0] != LNumber(3) {
			L.Close()
			t.Fatalf("unexpected resume result: st=%v err=%v vals=%v", st, rerr, vals)
		}
		for i := 0; i < 10 && atomic.LoadInt32(&finalized) == 0; i++ {
			runtime.GC()
			time.Sleep(5 * time.Millisecond)
		}
		if atomic.LoadInt32(&finalized) == 0 {
			L.Close()
			t.Fatalf("expected userdata from finished tail-Go coroutine to be GC'd while co is still referenced")
		}
		runtime.KeepAlive(co)
		L.Close()
	}

	// Repeated L.Resume on a dead coroutine must not leak stack frames / overflow CallStackSize.
	{
		L := NewState(Options{CallStackSize: 8})
		co, _ := L.NewThread()
		fn, err := L.LoadString(`return 1`)
		if err != nil {
			L.Close()
			t.Fatal(err)
		}
		st, rerr, _ := L.Resume(co, fn)
		if st != ResumeOK || rerr != nil {
			L.Close()
			t.Fatalf("initial resume failed: st=%v err=%v", st, rerr)
		}
		for i := 0; i < 20; i++ {
			st, rerr, _ = L.Resume(co, fn)
			if st != ResumeError || rerr == nil {
				L.Close()
				t.Fatalf("expected ResumeError on dead coroutine iter %d, got st=%v err=%v", i, st, rerr)
			}
		}
		L.Close()
	}

	// coroutine.wrap throwing an error must restore CurrentThread and parent status.
	{
		L := NewState()
		if err := L.DoString(`
			local co = coroutine.create(function()
				local self = coroutine.running()
				local ok = pcall(coroutine.wrap(function()
					error("boom")
				end))
				assert(ok == false)
				assert(coroutine.running() == self, "running thread not restored")
				assert(coroutine.status(self) == "running", "status=" .. tostring(coroutine.status(self)))
			end)
			local ok, err = coroutine.resume(co)
			assert(ok == true, tostring(err))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// L.Resume(co, f) on coroutine created via Lua coroutine.create(f) runs f once and returns its value.
	{
		L := NewState()
		if err := L.DoString(`n = 0; function f() n = n + 1; return n end; co = coroutine.create(f)`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		co := L.GetGlobal("co").(*LState)
		f := L.GetGlobal("f").(*LFunction)
		st, err, vals := L.Resume(co, f)
		if st != ResumeOK || err != nil || len(vals) != 1 || vals[0] != LNumber(1) || L.GetGlobal("n") != LNumber(1) {
			L.Close()
			t.Fatalf("unexpected result: st=%v err=%v vals=%v n=%v", st, err, vals, L.GetGlobal("n"))
		}
		// Fresh thread resumed with nil fn must return ResumeError cleanly.
		co2, _ := L.NewThread()
		st2, err2, _ := L.Resume(co2, nil)
		if st2 != ResumeError || err2 == nil {
			L.Close()
			t.Fatalf("expected ResumeError for nil fn on fresh thread, got st=%v err=%v", st2, err2)
		}
		L.Close()
	}

	// Empty Go thread resumed from Lua coroutine.resume must not panic or corrupt CurrentThread/Parent.
	{
		L := NewState()
		co, _ := L.NewThread()
		L.SetGlobal("co", co)
		if err := L.DoString(`
			local ok, msg = coroutine.resume(co)
			assert(ok == false and type(msg) == "string")
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		if L.G.CurrentThread != L || co.Parent != nil {
			L.Close()
			t.Fatalf("thread state corrupted after empty-thread coroutine.resume")
		}
		fn, _ := L.LoadString(`return 123`)
		st, err, vals := L.Resume(co, fn)
		if st != ResumeOK || err != nil || len(vals) != 1 || vals[0] != LNumber(123) {
			L.Close()
			t.Fatalf("expected co to remain usable via Go L.Resume, got st=%v err=%v vals=%v", st, err, vals)
		}
		L.Close()
	}

	// coroutine.wrap error exit must preserve Lua stack frames for debug.traceback(co, 0).
	{
		L := NewState()
		if err := L.DoString(`
			local co
			local function failHere()
				error("boom")
			end
			local w = coroutine.wrap(function()
				co = coroutine.running()
				failHere()
			end)
			local ok, err = pcall(w)
			assert(ok == false and string.find(err, "boom"))
			assert(coroutine.status(co) == "dead")
			local tb = debug.traceback(co, 0)
			assert(string.find(tb, "failHere"), "expected failHere in traceback, got:\n" .. tostring(tb))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// Resuming a coroutine created by coroutine.wrap via coroutine.resume
	// or Go L.Resume must return standard resume results (leading true / ResumeOK) instead of
	// treating wrapped as a permanent thread property.
	{
		L := NewState()
		if err := L.DoString(`
			local w = coroutine.wrap(function()
				coroutine.yield(coroutine.running())
				return false, "done"
			end)
			local co = w()
			local ok, r1, r2 = coroutine.resume(co)
			assert(ok == true and r1 == false and r2 == "done",
				"got " .. tostring(ok) .. "," .. tostring(r1) .. "," .. tostring(r2))
			-- Resuming dead thread via coroutine.resume returns false, msg; via w() raises error.
			local ok2, msg2 = coroutine.resume(co)
			assert(ok2 == false and string.find(msg2, "dead"))
			local wok, werr = pcall(w)
			assert(wok == false and string.find(werr, "dead"))

			-- Now test Go L.Resume on a wrapped coroutine that returns false, "done".
			w2 = coroutine.wrap(function()
				co2 = coroutine.running()
				coroutine.yield(1)
				return false, "done"
			end)
			assert(w2() == 1)
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		co2 := L.GetGlobal("co2").(*LState)
		st, err, vals := L.Resume(co2, nil)
		if st != ResumeOK || err != nil || len(vals) != 2 || vals[0] != LFalse || vals[1] != LString("done") {
			L.Close()
			t.Fatalf("expected ResumeOK [false done], got st=%v err=%v vals=%v", st, err, vals)
		}
		L.Close()
	}

	// coResumeAux checks isNormalThread before empty-stack dead check.
	{
		L := NewState()
		L.SetGlobal("main_th", L)
		L.SetGlobal("resume_b", L.NewFunction(func(P *LState) int {
			thB, _ := P.NewThread()
			fnB, err := P.LoadString(`
				local st = coroutine.status(main_th)
				local ok, msg = coroutine.resume(main_th)
				return st, ok, msg
			`)
			if err != nil {
				P.RaiseError(err.Error())
			}
			st, rerr, vals := P.Resume(thB, fnB)
			if st != ResumeOK || rerr != nil {
				P.RaiseError("inner resume failed: %v", rerr)
			}
			for _, v := range vals {
				P.Push(v)
			}
			return len(vals)
		}))
		thA, _ := L.NewThread()
		fnA, err := L.LoadString(`return resume_b()`)
		if err != nil {
			L.Close()
			t.Fatal(err)
		}
		st, rerr, vals := L.Resume(thA, fnA)
		if st != ResumeOK || rerr != nil || len(vals) != 3 {
			L.Close()
			t.Fatalf("unexpected result: st=%v err=%v vals=%v", st, rerr, vals)
		}
		if vals[0] != LString("normal") || vals[1] != LFalse || !strings.Contains(vals[2].String(), "normal") {
			L.Close()
			t.Fatalf("expected (normal, false, *normal*), got (%v, %v, %v)", vals[0], vals[1], vals[2])
		}
		L.Close()
	}
}

func TestCoroutineOverflowAndBoundaryGuards(t *testing.T) {
	// L.Resume initCallFrame overflow must return ResumeError and restore CurrentThread & Parent.
	{
		L := NewState(Options{RegistrySize: 128})
		co, _ := L.NewThread()
		fn, err := L.LoadString("for i=1,2 do end")
		if err != nil {
			L.Close()
			t.Fatal(err)
		}
		args := make([]LValue, 124)
		for i := range args {
			args[i] = LTrue
		}
		st, rerr, _ := L.Resume(co, fn, args...)
		if st != ResumeError || rerr == nil {
			L.Close()
			t.Fatalf("expected ResumeError on init overflow, got st=%v err=%v", st, rerr)
		}
		if L.G.CurrentThread != L {
			L.Close()
			t.Fatalf("expected CurrentThread restored to main state")
		}
		if co.Parent != nil {
			L.Close()
			t.Fatalf("expected co.Parent restored to nil")
		}
		L.Close()
	}

	// Parent thread registry overflow while receiving coroutine return values must return ResumeError,
	// restore parent GetTop(), and mark finished coroutine dead.
	{
		L := NewState(Options{RegistrySize: 128})
		co, _ := L.NewThread()
		fn, err := L.LoadString("return 42")
		if err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.SetTop(127)
		st, rerr, _ := L.Resume(co, fn)
		if st != ResumeError || rerr == nil || !strings.Contains(rerr.Error(), "registry overflow") {
			L.Close()
			t.Fatalf("expected ResumeError(registry overflow), got st=%v err=%v", st, rerr)
		}
		if gotTop := L.GetTop(); gotTop != 127 {
			L.Close()
			t.Fatalf("expected parent GetTop()==127, got %d", gotTop)
		}
		if !co.Dead || L.Status(co) != "dead" {
			L.Close()
			t.Fatalf("expected co to be dead, Dead=%v status=%s", co.Dead, L.Status(co))
		}
		if L.G.CurrentThread != L || co.Parent != nil {
			L.Close()
			t.Fatalf("thread state not restored")
		}
		L.Close()
	}

	// Coroutine exiting via Lua error must have non-negative GetTop() == 0 while keeping stack for traceback.
	{
		L := NewState()
		co, _ := L.NewThread()
		fn, err := L.LoadString(`
			local function f()
				error("boom")
			end
			f()
		`)
		if err != nil {
			L.Close()
			t.Fatal(err)
		}
		st, rerr, _ := L.Resume(co, fn)
		if st != ResumeError || rerr == nil {
			L.Close()
			t.Fatalf("expected ResumeError, got st=%v err=%v", st, rerr)
		}
		if !co.Dead {
			L.Close()
			t.Fatalf("expected co.Dead == true")
		}
		if gotTop := co.GetTop(); gotTop != 0 {
			L.Close()
			t.Fatalf("expected co.GetTop() == 0, got %d", gotTop)
		}
		if _, ok := co.GetStack(0); !ok {
			L.Close()
			t.Fatalf("expected co.GetStack(0) to remain inspectable for debug.traceback(co)")
		}
		L.Close()
	}

	// coroutine.yield overflowing parent stack must terminate co cleanly instead of leaving
	// stale yield function/args for a later Resume.
	{
		L := NewState(Options{RegistrySize: 128})
		co, _ := L.NewThread()
		fn, err := L.LoadString(`local a, b = coroutine.yield(7, 8); return a, b`)
		if err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.SetTop(127)
		st, rerr, _ := L.Resume(co, fn)
		if st != ResumeError || rerr == nil {
			L.Close()
			t.Fatalf("expected ResumeError on parent overflow during yield, got st=%v err=%v", st, rerr)
		}
		if !co.Dead || L.Status(co) != "dead" || L.GetTop() != 127 {
			L.Close()
			t.Fatalf("unexpected state after yield overflow: Dead=%v status=%s parentTop=%d", co.Dead, L.Status(co), L.GetTop())
		}
		L.SetTop(0)
		st2, rerr2, _ := L.Resume(co, fn, LNumber(41), LNumber(42))
		if st2 != ResumeError || rerr2 == nil {
			L.Close()
			t.Fatalf("expected ResumeError retrying dead coroutine, got st=%v err=%v", st2, rerr2)
		}
		L.Close()
	}

	// L.Resume recovering a parent registry overflow must not
	// prematurely close open upvalues in the parent coroutine.
	{
		L := NewState(Options{RegistrySize: 128})
		L.SetGlobal("attempt", L.NewFunction(func(P *LState) int {
			child, _ := P.NewThread()
			f, err := P.LoadString("return 1, 2, 3")
			if err != nil {
				t.Fatalf("load child: %v", err)
			}
			for i := 0; i < 120; i++ {
				P.Push(LNil)
			}
			_, _, _ = P.Resume(child, f)
			return 0
		}))
		for i := 0; i < 5; i++ {
			co, _ := L.NewThread()
			fn, err := L.LoadString("local x=11; local function get() return x end;" +
				strings.Repeat("local a=1;", i) +
				" attempt(); x=22; return get()")
			if err != nil {
				L.Close()
				t.Fatal(err)
			}
			st, rerr, vals := L.Resume(co, fn)
			if st != ResumeOK || rerr != nil || len(vals) != 1 || vals[0] != LNumber(22) {
				L.Close()
				t.Fatalf("iter %d: expected ResumeOK [22], got st=%v err=%v vals=%v", i, st, rerr, vals)
			}
		}
		L.Close()
	}

	// Resuming an ancestor/normal coroutine (2-level, 3-level, or Go Resume)
	// must fail cleanly instead of overflowing the Go stack.
	{
		L := NewState()
		if err := L.DoString(`
			local outer, inner
			local n = 0
			outer = coroutine.create(function()
				local ok, v = coroutine.resume(inner)
				return ok, v
			end)
			inner = coroutine.create(function()
				n = n + 1
				assert(coroutine.status(outer) == "normal")
				local ok, err = coroutine.resume(outer)
				assert(ok == false and string.find(err, "normal"), "expected normal error, got " .. tostring(ok) .. "," .. tostring(err))
				return 99
			end)
			local ok, iok, iv = coroutine.resume(outer)
			assert(ok == true and iok == true and iv == 99 and n == 1)
			assert(coroutine.status(outer) == "dead" and coroutine.status(inner) == "dead")

			-- 3-level ancestor check: co3 -> co2 -> co1
			local c1, c2, c3
			c1 = coroutine.create(function() return coroutine.resume(c2) end)
			c2 = coroutine.create(function() return coroutine.resume(c3) end)
			c3 = coroutine.create(function()
				assert(coroutine.status(c1) == "normal")
				assert(coroutine.status(c2) == "normal")
				local ok1, err1 = coroutine.resume(c1)
				assert(ok1 == false and string.find(err1, "normal"))
				return "ok3"
			end)
			local a, b, c, d = coroutine.resume(c1)
			assert(a == true and b == true and c == true and d == "ok3")
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		// Go API: self-resume and normal ancestor resume must return ResumeError.
		co1, _ := L.NewThread()
		if st, err, _ := co1.Resume(co1, nil); st != ResumeError || err == nil {
			L.Close()
			t.Fatalf("expected ResumeError on self-resume, got st=%v err=%v", st, err)
		}
		L.SetGlobal("resume_main", L.NewFunction(func(P *LState) int {
			st, err, _ := P.Resume(L, nil)
			P.Push(LBool(st == ResumeError && err != nil))
			return 1
		}))
		fn, err := L.LoadString(`return resume_main()`)
		if err != nil {
			L.Close()
			t.Fatal(err)
		}
		st, rerr, vals := L.Resume(co1, fn)
		if st != ResumeOK || rerr != nil || len(vals) != 1 || vals[0] != LTrue {
			L.Close()
			t.Fatalf("expected ResumeOK [true], got st=%v err=%v vals=%v", st, rerr, vals)
		}
		L.Close()
	}

	// Yielding across metamethod/C-call boundaries (__index, for-in iterator,
	// pcall, pcall(coroutine.yield)) must raise a Lua error cleanly per Lua 5.1 semantics instead of panicking.
	{
		L := NewState()
		if err := L.DoString(`
			-- (a) for-in custom iterator yielding
			local n1 = 0
			local co1 = coroutine.create(function()
				local function iter(t, k)
					if not k then coroutine.yield(10); return 1 end
				end
				for k in iter do n1 = n1 + 1 end
				n1 = n1 + 100
				return n1
			end)
			local ok1, err1 = coroutine.resume(co1)
			assert(ok1 == false and string.find(err1, "boundary"), "iter yield: " .. tostring(ok1) .. "," .. tostring(err1))
			assert(n1 == 0 and coroutine.status(co1) == "dead")

			-- (b) __index metamethod yielding
			local n2 = 0
			local co2 = coroutine.create(function()
				local t = setmetatable({}, {
					__index = function()
						coroutine.yield(10)
						return 42
					end
				})
				local a = t.a
				n2 = 100
				return a
			end)
			local ok2, err2 = coroutine.resume(co2)
			assert(ok2 == false and string.find(err2, "boundary"), "__index yield: " .. tostring(ok2) .. "," .. tostring(err2))
			assert(n2 == 0 and coroutine.status(co2) == "dead")

			-- (c) pcall catching boundary yield keeps coroutine healthy and still yieldable afterward
			local co3 = coroutine.create(function()
				local pok1, perr1 = pcall(function() coroutine.yield(5) end)
				assert(pok1 == false and string.find(perr1, "boundary"))
				local pok2, perr2 = pcall(coroutine.yield, 6)
				assert(pok2 == false and string.find(perr2, "boundary"))
				local v = coroutine.yield("after_pcall")
				return v + 1
			end)
			local ok3a, v3a = coroutine.resume(co3)
			assert(ok3a == true and v3a == "after_pcall")
			local ok3b, v3b = coroutine.resume(co3, 41)
			assert(ok3b == true and v3b == 42)

			-- (d) wrapped coroutine yielding across __index propagates error cleanly to pcall
			local w = coroutine.wrap(function()
				local t = setmetatable({}, { __index = function() coroutine.yield(1) end })
				return t.x
			end)
			local wok, werr = pcall(w)
			assert(wok == false and string.find(werr, "boundary"))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// L.XMoveTo(other, n) ignores n <= 0 and pre-checks target capacity before moving.
	{
		L := NewState(Options{RegistrySize: 128})
		other, _ := L.NewThread()
		L.Push(LNumber(10))
		L.XMoveTo(other, -2)
		L.XMoveTo(other, 0)
		if L.GetTop() != 1 || other.GetTop() != 0 {
			L.Close()
			t.Fatalf("XMoveTo(<=0) mutated stacks: L.top=%d other.top=%d", L.GetTop(), other.GetTop())
		}
		for i := 0; i < 127; i++ {
			other.Push(LNumber(i))
		}
		L.Push(LNumber(20))
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			L.XMoveTo(other, 2)
		}()
		if !panicked || L.GetTop() != 2 || other.GetTop() != 128 || other.Get(127) != LNumber(126) || !strings.Contains(other.Get(128).String(), "registry overflow") {
			L.Close()
			t.Fatalf("XMoveTo overflow partial state: panicked=%v L.top=%d other.top=%d top2=%v top1=%v",
				panicked, L.GetTop(), other.GetTop(), other.Get(127), other.Get(128))
		}
		L.Close()
	}
}
