package lua

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestSubprocessIOHelper is a subprocess helper for testing io.popen exit codes,
// stdin EOF handling, dynamic os.Stdout, and os.exit from child coroutines.
func TestSubprocessIOHelper(t *testing.T) {
	mode := os.Getenv("GLUAVM_IO_HELPER")
	if mode == "" {
		return
	}
	switch mode {
	case "exit0":
		os.Exit(0)
	case "exit7":
		os.Exit(7)
	case "cat_eof":
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			os.Exit(2)
		}
		outPath := os.Getenv("GLUAVM_IO_OUT")
		if outPath != "" {
			if err := os.WriteFile(outPath, data, 0600); err != nil {
				os.Exit(3)
			}
		}
		os.Exit(0)
	case "spam_lines":
		for i := 0; i < 10000; i++ {
			if _, err := fmt.Fprintf(os.Stdout, "line-%d\n", i); err != nil {
				os.Exit(0)
			}
		}
		os.Exit(0)
	case "coro_exit7":
		L := NewState()
		if err := L.DoString(`
			tmp = assert(io.tmpfile())
			assert(tmp:write("temp_payload"))
		`); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(99)
		}
		if outPath := os.Getenv("GLUAVM_IO_OUT"); outPath != "" && len(L.G.tempFiles) > 0 {
			_ = os.WriteFile(outPath, []byte(L.G.tempFiles[0].tempPath), 0600)
		}
		if err := L.DoString(`
			local co = coroutine.create(function()
				os.exit(7)
			end)
			coroutine.resume(co)
		`); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(99)
		}
		os.Exit(98)
	case "dyn_stdout":
		r, w, err := os.Pipe()
		if err != nil {
			os.Exit(2)
		}
		orig := os.Stdout
		os.Stdout = w
		L := NewState()
		err = L.DoString(`io.write("hello_dyn_stdout")`)
		L.Close()
		w.Close()
		os.Stdout = orig
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		got, _ := io.ReadAll(r)
		r.Close()
		if string(got) != "hello_dyn_stdout" {
			fmt.Fprintf(os.Stderr, "got %q", string(got))
			os.Exit(4)
		}
		os.Exit(0)
	}
	os.Exit(97)
}

