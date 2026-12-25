package lua

import (
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
	"math"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

type customExternalValue struct {
	id int
}

func (c *customExternalValue) String() string   { return "custom" }
func (c *customExternalValue) Type() LValueType { return LTUserData }

func TestTValueSizeAndBasicTypes(t *testing.T) {
	wantSize := unsafe.Sizeof(unsafe.Pointer(nil)) + unsafe.Sizeof(uint64(0))
	if got := unsafe.Sizeof(Value{}); got != wantSize {
		t.Fatalf("expected sizeof(Value) == %d, got %d", wantSize, got)
	}

	// Nil / Bool / Number / String / Empty string
	if !valNil.isNil() || valNil.asBool() || valNil.Type() != LTNil {
		t.Fatalf("invalid valNil")
	}
	if valFalse.asBool() || !valFalse.isFalse() || valFalse.Type() != LTBool {
		t.Fatalf("invalid valFalse")
	}
	if !valTrue.asBool() || valTrue.isFalse() || valTrue.Type() != LTBool {
		t.Fatalf("invalid valTrue")
	}
	es := valString("")
	if !es.isString() || es.ptr == nil || es.str() != "" || es.Type() != LTString {
		t.Fatalf("invalid empty string value: %+v", es)
	}
	if valToLValue(es) != LString("") {
		t.Fatalf("empty string round-trip mismatch")
	}
	if !valRawEqual(es, valString("")) {
		t.Fatalf("empty strings should be raw equal")
	}

	// -0.0 and +0.0 equivalence
	pz := valNumber(0)
	nz := valNumber(LNumber(math.Copysign(0, -1)))
	if !valRawEqual(pz, nz) {
		t.Fatalf("-0.0 and +0.0 must be raw equal")
	}
	if hashValue(pz) != hashValue(nz) {
		t.Fatalf("-0.0 and +0.0 must have identical hash")
	}
	tb := newLTable(0, 4)
	tb.rawSetV(nz, valNumber(42))
	if got := tb.rawGetV(pz); !got.isNumber() || got.number() != 42 {
		t.Fatalf("expected table[+0.0] == 42 after setting table[-0.0], got %+v", got)
	}

	// Adversarial NaN payloads near/above tagNil must normalize safely and survive unary minus.
	for _, bits := range []uint64{
		0x7ff9_0000_0000_0000,
		0xfff9_0000_0000_0000,
		0xfff9_0000_0000_0001,
		0xfff9_0000_0000_0002,
		0xfffa_0000_0000_0005,
		0xffff_ffff_ffff_ffff,
	} {
		nan := LNumber(math.Float64frombits(bits))
		v := valFromLValue(nan)
		if !v.isNumber() || v.isNil() || !math.IsNaN(float64(v.number())) {
			t.Fatalf("NaN payload 0x%x failed normalization: %+v", bits, v)
		}
		neg := valNumber(-v.number())
		if !neg.isNumber() || neg.isNil() || !math.IsNaN(float64(neg.number())) {
			t.Fatalf("negated NaN payload 0x%x spoofed tag: %+v", bits, neg)
		}
	}

	// Nil LChannel and custom external LValue round-trip.
	var nilCh LChannel
	vc := valFromLValue(nilCh)
	if !vc.isChannel() || vc.Type() != LTChannel || vc.channel() != nil {
		t.Fatalf("nil LChannel round-trip failed: %+v", vc)
	}
	if !valRawEqual(vc, valFromLValue(nilCh)) {
		t.Fatalf("two nil LChannels should be equal")
	}
	ext1 := &customExternalValue{id: 1}
	ext2 := &customExternalValue{id: 2}
	ve1 := valFromLValue(ext1)
	if valToLValue(ve1) != ext1 {
		t.Fatalf("external LValue round-trip failed")
	}
	if !valRawEqual(ve1, valFromLValue(ext1)) || valRawEqual(ve1, valFromLValue(ext2)) {
		t.Fatalf("external LValue equality failed")
	}
}

func TestUnboxedGoAPIs(t *testing.T) {
	L := NewState()
	defer L.Close()

	L.PushNumber(3.5)
	L.PushString("hello")
	L.PushBool(true)
	L.PushBool(false)
	L.PushNil()
	L.PushNumber(LNumber(math.Float64frombits(0xfff9_0000_0000_0000)))

	if n, ok := L.GetNumber(1); !ok || n != 3.5 {
		t.Fatalf("GetNumber(1) = %v, %v", n, ok)
	}
	if _, ok := L.GetString(1); ok {
		t.Fatalf("GetString(1) should fail on number")
	}
	if s, ok := L.GetString(2); !ok || s != "hello" {
		t.Fatalf("GetString(2) = %q, %v", s, ok)
	}
	if b, ok := L.GetBool(3); !ok || !b {
		t.Fatalf("GetBool(3) = %v, %v", b, ok)
	}
	if b, ok := L.GetBool(4); !ok || b {
		t.Fatalf("GetBool(4) = %v, %v", b, ok)
	}
	if _, ok := L.GetBool(5); ok {
		t.Fatalf("GetBool(5) should fail on nil")
	}
	if L.GetType(1) != LTNumber || L.GetType(2) != LTString || L.GetType(3) != LTBool || L.GetType(5) != LTNil {
		t.Fatalf("GetType mismatch")
	}
	if n, ok := L.GetNumber(6); !ok || !math.IsNaN(float64(n)) || L.GetType(6) != LTNumber {
		t.Fatalf("PushNumber NaN normalization failed: %v %v %v", n, ok, L.GetType(6))
	}

	// Verify zero-alloc Go<->Lua callback using unboxed APIs.
	L.SetGlobal("add2", L.NewFunction(func(L *LState) int {
		a, ok1 := L.GetNumber(1)
		b, ok2 := L.GetNumber(2)
		if !ok1 || !ok2 {
			L.RaiseError("expected numbers")
		}
		L.PushNumber(a + b)
		return 1
	}))
	if err := L.DoString(`assert(add2(10.5, 20.25) == 30.75)`); err != nil {
		t.Fatal(err)
	}
}

func TestFieldICInvalidationAndSafety(t *testing.T) {
	L := NewState()
	defer L.Close()

	code := `
		-- 1. Warm up IC on read & write, then delete key, then re-insert, then rehash.
		local t = { a = 1, b = 2 }
		local function readA(x) return x.a end
		local function writeA(x, v) x.a = v end
		local function readB(x) return x.b end

		for i = 1, 20 do
			writeA(t, i)
			assert(readA(t) == i)
			assert(readB(t) == 2)
		end

		-- Delete t.a -> must invalidate IC
		t.a = nil
		assert(readA(t) == nil)

		-- Attach __index / __newindex metatable dynamically after IC warm-up
		local niCalls = 0
		local mt = {
			__index = function(_, k) return "from_mt_" .. k end,
			__newindex = function(tbl, k, v)
				niCalls = niCalls + 1
				rawset(tbl, k, v * 10)
			end
		}
		setmetatable(t, mt)
		assert(readA(t) == "from_mt_a")
		writeA(t, 7)
		assert(niCalls == 1)
		assert(readA(t) == 70)

		-- Updating existing key should NOT invoke __newindex
		writeA(t, 8)
		assert(niCalls == 1)
		assert(readA(t) == 8)

		-- Force rehash with many new string keys -> must invalidate IC slots cleanly
		for i = 1, 200 do
			t["k_" .. i] = i
		end
		assert(readA(t) == 8)
		assert(readB(t) == 2)
		writeA(t, 99)
		assert(readA(t) == 99)

		-- 2. Updating a metatable's __index via IC write must clear nomm negative cache
		local obj = {}
		local mt2 = { dummy = 1 }
		setmetatable(obj, mt2)
		local function setIdx(m, f) m.__index = f end
		-- First read populates nomm negative cache for __index
		assert(obj.foo == nil)
		mt2.__index = { foo = 10 }
		assert(obj.foo == 10)
		setIdx(mt2, { foo = 20 })
		assert(obj.foo == 20)
		setIdx(mt2, { foo = 30 })
		assert(obj.foo == 30)

		-- 3. Global read/write IC invalidation
		gval = 1
		local function getG() return gval end
		local function setG(v) gval = v end
		for i = 1, 20 do
			setG(i)
			assert(getG() == i)
		end
		gval = nil
		assert(getG() == nil)
		gval = 123
		assert(getG() == 123)

		-- 4. Many distinct functions accessing many keys on the same table to exercise IC hash collisions
		local big = {}
		local fns = {}
		for i = 1, 400 do
			big["f" .. i] = i
			fns[i] = assert(loadstring("return function(x) return x.f" .. i .. " end"))()
		end
		for round = 1, 3 do
			for i = 1, 400 do
				assert(fns[i](big) == i)
			end
		end
	`
	if err := L.DoString(code); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
}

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

func TestParallelAssignmentSemantics(t *testing.T) {
	L := NewState()
	defer L.Close()

	code := `
		-- 1. Local variable swap & rotation
		local a, b, c = 1, 2, 3
		a, b = b, a
		assert(a == 2 and b == 1)
		a, b, c = b, c, a
		assert(a == 1 and b == 3 and c == 2)

		-- 2. Cross-referenced expressions
		a, b = b + 10, a + 20
		assert(a == 13 and b == 21)

		-- 3. Table field & local swap (both directions, including fannkuch rotation)
		local p = {1, 2, 3, 4}
		local t = p[1]
		for j = 4, 1, -1 do
			p[j], t = t, p[j]
		end
		assert(p[1] == 2 and p[2] == 3 and p[3] == 4 and p[4] == 1 and t == 1)

		local x = 99
		x, p[2] = p[2], x
		assert(x == 3 and p[2] == 99)

		-- 4. Table element swap
		p[1], p[4] = p[4], p[1]
		assert(p[1] == 1 and p[4] == 2)

		-- 5. Table object reassigned on LHS (must mutate old table)
		local oldT = { v = 0 }
		local newT = { v = 0 }
		local cur = oldT
		cur.v, cur = 42, newT
		assert(oldT.v == 42 and newT.v == 0 and cur == newT)

		-- 6. Table key variable reassigned on LHS (must use old key)
		local tbl = {}
		local k = 1
		tbl[k], k = "one", 2
		assert(tbl[1] == "one" and tbl[2] == nil and k == 2)

		-- 7. Mixed table constant value + local + global + upvalue
		local uv = 5
		local function testMixed()
			local m = { a = 1 }
			local u = 7
			g1 = 0
			g1, m.a, u, uv = 10, 20, m.a + uv, u + 1
			assert(g1 == 10 and m.a == 20 and u == 6 and uv == 8)
		end
		testMixed()

		-- 8. Trailing multi-return and vararg in parallel assignment
		local function pair(x, y) return x * 2, y * 3 end
		local r1, r2 = { k = 0 }, 0
		r1.k, r2 = pair(5, 7)
		assert(r1.k == 10 and r2 == 21)

		local function testVararg(...)
			local o = { a = 0 }
			local z = 0
			o.a, z = ...
			assert(o.a == 11 and z == 22)
		end
		testVararg(11, 22, 33)

		-- 9. Single LHS with extra RHS side effects reading LHS before assignment
		local s = 1
		local observed = 0
		local function peek(v) observed = v end
		s = 9, peek(s)
		assert(s == 9 and observed == 1)

		-- 10. More LHS than RHS fills nil
		local n1, n2 = 10, 20
		n1, n2 = 30
		assert(n1 == 30 and n2 == nil)

		-- 11. Logical expressions in parallel assignment
		local l1, l2 = 1, 2
		l1, l2 = (l2 == 2 and l1 + 100 or 0), (l1 == 1 and l2 + 200 or 0)
		assert(l1 == 101 and l2 == 202)

		-- 12. Duplicate LHS local (right-to-left semantics matching Lua 5.1)
		local d = 0
		d, d = 1, 2
		assert(d == 1)
	`
	if err := L.DoString(code); err != nil {
		t.Fatal(err)
	}
}

func TestCallStaleRegisterNoLeak(t *testing.T) {
	L := NewState()
	defer L.Close()

	// 1. Pure Lua: outer (high NumUsedRegisters) -> mid (low NumUsedRegisters) -> inner (omitted params)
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

	// 2. Go callback lowering reg.top then calling L.SetTop(6) must see nil, not caller's dead locals.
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

	// 3. Custom Go TFORLOOP iterator calling L.SetTop(6) must also see nil.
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

func TestLargeTableLiteralSetList(t *testing.T) {
	L := NewState()
	defer L.Close()

	// > 511 * 50 = 25,550 array items triggers OP_SETLIST with C == 0 and extra batch word.
	code := `
		local chunk = string.rep('1,', 500)
		local s = 'local x = 7; local t = {' .. string.rep(chunk, 51) .. string.rep('1,', 100) .. 'x, 9}; return t[25550], t[25551], t[25600], t[25601], t[25602], #t'
		local fn = assert(loadstring(s))
		local a, b, c, d, e, n = fn()
		assert(a == 1, "t[25550]=" .. tostring(a))
		assert(b == 1, "t[25551]=" .. tostring(b))
		assert(c == 1, "t[25600]=" .. tostring(c))
		assert(d == 7, "t[25601]=" .. tostring(d))
		assert(e == 9, "t[25602]=" .. tostring(e))
		assert(n == 25602, "#t=" .. tostring(n))
	`
	if err := L.DoString(code); err != nil {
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

func TestTableInsertRemoveSparseAnyNodes(t *testing.T) {
	L := NewState()
	defer L.Close()

	code := `
		local t = {}
		t[33] = "ghost"
		for i = 1, 32 do t[i] = i end
		assert(#t == 33)

		-- Append must place at #t + 1 = 34 without duplicating key 33.
		table.insert(t, "real")
		assert(#t == 34)
		assert(t[33] == "ghost" and t[34] == "real")
		local seen = {}
		for k, v in pairs(t) do
			assert(not seen[k], "duplicate key in pairs: " .. tostring(k))
			seen[k] = v
		end
		assert(seen[33] == "ghost" and seen[34] == "real")

		-- Insert at position 1 with sparse key at boundary 33.
		local t2 = {}
		t2[33] = "tail"
		for i = 1, 32 do t2[i] = i end
		table.insert(t2, 1, "head")
		assert(#t2 == 34)
		assert(t2[1] == "head" and t2[2] == 1 and t2[33] == 32 and t2[34] == "tail")
		local seen2 = {}
		for k, v in pairs(t2) do
			assert(not seen2[k], "duplicate key in t2 pairs: " .. tostring(k))
			seen2[k] = v
		end

		-- Remove from sparse boundary table.
		local t3 = {}
		t3[33] = "last"
		for i = 1, 32 do t3[i] = i end
		assert(table.remove(t3) == "last")
		assert(#t3 == 32 and t3[33] == nil)
		assert(table.remove(t3, 1) == 1)
		assert(#t3 == 31 and t3[1] == 2 and t3[31] == 32)
	`
	if err := L.DoString(code); err != nil {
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

type customStringExternalValue struct {
	s string
}

func (c customStringExternalValue) String() string   { return c.s }
func (c customStringExternalValue) Type() LValueType { return LTString }

func TestPass2BugFixes(t *testing.T) {
	// 1. P0: initVarArgFrame lowering reg.top when nargs < np must not leak grandparent locals.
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

	// 2. P0: equalsV with custom external LValue (userdata-typed & string-typed).
	ext1 := &customExternalValue{id: 1}
	ext2 := &customExternalValue{id: 2}
	if !L.RawEqual(ext1, ext1) || !L.Equal(ext1, ext1) {
		t.Fatalf("expected external LValue to equal itself")
	}
	if L.RawEqual(ext1, ext2) || L.Equal(ext1, ext2) {
		t.Fatalf("expected distinct external LValues to be unequal")
	}
	sext1 := customStringExternalValue{s: "alpha"}
	sext2 := customStringExternalValue{s: "beta"}
	if !L.RawEqual(sext1, sext1) || !L.Equal(sext1, sext1) {
		t.Fatalf("expected string-typed external LValue to equal itself")
	}
	if L.RawEqual(sext1, sext2) || L.Equal(sext1, sext2) {
		t.Fatalf("expected distinct string-typed external LValues to be unequal")
	}

	// 3. P1: coroutine.create(goFunc) must return values to parent and mark thread dead.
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

	// 4. P1: ctx cancellation must interrupt vararg & __call infinite tail recursion.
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
}

func TestPass3BugFixes(t *testing.T) {
	L := NewState()
	defer L.Close()

	// 1. P1: table.sort with trailing nil, optional nil comparator, and sparse anyNodes entries.
	if err := L.DoString(`
		-- Trailing nil must not crash table.sort; only 1..#t is sorted.
		local t1 = {3, 1, 2}
		t1[3] = nil
		table.sort(t1)
		assert(#t1 == 2 and t1[1] == 1 and t1[2] == 3 and t1[3] == nil)

		-- Explicit nil comparator is allowed in Lua 5.1 (uses default '<').
		local t2 = {5, 2, 4, 1}
		t2[4] = nil
		table.sort(t2, nil)
		assert(#t2 == 3 and t2[1] == 2 and t2[2] == 4 and t2[3] == 5 and t2[4] == nil)

		-- Custom comparator on table with trailing nil.
		table.sort(t2, function(a, b) return a > b end)
		assert(t2[1] == 5 and t2[2] == 4 and t2[3] == 2 and t2[4] == nil)

		-- Invalid 2nd argument still raises error even when #t <= 1.
		local ok = pcall(table.sort, {}, 123)
		assert(not ok, "expected type error for non-function comparator")

		-- Sparse table where #t spans into anyNodes (index 33 > default array growth limit 32).
		local ts = {}
		ts[33] = 1
		for i = 1, 32 do
			ts[i] = 40 - i
		end
		assert(#ts == 33)
		table.sort(ts)
		assert(#ts == 33 and ts[1] == 1 and ts[2] == 8 and ts[33] == 39,
			"sparse sort failed: ts[1]=" .. tostring(ts[1]) .. " ts[33]=" .. tostring(ts[33]))
		for i = 2, 33 do
			assert(ts[i - 1] <= ts[i], "not sorted at " .. i)
		end

		-- Sparse table with custom descending comparator (staying sparse across multiple buckets).
		local ts2 = {}
		ts2[100] = 0
		for i = 1, 99 do
			ts2[i] = i
		end
		assert(#ts2 == 100)
		table.sort(ts2, function(a, b) return a > b end)
		assert(ts2[1] == 99 and ts2[99] == 1 and ts2[100] == 0)
	`); err != nil {
		t.Fatal(err)
	}

	// 2. P1: compileTableExpr with exact FieldsPerFlush (50) multiples + vararg or named fields.
	if err := L.DoString(`
		local function multi() return 999, 888, 777 end

		-- 50 items + trailing vararg call.
		local fn50v = assert(loadstring([[
			local multi = ...
			return { ]] .. string.rep("1,", 50) .. [[ multi() }
		]]))
		local a = fn50v(multi)
		assert(#a == 53, "expected #a==53, got " .. tostring(#a))
		assert(a[1] == 1 and a[50] == 1, "t[1..50] corrupted: " .. tostring(a[1]))
		assert(a[51] == 999 and a[52] == 888 and a[53] == 777,
			"t[51..53] wrong: " .. tostring(a[51]) .. "," .. tostring(a[52]) .. "," .. tostring(a[53]))

		-- 100 items + trailing vararg call.
		local fn100v = assert(loadstring([[
			local multi = ...
			return { ]] .. string.rep("2,", 100) .. [[ multi() }
		]]))
		local a100 = fn100v(multi)
		assert(#a100 == 103 and a100[1] == 2 and a100[100] == 2 and a100[101] == 999 and a100[103] == 777)

		-- 50 items + trailing non-constant named key(s).
		local fn50k = assert(loadstring([[
			local x, y = ...
			return { ]] .. string.rep("1,", 50) .. [[ k = x + y }
		]]))
		local b = fn50k(100, 200)
		assert(#b == 50 and b[1] == 1 and b[50] == 1 and b.k == 300,
			"b[1]=" .. tostring(b[1]) .. " b.k=" .. tostring(b.k))

		local fn50k2 = assert(loadstring([[
			local x, y = ...
			return { ]] .. string.rep("1,", 50) .. [[ k1 = x + y, k2 = x * y }
		]]))
		local b2 = fn50k2(10, 20)
		assert(#b2 == 50 and b2[1] == 1 and b2[50] == 1 and b2.k1 == 30 and b2.k2 == 200)

		-- 50 items + mid named field + more array items.
		local fn50mid = assert(loadstring([[
			local x, y = ...
			return { ]] .. string.rep("1,", 50) .. [[ k = x + y, 51, 52 }
		]]))
		local bm = fn50mid(10, 20)
		assert(#bm == 52 and bm[1] == 1 and bm[50] == 1 and bm[51] == 51 and bm[52] == 52 and bm.k == 30)

		-- Non-multiple-of-50 array items + trailing named field whose value is a vararg call.
		local c = { 1, 2, k = multi() }
		assert(#c == 2 and c[1] == 1 and c[2] == 2 and c[3] == nil and c.k == 999,
			"c corrupted: #c=" .. tostring(#c) .. " c[3]=" .. tostring(c[3]) .. " c.k=" .. tostring(c.k))

		-- Trailing vararg with 0 and <50 items.
		local d0 = { multi() }
		assert(#d0 == 3 and d0[1] == 999 and d0[2] == 888 and d0[3] == 777)
		local d2 = { 10, 20, multi() }
		assert(#d2 == 5 and d2[1] == 10 and d2[2] == 20 and d2[3] == 999 and d2[5] == 777)

		-- Non-multiple-of-50 array items + trailing non-const named field.
		local x, y = 7, 8
		local e = { 1, 2, 3, k = x + y }
		assert(#e == 3 and e[1] == 1 and e[2] == 2 and e[3] == 3 and e.k == 15)
	`); err != nil {
		t.Fatal(err)
	}
}

type mutableExternalValue struct {
	label string
}

func (m *mutableExternalValue) String() string   { return m.label }
func (m *mutableExternalValue) Type() LValueType { return LTUserData }

func TestCodexAuditFixes(t *testing.T) {
	// 1. P1: cf.Pc == 0 errors (cancelled ctx, while true timeout, tailcall timeout, registry overflow)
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

	// 2. P1: Parenthesized call in return statement must adjust to exactly 1 return value.
	{
		L := NewState()
		L.SetGlobal("gofn", L.NewFunction(func(L *LState) int {
			L.Push(LNumber(2))
			L.Push(LNumber(99))
			return 2
		}))
		if err := L.DoString(`
			local function luafn(a, b, c) return c, b, a end
			local function f_fast() return (math.min(7, 4, 2)) end
			local function f_lua()  return (luafn(7, 4, 2)) end
			local function f_go()   return (gofn(7, 4, 2)) end
			assert(select("#", f_fast()) == 1 and f_fast() == 2)
			assert(select("#", f_lua())  == 1 and f_lua()  == 2)
			assert(select("#", f_go())   == 1 and f_go()   == 2)
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 3. P1: Direct NewThread + Resume on fresh LState (with __index) must not panic,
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

	// 4. P1: FastFunc with nret==0 must not leave stale argument registers breaking `for k, v in next, t`.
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

	// 5. P1: OP_SELF with >256 constants must not clobber method name register A+1.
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

	// 6. P1: Updating existing sparse keys during pairs(t) must not duplicate or skip entries.
	{
		L := NewState()
		if err := L.DoString(`
			local t = {}
			t[50] = 50
			t[51] = 51
			t[60] = 60
			for i = 1, 32 do t[i] = i end
			local n = 0
			for k, v in pairs(t) do
				t[k] = v + 1
				n = n + 1
			end
			assert(n == 35, "expected 35 visits, got " .. tostring(n))
			assert(t[1] == 2 and t[32] == 33 and t[50] == 51 and t[51] == 52 and t[60] == 61)
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 7. P1: LTable.ForEach deleting the last non-string key must not panic.
	{
		L := NewState()
		tbl := L.NewTable()
		tbl.RawSet(LTrue, LTrue)
		tbl.ForEach(func(k, v LValue) {
			tbl.RawSet(k, LNil)
		})
		if tbl.RawGet(LTrue) != LNil {
			L.Close()
			t.Fatalf("expected key to be deleted")
		}
		L.Close()
	}

	// 8. P1/P2: Float with bit pattern 0x0900000000000000 (== tagExternal) must not panic in RawEqual/Equal.
	{
		L := NewState()
		x := LNumber(math.Float64frombits(0x0900000000000000))
		if !L.RawEqual(x, x) || !L.Equal(x, x) {
			L.Close()
			t.Fatalf("expected float 0x0900000000000000 to equal itself")
		}
		L.Close()
	}

	// 9. P2: Mutable custom external LValue pointer key must have stable hash.
	{
		L := NewState()
		tbl := L.NewTable()
		k := &mutableExternalValue{label: "before"}
		tbl.RawSet(k, LNumber(1))
		k.label = "after"
		if got := tbl.RawGet(k); got != LNumber(1) {
			L.Close()
			t.Fatalf("lost key after mutation: got %v", got)
		}
		tbl.RawSet(k, LNumber(2))
		count := 0
		tbl.ForEach(func(key, val LValue) {
			count++
		})
		if count != 1 || tbl.RawGet(k) != LNumber(2) {
			L.Close()
			t.Fatalf("expected 1 key with value 2, got count=%d val=%v", count, tbl.RawGet(k))
		}
		L.Close()
	}

	// 10. P2: Re-opening stdlib must not overwrite ffid on user-replaced Go function.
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

	// 11. P2: OP_SETTABLEI must respect lowered MaxArrayIndex.
	{
		oldMax := MaxArrayIndex
		MaxArrayIndex = 8
		defer func() { MaxArrayIndex = oldMax }()
		L := NewState()
		if err := L.DoString(`
			local t = {}
			t[8] = "ok"
			assert(t[8] == "ok" and rawget(t, 8) == "ok", "got " .. tostring(rawget(t, 8)))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 12. P2: table.concat with explicit i, j on sparse table.
	{
		L := NewState()
		if err := L.DoString(`
			local t = {}
			t[40] = "yes"
			assert(table.concat(t, "", 40, 40) == "yes", "got: " .. tostring(table.concat(t, "", 40, 40)))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 14. Pointer-free fieldIC must not pin cached tables/userdata across Go GC.
	{
		L := NewState()
		var finalized int32
		L.SetGlobal("make_tracked", L.NewFunction(func(L *LState) int {
			ud := L.NewUserData()
			obj := new(int)
			runtime.SetFinalizer(obj, func(_ *int) {
				atomic.StoreInt32(&finalized, 1)
			})
			ud.Value = obj
			L.Push(ud)
			return 1
		}))
		if err := L.DoString(`
			local function touch(t) return t.x end
			local t = { x = 1, ud = make_tracked() }
			assert(touch(t) == 1)
			assert(touch(t) == 1)
			t = nil
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		// Run Go GC WITHOUT calling Lua collectgarbage() or L.Close().
		for i := 0; i < 10 && atomic.LoadInt32(&finalized) == 0; i++ {
			runtime.GC()
			time.Sleep(5 * time.Millisecond)
		}
		if atomic.LoadInt32(&finalized) == 0 {
			L.Close()
			t.Fatalf("fieldIC pinned cached table/userdata across Go GC")
		}
		L.Close()
	}

	// 15. Write-maintained nomm: concurrent read-only shared metatable across multiple LStates.
	{
		protoState := NewState()
		sharedMT := protoState.NewTable()
		sharedMT.RawSetString("marker", LNumber(1))
		protoState.Close()

		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				L := NewState()
				defer L.Close()
				L.SetGlobal("sharedMT", sharedMT)
				if err := L.DoString(`
					local t = setmetatable({ a = 1 }, sharedMT)
					for i = 1, 200 do
						local v = t.missing
						assert(v == nil)
						t.a = i
					end
					assert(#t == 0 and t.a == 200)
				`); err != nil {
					errs <- err
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
	}
}

type customType9Value struct {
	id int
}

func (c *customType9Value) String() string   { return fmt.Sprintf("type9:%d", c.id) }
func (c *customType9Value) Type() LValueType { return LValueType(9) }

func TestCodexAuditRound2Fixes(t *testing.T) {
	// 1. P1: Parenthesized vararg assignment `a = (...)` must not emit bogus MOVE or overflow registers.
	{
		L := NewState(Options{RegistrySize: 128})
		if err := L.DoString(`
			local function f(a, ...)
				a = (...)
				return a
			end
			assert(f(1, 42) == 42, "got " .. tostring(f(1, 42)))

			local function f2(a, b, ...)
				a, b = (...), 99
				return a, b
			end
			local r1, r2 = f2(1, 2, 77, 88)
			assert(r1 == 77 and r2 == 99)

			local function f3(a, b, ...)
				a, b = 11, (...)
				return a, b
			end
			local s1, s2 = f3(1, 2, 55, 66)
			assert(s1 == 11 and s2 == 55)

			-- Fixed-count OP_VARARG must not wipe locals/temps above target register.
			local function f4(a, b, ...)
				a = (...)
				return a, b
			end
			local u1, u2 = f4(1, 2, 42)
			assert(u1 == 42 and u2 == 2)

			local function f5(a, b, ...)
				a, b = b, (...)
				return a, b
			end
			local v1, v2 = f5(1, 2, 88)
			assert(v1 == 2 and v2 == 88)
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		// Exact registry boundary repro: RegistrySize=128, SetTop(123), calling f(1, 42) directly
		// puts f's LocalBase=126 and NumUsedRegisters=2 (top=128 exact boundary).
		if err := L.DoString(`
			function f_boundary(a, ...)
				a = (...)
				return a
			end
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		f := L.GetGlobal("f_boundary")
		L.SetTop(123)
		L.Push(f)
		L.Push(LNumber(1))
		L.Push(LNumber(42))
		if err := L.PCall(2, 1, nil); err != nil {
			L.Close()
			t.Fatalf("unexpected error at registry boundary: %v", err)
		}
		if got := L.Get(-1); got != LNumber(42) {
			L.Close()
			t.Fatalf("expected 42, got %v", got)
		}
		L.Close()
	}

	// 2. P1: MaxArrayIndex enforced across table.insert (appendV/insertV), OP_SETTABLEI, OP_GETTABLEI, rawget, pairs.
	func() {
		oldMax := MaxArrayIndex
		MaxArrayIndex = 4
		defer func() { MaxArrayIndex = oldMax }()
		L := NewState()
		defer L.Close()
		if err := L.DoString(`
			local t = {1, 2, 3}
			table.insert(t, 4)
			t[4] = 100
			assert(t[4] == 100 and rawget(t, 4) == 100, "mismatch: " .. tostring(t[4]) .. "," .. tostring(rawget(t, 4)))
			local seen = {}
			local count = 0
			for k, v in pairs(t) do
				assert(seen[k] == nil, "duplicate key " .. tostring(k))
				seen[k] = v
				count = count + 1
			end
			assert(count == 4 and seen[1] == 1 and seen[2] == 2 and seen[3] == 3 and seen[4] == 100)

			local t2 = {1, 2, 3}
			table.insert(t2, 2, 99)
			assert(t2[1] == 1 and t2[2] == 99 and t2[3] == 2 and t2[4] == 3 and rawget(t2, 4) == 3)
			local c2 = 0
			for _ in pairs(t2) do c2 = c2 + 1 end
			assert(c2 == 4)
		`); err != nil {
			t.Fatal(err)
		}
	}()

	// 3. P2: Custom LTUserData external LValue vs native *LUserData with shared __eq metatable.
	{
		L := NewState()
		mt := L.NewTable()
		mt.RawSetString("__eq", L.NewFunction(func(L *LState) int {
			L.Push(LTrue)
			return 1
		}))
		ext := &customExternalValue{id: 1}
		L.SetMetatable(ext, mt)
		ud := L.NewUserData()
		L.SetMetatable(ud, mt)
		if !L.Equal(ext, ud) || !L.Equal(ud, ext) {
			L.Close()
			t.Fatalf("expected Go L.Equal(ext, ud) == true")
		}
		L.SetGlobal("ext", ext)
		L.SetGlobal("ud", ud)
		if err := L.DoString(`
			assert(ext == ud, "expected ext == ud")
			assert(ud == ext, "expected ud == ext")
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 4. P2: MinimizeStackMemory plain L.Call must clear popped frame Fn refs and shrink stack.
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

	// 5. P2: Debug handle from L.GetStack survives callFrameStack grow() under MinimizeStackMemory.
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

	// 6. P2: Parallel assignment of 128+ locals must not double register usage, while preserving Lua 5.1 semantics.
	{
		L := NewState()
		var sb strings.Builder
		var names, vals []string
		for i := 1; i <= 140; i++ {
			names = append(names, fmt.Sprintf("x%d", i))
			vals = append(vals, fmt.Sprintf("%d", i))
		}
		sb.WriteString("local " + strings.Join(names, ", ") + "\n")
		sb.WriteString(strings.Join(names, ", ") + " = " + strings.Join(vals, ", ") + "\n")
		sb.WriteString("assert(x1 == 1 and x140 == 140 and x1 + x140 == 141)\n")
		sb.WriteString(`
			-- Duplicate LHS commits right-to-left (x gets 1).
			local x = 0
			x, x = 1, 2
			assert(x == 1)

			-- Side-effecting later RHS must see old local value.
			local u = 1
			local function getu() return u end
			local v
			u, v = 2, getu()
			assert(u == 2 and v == 1)

			-- Table __newindex commit order (right-to-left).
			local b = 1
			local seen1, seen2
			local t1 = setmetatable({}, { __newindex = function() seen1 = b end })
			b, t1.k = 20, 10
			assert(seen1 == 1 and b == 20)

			b = 1
			local t2 = setmetatable({}, { __newindex = function() seen2 = b end })
			t2.k, b = 10, 20
			assert(seen2 == 20 and b == 20)
		`)
		if err := L.DoString(sb.String()); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 7. P2: pairs() internal tagIter cursor must be transparent to debug.getlocal / debug.setlocal.
	{
		L := NewState()
		if err := L.DoString(`
			local t = {one=1, two=2, three=3}
			local n = 0
			for k, v in pairs(t) do
				n = n + 1
				local name, actual = debug.getlocal(1, 5)
				assert(name == "(for control)" and actual == k,
					"got name=" .. tostring(name) .. " actual=" .. tostring(actual) .. " k=" .. tostring(k))
				debug.setlocal(1, 5, actual)
			end
			assert(n == 3, "expected 3 iterations, got " .. tostring(n))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 8. Go API: Custom LValueType >= 9 must not panic in SetMetatable / GetMetatable.
	{
		L := NewState()
		v := &customType9Value{id: 7}
		mt := L.NewTable()
		mt.RawSetString("tag", LString("ok"))
		L.SetMetatable(v, mt)
		got := L.GetMetatable(v)
		if got != mt {
			L.Close()
			t.Fatalf("expected custom LValueType metatable to round-trip, got %v", got)
		}
		L.Close()
	}

	// 9. Coroutine tail-calling coroutine.yield must resume cleanly without nil deref panic.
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

	// 10. table.remove with trailing nil must behave identically for pure arrays and mixed tables,
	// without disturbing non-nil entries beyond an internal hole.
	{
		L := NewState()
		if err := L.DoString(`
			local a = {1, 2, 3}
			a[3] = nil
			local b = {1, 2, 3}
			b[3] = nil
			b[true] = 11
			assert(#a == 2 and #b == 2)
			assert(table.remove(a) == 2 and table.remove(b) == 2)
			assert(#a == 1 and a[1] == 1 and a[2] == nil)
			assert(#b == 1 and b[1] == 1 and b[2] == nil and b[true] == 11)

			-- Preserve non-nil element after internal hole.
			local c = {1, nil, 3, 4}
			c[4] = nil
			assert(#c == 1, "expected #c==1, got " .. tostring(#c))
			local rc = table.remove(c)
			assert(rc == 1, "expected rc==1, got " .. tostring(rc))
			assert(c[1] == nil and c[3] == 3, "c[1]=" .. tostring(c[1]) .. " c[3]=" .. tostring(c[3]))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}
}

type wrappedTableValue struct {
	*LTable
}

func TestCodexAuditRound3Fixes(t *testing.T) {
	// 1. P1: PCall return value overflow must return an error cleanly instead of nil-deref panicking.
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

	// 2. P1: L.Resume initCallFrame overflow must return ResumeError and restore CurrentThread & Parent.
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

	// 3. P2: pairs() with table.remove() during string-key traversal must not skip remaining string keys.
	{
		L := NewState()
		if err := L.DoString(`
			local t = {1, a = 2, b = 3}
			local count = 0
			for k in pairs(t) do
				count = count + 1
				if type(k) == "string" then
					table.remove(t)
				end
			end
			assert(count == 3, "expected 3 visits, got " .. tostring(count))

			-- 6 array elements + 150 string keys; remove array elements during string phase.
			local big = {}
			for i = 1, 6 do big[i] = i end
			for i = 1, 150 do big["k" .. i] = i end
			local n = 0
			for k in pairs(big) do
				n = n + 1
				if type(k) == "string" and #big > 0 then
					table.remove(big)
				end
			end
			assert(n == 156, "expected 156 visits, got " .. tostring(n))

			-- Also verify debug.getlocal after table.remove during string phase still recovers key.
			local function check_debug_after_remove()
				local t2 = {1, x = 10, y = 20}
				local n2 = 0
				for k in pairs(t2) do
					n2 = n2 + 1
					if type(k) == "string" then
						table.remove(t2)
						local name, actual = debug.getlocal(1, 5)
						assert(name == "(for control)" and actual == k,
							"got name=" .. tostring(name) .. " actual=" .. tostring(actual) .. " k=" .. tostring(k))
					end
				end
				assert(n2 == 3)
			end
			check_debug_after_remove()
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 4. P2: Coroutine tail-calling a Go function must clear local userdata on normal completion.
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

	// 5. P3: RegisterModule must not panic when package.loaded contains a custom LTTable wrapper.
	{
		L := NewState()
		w := &wrappedTableValue{L.NewTable()}
		L.SetGlobal("w", w)
		if err := L.DoString(`package.loaded.hook = w`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		got := L.RegisterModule("hook", nil)
		if got != w {
			L.Close()
			t.Fatalf("expected wrapped table back, got %T", got)
		}
		L.Close()
	}

	// 6. Historical P1: pcall error must NOT close outer active upvalues, while still closing inner upvalues.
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

	// 7. Historical P1: Empty string function name must not panic in traceback generation.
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

	// 9. Historical P2: Repeated L.Resume on a dead coroutine must not leak stack frames / overflow CallStackSize.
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

	// 10. Historical P2: coroutine.wrap throwing an error must restore CurrentThread and parent status.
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

	// 11. Parent thread registry overflow while receiving coroutine return values must return ResumeError,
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

	// 12. Coroutine exiting via Lua error must have non-negative GetTop() == 0 while keeping stack for traceback.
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
}

func TestCodexAuditRound4Fixes(t *testing.T) {
	// 1. P0: patchCode OP_JMP chain across backward already-patched jumps & OP_TFORLOOP JMP preservation.
	for _, tc := range []struct {
		script string
		want   LNumber
	}{
		{`local t={1,2}; local n=0; for k in pairs(t) do if false then t.x=1 end n=n+1 end; return n`, 2},
		{`local t={1,2}; local n=0; for k in pairs(t) do if false then t[1]=1 end n=n+1 end; return n`, 2},
		{`local t={1,2}; local n=0; for k in ipairs(t) do if false then t.x=1 end n=n+1 end; return n`, 2},
		{`local t={1}; if t then t[1]=2 end; for k in pairs(t) do break end; return 42`, 42},
		{`for k in pairs({1,2,3}) do break end; return 42`, 42},
		{`local t={1,2,3}; for i=1,2 do for k in pairs(t) do break end end; return 42`, 42},
	} {
		L := NewState()
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		L.SetContext(ctx)
		err := L.DoString(tc.script)
		got := L.Get(-1)
		cancel()
		L.Close()
		if err != nil {
			t.Fatalf("script %q failed: %v", tc.script, err)
		}
		if got != tc.want {
			t.Fatalf("script %q: expected %v, got %v", tc.script, tc.want, got)
		}
	}

	// 2. P1: coroutine.yield overflowing parent stack must terminate co cleanly instead of leaving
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

	// 3. P2: Manual next(t, k) after table.remove(t, k) shrinks array must continue into strNodes/anyNodes.
	{
		L := NewState()
		if err := L.DoString(`
			local t = {1, aa = 1, bb = 2}
			local k = next(t)
			assert(k == 1)
			table.remove(t, k)
			local seen = {}
			local cnt = 0
			k = next(t, k)
			while k ~= nil do
				seen[k] = t[k]
				cnt = cnt + 1
				k = next(t, k)
			end
			assert(cnt == 2 and seen.aa == 1 and seen.bb == 2, "got cnt=" .. tostring(cnt))
			assert(next({a = 1}, 999) == nil)
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 4. P2: L.Resume(co, f) on coroutine created via Lua coroutine.create(f) runs f once and returns its value.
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

	// 5. P2: Unprotected L.Call error recovered in Go must close captured upvalues (while pcall preserves outer upvalues).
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

	// 6. P3: Dynamic MaxArrayIndex reduction after table creation keeps all access paths
	// (t[3], t[k], rawget, unpack, table.concat, next) consistent with no duplicate keys or loop.
	func() {
		old := MaxArrayIndex
		defer func() { MaxArrayIndex = old }()
		L := NewState()
		defer L.Close()
		if err := L.DoString(`t = {1, 2, 3, 4}; k = 3`); err != nil {
			t.Fatal(err)
		}
		MaxArrayIndex = 3
		if err := L.DoString(`
			assert(t[3] == 3 and t[k] == 3 and rawget(t, k) == 3 and unpack(t, 3, 3) == 3)
			t[3] = 100
			assert(t[3] == 100 and t[k] == 100 and rawget(t, k) == 100 and unpack(t, 3, 3) == 100 and table.concat(t, ",", 3, 3) == "100")
			t[k] = 900
			assert(t[3] == 900 and t[k] == 900 and rawget(t, k) == 900 and unpack(t, 3, 3) == 900)
			local seen = {}
			local cnt = 0
			local nk
			for i = 1, 10 do
				nk = next(t, nk)
				if nk == nil then break end
				assert(seen[nk] == nil, "duplicate/looped key " .. tostring(nk))
				seen[nk] = t[nk]
				cnt = cnt + 1
			end
			assert(cnt == 4 and seen[3] == 900 and seen[4] == 4)
		`); err != nil {
			t.Fatal(err)
		}
	}()

	// 7. Empty Go thread resumed from Lua coroutine.resume must not panic or corrupt CurrentThread/Parent.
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

	// 8. PCall with errfunc when return value overflows fixed RegistrySize must not panic.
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

	// 9. P1 (Codex Round 5 #1): compileFuncCallExpr must not clobber last parameter or following locals.
	{
		L := NewState()
		if err := L.DoString(`
			local function f1(a)
				a = (math.abs(a))
				return a
			end
			assert(f1(-42) == 42)

			local function f2(a)
				local b = 2
				a = (math.abs(-42))
				return a, b
			end
			local r1, r2 = f2(7)
			assert(r1 == 42 and r2 == 2, "got " .. tostring(r1) .. "," .. tostring(r2))

			local function f3(a)
				local b = 2
				a, b = math.abs(-42), b
				return a, b
			end
			local s1, s2 = f3(1)
			assert(s1 == 42 and s2 == 2, "got " .. tostring(s1) .. "," .. tostring(s2))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 10. P1 (Codex Round 5 #2): Deleting the last sparse integer key in anyNodes during manual next()
	// must terminate cleanly and not loop back into strNodes.
	{
		L := NewState()
		if err := L.DoString(`
			local t = {}
			t[40] = 4
			t.a = 1
			for i = 1, 33 do t[i] = i end
			local k
			local a = 0
			local n = 0
			for i = 1, 60 do
				k = next(t, k)
				if k == nil then break end
				n = n + 1
				if k == "a" then a = a + 1 end
				if k == 40 then t[k] = nil end
			end
			assert(a == 1 and n == 35, "expected a==1 n==35, got a=" .. tostring(a) .. " n=" .. tostring(n))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 11. P2 (Codex Round 5 #3): Parallel assignment with RHS table constructor error (nil/NaN key)
	// must not have prematurely overwritten earlier local LHS variables.
	{
		L := NewState()
		if err := L.DoString(`
			local get1
			local ok1 = pcall(function()
				local x, y, k = 1, 2
				get1 = function() return x end
				x, y = 3, { [k] = 4 }
			end)
			assert(ok1 == false and get1() == 1, "nil key mutated x: " .. tostring(get1()))

			local get2
			local ok2 = pcall(function()
				local x, y = 1, 2
				get2 = function() return x end
				x, y = 3, { [nil] = 4 }
			end)
			assert(ok2 == false and get2() == 1, "literal nil key mutated x: " .. tostring(get2()))

			local get3
			local ok3 = pcall(function()
				local x, y = 1, 2
				get3 = function() return x end
				x, y = 3, { [0/0] = 4 }
			end)
			assert(ok3 == false and get3() == 1, "NaN key mutated x: " .. tostring(get3()))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}
}

func TestCodexAuditRound6Fixes(t *testing.T) {
	// 1. P1 (Codex Round 6 #1): L.Resume recovering a parent registry overflow must not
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

	// 2. P1 (Codex Round 6 #2): Resuming an ancestor/normal coroutine (2-level, 3-level, or Go Resume)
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

	// 3. P1 (Codex Round 6 #3): Yielding across metamethod/C-call boundaries (__index, for-in iterator,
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

	// 4. P2 (Codex Round 6 #4): Assigning a field on a literal expression like ("abc").x = 5 must
	// not fold the object into an RK operand and corrupt register A.
	{
		L := NewState()
		if err := L.DoString(`
			local victim = {}
			local got_s, got_k, got_v
			local mt = getmetatable("")
			local old = mt.__newindex
			mt.__newindex = function(s, k, v)
				got_s, got_k, got_v = s, k, v
			end
			("abc").x = 5
			mt.__newindex = old
			assert(got_s == "abc" and got_k == "x" and got_v == 5,
				"got " .. tostring(got_s) .. "," .. tostring(got_k) .. "," .. tostring(got_v))
			assert(victim.x == nil)

			local ok, err = pcall(function()
				local keep = {}
				("abc").y = 9
				return keep.y
			end)
			assert(ok == false and string.find(err, "string"), "expected string index error, got: " .. tostring(err))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 5. P3 (Codex Round 6 #5): Stale dead scalar tombstones in anyNodes must not interfere with
	// next(t, k) after key k is later populated in tb.array and removed via table.remove.
	{
		L := NewState()
		if err := L.DoString(`
			-- Case A: anyCount == 0 with stale tombstone for 40
			local t1 = {a = 1}
			t1[40] = 1
			t1[40] = nil
			for i = 1, 40 do t1[i] = i end
			local k1
			for i = 1, 40 do k1 = next(t1, k1) end
			assert(k1 == 40 and table.remove(t1) == 40)
			local nk1, nv1 = next(t1, k1)
			assert(nk1 == "a" and nv1 == 1, "case A got " .. tostring(nk1) .. "," .. tostring(nv1))

			-- Case B: anyCount > 0 (unrelated bool key) with stale tombstone for 40
			local t2 = {a = 1, [true] = 9}
			t2[40] = 1
			t2[40] = nil
			for i = 1, 40 do t2[i] = i end
			local k2
			for i = 1, 40 do k2 = next(t2, k2) end
			assert(k2 == 40 and table.remove(t2) == 40)
			local nk2, nv2 = next(t2, k2)
			assert(nk2 == "a" and nv2 == 1, "case B got " .. tostring(nk2) .. "," .. tostring(nv2))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}
}

func TestCodexAuditRound7Fixes(t *testing.T) {
	// 1. P2 (Codex Round 7 #1): Deleting a sparse integer key then a pointer key in anyNodes
	// during manual next() must preserve the integer tombstone so next(t, 40) terminates
	// cleanly instead of looping back into strNodes (while still scrubbing pointer keys for GC).
	{
		L := NewState()
		if err := L.DoString(`
			local u, t = {}, {}
			t[40] = 1
			t.a = 1
			t[u] = 2
			for i = 1, 33 do t[i] = i end

			local k
			local count = 0
			for i = 1, 60 do
				k = next(t, k)
				if k == nil then break end
				if k == "a" then count = count + 1 end
				if k == 40 then
					t[40] = nil
					t[u] = nil
				end
			end
			assert(count == 1, "expected count == 1, got " .. tostring(count))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 2. P2 (Codex Round 7 #2): Parallel assignment of >128 locals to pure constant expressions
	// (-1, 1+0, "a".."b", #"abc", function() end) must compile without overflowing registers.
	{
		L := NewState()
		names := make([]string, 135)
		zeros := make([]string, 135)
		negs := make([]string, 135)
		adds := make([]string, 135)
		cats := make([]string, 135)
		for i := range names {
			names[i] = fmt.Sprintf("x%d", i+1)
			zeros[i] = "0"
			negs[i] = "-1"
			adds[i] = "1+2"
			cats[i] = `"a".."b"`
		}
		lhs := strings.Join(names, ",")
		src := fmt.Sprintf(`
			local %s = %s
			%s = %s
			assert(x1 == -1 and x135 == -1)
			%s = %s
			assert(x1 == 3 and x135 == 3)
			%s = %s
			assert(x1 == "ab" and x135 == "ab")
		`, lhs, strings.Join(zeros, ","),
			lhs, strings.Join(negs, ","),
			lhs, strings.Join(adds, ","),
			lhs, strings.Join(cats, ","))
		if err := L.DoString(src); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 3. P3 (Codex Round 7 #3): coroutine.wrap error exit must preserve Lua stack frames for debug.traceback(co, 0).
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

	// 4. P1 (Codex Round 7 #4 + symmetric or/and case): Short-circuit logical assignment must
	// write falsy LHS on `and` (not keep old local value) and must not clobber target local on
	// intermediate `(t.ok or 1) and x` jumps.
	{
		L := NewState()
		if err := L.DoString(`
			local t = {}
			local x = 42
			x = t.missing and 9
			assert(x == nil, "expected nil, got " .. tostring(x))

			local function retFalse() return false end
			x = 42
			x = retFalse() and 5
			assert(x == false, "expected false, got " .. tostring(x))

			local a, b = 42, 0
			a, b = t.missing and 9, 1
			assert(a == nil and b == 1, "expected nil,1 got " .. tostring(a) .. "," .. tostring(b))

			-- Symmetric intermediate jump must not clobber target local before RHS reads it.
			local t2 = { ok = 7 }
			local v = 42
			v = (t2.ok or 1) and v
			assert(v == 42, "expected 42, got " .. tostring(v))

			local v2 = 42
			v2 = (t.missing and 9) or v2
			assert(v2 == 42, "expected 42, got " .. tostring(v2))

			-- Nested combinations
			local v3 = 99
			v3 = (t.missing and 9) and 10
			assert(v3 == nil, "expected nil, got " .. tostring(v3))

			local v4 = 99
			v4 = (t2.ok and retFalse()) and 10
			assert(v4 == false, "expected false, got " .. tostring(v4))

			local v5 = 99
			v5 = (t2.ok or 1) or 2
			assert(v5 == 7, "expected 7, got " .. tostring(v5))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 5. P2 (Codex Round 7 #5): Resuming a coroutine created by coroutine.wrap via coroutine.resume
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

	// 6. P3 (Codex Round 8): table.insert (append and positional) on tables with internal holes
	// and trailing nils must behave identically for pure arrays and mixed tables (matching #t / Lua 5.1).
	{
		L := NewState()
		if err := L.DoString(`
			local function check(pos)
				local a = {1, nil, 3, 4}
				a[4] = nil
				local b = {1, nil, 3, 4}
				b[4] = nil
				b[true] = 8
				assert(#a == #b)
				if pos == nil then
					table.insert(a, 55)
					table.insert(b, 55)
				else
					table.insert(a, pos, 55)
					table.insert(b, pos, 55)
				end
				assert(#a == #b, "len mismatch for pos=" .. tostring(pos) .. ": " .. #a .. " vs " .. #b)
				for i = 1, 5 do
					assert(a[i] == b[i], "slot " .. i .. " mismatch for pos=" .. tostring(pos) .. ": " .. tostring(a[i]) .. " vs " .. tostring(b[i]))
				end
			end
			check(nil)
			check(1)
			check(2)
			check(3)
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}
}

type reentrantExternalValue struct {
	L  *LState
	id int
}

func (x *reentrantExternalValue) String() string { return "reentrant" }
func (x *reentrantExternalValue) Type() LValueType {
	n := x.L.GetTop()
	x.L.SetTop(600)
	x.L.SetTop(n)
	return LTUserData
}

type nanExternalValue struct {
	v float64
}

func (x nanExternalValue) String() string   { return "nanext" }
func (x nanExternalValue) Type() LValueType { return LTUserData }

func TestCodexAuditRound9Fixes(t *testing.T) {
	// 1. New #1 (P1): Compiler must return *CompileError (not Go panic) when registers exceed 255 / RK range.
	{
		L := NewState()
		_, err := L.LoadString("return f(" + strings.Repeat("nil,", 256) + "t[true])")
		if err == nil || !strings.Contains(err.Error(), "register overflow") {
			L.Close()
			t.Fatalf("expected register overflow compile error, got %v", err)
		}
		// 130 locals receiving 130 {[-1]=1} tables (OP_SETTABLE path) must also return compile error cleanly.
		names := make([]string, 130)
		vals := make([]string, 130)
		for i := range names {
			names[i] = fmt.Sprintf("x%d", i+1)
			vals[i] = "{[-1]=1}"
		}
		src := "local " + strings.Join(names, ",") + "\n" +
			strings.Join(names, ",") + " = " + strings.Join(vals, ",")
		_, err = L.LoadString(src)
		if err == nil || !strings.Contains(err.Error(), "register overflow") {
			L.Close()
			t.Fatalf("expected register overflow compile error for 130 tables, got %v", err)
		}
		L.Close()
	}

	// 2. New #2 (P1): Parallel assignment `t, t.x = f()` vs `t.x, t = f()` must match Lua 5.1 check_conflict.
	{
		L := NewState()
		if err := L.DoString(`
			local a, b = {}, {}
			local t = a
			local function f()
				t = b
				return a, 42
			end
			t, t.x = f()
			assert(a.x == nil and b.x == 42 and t == a,
				"t,t.x=f(): a.x=" .. tostring(a.x) .. " b.x=" .. tostring(b.x) .. " t==a:" .. tostring(t == a))

			local c, d, e = {}, {}, {}
			local t2 = c
			local function g()
				t2 = d
				return 99, e
			end
			t2.x, t2 = g()
			assert(c.x == 99 and d.x == nil and e.x == nil and t2 == e,
				"t2.x,t2=g(): c.x=" .. tostring(c.x) .. " d.x=" .. tostring(d.x) .. " e.x=" .. tostring(e.x))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 3. New #3 (P1): table.remove / table.insert FastFunc must honor Context cancellation/timeout.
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

	// 4. New #4 (P2): Custom LValue.Type() re-entering VM and resizing registry must not corrupt ffType or OP_EQ.
	{
		L := NewState(Options{RegistrySize: 128, RegistryMaxSize: 2000})
		L.SetGlobal("x", &reentrantExternalValue{L: L, id: 1})
		L.SetGlobal("y", &reentrantExternalValue{L: L, id: 2})
		if err := L.DoString(`local a = type(x); assert(a == "userdata", "got " .. tostring(a))`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()

		L2 := NewState(Options{RegistrySize: 128, RegistryMaxSize: 2000})
		L2.SetGlobal("x", &reentrantExternalValue{L: L2, id: 1})
		L2.SetGlobal("y", &reentrantExternalValue{L: L2, id: 2})
		if err := L2.DoString(`local a = (x == y); assert(a == false, "expected false, got " .. tostring(a))`); err != nil {
			L2.Close()
			t.Fatal(err)
		}
		L2.Close()
	}

	// 5. New #5 (P2): Value returned by Upvalue.ValueV() passed back via LValue APIs preserves native semantics.
	{
		L := NewState()
		uFalse := L.NewClosure(func(*LState) int { return 0 }, LFalse).Upvalues[0]
		uNil := L.NewClosure(func(*LState) int { return 0 }, LNil).Upvalues[0]
		uNum := L.NewClosure(func(*LState) int { return 0 }, LNumber(42)).Upvalues[0]
		uStr := L.NewClosure(func(*LState) int { return 0 }, LString("abc")).Upvalues[0]
		tb := L.NewTable()
		uTab := L.NewClosure(func(*LState) int { return 0 }, tb).Upvalues[0]

		L.SetGlobal("xf", uFalse.ValueV())
		L.SetGlobal("xn", uNil.ValueV())
		L.SetGlobal("xnum", uNum.ValueV())
		L.SetGlobal("xstr", uStr.ValueV())
		L.SetGlobal("xtab", uTab.ValueV())
		L.SetGlobal("realtab", tb)
		if err := L.DoString(`
			assert(type(xf) == "boolean" and not xf and xf == false)
			assert(type(xn) == "nil" and not xn and xn == nil)
			assert(type(xnum) == "number" and xnum == 42)
			assert(type(xstr) == "string" and xstr == "abc")
			assert(type(xtab) == "table" and xtab == realtab)
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 6. New #6 (P2): pairs hidden tagIter must not leak when iterator is swapped via debug.setlocal
	// or when current pointer key is deleted with integer tombstones remaining.
	{
		L := NewState()
		if err := L.DoString(`
			local t = {x = 1}
			local seen
			local function iter(_, k) seen = k end
			for k, v in pairs(t) do
				debug.setlocal(1, 4, iter)
			end
			assert(seen == "x", "expected seen=='x', got " .. tostring(seen))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		if err := L.DoString(`
			local u = {}
			local t = {[u] = 1, [100] = 1}
			t[100] = nil
			local matched = false
			for k in pairs(t) do
				t[k] = nil
				local name, actual = debug.getlocal(1, 6)
				assert(name == "(for control)", "expected (for control), got " .. tostring(name))
				matched = (actual == u)
			end
			assert(matched == true, "expected debug.getlocal to return u")
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 7. New #7 (P2): Parallel assignment of 130 locals to pure constant comparisons and #("a".."b").
	{
		L := NewState()
		names := make([]string, 130)
		zeros := make([]string, 130)
		for i := range names {
			names[i] = fmt.Sprintf("x%d", i+1)
			zeros[i] = "0"
		}
		lhs := strings.Join(names, ",")
		for _, expr := range []string{`1<2`, `true==false`, `not (1<2)`, `"a"=="a"`, `#("a".."b")`} {
			rhs := make([]string, 130)
			for i := range rhs {
				rhs[i] = expr
			}
			src := fmt.Sprintf("local %s = %s\n%s = %s\nreturn x1, x130",
				lhs, strings.Join(zeros, ","), lhs, strings.Join(rhs, ","))
			if err := L.DoString(src); err != nil {
				L.Close()
				t.Fatalf("parallel const assign %s failed: %v", expr, err)
			}
			if L.Get(-2) != L.Get(-1) {
				L.Close()
				t.Fatalf("parallel const assign %s mismatch: %v vs %v", expr, L.Get(-2), L.Get(-1))
			}
			L.SetTop(0)
		}
		L.Close()
	}

	// 8. New #8 (P3): FunctionProto gob round-trip must rebuild private constant caches automatically.
	{
		gob.Register(LNumber(0))
		gob.Register(LString(""))
		gob.Register(LBool(false))
		gob.Register(LNil)

		L := NewState()
		fn, err := L.LoadString(`local function add(a) return a + 40 end; return add(2), "hello"`)
		if err != nil {
			L.Close()
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if err := gob.NewEncoder(&buf).Encode(fn.Proto); err != nil {
			L.Close()
			t.Fatal(err)
		}
		var decoded FunctionProto
		if err := gob.NewDecoder(&buf).Decode(&decoded); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L2 := NewState()
		L2.Push(L2.NewFunctionFromProto(&decoded))
		if err := L2.PCall(0, 2, nil); err != nil {
			L.Close()
			L2.Close()
			t.Fatalf("gob-decoded proto failed: %v", err)
		}
		if L2.Get(-2) != LNumber(42) || L2.Get(-1) != LString("hello") {
			L.Close()
			L2.Close()
			t.Fatalf("gob-decoded proto returned %v, %v", L2.Get(-2), L2.Get(-1))
		}
		L.Close()
		L2.Close()
	}

	// 9. New #9 (P3): Custom external LValue containing NaN must behave consistently across ==, rawequal, and table indexing.
	{
		L := NewState()
		L.SetGlobal("x", nanExternalValue{v: math.NaN()})
		if err := L.DoString(`
			local t = {[x] = 42}
			local function slowRawEq() return rawequal(x, x) end
			assert((x == x) == false, "x==x should be false")
			assert(rawequal(x, x) == false, "fast rawequal should be false")
			assert(slowRawEq() == false, "slow rawequal should be false")
			assert(t[x] == nil, "t[x] should be nil")
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 10. Historical #1 (P1): break exiting nested inner blocks must close captured upvalues in all intermediate blocks.
	{
		L := NewState()
		if err := L.DoString(`
			local f
			while true do
				do
					local x = 9
					f = function() return x end
					break
				end
			end
			local x = 8
			assert(f() == 9, "expected 9, got " .. tostring(f()))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 11. Historical #3 (P1): CallByParam with Protect:true (and GPCall) must return registry overflow error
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
}

func TestAuditReportFixes(t *testing.T) {
	// 1. New P1 #1: Concurrent NewFunctionFromProto on a gob-decoded FunctionProto must be race-free
	// and never observe partially initialized constant caches.
	{
		gob.Register(LNumber(0))
		gob.Register(LString(""))
		gob.Register(LBool(false))
		gob.Register(LNil)

		var sb strings.Builder
		sb.WriteString("local s = 0\n")
		for i := 1; i <= 150; i++ {
			fmt.Fprintf(&sb, "s = s + %d\n", i)
		}
		sb.WriteString(`return s, "v1", "v100"`)

		L0 := NewState()
		fn, err := L0.LoadString(sb.String())
		if err != nil {
			L0.Close()
			t.Fatal(err)
		}
		var encoded bytes.Buffer
		if err := gob.NewEncoder(&encoded).Encode(fn.Proto); err != nil {
			L0.Close()
			t.Fatal(err)
		}
		L0.Close()
		rawBytes := encoded.Bytes()

		for iter := 0; iter < 40; iter++ {
			var decoded FunctionProto
			if err := gob.NewDecoder(bytes.NewReader(rawBytes)).Decode(&decoded); err != nil {
				t.Fatal(err)
			}
			start := make(chan struct{})
			var wg sync.WaitGroup
			errCh := make(chan string, 8)
			for w := 0; w < 8; w++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					L := NewState()
					defer L.Close()
					<-start
					L.Push(L.NewFunctionFromProto(&decoded))
					if err := L.PCall(0, 3, nil); err != nil {
						errCh <- err.Error()
						return
					}
					if L.Get(-3) != LNumber(11325) || L.Get(-2) != LString("v1") || L.Get(-1) != LString("v100") {
						errCh <- fmt.Sprintf("got (%v, %v, %v)", L.Get(-3), L.Get(-2), L.Get(-1))
					}
				}()
			}
			close(start)
			wg.Wait()
			close(errCh)
			for msg := range errCh {
				t.Fatalf("concurrent gob proto iter %d failed: %s", iter, msg)
			}
		}
	}

	// 2. New P1 #2 & #3: pairs() stores real Lua keys in (for control) at all times;
	// replacing (for state), rehashing, tombstone reuse, shadowing loop var k, and deleting
	// the last string key with live anyNodes must all remain 100% consistent.
	{
		L := NewState()
		if err := L.DoString(`
			-- (a) Replace (for state) with nil and another table
			local t = {a = 1, b = 2, c = 3}
			local other = {x = 10, y = 20, z = 30}
			for k, v in pairs(t) do
				local orig = k
				k = "SHADOWED"
				for i = 1, 20 do
					if debug.getlocal(1, i) == "(for state)" then
						debug.setlocal(1, i, nil)
					end
				end
				for i = 1, 20 do
					local n, cv = debug.getlocal(1, i)
					if n == "(for control)" then
						assert(cv == orig and type(cv) == "string", "nil state leaked: " .. tostring(cv) .. " (" .. type(cv) .. ")")
					end
				end
				for i = 1, 20 do
					if debug.getlocal(1, i) == "(for state)" then
						debug.setlocal(1, i, other)
					end
				end
				for i = 1, 20 do
					local n, cv = debug.getlocal(1, i)
					if n == "(for control)" then
						assert(cv == orig, "other table leaked: " .. tostring(cv))
					end
				end
				break
			end

			-- (b) rehashStr + tombstone reuse + swap (for generator)
			local t2 = {a = 1, b = 2, c = 3}
			local passedToCustom
			local function customIter(_, ctrl) passedToCustom = ctrl end
			local expectedOrig
			for k, v in pairs(t2) do
				expectedOrig = k
				t2[k] = nil
				for j = 1, 20 do t2["new" .. j] = j end
				for i = 1, 20 do
					local n, cv = debug.getlocal(1, i)
					if n == "(for control)" then
						assert(cv == expectedOrig, "rehashStr mutated (for control): want " .. tostring(expectedOrig) .. " got " .. tostring(cv))
					elseif n == "(for generator)" then
						debug.setlocal(1, i, customIter)
					end
				end
			end
			assert(passedToCustom == expectedOrig, "customIter got " .. tostring(passedToCustom) .. " want " .. tostring(expectedOrig))

			-- (c) Deleting last string key while anyNodes still has entries must continue into anyNodes.
			local t3 = {a = 1, [true] = 99}
			local sawTrue = false
			for k, v in pairs(t3) do
				if k == "a" then t3.a = nil end
				if k == true and v == 99 then sawTrue = true end
			end
			assert(sawTrue, "failed to visit anyNodes after deleting last string key")
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 3. New P2 #1: LState.RawSet must reject valNil, NaN Value, (*Value)(nil), (*LTable)(nil), and nil.
	{
		L := NewState()
		tb := L.NewTable()
		badKeys := []LValue{
			nil,
			LNil,
			valNil,
			valNumberSafe(LNumber(math.NaN())),
			(*Value)(nil),
			(*LTable)(nil),
		}
		for i, k := range badKeys {
			panicked := false
			func() {
				defer func() {
					if recover() != nil {
						panicked = true
					}
				}()
				L.RawSet(tb, k, LNumber(1))
			}()
			if !panicked {
				L.Close()
				t.Fatalf("bad key #%d (%T) bypassed L.RawSet validation", i, k)
			}
		}
		if tb.anyCount != 0 {
			L.Close()
			t.Fatalf("expected tb.anyCount == 0, got %d", tb.anyCount)
		}
		L.Close()
	}

	// 4. New P2 #2: nextV must not treat never-existed integer keys 1..cap(array) as deleted array keys.
	{
		L := NewState()
		tb := L.NewTable()
		tb.RawSetString("a", LNumber(1))
		if nk, nv := tb.Next(LNumber(1)); nk != LNil || nv != LNil {
			L.Close()
			t.Fatalf("expected (nil, nil) for fresh NewTable.Next(1), got (%v, %v)", nk, nv)
		}
		if err := L.DoString(`
			local t = {}
			for i = 1, 100 do t[i] = i end
			for i = 100, 3, -1 do table.remove(t) end
			t.a = 99
			local nk, nv = next(t, 50)
			assert(nk == nil and nv == nil, "expected nil for next(shrunk, 50), got " .. tostring(nk))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 5. New P2 #3: coResumeAux checks isNormalThread before empty-stack dead check.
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

	// 6. New P2 #4: Repeated GPCall / CallByParam(Protect:true) overflows must NOT expand cap(reg.array) past RegistryMaxSize.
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

	// 7. New P3 #1: luaModulo(-0.0, b) must return +0.0 (not -0.0).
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

	// 8. Historical P1 #1: RawSetH / RawGetH must share unified integer storage with RawSetInt (no duplicates or Next infinite loop).
	{
		L := NewState()
		tb := L.NewTable()
		tb.RawSetInt(30, LNumber(30))
		tb.RawSetInt(33, LNumber(33))
		tb.RawSetString("s", LString("sv"))
		tb.RawSetH(LNumber(9), LString("from_RawSetH"))
		steps := 0
		for k, _ := tb.Next(LNil); k != LNil; k, _ = tb.Next(k) {
			steps++
			if steps > 10 {
				L.Close()
				t.Fatalf("tb.Next() infinite loop after RawSetH(LNumber(9))")
			}
		}
		if steps != 4 {
			L.Close()
			t.Fatalf("expected 4 keys in Next(), got %d", steps)
		}
		tb.RawSetInt(9, LString("from_RawSetInt"))
		if tb.RawGetH(LNumber(9)) != LString("from_RawSetInt") || tb.RawGetInt(9) != LString("from_RawSetInt") {
			L.Close()
			t.Fatalf("RawGetH/RawGetInt mismatch: %v vs %v", tb.RawGetH(LNumber(9)), tb.RawGetInt(9))
		}
		seen9 := 0
		tb.ForEach(func(k, v LValue) {
			if k == LNumber(9) {
				seen9++
			}
		})
		if seen9 != 1 {
			L.Close()
			t.Fatalf("expected key 9 once in ForEach, got %d", seen9)
		}
		L.Close()
	}

	// 9. Historical P1 #2: findLocal / GetLocal / SetLocal must reject no < 1 (no panic, no cross-frame access).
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

	// 10. Historical P1 #3: GetInfo(">Sl", dbg, smallFn) must not panic when dbg.frame has larger Pc.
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

	// 11. Historical P2: strNodes released when strCount reaches 0 (no large string key GC retention).
	{
		L := NewState()
		tb := L.NewTable()
		for i := 0; i < 64; i++ {
			tb.RawSetString(fmt.Sprintf("key_%d_%s", i, strings.Repeat("x", 1024)), LNumber(i))
		}
		for i := 0; i < 64; i++ {
			tb.RawSetString(fmt.Sprintf("key_%d_%s", i, strings.Repeat("x", 1024)), LNil)
		}
		if tb.strCount != 0 || tb.strNodes != nil {
			L.Close()
			t.Fatalf("expected strNodes == nil when strCount == 0, got strCount=%d len=%d", tb.strCount, len(tb.strNodes))
		}
		L.Close()
	}

	// 12. Historical P2: EndScope must update DbgLocals by dbgIdx (not register slot) so sequential loops have accurate debug.getlocal names.
	{
		L := NewState()
		if err := L.DoString(`
			local t = {a = 1, b = 2}
			for k, v in pairs(t) do break end
			local t2 = {c = 3, d = 4}
			for k2, v2 in pairs(t2) do
				local n1 = debug.getlocal(1, 1)
				local n2 = debug.getlocal(1, 2)
				local n3 = debug.getlocal(1, 3)
				local n4 = debug.getlocal(1, 4)
				local n5 = debug.getlocal(1, 5)
				local n6 = debug.getlocal(1, 6)
				local n7 = debug.getlocal(1, 7)
				assert(n1 == "t" and n2 == "t2" and n3 == "(for generator)" and n4 == "(for state)" and n5 == "(for control)" and n6 == "k2" and n7 == "v2",
					table.concat({tostring(n1), tostring(n2), tostring(n3), tostring(n4), tostring(n5), tostring(n6), tostring(n7)}, ","))
				break
			end
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 13. Historical P2: CompileError for >255 upvalues and >131071-inst numeric for loop.
	{
		L := NewState()
		var sb strings.Builder
		sb.WriteString("local function f1()\n")
		for i := 0; i < 150; i++ {
			fmt.Fprintf(&sb, "local a%d = %d\n", i, i)
		}
		sb.WriteString("return function()\n")
		for i := 0; i < 110; i++ {
			fmt.Fprintf(&sb, "local b%d = %d\n", i, i)
		}
		sb.WriteString("return function() return ")
		for i := 0; i < 150; i++ {
			fmt.Fprintf(&sb, "a%d+", i)
		}
		for i := 0; i < 109; i++ {
			fmt.Fprintf(&sb, "b%d+", i)
		}
		sb.WriteString("b109 end end end")
		if _, err := L.LoadString(sb.String()); err == nil || !strings.Contains(err.Error(), "too many upvalues") {
			L.Close()
			t.Fatalf("expected too many upvalues compile error, got %v", err)
		}

		var fsb strings.Builder
		fsb.WriteString("local a = 0\nfor i = 1, 2 do\n")
		fsb.WriteString(strings.Repeat("a = 1\n", 131075))
		fsb.WriteString("end\n")
		if _, err := L.LoadString(fsb.String()); err == nil || !strings.Contains(err.Error(), "control structure too long") {
			L.Close()
			t.Fatalf("expected control structure too long compile error, got %v", err)
		}
		L.Close()
	}

	// 14. Historical P2: L.XMoveTo(other, n) ignores n <= 0 and pre-checks target capacity before moving.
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

	// 15. Historical P2: baseXPCall reuses its own frame slots so calling xpcall at tight RegistrySize succeeds.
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

	// 16. Audit Round 2 P1/P2: Consecutive table.remove during pairs must not drop strNodes/anyNodes,
	// 2^32+k must not truncate to match removedHigh, and strCleared must not falsely match unrelated keys.
	{
		L := NewState()
		if err := L.DoString(`
			-- Consecutive tail removes + updating existing string field
			local t = {1, 2, 3, 4, 5, a = 1}
			local seen = {}
			for k in pairs(t) do
				seen[#seen+1] = tostring(k)
				if k == 5 then
					table.remove(t)
					table.remove(t)
					t.a = 99
				end
			end
			assert(table.concat(seen, ",") == "1,2,3,4,5,a", "got " .. table.concat(seen, ","))

			-- Consecutive tail removes with sparse anyNodes
			local t2 = {1, 2, 3, 4, 5}
			t2[100] = "x"
			local seen2 = {}
			for k in pairs(t2) do
				seen2[#seen2+1] = tostring(k)
				if k == 5 then table.remove(t2); table.remove(t2) end
			end
			assert(table.concat(seen2, ",") == "1,2,3,4,5,100", "got " .. table.concat(seen2, ","))

			-- 64-bit truncation check (2^32 + 3 must not match removedHigh=3)
			local t3 = {1, 2, 3, a = 1}
			table.remove(t3)
			local nk3, nv3 = next(t3, 4294967296 + 3)
			assert(nk3 == nil and nv3 == nil, "2^32+3 matched: " .. tostring(nk3))

			-- Residual removedHigh cleared on new string key insert
			local t4 = {1, 2, 3, 4, 5}
			table.remove(t4)
			t4.a = 1
			local nk4, nv4 = next(t4, 5)
			assert(nk4 == nil and nv4 == nil, "residual removedHigh matched: " .. tostring(nk4))

			-- Single deleted string key fingerprint: never_existed returns nil, real deleted key continues to anyNodes
			local t5 = {a = 1, [true] = 2}
			t5.a = nil
			local nk5a, nv5a = next(t5, "never_existed")
			assert(nk5a == nil and nv5a == nil, "never_existed matched: " .. tostring(nk5a))
			local nk5b, nv5b = next(t5, "a")
			assert(nk5b == true and nv5b == 2, "deleted 'a' failed to reach [true]=2: " .. tostring(nk5b))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// 17. Audit Round 2 P1: Stale *Debug pointing to returned frame (Fn == nil) must not panic in GetLocal/SetLocal.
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

	// 18. Audit Round 2 P3: Abnormal scalar Value bits (> tagTrue) must be consistent across Type/String/valToLValue.
	{
		v := Value{bits: 0xfff9_0000_0000_0005}
		if v.Type() != LTNil || v.String() != "nil" || valToLValue(v) != LNil {
			t.Fatalf("inconsistent abnormal scalar Value: Type=%v String=%q LValue=%v", v.Type(), v.String(), valToLValue(v))
		}
	}

	// 19. Audit Round 2 Historical P1: >131071 labels (43,692 empty ifs) must return *CompileError instead of wrapping to infinite loop.
	{
		L := NewState()
		src := "local c = false; local x = 0;\n" + strings.Repeat("if c then end\n", 43692) + "return x"
		if _, err := L.LoadString(src); err == nil || !strings.Contains(err.Error(), "control structure too long") {
			L.Close()
			t.Fatalf("expected control structure too long compile error for 43692 ifs, got %v", err)
		}
		L.Close()
	}
}
