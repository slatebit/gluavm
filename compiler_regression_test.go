package lua

import (
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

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

func TestCompilerAssignmentAndVararg(t *testing.T) {
	{
		L := NewState()
		defer L.Close()
		// compileTableExpr with exact FieldsPerFlush (50) multiples + vararg or named fields.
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

	// Parenthesized call in return statement must adjust to exactly 1 return value.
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

	// Parenthesized vararg assignment `a = (...)` must not emit bogus MOVE or overflow registers.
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

	// Parallel assignment of 128+ locals must not double register usage, while preserving Lua 5.1 semantics.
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

	// compileFuncCallExpr must not clobber last parameter or following locals.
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

	// Parallel assignment with RHS table constructor error (nil/NaN key)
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

	// Assigning a field on a literal expression like ("abc").x = 5 must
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

	// Parallel assignment of >128 locals to pure constant expressions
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

	// Short-circuit logical assignment must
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

	// New #2 (P1): Parallel assignment `t, t.x = f()` vs `t.x, t = f()` must match Lua 5.1 check_conflict.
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

	// New #7 (P2): Parallel assignment of 130 locals to pure constant comparisons and #("a".."b").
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
}

func TestCompilerControlFlowAndLimits(t *testing.T) {
	// patchCode OP_JMP chain across backward already-patched jumps & OP_TFORLOOP JMP preservation.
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

	// New #1 (P1): Compiler must return *CompileError (not Go panic) when registers exceed 255 / RK range.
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

	// New #8 (P3): FunctionProto gob round-trip must rebuild private constant caches automatically.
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

	// Historical #1 (P1): break exiting nested inner blocks must close captured upvalues in all intermediate blocks.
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

	// Concurrent NewFunctionFromProto on a gob-decoded FunctionProto must be race-free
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

	// EndScope must update DbgLocals by dbgIdx (not register slot) so sequential loops have accurate debug.getlocal names.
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

	// CompileError for >255 upvalues and >131071-inst numeric for loop.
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

	// >131071 labels (43,692 empty ifs) must return *CompileError instead of wrapping to infinite loop.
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