func TestCoroCrossGlobalAndClose(t *testing.T) {
	// 1. Cross-Global resume must fail cleanly in Go Resume, Lua coroutine.resume, and coroutine.wrap.
	{
		a := NewState()
		b := NewState()
		defer a.Close()
		defer b.Close()

		th, _ := b.NewThread()
		fn, err := b.LoadString("return 42")
		if err != nil {
			t.Fatal(err)
		}

		// Go Resume across different Global states.
		a.Push(LNumber(99))
		st, rerr, _ := a.Resume(th, fn)
		if st != ResumeError || rerr == nil || !strings.Contains(rerr.Error(), "different state") {
			t.Fatalf("expected cross-Global ResumeError, got st=%v err=%v", st, rerr)
		}
		if a.G.CurrentThread != a || b.G.CurrentThread != b || th.Parent != nil || th.Dead || a.GetTop() != 1 {
			t.Fatalf("state corrupted after rejected cross-Global Go Resume")
		}
		a.Pop(1)

		// Go Resume(nil, nil).
		if stNil, errNil, _ := a.Resume(nil, nil); stNil != ResumeError || errNil == nil {
			t.Fatalf("expected ResumeError for nil thread, got st=%v err=%v", stNil, errNil)
		}

		// Lua coroutine.resume across different Global states.
		a.SetGlobal("foreign_th", th)
		if err := a.DoString(`
			local ok, msg = coroutine.resume(foreign_th)
			assert(ok == false and string.find(msg, "different state"), "got: " .. tostring(ok) .. "," .. tostring(msg))
		`); err != nil {
			t.Fatal(err)
		}
		if a.G.CurrentThread != a || b.G.CurrentThread != b || th.Parent != nil || th.Dead {
			t.Fatalf("state corrupted after rejected cross-Global Lua resume")
		}

		// coroutine.wrap whose upvalue is mutated to a foreign thread must raise an error safely.
		if err := a.DoString(`w = coroutine.wrap(function() return 1 end)`); err != nil {
			t.Fatal(err)
		}
		w := a.GetGlobal("w").(*LFunction)
		w.Upvalues[0].SetValue(th)
		if err := a.DoString(`
			local ok, msg = pcall(w)
			assert(ok == false and string.find(msg, "different state"), "got: " .. tostring(ok) .. "," .. tostring(msg))
		`); err != nil {
			t.Fatal(err)
		}

		// Target thread remains fully runnable in its own state b.
		st2, err2, vals2 := b.Resume(th, fn)
		if st2 != ResumeOK || err2 != nil || len(vals2) != 1 || vals2[0] != LNumber(42) {
			t.Fatalf("foreign thread damaged for home state: st=%v err=%v vals=%v", st2, err2, vals2)
		}
	}

	// 2. Mutated coroutine.wrap upvalue (non-thread, nil upvalue element, empty upvalue slice).
	{
		L := NewState()
		defer L.Close()
		if err := L.DoString(`w1 = coroutine.wrap(function() return 1 end)`); err != nil {
			t.Fatal(err)
		}
		w1 := L.GetGlobal("w1").(*LFunction)
		w1.Upvalues[0].SetValue(LString("malformed"))
		if err := L.DoString(`
			local ok, msg = pcall(w1)
			assert(ok == false and string.find(msg, "thread expected, got nil"), "w1 got: " .. tostring(msg))
		`); err != nil {
			t.Fatal(err)
		}

		w1.Upvalues[0] = nil
		if err := L.DoString(`
			local ok, msg = pcall(w1)
			assert(ok == false and string.find(msg, "thread expected, got nil"), "nil uv got: " .. tostring(msg))
		`); err != nil {
			t.Fatal(err)
		}

		w1.Upvalues = nil
		if err := L.DoString(`
			local ok, msg = pcall(w1)
			assert(ok == false and string.find(msg, "thread expected, got nil"), "empty uv got: " .. tostring(msg))
		`); err != nil {
			t.Fatal(err)
		}
	}

	// 3. Standalone subthread running PCall directly must still see MainThread as "normal".
	{
		M := NewState()
		defer M.Close()
		M.SetGlobal("main_th", M)
		A, _ := M.NewThread()
		fn, err := A.LoadString(`
			local b = coroutine.create(function() return 7 end)
			coroutine.resume(b)
			return coroutine.status(main_th), coroutine.resume(main_th)
		`)
		if err != nil {
			t.Fatal(err)
		}
		A.Push(fn)
		if err := A.PCall(0, 3, nil); err != nil {
			t.Fatal(err)
		}
		if A.Get(-3) != LString("normal") || A.Get(-2) != LFalse || !strings.Contains(A.Get(-1).String(), "normal") {
			t.Fatalf("expected (normal, false, *normal*), got (%v, %v, %v)", A.Get(-3), A.Get(-2), A.Get(-1))
		}
	}

	// 4. Close() on suspended subthread: idempotent, Status == "dead", traceback safe, upvalues closed,
	//    and does NOT delete main thread's io.tmpfile().
	{
		L := NewState()
		defer L.Close()
		if err := L.DoString(`
			tmpf = assert(io.tmpfile())
			assert(tmpf:write("alive"))
			local getter
			co = coroutine.create(function()
				local x = 123
				getter = function() return x end
				coroutine.yield("paused")
				return x
			end)
			local ok, v = coroutine.resume(co)
			assert(ok == true and v == "paused")
			get_x = getter
		`); err != nil {
			t.Fatal(err)
		}
		co := L.GetGlobal("co").(*LState)
		staleDbg, okDbg := co.GetStack(0)
		if !okDbg {
			t.Fatalf("expected valid debug frame on suspended coroutine")
		}
		co.Close()
		co.Close() // must be idempotent

		// Stale Debug handle must not panic in GetLocal/SetLocal/GetInfo after Close().
		if name, val := co.GetLocal(staleDbg, 1); name != "" || val != LNil {
			t.Fatalf("expected empty GetLocal on closed thread, got (%q, %v)", name, val)
		}
		if name := co.SetLocal(staleDbg, 1, LNumber(1)); name != "" {
			t.Fatalf("expected empty SetLocal on closed thread, got %q", name)
		}
		if _, gerr := co.GetInfo("nSluf", staleDbg, LNil); gerr == nil {
			t.Fatalf("expected GetInfo error on closed thread")
		}

		if L.Status(co) != "dead" {
			t.Fatalf("expected closed thread status dead, got %q", L.Status(co))
		}
		if _, ok := co.GetStack(-1); ok {
			t.Fatalf("expected GetStack(-1) false on closed thread")
		}
		if st, rerr, _ := L.Resume(co, nil); st != ResumeError || rerr == nil {
			t.Fatalf("expected ResumeError on closed thread, got st=%v err=%v", st, rerr)
		}
		if err := L.DoString(`
			assert(coroutine.status(co) == "dead")
			local ok, msg = coroutine.resume(co)
			assert(ok == false and string.find(msg, "dead"))
			local tbok, tb = pcall(debug.traceback, co, 0)
			assert(tbok == true and type(tb) == "string", tostring(tb))
			assert(get_x() == 123)
			-- Main thread tmpfile must remain open and writable after child Close()
			assert(io.type(tmpf) == "file")
			assert(tmpf:write("_more"))
			assert(tmpf:seek("set", 0))
			assert(tmpf:read("*a") == "alive_more")
			tmpf:close()
		`); err != nil {
			t.Fatal(err)
		}
	}

	// 5. After main state Close(), resuming a child thread or calling io.tmpfile() on child must fail cleanly,
	//    and Close() releases active local references in co.reg.array for GC.
	{
		L := NewState()
		var finalized int32
		L.SetGlobal("mkud_close", L.NewFunction(func(L *LState) int {
			ud := L.NewUserData()
			obj := new([64]byte)
			runtime.SetFinalizer(obj, func(_ *[64]byte) {
				atomic.StoreInt32(&finalized, 1)
			})
			ud.Value = obj
			L.Push(ud)
			return 1
		}))
		co, _ := L.NewThread()
		fn, err := L.LoadString(`
			local held = mkud_close()
			coroutine.yield(1)
			return held
		`)
		if err != nil {
			t.Fatal(err)
		}
		st, rerr, _ := L.Resume(co, fn)
		if st != ResumeYield || rerr != nil {
			t.Fatalf("initial resume failed: st=%v err=%v", st, rerr)
		}
		co.Close()
		for i := 0; i < 15 && atomic.LoadInt32(&finalized) == 0; i++ {
			runtime.GC()
			time.Sleep(5 * time.Millisecond)
		}
		if atomic.LoadInt32(&finalized) == 0 {
			t.Fatalf("expected local userdata in suspended coroutine to be GC'd after co.Close()")
		}
		runtime.KeepAlive(co)

		// Main state Close() blocks further Resume and io.tmpfile() on surviving child thread.
		co2, _ := L.NewThread()
		fn2, err := L.LoadString(`coroutine.yield(1); return io.tmpfile()`)
		if err != nil {
			t.Fatal(err)
		}
		st2, rerr2, _ := L.Resume(co2, fn2)
		if st2 != ResumeYield || rerr2 != nil {
			t.Fatalf("co2 yield failed: st=%v err=%v", st2, rerr2)
		}
		L.Close()
		if st3, rerr3, _ := L.Resume(co2, nil); st3 != ResumeError || rerr3 == nil {
			t.Fatalf("expected ResumeError after main L.Close(), got st=%v err=%v", st3, rerr3)
		}
		// Direct DoString on child thread after main Close() must not create orphaned temp files.
		if err := co2.DoString(`
			local f, msg = io.tmpfile()
			assert(f == nil and string.find(msg, "closed"), tostring(f) .. "," .. tostring(msg))
		`); err != nil {
			t.Fatal(err)
		}
		if len(L.G.tempFiles) != 0 {
			t.Fatalf("expected 0 orphaned tempFiles after main Close(), got %d", len(L.G.tempFiles))
		}
		co2.Close()
	}

	// 6. Main Close() marks existing io.tmpfile() handles closed and clears buffers for surviving child states,
	//    and explicit tmp:close() unregisters and deletes the temp file.
	{
		L := NewState()
		if err := L.DoString(`
			tf_explicit = assert(io.tmpfile())
			assert(tf_explicit:write("x"))
		`); err != nil {
			t.Fatal(err)
		}
		if len(L.G.tempFiles) != 1 {
			t.Fatalf("expected 1 registered tempFile, got %d", len(L.G.tempFiles))
		}
		explicitPath := L.G.tempFiles[0].tempPath
		if err := L.DoString(`assert(tf_explicit:close())`); err != nil {
			t.Fatal(err)
		}
		if len(L.G.tempFiles) != 0 {
			t.Fatalf("expected 0 registered tempFiles after explicit close, got %d", len(L.G.tempFiles))
		}
		if _, err := os.Stat(explicitPath); !os.IsNotExist(err) {
			_ = os.Remove(explicitPath)
			t.Fatalf("expected explicit tmpfile close to remove %q, err=%v", explicitPath, err)
		}

		// Open two tempfiles (one with active lines iterator, one buffered), then close main state.
		if err := L.DoString(`
			tf_read = assert(io.tmpfile())
			assert(tf_read:write("A\nB\n"))
			assert(tf_read:seek("set", 0))
			tf_it = tf_read:lines()
			assert(tf_it() == "A")

			tf_buf = assert(io.tmpfile())
			assert(tf_buf:setvbuf("full"))
			assert(tf_buf:write("a"))
		`); err != nil {
			t.Fatal(err)
		}
		co, _ := L.NewThread()
		L.Close()
		if err := co.DoString(`
			assert(io.type(tf_read) == "closed file", "tf_read type=" .. tostring(io.type(tf_read)))
			assert(io.type(tf_buf) == "closed file", "tf_buf type=" .. tostring(io.type(tf_buf)))
			local okIt = pcall(tf_it)
			assert(okIt == false, "iterator on main-closed tmpfile must fail")
			local okW = pcall(tf_buf.write, tf_buf, "b")
			assert(okW == false, "write on main-closed tmpfile must fail")
		`); err != nil {
			co.Close()
			t.Fatal(err)
		}
		co.Close()
	}

	// 7. Stale Debug handle across callstack growth must NOT read/write caller locals
	//    and must NOT pin the old callFrame backing array or captured closures/userdata.
	{
		L := NewState()
		defer L.Close()
		var savedDbg *Debug
		L.SetGlobal("save_debug", L.NewFunction(func(c *LState) int {
			dbg, ok := c.GetStack(1)
			if !ok {
				t.Errorf("GetStack(1) failed")
				return 0
			}
			savedDbg = dbg
			return 0
		}))
		if err := L.DoString(`
			local function deep(n)
				if n == 0 then return 42 end
				local v = deep(n - 1)
				return v + 0
			end
			local function f()
				local x = 5
				save_debug()
				local v = deep(18)
				return x + v
			end
			dbg_co = coroutine.create(function()
				local a = f()
				local b = 123
				local c = 456
				coroutine.yield(b)
				return a, b, c
			end)
			local ok1, y1 = coroutine.resume(dbg_co)
			assert(ok1 == true and y1 == 123)
		`); err != nil {
			t.Fatal(err)
		}
		co := L.GetGlobal("dbg_co").(*LState)
		if name, val := co.GetLocal(savedDbg, 1); name != "" || val != LNil {
			t.Fatalf("stale Debug after callstack growth read (%q, %v), want empty/nil", name, val)
		}
		if name := co.SetLocal(savedDbg, 1, LNumber(99)); name != "" {
			t.Fatalf("stale Debug after callstack growth wrote %q", name)
		}
		if _, err := co.GetInfo("f", savedDbg, LNil); err == nil {
			t.Fatalf("stale Debug GetInfo('f') should fail after frame returned")
		}
		if err := L.DoString(`
			local ok2, a, b, c = coroutine.resume(dbg_co)
			assert(ok2 == true and a == 47 and b == 123 and c == 456,
				"got " .. tostring(a) .. "," .. tostring(b) .. "," .. tostring(c))
		`); err != nil {
			t.Fatal(err)
		}

		// Retaining savedDbg after callstack growth must NOT pin captured userdata in old backing array.
		var finalized int32
		L.SetGlobal("mkud_dbg", L.NewFunction(func(L *LState) int {
			ud := L.NewUserData()
			obj := new([64]byte)
			runtime.SetFinalizer(obj, func(_ *[64]byte) {
				atomic.StoreInt32(&finalized, 1)
			})
			ud.Value = obj
			L.Push(ud)
			return 1
		}))
		savedDbg = nil
		if err := L.DoString(`
			local function deep(n)
				if n == 0 then return 1 end
				return deep(n - 1) + 0
			end
			local co = coroutine.create(function()
				local u = mkud_dbg()
				local function inner()
					local _ = u
					save_debug()
					return deep(18)
				end
				return inner()
			end)
			local ok, r = coroutine.resume(co)
			assert(ok == true and r == 1)
		`); err != nil {
			t.Fatal(err)
		}
		if savedDbg == nil {
			t.Fatalf("expected savedDbg to be captured")
		}
		for i := 0; i < 15 && atomic.LoadInt32(&finalized) == 0; i++ {
			runtime.GC()
			time.Sleep(5 * time.Millisecond)
		}
		if atomic.LoadInt32(&finalized) == 0 {
			t.Fatalf("retained Debug handle pinned old callFrame backing array and prevented GC")
		}
		runtime.KeepAlive(savedDbg)
	}
}

func TestCoroCompactStackAndGrowth(t *testing.T) {
	// 1. Default NewThread uses compact initial backing arrays (64 slots, 8 frames).
	{
		L := NewState()
		defer L.Close()
		th, _ := L.NewThread()
		if cap(th.reg.array) != threadInitRegistrySize {
			t.Fatalf("expected compact thread registry cap %d, got %d", threadInitRegistrySize, cap(th.reg.array))
		}
		if len(th.stack.array) != FramesPerSegment {
			t.Fatalf("expected compact thread callstack len %d, got %d", FramesPerSegment, len(th.stack.array))
		}
		if th.ic != &emptyFieldIC {
			t.Fatalf("expected fresh thread to share emptyFieldIC")
		}
		// Warmed allocation check (no context).
		allocs := testing.AllocsPerRun(50, func() {
			_, _ = L.NewThread()
		})
		if allocs > 8 {
			t.Fatalf("expected <= 8 allocs per NewThread, got %v", allocs)
		}
	}

	// 2. Growth from 64 to exact limits (128, non-power-of-two 129, custom small RegistryGrowStep),
	//    exact full / growable / hard overflow, and retry after overflow.
	for _, tc := range []struct {
		name     string
		opts     Options
		wantMax  int
		growStep int
	}{
		{"fixed128", Options{RegistrySize: 128, SkipOpenLibs: true}, 128, 0},
		{"fixed129", Options{RegistrySize: 129, SkipOpenLibs: true}, 129, 0},
		{"customStep", Options{RegistrySize: 128, RegistryMaxSize: 200, RegistryGrowStep: 5, SkipOpenLibs: true}, 200, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			L := NewState(tc.opts)
			defer L.Close()
			th, _ := L.NewThread()
			if th.reg.maxSize != tc.wantMax {
				t.Fatalf("maxSize = %d, want %d", th.reg.maxSize, tc.wantMax)
			}
			if tc.growStep > 0 && th.reg.growBy != tc.growStep {
				t.Fatalf("growBy = %d, want %d", th.reg.growBy, tc.growStep)
			}
			// Push up to exact ceiling without panic.
			for i := 0; i < tc.wantMax; i++ {
				th.Push(LNumber(i))
			}
			if th.GetTop() != tc.wantMax || cap(th.reg.array) != tc.wantMax {
				t.Fatalf("top=%d cap=%d, want %d", th.GetTop(), cap(th.reg.array), tc.wantMax)
			}
			// Next push exceeds hard ceiling -> registry overflow.
			fn, err := L.LoadString(`local x = 1; return x`)
			if err != nil {
				t.Fatal(err)
			}
			th.SetTop(tc.wantMax - 1)
			th.Push(fn)
			if err := th.PCall(0, 0, nil); err == nil || !strings.Contains(err.Error(), "registry overflow") {
				t.Fatalf("expected registry overflow at ceiling, got %v", err)
			}
			// Retry after reducing stack top succeeds cleanly.
			th.SetTop(0)
			th.Push(fn)
			if err := th.PCall(0, 1, nil); err != nil {
				t.Fatalf("retry after overflow failed: %v", err)
			}
			if th.Get(-1) != LNumber(1) {
				t.Fatalf("retry got %v, want 1", th.Get(-1))
			}
		})
	}

	// 3. Call stack 8 -> 16+ growth across non-tail-recursive nested yield/resume,
	//    plus vararg/metamethod/closure near 64 slots, verifying real stack & registry expansion.
	{
		L := NewState()
		defer L.Close()
		if err := L.DoString(`
			local function deep(n, ...)
				if n == 0 then
					local a1,a2,a3,a4,a5,a6,a7,a8,a9,a10 = 1,2,3,4,5,6,7,8,9,10
					local b1,b2,b3,b4,b5,b6,b7,b8,b9,b10 = 1,2,3,4,5,6,7,8,9,10
					local c1,c2,c3,c4,c5,c6,c7,c8,c9,c10 = 1,2,3,4,5,6,7,8,9,10
					local narg = select("#", ...)
					local fn = function() return a10 + b10 + c10 + narg end
					local y = coroutine.yield(fn())
					return y + fn()
				end
				-- Non-tail call forces genuine call-frame & registry growth.
				local res = deep(n - 1, ...)
				return res + 0
			end
			local callable = setmetatable({}, {
				__call = function(_, ...) return deep(18, ...) end
			})
			deep_co = coroutine.create(function()
				return callable(10, 20, 30)
			end)
			local ok1, v1 = coroutine.resume(deep_co)
			assert(ok1 == true and v1 == 33, "got " .. tostring(ok1) .. "," .. tostring(v1))
		`); err != nil {
			t.Fatal(err)
		}
		deepCo := L.GetGlobal("deep_co").(*LState)
		if deepCo.stack.Sp() < 18 || len(deepCo.stack.array) <= FramesPerSegment {
			t.Fatalf("expected non-tail callstack growth: sp=%d len=%d", deepCo.stack.Sp(), len(deepCo.stack.array))
		}
		if cap(deepCo.reg.array) <= threadInitRegistrySize {
			t.Fatalf("expected registry growth past %d, cap=%d", threadInitRegistrySize, cap(deepCo.reg.array))
		}
		if err := L.DoString(`
			local ok2, v2 = coroutine.resume(deep_co, 100)
			assert(ok2 == true and v2 == 133, "got " .. tostring(ok2) .. "," .. tostring(v2))
			assert(coroutine.status(deep_co) == "dead")
		`); err != nil {
			t.Fatal(err)
		}
	}

	// 4. GC finalizer on value stored in post-growth registry backing array (must be cleared on return).
	{
		L := NewState()
		defer L.Close()
		var finalized int32
		L.SetGlobal("mkud", L.NewFunction(func(L *LState) int {
			ud := L.NewUserData()
			obj := new([64]byte)
			runtime.SetFinalizer(obj, func(_ *[64]byte) {
				atomic.StoreInt32(&finalized, 1)
			})
			ud.Value = obj
			L.Push(ud)
			return 1
		}))
		co, _ := L.NewThread()
		// Force growth beyond 64 slots first, then place userdata in a high slot and yield/return.
		fn, err := L.LoadString(`
			local function use(...)
				return select(select("#", ...), ...)
			end
			local function growAndHold()
				local t = {}
				for i = 1, 80 do t[i] = i end
				local x = mkud()
				t[80] = x
				local u = use(unpack(t, 1, 80))
				assert(u == x)
				return 1
			end
			growAndHold()
			coroutine.yield("after")
			return 2
		`)
		if err != nil {
			t.Fatal(err)
		}
		st, rerr, vals := L.Resume(co, fn)
		if st != ResumeYield || rerr != nil || len(vals) != 1 || vals[0] != LString("after") {
			t.Fatalf("unexpected yield: st=%v err=%v vals=%v", st, rerr, vals)
		}
		if cap(co.reg.array) <= threadInitRegistrySize {
			t.Fatalf("expected co registry to have grown past %d, cap=%d", threadInitRegistrySize, cap(co.reg.array))
		}
		for i := 0; i < 15 && atomic.LoadInt32(&finalized) == 0; i++ {
			runtime.GC()
			time.Sleep(5 * time.Millisecond)
		}
		if atomic.LoadInt32(&finalized) == 0 {
			for i, v := range co.reg.array {
				if !v.isNil() {
					t.Logf("co.reg[%d] (top=%d) = %v (%s)", i, co.reg.top, v.Type(), v.String())
				}
			}
			t.Fatalf("userdata in post-growth thread registry backing array was not collected")
		}
		runtime.KeepAlive(co)
	}

	// 5. Context cancellation on thread Close() and parent cancel propagation.
	{
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		L := NewState()
		defer L.Close()
		L.SetContext(ctx)

		th1, _ := L.NewThread()
		if th1.Context().Err() != nil {
			t.Fatalf("fresh child ctx already canceled")
		}
		th1.Close()
		if th1.Context().Err() == nil {
			t.Fatalf("expected child ctx canceled after th1.Close()")
		}

		th2, _ := L.NewThread()
		cancel()
		if th2.Context().Err() == nil {
			t.Fatalf("expected child ctx canceled after parent cancel()")
		}
	}

	// 6. wrapaux preserves parent temporary thread slot (RegistrySize overflow boundary & debug.GetLocal).
	{
		L := NewState(Options{RegistrySize: 128})
		defer L.Close()
		sideEffect := false
		L.SetGlobal("mark", L.NewFunction(func(L *LState) int {
			sideEffect = true
			return 0
		}))
		if err := L.DoString(`w = coroutine.wrap(function(x) mark(); return x end)`); err != nil {
			t.Fatal(err)
		}
		L.SetTop(126)
		L.Push(L.GetGlobal("w"))
		L.Push(LNumber(7))
		if err := L.PCall(1, 1, nil); err == nil || !strings.Contains(err.Error(), "registry overflow") {
			t.Fatalf("expected registry overflow on wrap slot insertion, got %v", err)
		}
		if sideEffect {
			t.Fatalf("child coroutine ran before wrap slot overflow check")
		}

		// Debug observation of parent temporary thread slot inside wrapped coroutine.
		L2 := NewState()
		defer L2.Close()
		var observedThread *LState
		L2.SetGlobal("inspect_parent", L2.NewFunction(func(c *LState) int {
			p := c.Parent
			if p == nil {
				return 0
			}
			dbg, ok := p.GetStack(0)
			if !ok {
				return 0
			}
			_, lv := p.GetLocal(dbg, 1)
			if th, ok := lv.(*LState); ok {
				observedThread = th
			}
			return 0
		}))
		if err := L2.DoString(`
			local w = coroutine.wrap(function(a, b)
				inspect_parent()
				return b, a
			end)
			local r1, r2 = w(10, 20)
			assert(r1 == 20 and r2 == 10)
		`); err != nil {
			t.Fatal(err)
		}
		if observedThread == nil {
			t.Fatalf("expected parent wrap frame slot 1 to hold child thread")
		}
	}

	// 7. callGFunction 2-return fast path (exact 2, >2 truncated, <2 nil-padded, MultRet, top-level coro).
	{
		L := NewState()
		defer L.Close()
		L.SetGlobal("ret1", L.NewFunction(func(L *LState) int {
			L.Push(LNumber(11))
			return 1
		}))
		L.SetGlobal("ret2", L.NewFunction(func(L *LState) int {
			L.Push(LNumber(21))
			L.Push(LNumber(22))
			return 2
		}))
		L.SetGlobal("ret3", L.NewFunction(func(L *LState) int {
			L.Push(LNumber(31))
			L.Push(LNumber(32))
			L.Push(LNumber(33))
			return 3
		}))
		if err := L.DoString(`
			local a, b = ret2()
			assert(a == 21 and b == 22)
			local c, d = ret3()
			assert(c == 31 and d == 32)
			local e, f = ret1()
			assert(e == 11 and f == nil)
			local function pack(...) return select("#", ...), ... end
			local n, x, y = pack(ret2())
			assert(n == 2 and x == 21 and y == 22)
			local co = coroutine.create(ret2)
			local ok, r1, r2 = coroutine.resume(co)
			assert(ok == true and r1 == 21 and r2 == 22)
		`); err != nil {
			t.Fatal(err)
		}
	}

	// 8. Go L.Resume with large argument count (4096) pre-allocates in a single resize.
	{
		L := NewState()
		defer L.Close()
		co, _ := L.NewThread()
		fn, err := L.LoadString(`
			local a, b, c = ...
			return a, b, c
		`)
		if err != nil {
			t.Fatal(err)
		}
		args := make([]LValue, 4096)
		for i := range args {
			args[i] = LNumber(i + 1)
		}
		st, rerr, vals := L.Resume(co, fn, args...)
		if st != ResumeOK || rerr != nil || len(vals) != 3 || vals[0] != LNumber(1) || vals[1] != LNumber(2) || vals[2] != LNumber(3) {
			t.Fatalf("large-arg Resume failed: st=%v err=%v vals=%v", st, rerr, vals)
		}
	}
}

func refLuaModulo(lhs, rhs LNumber) LNumber {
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

func TestModuloExactFastPathMatrix(t *testing.T) {
	negZero := math.Copysign(0, -1)
	vals := []LNumber{
		0, LNumber(negZero), 1, -1, 3, -3, 7, 139968,
		0.1, -0.1, 1.5, -1.5,
		1e20, -1e20, 1e308, 1e-308,
		LNumber(math.MaxInt32), LNumber(math.MaxInt32) + 1, LNumber(math.MinInt32),
		LNumber(math.Inf(1)), LNumber(math.Inf(-1)), LNumber(math.NaN()),
	}
	for _, a := range vals {
		for _, b := range vals {
			got := luaModulo(a, b)
			want := refLuaModulo(a, b)
			if math.IsNaN(float64(want)) {
				if !math.IsNaN(float64(got)) {
					t.Fatalf("luaModulo(%v, %v) = %v, want NaN", a, b, got)
				}
				continue
			}
			if math.Float64bits(float64(got)) != math.Float64bits(float64(want)) {
				t.Fatalf("luaModulo(%v, %v) = %v (bits=%x), want %v (bits=%x)",
					a, b, got, math.Float64bits(float64(got)), want, math.Float64bits(float64(want)))
			}
		}
	}

	// Verify compile-time constant folding, runtime OP_MOD, string coercion, math.mod, and math.fmod.
	L := NewState()
	defer L.Close()
	if err := L.DoString(`
		local function id(x) return x end
		assert(10 % 3 == 1 and id(10) % id(3) == 1)
		assert(-4 % 3 == 2 and id(-4) % id(3) == 2)
		assert(4 % -3 == -2 and id(4) % id(-3) == -2)
		assert("10" % "3" == 1)
		assert(math.mod(10, 3) == 1 and math.mod(-4, 3) == 2)
		assert(math.fmod(-4, 3) == -1)
		assert(1 % 0.1 == id(1) % id(0.1) and 1 % 0.1 > 0)
		assert(1e20 % 3 == 1 and id(1e20) % id(3) == 1)
		assert(5 % (1/0) == 5 and id(5) % id(1/0) == 5)
		local nz = -0.0
		assert(1 / (nz % 2) > 0 and 1 / (nz % -2) > 0)
		local max32 = 2147483647
		assert(max32 % 139968 == 94591)
		assert((max32 + 1) % 139968 == 94592)
	`); err != nil {
		t.Fatal(err)
	}
}

func TestBaseUnpackAndStrChar(t *testing.T) {
	// 1. Validate singleByteStr table directly.
	if len(singleByteStr) != 256 {
		t.Fatalf("len(singleByteStr) = %d, want 256", len(singleByteStr))
	}
	for i := 0; i < 256; i++ {
		if singleByteStr[i] != byte(i) {
			t.Fatalf("singleByteStr[%d] = %d, want %d", i, singleByteStr[i], i)
		}
	}

	// 2. unpack: negative/zero keys, holes, sparse positive hash keys, sizes 0/1/60/2074/4096,
	//    explicit 3rd arg, start > end, 386 MaxInt32 boundaries, error contracts.
	{
		L := NewState()
		defer L.Close()
		if err := L.DoString(`
			-- Negative and zero keys (intHashCount == 0!)
			local t0 = {[-1]="neg", [0]="zero", [1]="one"}
			assert(select("#", unpack(t0, -1, 1)) == 3)
			local a, b, c = unpack(t0, -1, 1)
			assert(a == "neg" and b == "zero" and c == "one")
			assert(unpack({[0]="zero"}, 0, 0) == "zero")

			-- Cross-zero with holes and sparse positive key
			local tmix = {[-1]="m", [0]="z", [1]="p", [3]="q"}
			assert(select("#", unpack(tmix, -1, 4)) == 6)
			local r1,r2,r3,r4,r5,r6 = unpack(tmix, -1, 4)
			assert(r1=="m" and r2=="z" and r3=="p" and r4==nil and r5=="q" and r6==nil)

			-- Pure array sizes: 0, 1, 60, 2074, 4096 (with holes)
			for _, n in ipairs({0, 1, 60, 2074, 4096}) do
				local arr = {}
				for i = 1, n do arr[i] = 65 + (i % 26) end
				assert(select("#", unpack(arr, 1, n)) == n)
				if n > 0 then
					local s = string.char(unpack(arr, 1, n))
					assert(#s == n)
					assert(string.byte(s, 1) == arr[1])
					assert(string.byte(s, n) == arr[n])
				end
			end

			-- start > end returns 0 values
			assert(select("#", unpack({1,2,3}, 5, 2)) == 0)

			-- MaxInt32 single key and huge span overflow
			local max32 = 2147483647
			local tmax = {[max32] = 42}
			assert(unpack(tmax, max32, max32) == 42)
			local okBig, errBig = pcall(unpack, {}, -2147483648, max32)
			assert(okBig == false and string.find(errBig, "registry overflow"))

			-- Error contracts (numeric string rejected by OptInt/CheckInt just like HEAD)
			local ok1 = pcall(unpack, "not_table")
			local ok2 = pcall(unpack, {1}, "1", 1)
			local ok3 = pcall(unpack, {1}, 1, "1")
			assert(not ok1 and not ok2 and not ok3)
		`); err != nil {
			t.Fatal(err)
		}
	}

	// 3. unpack pre-check keeps xpcall/PCall error handler runnable and cap(reg.array) stable.
	{
		L := NewState(Options{RegistrySize: 128})
		defer L.Close()
		if err := L.DoString(`
			local hits = 0
			local ok, err = xpcall(function() return unpack({}, 1, 10000) end,
				function(e) hits = hits + 1; return "caught" end)
			assert(ok == false and err == "caught" and hits == 1,
				"got " .. tostring(ok) .. "," .. tostring(err) .. "," .. tostring(hits))
		`); err != nil {
			t.Fatal(err)
		}
		if cap(L.reg.array) != 128 {
			t.Fatalf("expected cap(reg.array) == 128 after xpcall unpack overflow, got %d", cap(L.reg.array))
		}
		// Repeated Go PCall with handler also executes handler and preserves cap == 128.
		handler := L.NewFunction(func(L *LState) int {
			L.Push(LString("go_caught"))
			return 1
		})
		for iter := 0; iter < 3; iter++ {
			L.Push(L.GetGlobal("unpack"))
			L.Push(L.NewTable())
			L.Push(LNumber(1))
			L.Push(LNumber(10000))
			err := L.PCall(3, 0, handler)
			aerr, ok := err.(*ApiError)
			if !ok || aerr.Type != ApiErrorError || aerr.Object != LString("go_caught") {
				t.Fatalf("iter %d: expected ApiErrorError(go_caught), got %v", iter, err)
			}
			if L.GetTop() != 0 || cap(L.reg.array) != 128 {
				t.Fatalf("iter %d: top=%d cap=%d, want 0/128", iter, L.GetTop(), cap(L.reg.array))
			}
		}
	}

	// 4. string.char: all 0..255 (especially 255), 0-arg, truncation/wrap, errors & arg index, GC immutability.
	{
		L := NewState()
		defer L.Close()
		if err := L.DoString(`
			assert(string.char() == "")
			for i = 0, 255 do
				local s = string.char(i)
				assert(#s == 1 and string.byte(s) == i, "failed for byte " .. i)
			end
			assert(string.byte(string.char(256)) == 0)
			assert(string.byte(string.char(-1)) == 255)
			assert(string.byte(string.char(65.9)) == 65)

			-- Numeric strings rejected with exact arg index
			local ok1, e1 = pcall(string.char, "65")
			assert(not ok1 and string.find(e1, "#1"), tostring(e1))
			local ok2, e2 = pcall(string.char, 65, "66", 67)
			assert(not ok2 and string.find(e2, "#2"), tostring(e2))

			-- 2074-byte construction + immutability across GC
			local buf = {}
			for i = 1, 2074 do buf[i] = (i - 1) % 256 end
			local big = string.char(unpack(buf, 1, 2074))
			assert(#big == 2074)
			big_ref = big
		`); err != nil {
			t.Fatal(err)
		}
		runtime.GC()
		if err := L.DoString(`
			for i = 1, 2074 do
				assert(string.byte(big_ref, i) == (i - 1) % 256)
			end
		`); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCopyRangeBulkEquivalence(t *testing.T) {
	refCopyRange := func(rg *registry, regv, start, limit, n int) {
		newSize := regv + n
		if newSize > cap(rg.array) {
			rg.resize(newSize)
		}
		if limit == -1 || limit > rg.top {
			limit = rg.top
		}
		arr := rg.array
		for i := 0; i < n; i++ {
			srcIdx := start + i
			if srcIdx >= limit || srcIdx < 0 {
				setSlotNil(&arr[regv+i])
			} else {
				arr[regv+i] = arr[srcIdx]
			}
		}
		oldtop := rg.top
		rg.top = regv + n
		if rg.top < oldtop {
			for i := rg.top; i < oldtop; i++ {
				setSlotNil(&arr[i])
			}
		}
	}

	L1 := NewState(Options{SkipOpenLibs: true})
	L2 := NewState(Options{SkipOpenLibs: true})
	defer L1.Close()
	defer L2.Close()

	tops := []int{0, 1, 16, 20, 40}
	ns := []int{0, 1, 15, 16, 17, 25, 35}
	limits := []int{-1, 5, 18, 30, 50}
	for _, top := range tops {
		for _, regv := range []int{0, 2, 10, 20} {
			for _, start := range []int{-2, 0, 2, 10, 20} {
				for _, n := range ns {
					for _, limit := range limits {
						rg1 := newRegistry(L1, 128, 32, 256)
						rg2 := newRegistry(L2, 128, 32, 256)
						for i := 0; i < top; i++ {
							v := valNumber(LNumber(i + 1))
							rg1.PushV(v)
							rg2.PushV(v)
						}
						rg1.CopyRange(regv, start, limit, n)
						refCopyRange(rg2, regv, start, limit, n)
						if rg1.top != rg2.top || len(rg1.array) != len(rg2.array) {
							t.Fatalf("mismatch top/len for top=%d regv=%d start=%d limit=%d n=%d",
								top, regv, start, limit, n)
						}
						for i := range rg1.array {
							if rg1.array[i] != rg2.array[i] {
								t.Fatalf("slot %d mismatch for top=%d regv=%d start=%d limit=%d n=%d: got %+v want %+v",
									i, top, regv, start, limit, n, rg1.array[i], rg2.array[i])
							}
						}
					}
				}
			}
		}
	}
}

type reentrantWriteVal struct {
	fn    func()
	fired bool
}

func (r *reentrantWriteVal) String() string { return "" }
func (r *reentrantWriteVal) Type() LValueType {
	if !r.fired {
		r.fired = true
		r.fn()
	}
	return LTString
}

type shortOrErrWriter struct {
	buf       bytes.Buffer
	failAfter int
	shortOnce bool
	err       error
}

func (w *shortOrErrWriter) Write(p []byte) (int, error) {
	if w.shortOnce {
		w.shortOnce = false
		if len(p) > 0 {
			w.buf.Write(p[:len(p)-1])
			return len(p) - 1, nil
		}
	}
	if w.failAfter >= 0 && w.buf.Len()+len(p) > w.failAfter {
		return 0, w.err
	}
	return w.buf.Write(p)
}

type partialErrReader struct {
	step int
	err  error
}

func (r *partialErrReader) Read(p []byte) (int, error) {
	if r.step == 0 {
		r.step++
		return copy(p, "part"), r.err
	}
	return 0, io.EOF
}

type zeroErrReader struct {
	err error
}

func (r *zeroErrReader) Read(p []byte) (int, error) {
	return 0, r.err
}

type closeErrReader struct {
	err error
}

func (r *closeErrReader) Read(p []byte) (int, error) { return 0, io.EOF }
func (r *closeErrReader) Close() error               { return r.err }

func TestIOLibStateMachineAndReentrancy(t *testing.T) {
	// 1. w+ read -> write direction switch must restore logical file offset before writing.
	{
		L := NewState()
		defer L.Close()
		path := filepath.Join(t.TempDir(), "rw_switch.txt")
		L.SetGlobal("test_path", LString(path))
		if err := L.DoString(`
			local f = assert(io.open(test_path, "w+"))
			assert(f:write("abcd"))
			assert(f:seek("set", 0) == 0)
			assert(f:read(1) == "a")
			assert(f:write("Z"))
			assert(f:seek("set", 0) == 0)
			assert(f:read("*a") == "aZcd")
			assert(f:close())
		`); err != nil {
			t.Fatal(err)
		}
	}

	// 2. Buffered write -> read / seek / lines / setvbuf("line"|"full"|"no") / invalid sizes.
	{
		L := NewState()
		defer L.Close()
		path := filepath.Join(t.TempDir(), "buf_modes.txt")
		L.SetGlobal("test_path", LString(path))
		if err := L.DoString(`
			local f = assert(io.open(test_path, "w+"))
			assert(f:setvbuf("full", 8192))
			assert(f:write("line1\n", 123, "\n", 1.5, "\n"))
			-- seek flushes write buffer automatically
			assert(f:seek("set", 0) == 0)
			local got = {}
			for ln in f:lines() do got[#got + 1] = ln end
			assert(#got == 3 and got[1] == "line1" and got[2] == "123" and got[3] == "1.5")

			-- setvbuf("line") flushes on newline and explicit flush
			assert(f:setvbuf("line", 4096))
			assert(f:write("OK"))
			assert(f:flush())
			assert(f:write("!\n"))
			assert(f:seek("set", 0) == 0)
			local all = f:read("*a")
			assert(all == "line1\n123\n1.5\nOK!\n", "got: " .. string.format("%q", all))

			-- setvbuf("no") ignores 3rd arg
			assert(f:setvbuf("no", -999))
			assert(f:write("tail"))
			assert(f:seek("cur", -4))
			assert(f:read("*a") == "tail")

			-- Invalid buffer sizes (negative, fractional, string, non-finite, oversized) rejected cleanly
			assert(not pcall(f.setvbuf, f, "full", -1))
			assert(not pcall(f.setvbuf, f, "full", 0.5))
			assert(not pcall(f.setvbuf, f, "line", 12.9))
			assert(not pcall(f.setvbuf, f, "full", "256"))
			assert(not pcall(f.setvbuf, f, "full", 0/0))
			assert(not pcall(f.setvbuf, f, "full", 1/0))
			assert(not pcall(f.setvbuf, f, "full", 10 * 1024 * 1024))
			assert(f:setvbuf("full", 0)) -- 0 means default buffer size
			assert(f:close())
			-- Double close raises error
			assert(not pcall(f.close, f))
		`); err != nil {
			t.Fatal(err)
		}
	}

	// 3. Closed file iterator must NOT yield prefetched lines, and >4096-byte lines + CRLF boundary work.
	{
		L := NewState()
		defer L.Close()
		path := filepath.Join(t.TempDir(), "long_lines.txt")
		longLine := strings.Repeat("X", 9000)
		crlfSplit := strings.Repeat("Y", 4095) + "\r\nsecond"
		if err := os.WriteFile(path, []byte(longLine+"\n"+crlfSplit), 0600); err != nil {
			t.Fatal(err)
		}
		L.SetGlobal("test_path", LString(path))
		L.SetGlobal("expected_long", LString(longLine))
		L.SetGlobal("expected_y", LString(strings.Repeat("Y", 4095)))
		if err := L.DoString(`
			-- Closed iterator must fail instead of returning prefetched "B"
			local f = assert(io.tmpfile())
			assert(f:write("A\nB\n"))
			assert(f:seek("set", 0))
			local it = f:lines()
			assert(it() == "A")
			assert(f:close())
			local ok = pcall(it)
			assert(ok == false, "closed iterator should error")

			-- Long line > 4096 bytes and CRLF split across 4096 boundary via io.lines(path)
			local lines = {}
			for ln in io.lines(test_path) do lines[#lines + 1] = ln end
			assert(#lines == 3, "got " .. #lines)
			assert(lines[1] == expected_long)
			assert(lines[2] == expected_y)
			assert(lines[3] == "second")

			-- io.input(io.stdout) + io.lines() must raise controlled error, not nil-deref panic
			local prevIn = io.input()
			io.input(io.stdout)
			local okLines = pcall(io.lines)
			assert(okLines == false)
			io.input(prevIn)

			-- Swapping io.lines(path) upvalue to another file userdata must NOT hijack or close it
			owned_it = io.lines(test_path)
			other_f = assert(io.tmpfile())
			assert(other_f:write("other\n"))
			assert(other_f:seek("set", 0))
		`); err != nil {
			t.Fatal(err)
		}
		ownedIt := L.GetGlobal("owned_it").(*LFunction)
		otherF := L.GetGlobal("other_f").(*LUserData)
		origState := ownedIt.Upvalues[0].Value()
		ownedIt.Upvalues[0].SetValue(otherF)
		if err := L.DoString(`
			local ok, msg = pcall(owned_it)
			assert(ok == false and string.find(msg, "invalid line iterator"), tostring(msg))
			assert(io.type(other_f) == "file")
			assert(other_f:read("*l") == "other")
			other_f:close()
		`); err != nil {
			t.Fatal(err)
		}
		// Close original owned file via original iterator state.
		ownedIt.Upvalues[0].SetValue(origState)
		if st, ok := origState.(*LUserData).Value.(*lineIterState); ok && st.file != nil {
			_, _ = closeFileResources(st.file)
		}
	}

	// 3b. Partial-data + error reader must NOT swallow read error in f:lines() or f:read("*l"),
	//     and closeFileResources must propagate stdout.Close() error.
	{
		L := NewState()
		defer L.Close()
		mkErrFile := func(name string) *LUserData {
			ud := L.NewUserData()
			ud.Value = &lFile{
				kind:   lFileFile,
				name:   name,
				reader: bufio.NewReaderSize(&partialErrReader{err: errors.New("lost read error")}, 64),
			}
			L.SetMetatable(ud, L.GetTypeMetatable(lFileClass))
			return ud
		}
		L.SetGlobal("ef_iter", mkErrFile("file err_iter"))
		L.SetGlobal("ef_read", mkErrFile("file err_read"))
		udRead0 := L.NewUserData()
		udRead0.Value = &lFile{
			kind:    lFileFile,
			rawName: "err_read0",
			reader:  bufio.NewReaderSize(&zeroErrReader{err: errors.New("lost read0 error")}, 64),
		}
		L.SetMetatable(udRead0, L.GetTypeMetatable(lFileClass))
		L.SetGlobal("ef_read0", udRead0)
		if err := L.DoString(`
			local it = ef_iter:lines()
			local ok, msg = pcall(it)
			assert(ok == false and string.find(msg, "lost read error"), "lines got: " .. tostring(ok) .. "," .. tostring(msg))

			local v, rmsg, rcode = ef_read:read("*l")
			assert(v == nil and string.find(rmsg, "lost read error") and rcode == 1,
				"read(*l) got: " .. tostring(v) .. "," .. tostring(rmsg))

			local v0, rmsg0, rcode0 = ef_read0:read(0)
			assert(v0 == nil and string.find(rmsg0, "lost read0 error") and rcode0 == 1,
				"read(0) got: " .. tostring(v0) .. "," .. tostring(rmsg0))

			-- Empty and "*" read formats must raise controlled ArgError (not slice panic).
			local ffmt = assert(io.tmpfile())
			local okEmpty, errEmpty = pcall(ffmt.read, ffmt, "")
			assert(okEmpty == false and string.find(errEmpty, "invalid options"), tostring(errEmpty))
			local okStar, errStar = pcall(ffmt.read, ffmt, "*")
			assert(okStar == false and string.find(errStar, "invalid options"), tostring(errStar))
			ffmt:close()

			-- io.lines on nonexistent path must raise open error instead of returning 0 values.
			local okMissing, errMissing = pcall(io.lines, "/nonexistent_io_missing_file_xyz")
			assert(okMissing == false and type(errMissing) == "string", tostring(okMissing))
		`); err != nil {
			t.Fatal(err)
		}

		// stdout.Close() error must be captured in closeFileResources.
		pf := &lFile{
			kind:   lFileProcess,
			name:   "process mock",
			stdout: &closeErrReader{err: errors.New("stdout close boom")},
		}
		if _, cerr := closeFileResources(pf); cerr == nil || !strings.Contains(cerr.Error(), "stdout close boom") {
			t.Fatalf("expected stdout.Close() error propagated, got %v", cerr)
		}
	}

	// 4. Reentrant external LValue.Type() callbacks during io.write("A", x, "B").
	for _, scenario := range []string{"setvbuf_no", "close", "read_prefetch", "switch_io_output"} {
		t.Run("reentrant_"+scenario, func(t *testing.T) {
			L := NewState()
			defer L.Close()
			var cbErr error
			var cb func()
			switch scenario {
			case "setvbuf_no":
				cb = func() { cbErr = L.DoString(`assert(f:flush()); assert(f:setvbuf("no"))`) }
			case "close":
				cb = func() { cbErr = L.DoString(`assert(f:close())`) }
			case "read_prefetch":
				cb = func() { cbErr = L.DoString(`assert(f:flush()); assert(f:seek("set", 0)); assert(f:read(1) == "A")`) }
			case "switch_io_output":
				cb = func() { cbErr = L.DoString(`io.output(f2)`) }
			}
			L.SetGlobal("x", &reentrantWriteVal{fn: cb})
			err := L.DoString(`
				f = assert(io.tmpfile())
				f2 = assert(io.tmpfile())
				assert(f:setvbuf("full"))
				io.output(f)
				ok, r1 = pcall(io.write, "A", x, "B")
			`)
			if err != nil {
				t.Fatal(err)
			}
			if cbErr != nil {
				t.Fatalf("reentrant callback failed: %v", cbErr)
			}
			if scenario == "close" {
				if L.GetGlobal("ok") != LFalse {
					t.Fatalf("expected io.write to fail after callback closed f")
				}
				return
			}
			if err := L.DoString(`
				assert(ok == true and r1 == true)
				assert(f:flush())
				assert(f:seek("set", 0))
				got_f = f:read("*a")
				assert(f2:seek("set", 0))
				got_f2 = f2:read("*a")
			`); err != nil {
				t.Fatal(err)
			}
			if L.GetGlobal("got_f") != LString("AB") {
				t.Fatalf("scenario %s: got_f = %q, want %q", scenario, L.GetGlobal("got_f"), "AB")
			}
			if scenario == "switch_io_output" && L.GetGlobal("got_f2") != LString("") {
				t.Fatalf("scenario %s: got_f2 = %q, want empty", scenario, L.GetGlobal("got_f2"))
			}
		})
	}

	// 5. Injected flush/short-write failures and write error stopping before invalid later arg.
	{
		L := NewState()
		defer L.Close()
		sw := &shortOrErrWriter{failAfter: 2, err: errors.New("disk full")}
		ud := L.NewUserData()
		lf := &lFile{kind: lFileFile, name: "file mock", rawWriter: sw, writer: bufio.NewWriterSize(sw, 4)}
		ud.Value = lf
		L.SetMetatable(ud, L.GetTypeMetatable(lFileClass))
		L.SetGlobal("mf", ud)

		// Flush error on setvbuf keeps original writer and returns nil, msg.
		if err := L.DoString(`
			assert(mf:write("123"))
			local ok, msg = mf:setvbuf("no")
			assert(ok == nil and string.find(msg, "disk full"), tostring(ok) .. "," .. tostring(msg))
		`); err != nil {
			t.Fatal(err)
		}

		// Short write check returns ErrShortWrite and stops before arg 3 invalid type.
		sw2 := &shortOrErrWriter{failAfter: -1, shortOnce: true}
		ud2 := L.NewUserData()
		ud2.Value = &lFile{kind: lFileFile, name: "file short", rawWriter: sw2, writer: sw2}
		L.SetMetatable(ud2, L.GetTypeMetatable(lFileClass))
		L.SetGlobal("sf", ud2)
		if err := L.DoString(`
			local ok, msg, code = sf:write("ab", {})
			assert(ok == nil and string.find(msg, "short write") and code == 1,
				tostring(ok) .. "," .. tostring(msg) .. "," .. tostring(code))
		`); err != nil {
			t.Fatal(err)
		}
	}

	// 6. Mutated io.write upvalue safety + recovery via io.output.
	{
		L := NewState()
		defer L.Close()
		ioMod := L.GetGlobal("io").(*LTable)
		ioW := ioMod.RawGetString("write").(*LFunction)
		origUV := ioW.Upvalues[0].Value()
		ioW.Upvalues[0].SetValue(LString("corrupt"))
		if err := L.DoString(`
			local ok, msg = pcall(io.write, "hi")
			assert(ok == false and string.find(msg, "invalid"), tostring(msg))
		`); err != nil {
			t.Fatal(err)
		}
		// Corrupted io.output upvalue must NOT create an unwanted file on disk before erroring.
		ioOut := ioMod.RawGetString("output").(*LFunction)
		origOutUV := ioOut.Upvalues[0].Value()
		ioOut.Upvalues[0].SetValue(LString("corrupt"))
		unwantedPath := filepath.Join(t.TempDir(), "unwanted.tmp")
		L.SetGlobal("unwanted_path", LString(unwantedPath))
		if err := L.DoString(`
			local ok, msg = pcall(io.output, unwanted_path)
			assert(ok == false and string.find(msg, "invalid"), tostring(msg))
		`); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(unwantedPath); !os.IsNotExist(err) {
			t.Fatalf("io.output with invalid upvalue created unwanted file %q", unwantedPath)
		}
		ioOut.Upvalues[0].SetValue(origOutUV)
		ioW.Upvalues[0].SetValue(origUV)
		// Corrupt slot 1 in table, verify io.write fails safely and io.output(tmp) repairs it.
		origUV.(*LTable).RawSetInt(fileDefOutIndex, LString("not_file"))
		if err := L.DoString(`
			assert(not pcall(io.write, "hi"))
			local f = assert(io.tmpfile())
			io.output(f)
			assert(io.write("recovered"))
			assert(f:seek("set", 0))
			assert(f:read("*a") == "recovered")
		`); err != nil {
			t.Fatal(err)
		}
	}

	// 7. Nil standard stream safety.
	{
		L := NewState()
		defer L.Close()
		ud := newNilStdFile(L, "stdout")
		L.SetGlobal("nilf", ud)
		if err := L.DoString(`
			local ok, msg, code = nilf:write("x")
			assert(ok == nil and code == 1)
			local ok2, msg2 = nilf:seek("set", 0)
			assert(ok2 == nil and type(msg2) == "string")
		`); err != nil {
			t.Fatal(err)
		}
	}

	// 8. appendLNumber matches LNumber.String() across 30+ edge cases + 0-alloc buffered number write.
	{
		nums := []LNumber{
			0, LNumber(math.Copysign(0, -1)), 1, -1, 42, -42, 1000000, -1000000,
			1e6 + 0.5, 0.1, -0.1, 3.141592653589793, 1e15, -1e15, 1e20, -1e20,
			1e-10, -1e-10, 1e308, 1e-308, math.MaxFloat64, -math.MaxFloat64,
			LNumber(math.MaxInt32), LNumber(math.MinInt32),
			LNumber(int64(1) << 53), -LNumber(int64(1) << 53),
			LNumber(math.Inf(1)), LNumber(math.Inf(-1)), LNumber(math.NaN()),
		}
		for _, nm := range nums {
			got := string(appendLNumber(nil, nm))
			want := nm.String()
			if got != want {
				t.Fatalf("appendLNumber(%v) = %q, want %q", nm, got, want)
			}
		}
		bw := bufio.NewWriterSize(io.Discard, 4096)
		lf := &lFile{kind: lFileFile, name: "file alloc"}
		var ref [64]byte
		baseAllocs := testing.AllocsPerRun(100, func() {
			_ = appendLNumber(ref[:0], LNumber(123456.75))
		})
		allocs := testing.AllocsPerRun(100, func() {
			if err := lf.writeNumberChecked(bw, LNumber(123456.75)); err != nil {
				t.Fatal(err)
			}
		})
		if allocs > baseAllocs {
			t.Fatalf("expected <= %v allocs for buffered writeNumberChecked, got %v", baseAllocs, allocs)
		}
		intAllocs := testing.AllocsPerRun(100, func() {
			if err := lf.writeNumberChecked(bw, LNumber(123456)); err != nil {
				t.Fatal(err)
			}
		})
		if intAllocs != 0 {
			t.Fatalf("expected 0 allocs for buffered integer writeNumberChecked, got %v", intAllocs)
		}
		// Unbuffered *os.File integer write must add 0 allocs beyond os.File.Write via lFile.numBuf.
		devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
		if err == nil {
			defer devNull.Close()
			sample := []byte("123456")
			baseFileAllocs := testing.AllocsPerRun(100, func() {
				_, _ = devNull.Write(sample)
			})
			fileAllocs := testing.AllocsPerRun(100, func() {
				if err := lf.writeNumberChecked(devNull, LNumber(123456)); err != nil {
					t.Fatal(err)
				}
			})
			if fileAllocs > baseFileAllocs {
				t.Fatalf("expected <= %v allocs for unbuffered *os.File integer writeNumberChecked, got %v", baseFileAllocs, fileAllocs)
			}
		}
	}
}

func TestSubprocessPopenAndExit(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Skipf("cannot resolve test executable: %v", err)
	}

	runHelper := func(helperMode string, extraEnv ...string) (int, string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestSubprocessIOHelper$")
		cmd.Env = append(os.Environ(), "GLUAVM_IO_HELPER="+helperMode)
		cmd.Env = append(cmd.Env, extraEnv...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				return ee.ExitCode(), string(out), nil
			}
			return -1, string(out), err
		}
		return 0, string(out), nil
	}

	// 1. Dynamic os.Stdout captured by OpenIo inside child process.
	if code, out, err := runHelper("dyn_stdout"); err != nil || code != 0 {
		t.Fatalf("dyn_stdout failed: code=%d err=%v out=%s", code, err, out)
	}

	// 2. Child coroutine calling os.exit(7) exits with code 7 cleanly and deletes main thread's temp file.
	tmpNameFile := filepath.Join(t.TempDir(), "tmpfile_path.txt")
	if code, out, err := runHelper("coro_exit7", "GLUAVM_IO_OUT="+tmpNameFile); err != nil || code != 7 {
		t.Fatalf("coro_exit7 failed: code=%d err=%v out=%s", code, err, out)
	}
	if raw, err := os.ReadFile(tmpNameFile); err != nil {
		t.Fatalf("failed reading recorded temp file path: %v", err)
	} else {
		recPath := strings.TrimSpace(string(raw))
		if recPath == "" {
			t.Fatalf("expected recorded temp file path")
		}
		if _, statErr := os.Stat(recPath); !os.IsNotExist(statErr) {
			_ = os.Remove(recPath)
			t.Fatalf("expected temp file %q to be deleted by coro os.exit(7), statErr=%v", recPath, statErr)
		}
	}

	// 3. io.popen exit status 0, non-zero exit status 7, writable EOF + setvbuf, early close of readable pipe.
	//    Stage helper executable under a quote-free basename in workDir so Windows cmd.exe /c works
	//    even when the original test binary path or temp directory contains spaces.
	workDir := t.TempDir()
	winHelperExe := filepath.Join(workDir, "iohelper.exe")
	if runtime.GOOS == "windows" {
		if err := os.Link(exe, winHelperExe); err != nil {
			data, rerr := os.ReadFile(exe)
			if rerr != nil {
				t.Fatalf("read test executable: %v", rerr)
			}
			if werr := os.WriteFile(winHelperExe, data, 0700); werr != nil {
				t.Fatalf("stage helper executable: %v", werr)
			}
		}
	}
	makeHelperCmd := func(mode string, extraEnv ...string) string {
		if runtime.GOOS == "windows" {
			var prefix strings.Builder
			prefix.WriteString("cd /d " + workDir + "&&set GLUAVM_IO_HELPER=" + mode + "&&")
			for _, kv := range extraEnv {
				prefix.WriteString("set " + kv + "&&")
			}
			return prefix.String() + "iohelper.exe -test.run=^TestSubprocessIOHelper$"
		}
		var prefix strings.Builder
		prefix.WriteString("GLUAVM_IO_HELPER=" + mode + " ")
		for _, kv := range extraEnv {
			prefix.WriteString(kv + " ")
		}
		return prefix.String() + fmt.Sprintf(`"%s" -test.run=^TestSubprocessIOHelper$`, exe)
	}

	done := make(chan error, 1)
	procCh := make(chan *os.Process, 8)
	go func() {
		L := NewState()
		defer L.Close()
		outPath := filepath.Join(workDir, "popen_in.txt")
		outEnvVal := outPath
		if runtime.GOOS == "windows" {
			outEnvVal = "popen_in.txt"
		}
		L.SetGlobal("track_proc", L.NewFunction(func(L *LState) int {
			ud := L.CheckUserData(1)
			if lf, ok := ud.Value.(*lFile); ok && lf != nil && lf.pp != nil && lf.pp.Process != nil {
				procCh <- lf.pp.Process
			}
			return 0
		}))
		L.SetGlobal("cmd_exit0", LString(makeHelperCmd("exit0")))
		L.SetGlobal("cmd_exit7", LString(makeHelperCmd("exit7")))
		L.SetGlobal("cmd_cat", LString(makeHelperCmd("cat_eof", "GLUAVM_IO_OUT="+outEnvVal)))
		L.SetGlobal("cmd_spam", LString(makeHelperCmd("spam_lines")))
		if err := L.DoString(`
			local p0 = assert(io.popen(cmd_exit0, "r")); track_proc(p0)
			local out0 = p0:read("*a")
			local st0 = p0:close()
			assert(st0 == 0, "expected exit code 0, got " .. tostring(st0) .. " out=" .. tostring(out0))

			local p7 = assert(io.popen(cmd_exit7, "r")); track_proc(p7)
			p7:read("*a")
			local st7 = p7:close()
			assert(st7 == 7, "expected exit code 7, got " .. tostring(st7))

			-- Writable popen with setvbuf("full") must flush + close stdin EOF before Wait()
			local pw = assert(io.popen(cmd_cat, "w")); track_proc(pw)
			assert(pw:setvbuf("full", 4096))
			assert(pw:write("hello_popen_eof"))
			assert(pw:close() == 0)

			-- Early close of readable popen
			local ps = assert(io.popen(cmd_spam, "r")); track_proc(ps)
			local first = ps:read("*l")
			assert(first == "line-0", "got " .. tostring(first))
			ps:close()
		`); err != nil {
			done <- err
			return
		}
		got, err := os.ReadFile(outPath)
		if err != nil {
			done <- err
			return
		}
		if string(got) != "hello_popen_eof" {
			done <- fmt.Errorf("popen cat_eof got %q, want %q", string(got), "hello_popen_eof")
			return
		}
		done <- nil
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(15 * time.Second):
		for {
			select {
			case p := <-procCh:
				_ = p.Kill()
			default:
				t.Fatal("io.popen test timed out (possible stdin EOF or Wait deadlock)")
			}
		}
	}
}
