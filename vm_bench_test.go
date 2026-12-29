package lua

import (
	"context"
	"os"
	"runtime"
	"strings"
	"testing"
)

// benchLuaFunc compiles script, executes it once to define global function "run",
// verifies it runs without error once, and returns the state and function.
func benchLuaFunc(b *testing.B, script string, setup func(L *LState)) (*LState, *LFunction) {
	b.Helper()
	L := NewState()
	if setup != nil {
		setup(L)
	}
	if err := L.DoString(script); err != nil {
		L.Close()
		b.Fatalf("DoString failed: %v", err)
	}
	fn, ok := L.GetGlobal("run").(*LFunction)
	if !ok {
		L.Close()
		b.Fatalf("global 'run' function not found")
	}
	// Warmup & correctness sanity check
	L.Push(fn)
	if err := L.PCall(0, 1, nil); err != nil {
		L.Close()
		b.Fatalf("warmup run failed: %v", err)
	}
	L.Pop(1)
	return L, fn
}

func runBenchLua(b *testing.B, script string, setup func(L *LState)) {
	L, fn := benchLuaFunc(b, script, setup)
	defer L.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		L.Push(fn)
		L.Call(0, 1)
		L.Pop(1)
	}
}

// 1. Numeric loops & arithmetic

func BenchmarkVM_NumericForSum(b *testing.B) {
	runBenchLua(b, `
		function run()
			local s = 0
			for i = 1, 10000 do
				s = s + i
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_NumericArith(b *testing.B) {
	runBenchLua(b, `
		function run()
			local a, b, c = 1.5, 2.25, 3.75
			local s = 0
			for i = 1, 5000 do
				local x = (a * b + c) - (-a / 2.0) + (i % 7)
				s = s + x
				a = a + 0.001
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_NumericForWithContext(b *testing.B) {
	runBenchLua(b, `
		function run()
			local s = 0
			for i = 1, 10000 do
				s = s + i
			end
			return s
		end
	`, func(L *LState) {
		L.SetContext(context.Background())
	})
}

// 2. Recursion & intensive function calls

func BenchmarkVM_Fib20(b *testing.B) {
	runBenchLua(b, `
		local function fib(n)
			if n < 2 then return n end
			return fib(n - 1) + fib(n - 2)
		end
		function run()
			return fib(20)
		end
	`, nil)
}

func BenchmarkVM_CallDense(b *testing.B) {
	runBenchLua(b, `
		local function add(a, b)
			return a + b
		end
		function run()
			local s = 0
			for i = 1, 2000 do
				s = add(s, i)
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_TailCall(b *testing.B) {
	runBenchLua(b, `
		local function countdown(n, acc)
			if n <= 0 then return acc end
			return countdown(n - 1, acc + n)
		end
		function run()
			return countdown(1000, 0)
		end
	`, nil)
}

func BenchmarkVM_ClosureUpvalue(b *testing.B) {
	runBenchLua(b, `
		local function makeCounter()
			local n = 0
			return function(d)
				n = n + d
				return n
			end
		end
		local inc = makeCounter()
		function run()
			local s = 0
			for i = 1, 2000 do
				s = inc(1)
			end
			return s
		end
	`, nil)
}

// 3. Small table field read/write & creation

func BenchmarkVM_SmallTableFields(b *testing.B) {
	runBenchLua(b, `
		local p = { x = 1.0, y = 2.0, z = 3.0, vx = 0.5, vy = 0.25, vz = 0.125 }
		function run()
			for i = 1, 2000 do
				p.x = p.x + p.vx
				p.y = p.y + p.vy
				p.z = p.z + p.vz
			end
			return p.x + p.y + p.z
		end
	`, nil)
}

func BenchmarkVM_TableCreatePopulate(b *testing.B) {
	runBenchLua(b, `
		function run()
			local s = 0
			for i = 1, 500 do
				local t = { x = i, y = i + 1, z = i + 2, tag = "item" }
				s = s + t.x + t.y + t.z
			end
			return s
		end
	`, nil)
}

// 4. Array read/write

func BenchmarkVM_ArrayReadWrite(b *testing.B) {
	runBenchLua(b, `
		local a = {}
		for i = 1, 1000 do a[i] = i end
		function run()
			local s = 0
			local n = #a
			for i = 1, n do
				local v = a[i]
				a[i] = v + 1
				s = s + v
			end
			return s
		end
	`, nil)
}

// 5. pairs / ipairs iteration

func BenchmarkVM_Pairs(b *testing.B) {
	runBenchLua(b, `
		local t = {}
		for i = 1, 64 do
			t["key_" .. i] = i
		end
		function run()
			local s = 0
			for r = 1, 50 do
				for k, v in pairs(t) do
					s = s + v
				end
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_IPairs(b *testing.B) {
	runBenchLua(b, `
		local a = {}
		for i = 1, 1000 do a[i] = i end
		function run()
			local s = 0
			for i, v in ipairs(a) do
				s = s + v
			end
			return s
		end
	`, nil)
}

// 6. Metatable access

func BenchmarkVM_MetatableIndex(b *testing.B) {
	runBenchLua(b, `
		local Vec = {}
		Vec.__index = Vec
		function Vec:dot(other)
			return self.x * other.x + self.y * other.y
		end
		local v1 = setmetatable({ x = 3.0, y = 4.0 }, Vec)
		local v2 = setmetatable({ x = 1.5, y = 2.5 }, Vec)
		function run()
			local s = 0
			for i = 1, 1000 do
				s = s + v1:dot(v2)
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_MetatableAdd(b *testing.B) {
	runBenchLua(b, `
		local mt = {}
		mt.__add = function(a, b)
			return setmetatable({ x = a.x + b.x, y = a.y + b.y }, mt)
		end
		local a = setmetatable({ x = 1.0, y = 2.0 }, mt)
		local b = setmetatable({ x = 3.0, y = 4.0 }, mt)
		function run()
			local c = a
			for i = 1, 500 do
				c = c + b
			end
			return c.x
		end
	`, nil)
}

// 7. String, math, and builtin stdlib calls

func BenchmarkVM_MathCalls(b *testing.B) {
	runBenchLua(b, `
		local floor, abs, sqrt, min, max = math.floor, math.abs, math.sqrt, math.min, math.max
		function run()
			local s = 0
			for i = 1, 1000 do
				local x = sqrt(i)
				s = s + floor(x) + abs(-x) + min(x, 10) + max(x, 5)
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_StringOps(b *testing.B) {
	runBenchLua(b, `
		local byte, sub, len = string.byte, string.sub, string.len
		local base = "abcdefghijklmnopqrstuvwxyz0123456789"
		function run()
			local s = 0
			for i = 1, 500 do
				local p = sub(base, 5, 20)
				if p < "z" then
					s = s + byte(p, 1) + len(p) + #p
				end
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_BuiltinCalls(b *testing.B) {
	runBenchLua(b, `
		local t = { a = 10, b = 20 }
		function run()
			local s = 0
			for i = 1, 1000 do
				if type(t) == "table" then
					local v = rawget(t, "a")
					rawset(t, "b", v + i)
					s = s + tonumber(v) + select("#", 1, 2, 3)
				end
			end
			return s
		end
	`, nil)
}

// 8. Go <-> Lua boundary calls

func BenchmarkVM_LuaCallsGo(b *testing.B) {
	runBenchLua(b, `
		function run()
			local s = 0
			for i = 1, 1000 do
				s = goAdd(s, i)
			end
			return s
		end
	`, func(L *LState) {
		L.SetGlobal("goAdd", L.NewFunction(func(L *LState) int {
			a := L.ToNumber(1)
			c := L.ToNumber(2)
			L.Push(a + c)
			return 1
		}))
	})
}

func BenchmarkVM_GoCallsLua(b *testing.B) {
	L := NewState()
	defer L.Close()
	if err := L.DoString(`
		function luaAdd(a, b)
			return a + b
		end
	`); err != nil {
		b.Fatal(err)
	}
	fn := L.GetGlobal("luaAdd").(*LFunction)
	b.ReportAllocs()
	b.ResetTimer()
	var sum LNumber
	for i := 0; i < b.N; i++ {
		L.Push(fn)
		L.Push(LNumber(i))
		L.Push(LNumber(1))
		L.Call(2, 1)
		sum += L.ToNumber(-1)
		L.Pop(1)
	}
	_ = sum
}

// 9. Unboxed fast-path Go <-> Lua APIs (PushNumber / GetNumber)

func BenchmarkGoAPI_LuaCallsGoUnboxed(b *testing.B) {
	runBenchLua(b, `
		function run()
			local s = 0
			for i = 1, 1000 do
				s = goAddFast(s, i)
			end
			return s
		end
	`, func(L *LState) {
		L.SetGlobal("goAddFast", L.NewFunction(func(L *LState) int {
			a, _ := L.GetNumber(1)
			c, _ := L.GetNumber(2)
			L.PushNumber(a + c)
			return 1
		}))
	})
}

func BenchmarkGoAPI_GoCallsLuaUnboxed(b *testing.B) {
	L := NewState()
	defer L.Close()
	if err := L.DoString(`
		function luaAdd(a, b)
			return a + b
		end
	`); err != nil {
		b.Fatal(err)
	}
	fn := L.GetGlobal("luaAdd").(*LFunction)
	b.ReportAllocs()
	b.ResetTimer()
	var sum LNumber
	for i := 0; i < b.N; i++ {
		L.Push(fn)
		L.PushNumber(LNumber(i))
		L.PushNumber(1)
		L.Call(2, 1)
		v, _ := L.GetNumber(-1)
		sum += v
		L.Pop(1)
	}
	_ = sum
}

// 10. Shape IC, record construction, and open-upvalue return microbenchmarks

func BenchmarkVM_OpenUpvalueReturn(b *testing.B) {
	runBenchLua(b, `
		local function leaf(a, b)
			return a + b
		end
		function run()
			local u1, u2, u3, u4, u5, u6, u7, u8 = 1, 2, 3, 4, 5, 6, 7, 8
			local u9, u10, u11, u12, u13, u14, u15, u16 = 9, 10, 11, 12, 13, 14, 15, 16
			local function keep()
				return u1+u2+u3+u4+u5+u6+u7+u8+u9+u10+u11+u12+u13+u14+u15+u16
			end
			local s = keep()
			for i = 1, 2000 do
				s = s + leaf(i, 1)
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_ShapeMonoInstances(b *testing.B) {
	runBenchLua(b, `
		local bodies = {
			{ x = 1.0, y = 2.0, z = 3.0, vx = 0.1, vy = 0.2, vz = 0.3, mass = 1.0 },
			{ x = 4.0, y = 5.0, z = 6.0, vx = 0.4, vy = 0.5, vz = 0.6, mass = 2.0 },
			{ x = 7.0, y = 8.0, z = 9.0, vx = 0.7, vy = 0.8, vz = 0.9, mass = 3.0 },
			{ x = 1.5, y = 2.5, z = 3.5, vx = 0.2, vy = 0.3, vz = 0.4, mass = 4.0 },
			{ x = 4.5, y = 5.5, z = 6.5, vx = 0.5, vy = 0.6, vz = 0.7, mass = 5.0 },
		}
		function run()
			local s = 0
			for iter = 1, 400 do
				for i = 1, 5 do
					local b = bodies[i]
					b.x = b.x + b.vx
					b.y = b.y + b.vy
					b.z = b.z + b.vz
					s = s + b.x + b.y + b.z + b.mass
				end
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_ShapePoly2(b *testing.B) {
	runBenchLua(b, `
		local items = {
			{ x = 1.0, y = 2.0 },
			{ a = 0, b = 0, x = 3.0, y = 4.0 },
			{ x = 5.0, y = 6.0 },
			{ a = 0, b = 0, x = 7.0, y = 8.0 },
		}
		function run()
			local s = 0
			for iter = 1, 500 do
				for i = 1, 4 do
					local it = items[i]
					it.x = it.x + 1
					s = s + it.x + it.y
				end
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_ShapeOptionalNil(b *testing.B) {
	runBenchLua(b, `
		local ents = {
			{ x = 1.0, y = 2.0, hp = 100, target = nil },
			{ x = 3.0, y = 4.0, hp = 200, target = nil },
			{ x = 5.0, y = 6.0, hp = 300, target = nil },
			{ x = 7.0, y = 8.0, hp = 400, target = nil },
		}
		function run()
			local s = 0
			for iter = 1, 500 do
				for i = 1, 4 do
					local e = ents[i]
					e.x = e.x + 1
					e.y = e.y + 1
					s = s + e.x + e.y + e.hp
				end
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_ShapePairsMixed(b *testing.B) {
	runBenchLua(b, `
		local t = { a = 1, b = 2, c = 3, d = 4, e = 5, f = 6, g = 7, h = 8 }
		for i = 1, 8 do t[i] = i end
		function run()
			local s = 0
			for iter = 1, 200 do
				for _, v in pairs(t) do
					s = s + v
				end
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_RecordConst(b *testing.B) {
	runBenchLua(b, `
		function run()
			local s = 0
			for i = 1, 500 do
				local t = { x = 1.0, y = 2.0, z = 3.0, tag = "item" }
				s = s + t.x + t.y + t.z
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_ShapeMissingField(b *testing.B) {
	runBenchLua(b, `
		local items = {
			{ x = 1, y = 2, z = 3, w = 4 },
			{ a = 1, b = 2, c = 3, d = 4 },
		}
		function run()
			local s = 0
			for iter = 1, 1000 do
				local o1 = items[1]
				local o2 = items[2]
				if o1.override then s = s + 1 end
				if o2.override then s = s + 1 end
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_ShapeOptionalNilRead(b *testing.B) {
	runBenchLua(b, `
		local ents = {
			{ x = 1.0, y = 2.0, hp = 100, target = nil },
			{ x = 3.0, y = 4.0, hp = 200, target = nil },
			{ x = 5.0, y = 6.0, hp = 300, target = nil },
			{ x = 7.0, y = 8.0, hp = 400, target = nil },
		}
		function run()
			local s = 0
			for iter = 1, 500 do
				for i = 1, 4 do
					local e = ents[i]
					if e.target then s = s + 1 end
					s = s + e.x
				end
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_MissingFieldMixedPositive(b *testing.B) {
	runBenchLua(b, `
		local items = {
			{ x = 1, a = 1 },
			{ x = 2, b = 2 },
			{ m = 3, c = 3 },
			{ n = 4, d = 4 },
		}
		local function getX(o)
			return o.x or 0
		end
		function run()
			local s = 0
			for iter = 1, 500 do
				for i = 1, 4 do
					s = s + getX(items[i])
				end
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_RecordPartialConst(b *testing.B) {
	runBenchLua(b, `
		function run()
			local s = 0
			for i = 1, 500 do
				local t = { tag = "item", kind = 7, active = true, x = i, y = i + 1, z = i + 2 }
				s = s + t.x + t.y + t.z + t.kind
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_PostConstructAddField(b *testing.B) {
	runBenchLua(b, `
		function run()
			local s = 0
			for i = 1, 500 do
				local t = { x = i, y = i + 1 }
				t.z = i + 2
				s = s + t.x + t.y + t.z
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_ImperativeTable3(b *testing.B) {
	runBenchLua(b, `
		function run()
			local s = 0
			for i = 1, 500 do
				local t = {}
				t.x = i
				t.y = i + 1
				t.z = i + 2
				s = s + t.x + t.y + t.z
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_ImperativeTable4(b *testing.B) {
	runBenchLua(b, `
		function run()
			local s = 0
			for i = 1, 500 do
				local t = {}
				t.x = i
				t.y = i + 1
				t.z = i + 2
				t.w = i + 3
				s = s + t.x + t.y + t.z + t.w
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_ImperativeMultiInstanceRead(b *testing.B) {
	runBenchLua(b, `
		local items = {}
		for i = 1, 64 do
			local t = {}
			t.x = i
			t.y = i + 1
			t.z = i + 2
			items[i] = t
		end
		function run()
			local s = 0
			for iter = 1, 40 do
				for i = 1, 64 do
					local t = items[i]
					s = s + t.x + t.y + t.z
				end
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_ClosureAfterShapePool(b *testing.B) {
	runBenchLua(b, `
		local seed = {}
		seed.x = 1
		local function make(v)
			return function()
				return { x = v, y = 1 }
			end
		end
		function run()
			local last
			for i = 1, 1000 do
				last = make(i)
			end
			return last
		end
	`, nil)
}

func BenchmarkVM_TransitionMixedOverwrite(b *testing.B) {
	runBenchLua(b, `
		local function setX(o, v)
			o.x = v
		end
		local existing = { x = 1 }
		function run()
			for i = 1, 500 do
				setX(existing, i)
				setX({}, i)
			end
			return existing.x
		end
	`, nil)
}

func BenchmarkVM_OwnNilMixedPositive(b *testing.B) {
	runBenchLua(b, `
		local items = {
			{ x = 1 },
			{ a = 1, x = 2 },
			{ x = nil, b = 1 },
			{ x = nil, c = 1 },
		}
		function run()
			local s = 0
			for iter = 1, 500 do
				for j = 1, 4 do
					s = s + (items[j].x or 0)
				end
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_DictMixedMissing(b *testing.B) {
	runBenchLua(b, `
		local d = { [false] = true }
		d.x = 1
		local m = { a = 1, b = 2 }
		local items = { d, m }
		function run()
			local s = 0
			for iter = 1, 1000 do
				for j = 1, 2 do
					s = s + (items[j].x or 0)
				end
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_TransitionAfterOverwrite(b *testing.B) {
	runBenchLua(b, `
		local function setZ(o, i)
			o.z = i
		end
		setZ({ x = 1, y = 1, z = 1 }, 1)
		function run()
			local s = 0
			for i = 1, 500 do
				local t = { x = i, y = i }
				setZ(t, i)
				s = s + t.z
			end
			return s
		end
	`, nil)
}

// 11. 2-way Proto IC, global fast path, mixed & non-self metatable benchmarks

func BenchmarkVM_OOPPoly2(b *testing.B) {
	runBenchLua(b, `
		local A = {}
		A.__index = A
		function A:step(v) return self.x + v end
		local B = {}
		B.__index = B
		function B:step(v) return self.y + v end
		local items = {
			setmetatable({ x = 1 }, A),
			setmetatable({ a = 0, y = 2 }, B),
			setmetatable({ x = 3 }, A),
			setmetatable({ a = 0, y = 4 }, B),
		}
		function run()
			local s = 0
			for iter = 1, 250 do
				for i = 1, 4 do
					s = s + items[i]:step(i)
				end
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_OOPPoly2Skewed(b *testing.B) {
	runBenchLua(b, `
		local A = {}
		A.__index = A
		function A:step(v) return self.x + v end
		local B = {}
		B.__index = B
		function B:step(v) return self.y + v end
		local items = {
			setmetatable({ x = 1 }, A),
			setmetatable({ a = 0, y = 2 }, B),
			setmetatable({ a = 0, y = 3 }, B),
			setmetatable({ a = 0, y = 4 }, B),
			setmetatable({ a = 0, y = 5 }, B),
		}
		function run()
			local s = 0
			for iter = 1, 200 do
				for i = 1, 5 do
					s = s + items[i]:step(i)
				end
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_ProtoGetKS(b *testing.B) {
	runBenchLua(b, `
		local M = { DEFAULT_SPEED = 42, SCALE = 3 }
		M.__index = M
		local o = setmetatable({ x = 1, y = 2 }, M)
		function run()
			local s = 0
			for i = 1, 1000 do
				s = s + o.DEFAULT_SPEED + o.SCALE
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_GlobalReadWrite(b *testing.B) {
	runBenchLua(b, `
		gx, gy, gz = 1, 2, 3
		function run()
			for i = 1, 2000 do
				gx = gx + gy
				gy = gy + gz
				gz = gz + 1
			end
			return gz
		end
	`, nil)
}

func BenchmarkVM_MixedOwnProto(b *testing.B) {
	runBenchLua(b, `
		local M = {}
		M.__index = M
		function M:eval() return 1 end
		local a = setmetatable({ x = 1 }, M)
		local b = { x = 2, eval = function(self) return 2 end }
		local function invoke(o) return o:eval() end
		function run()
			local s = 0
			for i = 1, 500 do
				s = s + invoke(a) + invoke(b)
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_FuncIndex(b *testing.B) {
	runBenchLua(b, `
		local mt = { __index = function(t, k) return 7 end }
		local o = setmetatable({ x = 1 }, mt)
		function run()
			local s = 0
			for i = 1, 1000 do
				s = s + o.missing
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_NonSelfTableIndex(b *testing.B) {
	runBenchLua(b, `
		local proto = { val = 11 }
		local mt = { __index = proto }
		local o = setmetatable({ x = 1 }, mt)
		function run()
			local s = 0
			for i = 1, 1000 do
				s = s + o.val
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_InheritanceChain(b *testing.B) {
	runBenchLua(b, `
		local Base = {}
		Base.__index = Base
		function Base:eval() return self.x + 1 end
		local Sub = setmetatable({}, Base)
		Sub.__index = Sub
		local o = setmetatable({ x = 5 }, Sub)
		function run()
			local s = 0
			for i = 1, 1000 do
				s = s + o:eval()
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_NewIndexOnly(b *testing.B) {
	runBenchLua(b, `
		local mt = { __newindex = function(t, k, v) rawset(t, k, v) end }
		local o = setmetatable({ x = 1 }, mt)
		function run()
			local s = 0
			for i = 1, 1000 do
				if o.missing then s = s + 1 end
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_MixedProtoDict1to4(b *testing.B) {
	runBenchLua(b, `
		local M = {}
		M.__index = M
		function M:eval() return 1 end
		local p = setmetatable({ x = 1 }, M)
		local d = { [false] = 2 }
		d.eval = function(self) return 2 end
		local items = { p, d, d, d, d }
		function run()
			local s = 0
			for iter = 1, 200 do
				for i = 1, 5 do
					s = s + items[i]:eval()
				end
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_MixedProtoDict4to4(b *testing.B) {
	runBenchLua(b, `
		local M = {}
		M.__index = M
		function M:eval() return 1 end
		local p = setmetatable({ x = 1 }, M)
		local d = { [false] = 2 }
		d.eval = function(self) return 2 end
		local items = { p, p, p, p, d, d, d, d }
		function run()
			local s = 0
			for iter = 1, 125 do
				for i = 1, 8 do
					s = s + items[i]:eval()
				end
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_SameShapeMixedIndex(b *testing.B) {
	runBenchLua(b, `
		local M = { x = 1, __index = nil }
		M.__index = M
		local N = { x = 2, __index = { x = 42 } }
		local p = setmetatable({ a = 1 }, M)
		local d = setmetatable({ a = 2 }, N)
		local items = { p, d, p, d }
		local function get(o) return o.x end
		function run()
			local s = 0
			for iter = 1, 250 do
				for i = 1, 4 do
					s = s + get(items[i])
				end
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_SameShapeMixedIndex1to4(b *testing.B) {
	runBenchLua(b, `
		local M = { x = 1, __index = nil }
		M.__index = M
		local N = { x = 2, __index = { x = 42 } }
		local p = setmetatable({ a = 1 }, M)
		local d = setmetatable({ a = 2 }, N)
		local items = { p, d, d, d, d }
		local function get(o) return o.x end
		function run()
			local s = 0
			for iter = 1, 200 do
				for i = 1, 5 do
					s = s + get(items[i])
				end
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_GenericForFieldIPairs(b *testing.B) {
	runBenchLua(b, `
		local node = { children = { 1, 2, 3, 4 } }
		function run()
			local s = 0
			for iter = 1, 1000 do
				for _, v in ipairs(node.children) do
					s = s + v
				end
			end
			return s
		end
		assert(run() == 10000)
	`, nil)
}

func BenchmarkVM_CallMultiRet2(b *testing.B) {
	runBenchLua(b, `
		local function pair(a, b)
			return a + 1, b + 2
		end
		function run()
			local x, y = 0, 0
			for i = 1, 1000 do
				x, y = pair(x, y)
			end
			return x + y
		end
		assert(run() == 3000)
	`, nil)
}

func BenchmarkVM_CallMultiRet3(b *testing.B) {
	runBenchLua(b, `
		local function vsub(a, b)
			return a[1] - b[1], a[2] - b[2], a[3] - b[3]
		end
		local p = { 3.5, 4.5, 5.5 }
		local q = { 1.2, 2.3, 3.4 }
		function run()
			local s = 0
			for i = 1, 1000 do
				local vx, vy, vz = vsub(p, q)
				s = s + vx + vy + vz
			end
			return s
		end
		assert(math.abs(run() - 6600) < 1e-6)
	`, nil)
}

func BenchmarkVM_NewThread(b *testing.B) {
	L := NewState()
	defer L.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = L.NewThread()
	}
}

func BenchmarkVM_CoroResumeYield(b *testing.B) {
	runBenchLua(b, `
		local resume, yield = coroutine.resume, coroutine.yield
		local co = coroutine.create(function(v)
			while true do
				v = yield(v + 1)
			end
		end)
		function run()
			local v = 0
			local ok
			for i = 1, 1000 do
				ok, v = resume(co, v)
			end
			return v
		end
		assert(run() == 1000)
	`, nil)
}

func BenchmarkVM_UnpackStrChar2074(b *testing.B) {
	runBenchLua(b, `
		local unpack, char = unpack, string.char
		local buf = {}
		for i = 1, 2074 do buf[i] = 65 + (i % 26) end
		function run()
			local s = char(unpack(buf, 1, 2074))
			return #s
		end
		assert(run() == 2074)
	`, nil)
}

func BenchmarkVM_ModuloInt(b *testing.B) {
	runBenchLua(b, `
		function run()
			local last = 42
			for i = 1, 5000 do
				last = (last * 3877 + 29573) % 139968
			end
			return last
		end
	`, nil)
}

func BenchmarkVM_ModuloFloatFallback(b *testing.B) {
	runBenchLua(b, `
		function run()
			local last = 42.5
			for i = 1, 2000 do
				last = (last * 3877 + 29573) % 139968.125
			end
			return last
		end
	`, nil)
}

func BenchmarkVM_FileLinesShort(b *testing.B) {
	L := NewState()
	defer L.Close()
	tmp := b.TempDir() + "/lines.txt"
	var sb strings.Builder
	line := strings.Repeat("a", 80) + "\n"
	for i := 0; i < 200; i++ {
		sb.WriteString(line)
	}
	if err := os.WriteFile(tmp, []byte(sb.String()), 0600); err != nil {
		b.Fatal(err)
	}
	L.SetGlobal("bench_lines_path", LString(tmp))
	if err := L.DoString(`
		bench_lines_f = assert(io.open(bench_lines_path, "r"))
		function run()
			assert(bench_lines_f:seek("set", 0))
			local n = 0
			for ln in bench_lines_f:lines() do n = n + #ln end
			return n
		end
		assert(run() == 16000)
	`); err != nil {
		b.Fatal(err)
	}
	defer func() {
		_ = L.DoString(`bench_lines_f:close()`)
	}()
	fn := L.GetGlobal("run")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := L.CallByParam(P{Fn: fn, NRet: 0, Protect: true}); err != nil {
			b.Fatal(err)
		}
	}
}

// 12. Dispatch coverage probes (strings, dynamic keys, #t, pairs variants, NEWTABLE, globals, pow)

func BenchmarkVM_CompareShort(b *testing.B) {
	runBenchLua(b, `
		local a, b, c = "abc", "abd", "ab" .. "c"
		function run()
			local n = 0
			for i = 1, 2000 do
				if a < b and a <= b and a == c then
					n = n + 1
				end
			end
			return n
		end
		assert(run() == 2000)
	`, nil)
}

func BenchmarkVM_DynWrite(b *testing.B) {
	runBenchLua(b, `
		local t = { a = 2, b = 3 }
		local k = "a"
		function run()
			for i = 1, 2000 do
				t[k] = i
			end
			return t[k]
		end
		assert(run() == 2000)
	`, nil)
}

func BenchmarkVM_DynRead(b *testing.B) {
	runBenchLua(b, `
		local t = { a = 2, b = 3 }
		local k = "a"
		function run()
			local s = 0
			for i = 1, 2000 do
				s = s + t[k]
			end
			return s
		end
		assert(run() == 4000)
	`, nil)
}

func BenchmarkVM_ArrayHoleMetaIndex(b *testing.B) {
	runBenchLua(b, `
		local t = setmetatable({ 1, 2, 3, 4 }, { __index = function() return 5 end })
		t[2] = nil
		local k = 2
		function run()
			local s = 0
			for i = 1, 1000 do
				s = s + t[k]
			end
			return s
		end
		assert(run() == 5000)
	`, nil)
}

func BenchmarkVM_ArrayHoleMetaIndexConst(b *testing.B) {
	runBenchLua(b, `
		local t = setmetatable({ 1, 2, 3, 4 }, { __index = function() return 5 end })
		t[2] = nil
		function run()
			local s = 0
			for i = 1, 1000 do
				s = s + t[2]
			end
			return s
		end
		assert(run() == 5000)
	`, nil)
}

func BenchmarkVM_DenseLen(b *testing.B) {
	runBenchLua(b, `
		local t = { 1, 2, 3, 4 }
		function run()
			local s = 0
			for i = 1, 2000 do
				s = s + #t
			end
			return s
		end
		assert(run() == 8000)
	`, nil)
}

func BenchmarkVM_EmptyLen(b *testing.B) {
	runBenchLua(b, `
		local t = {}
		function run()
			local s = 0
			for i = 1, 2000 do
				s = s + #t
			end
			return s
		end
		assert(run() == 0)
	`, nil)
}

func BenchmarkVM_SparseTailLen(b *testing.B) {
	runBenchLua(b, `
		local t = {}
		for i = 1, 64 do t[i] = i end
		for i = 33, 64 do t[i] = nil end
		function run()
			local s = 0
			for i = 1, 1000 do
				s = s + #t
			end
			return s
		end
		assert(run() == 32000)
	`, nil)
}

func BenchmarkVM_MixedIntHashLen(b *testing.B) {
	runBenchLua(b, `
		local t = {}
		t[64] = 64
		for i = 1, 63 do t[i] = i end
		assert(#t == 64)
		function run()
			local s = 0
			for i = 1, 1000 do
				s = s + #t
			end
			return s
		end
		assert(run() == 64000)
	`, nil)
}

func BenchmarkVM_MetaLen(b *testing.B) {
	runBenchLua(b, `
		local t = setmetatable({ 1, 2, 3 }, { __len = function() return 9 end })
		function run()
			local s = 0
			for i = 1, 1000 do
				s = s + #t
			end
			return s
		end
		assert(run() == 9000)
	`, nil)
}

func BenchmarkVM_PairsDense(b *testing.B) {
	runBenchLua(b, `
		local t = {}
		for i = 1, 2000 do t[i] = i end
		function run()
			local s = 0
			for k, v in pairs(t) do
				s = s + v
			end
			return s
		end
		assert(run() == 2001000)
	`, nil)
}

func BenchmarkVM_PairsSmallRecord(b *testing.B) {
	runBenchLua(b, `
		local t = { x = 1, y = 2, z = 3 }
		function run()
			local s = 0
			for i = 1, 500 do
				for k, v in pairs(t) do
					s = s + v
				end
			end
			return s
		end
		assert(run() == 3000)
	`, nil)
}

func BenchmarkVM_Pairs1Var(b *testing.B) {
	runBenchLua(b, `
		local t = {}
		for i = 1, 1000 do t[i] = i end
		function run()
			local n = 0
			for k in pairs(t) do
				n = n + 1
			end
			return n
		end
		assert(run() == 1000)
	`, nil)
}

func BenchmarkVM_PairsKeyDict(b *testing.B) {
	runBenchLua(b, `
		local t = {}
		for i = 1, 64 do t["key_" .. i] = i end
		function run()
			local n = 0
			for r = 1, 50 do
				for k in pairs(t) do
					n = n + 1
				end
			end
			return n
		end
		assert(run() == 3200)
	`, nil)
}

func BenchmarkVM_PairsSparseTailMixed(b *testing.B) {
	runBenchLua(b, `
		local t = { tag = 1 }
		for i = 1, 4096 do t[i] = i end
		for i = 2, 4096 do t[i] = nil end
		function run()
			local s = 0
			for r = 1, 20 do
				for k, v in pairs(t) do
					s = s + v
				end
			end
			return s
		end
		assert(run() == 40)
	`, nil)
}

func BenchmarkVM_NewTableEmpty(b *testing.B) {
	L, fn := benchLuaFunc(b, `
		function run()
			local n = 0
			for i = 1, 500 do
				local t = {}
				if t then n = n + 1 end
			end
			return n
		end
		assert(run() == 500)
	`, nil)
	defer L.Close()
	if !protoHasOpcode(fn.Proto, OP_NEWTABLE) {
		b.Fatalf("expected OP_NEWTABLE in NewTableEmpty")
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		L.Push(fn)
		L.Call(0, 1)
		L.Pop(1)
	}
}

func BenchmarkVM_NewTableArray(b *testing.B) {
	L, fn := benchLuaFunc(b, `
		function run()
			local s = 0
			for i = 1, 500 do
				local t = { i, i + 1, i + 2, i + 3 }
				s = s + t[1]
			end
			return s
		end
		assert(run() == 125250)
	`, nil)
	defer L.Close()
	if !protoHasOpcode(fn.Proto, OP_NEWTABLE) {
		b.Fatalf("expected OP_NEWTABLE in NewTableArray")
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		L.Push(fn)
		L.Call(0, 1)
		L.Pop(1)
	}
}

func BenchmarkVM_NewTableDynamicKey(b *testing.B) {
	L, fn := benchLuaFunc(b, `
		local k = "dyn"
		function run()
			local s = 0
			for i = 1, 500 do
				local t = { [k] = i }
				s = s + t[k]
			end
			return s
		end
		assert(run() == 125250)
	`, nil)
	defer L.Close()
	if !protoHasOpcode(fn.Proto, OP_NEWTABLE) {
		b.Fatalf("expected OP_NEWTABLE in NewTableDynamicKey")
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		L.Push(fn)
		L.Call(0, 1)
		L.Pop(1)
	}
}

func BenchmarkVM_GlobalChurn(b *testing.B) {
	runBenchLua(b, `
		function run()
			local s = 0
			for i = 1, 1000 do
				churn_g = i
				s = s + churn_g
				churn_g = nil
			end
			return s
		end
		assert(run() == 500500)
	`, nil)
}

func BenchmarkVM_GlobalMissing(b *testing.B) {
	runBenchLua(b, `
		function run()
			local n = 0
			for i = 1, 2000 do
				if never_defined_global == nil then
					n = n + 1
				end
			end
			return n
		end
		assert(run() == 2000)
	`, nil)
}

func BenchmarkVM_PowerTwo(b *testing.B) {
	runBenchLua(b, `
		function run()
			local s = 0
			for i = 1, 2000 do
				s = s + (i ^ 2)
			end
			return s
		end
		assert(run() == 2668667000)
	`, nil)
}

func BenchmarkVM_PowerGeneral(b *testing.B) {
	runBenchLua(b, `
		function run()
			local s = 0
			for i = 1, 1000 do
				s = s + ((i + 0.5) ^ 1.35)
			end
			return s
		end
		assert(run() > 0)
	`, nil)
}

func BenchmarkVM_MetaOnlyFast(b *testing.B) {
	runBenchLua(b, `
		local proto = { val = 11 }
		local mt = { __index = proto }
		local a = setmetatable({ x = 1, val = nil }, mt)
		local b = setmetatable({ y = 2, val = 7 }, mt)
		local function readVal(o)
			return o.val
		end
		function run()
			local s = 0
			for i = 1, 1000 do
				s = s + readVal(a) + readVal(b)
			end
			return s
		end
		assert(run() == 18000)
	`, nil)
}

func BenchmarkVM_NumberPtrOverwrite(b *testing.B) {
	L := NewState()
	defer L.Close()
	L.SetTop(64)
	slots := L.reg.array[:64:64]
	tb := newLTable(0, 0)
	tvTb := valTable(tb)
	var hits int
	for i := range slots {
		slots[i] = tvTb
	}
	for i := range slots {
		if slots[i].ptr != nil {
			hits++
		}
		setSlotNumber(&slots[i], LNumber(i))
	}
	if hits != len(slots) {
		b.Fatalf("expected 100%% ptr overwrite hit rate, got %d/%d", hits, len(slots))
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := range slots {
			slots[j] = tvTb
			setSlotNumber(&slots[j], LNumber(j))
		}
	}
	b.StopTimer()
	if !slots[63].isNumber() || slots[63].number() != 63 || slots[63].ptr != nil {
		b.Fatalf("unexpected final slot state: %+v", slots[63])
	}
	runtime.KeepAlive(L)
}

func BenchmarkVM_BoolArraySieve(b *testing.B) {
	runBenchLua(b, `
		local m = 20000
		local p = {}
		function run()
			for i = 2, m do p[i] = true end
			local count = 0
			for i = 2, m do
				if p[i] then
					for k = i + i, m, i do p[k] = false end
					count = count + 1
				end
			end
			return count
		end
		assert(run() == 2262)
	`, nil)
}

func BenchmarkVM_NumArrayGrow(b *testing.B) {
	runBenchLua(b, `
		function run()
			local a = {}
			for i = 1, 10000 do
				a[i] = i * 0.5
			end
			return a[10000]
		end
		assert(run() == 5000)
	`, nil)
}

func BenchmarkVM_AnyArrayReadWrite(b *testing.B) {
	runBenchLua(b, `
		local a = {}
		for i = 1, 1000 do a[i] = { x = i } end
		function run()
			local s = 0
			for i = 1, 1000 do
				local o = a[i]
				a[i] = o
				s = s + o.x
			end
			return s
		end
		assert(run() == 500500)
	`, nil)
}

func BenchmarkVM_NumArraySort(b *testing.B) {
	runBenchLua(b, `
		local src = {}
		local x = 12345
		for i = 1, 1000 do
			x = (x * 16807) % 2147483647
			src[i] = x - 1073741824
		end
		local buf = {}
		for i = 1, 1000 do buf[i] = src[i] end
		function run()
			for i = 1, 1000 do buf[i] = src[i] end
			table.sort(buf)
			return buf[1]
		end
	`, nil)
}

func BenchmarkVM_AnyRefilledNumArraySort(b *testing.B) {
	runBenchLua(b, `
		local src = {}
		local x = 12345
		for i = 1, 1000 do
			x = (x * 16807) % 2147483647
			src[i] = x - 1073741824
		end
		local buf = { "temporary" }
		for i = 1, 1000 do buf[i] = src[i] end
		function run()
			for i = 1, 1000 do buf[i] = src[i] end
			table.sort(buf)
			return buf[1]
		end
	`, nil)
}

func BenchmarkVM_DenseStringSort(b *testing.B) {
	runBenchLua(b, `
		local src = {}
		local x = 54321
		for i = 1, 500 do
			x = (x * 16807) % 2147483647
			src[i] = string.format("k_%08x", x)
		end
		local buf = {}
		for i = 1, 500 do buf[i] = src[i] end
		function run()
			for i = 1, 500 do buf[i] = src[i] end
			table.sort(buf)
			return buf[1]
		end
	`, nil)
}

func BenchmarkVM_CustomSortNumArray(b *testing.B) {
	runBenchLua(b, `
		local src = {}
		local x = 12345
		for i = 1, 1000 do
			x = (x * 16807) % 2147483647
			src[i] = x - 1073741824
		end
		local buf = {}
		for i = 1, 1000 do buf[i] = src[i] end
		local cmp = function(a, b) return a < b end
		function run()
			for i = 1, 1000 do buf[i] = src[i] end
			table.sort(buf, cmp)
			return buf[1]
		end
		run()
		for i = 1, 999 do assert(buf[i] <= buf[i + 1]) end
	`, nil)
}

func BenchmarkVM_CustomSortObjectArray(b *testing.B) {
	runBenchLua(b, `
		local src = {}
		local x = 54321
		for i = 1, 1000 do
			x = (x * 16807) % 2147483647
			src[i] = { x = x - 1073741824 }
		end
		local buf = {}
		for i = 1, 1000 do buf[i] = src[i] end
		local cmp = function(a, b) return a.x < b.x end
		function run()
			for i = 1, 1000 do buf[i] = src[i] end
			table.sort(buf, cmp)
			return buf[1].x
		end
		run()
		for i = 1, 999 do assert(buf[i].x <= buf[i + 1].x) end
	`, nil)
}

func BenchmarkVM_NewTableBoolArray(b *testing.B) {
	runBenchLua(b, `
		function run()
			local c = 0
			for i = 1, 500 do
				local t = { true, false, true, false }
				if t[1] then c = c + 1 end
			end
			return c
		end
		assert(run() == 500)
	`, nil)
}

func BenchmarkVM_NewTableMixedArray(b *testing.B) {
	runBenchLua(b, `
		function run()
			local c = 0
			for i = 1, 500 do
				local t = { i, "x", true, i + 1 }
				c = c + t[1]
			end
			return c
		end
		assert(run() == 125250)
	`, nil)
}

func BenchmarkVM_MixedArrayUpgradeAt51(b *testing.B) {
	var sb strings.Builder
	sb.WriteString("function run()\n  local t = {")
	for i := 1; i <= 50; i++ {
		sb.WriteString("1,")
	}
	sb.WriteString(`"x",`)
	for i := 52; i <= 1000; i++ {
		sb.WriteString("2,")
	}
	sb.WriteString("}\n  return #t\nend\nassert(run() == 1000)")
	runBenchLua(b, sb.String(), nil)
}

func BenchmarkVM_MixedArrayUpgradeAt501(b *testing.B) {
	var sb strings.Builder
	sb.WriteString("function run()\n  local t = {")
	for i := 1; i <= 500; i++ {
		sb.WriteString("1,")
	}
	sb.WriteString(`"x",`)
	for i := 502; i <= 1000; i++ {
		sb.WriteString("2,")
	}
	sb.WriteString("}\n  return #t\nend\nassert(run() == 1000)")
	runBenchLua(b, sb.String(), nil)
}

func BenchmarkVM_LargeMixedConstructor(b *testing.B) {
	var sb strings.Builder
	sb.WriteString("function run()\n  local t = {")
	for i := 1; i <= 50; i++ {
		sb.WriteString("1,")
	}
	sb.WriteString(`"mix",`)
	for i := 52; i <= 4000; i++ {
		sb.WriteString("2,")
	}
	sb.WriteString("}\n  return #t\nend\nassert(run() == 4000)")
	runBenchLua(b, sb.String(), nil)
}

func BenchmarkVM_UnpackNumArray(b *testing.B) {
	runBenchLua(b, `
		local a = {}
		for i = 1, 100 do a[i] = i end
		local function sum5(x1, x2, x3, x4, x5) return x1 + x2 + x3 + x4 + x5 end
		function run()
			local s = 0
			for i = 1, 500 do
				s = s + sum5(unpack(a, 1, 5))
			end
			return s
		end
		assert(run() == 7500)
	`, nil)
}

func BenchmarkVM_SmallArrayGrow(b *testing.B) {
	runBenchLua(b, `
		function run()
			local s = 0
			for i = 1, 500 do
				local a = { i }
				a[2] = i + 1
				a[3] = i + 2
				s = s + a[3]
			end
			return s
		end
		assert(run() == 126250)
	`, nil)
}

func BenchmarkVM_ExplicitReserveFill(b *testing.B) {
	L := NewState()
	defer L.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tb := L.CreateTable(4096, 0)
		for j := 1; j <= 4096; j++ {
			tb.RawSetInt(j, LNumber(j))
		}
	}
}

func BenchmarkVM_NumToAnyUpgrade(b *testing.B) {
	runBenchLua(b, `
		function run()
			local a = {}
			for i = 1, 4096 do a[i] = i end
			a[1] = "str"
			return a[4096]
		end
		assert(run() == 4096)
	`, nil)
}

func BenchmarkVM_BoolToAnyUpgrade(b *testing.B) {
	runBenchLua(b, `
		function run()
			local a = {}
			for i = 1, 4096 do a[i] = true end
			a[1] = "str"
			return a[4096]
		end
		assert(run() == true)
	`, nil)
}

func BenchmarkVM_BoolClearByNilThenUpgrade(b *testing.B) {
	runBenchLua(b, `
		function run()
			local a = {}
			for i = 1, 4096 do a[i] = true end
			for i = 1, 4096 do a[i] = nil end
			a[1] = "str"
			return a[1]
		end
		assert(run() == "str")
	`, nil)
}

func BenchmarkVM_SparseAbsorbWithGrow(b *testing.B) {
	runBenchLua(b, `
		function run()
			local t = {}
			t[40] = "forty"
			for i = 1, 32 do t[i] = i end
			t[41] = 41
			return t[40]
		end
		assert(run() == "forty")
	`, nil)
}

func BenchmarkVM_ArrayStoreOnly(b *testing.B) {
	runBenchLua(b, `
		local a = {}
		for i = 1, 1000 do a[i] = i end
		function run()
			for i = 1, 1000 do
				a[i] = i + 1
			end
			return a[1000]
		end
		assert(run() == 1001)
	`, nil)
}

func BenchmarkVM_ArrayFill(b *testing.B) {
	runBenchLua(b, `
		function run()
			local a = {}
			for i = 1, 1000 do
				a[i] = i
			end
			return a[1000]
		end
		assert(run() == 1000)
	`, nil)
}

func BenchmarkVM_PairsAlternatingHoles(b *testing.B) {
	runBenchLua(b, `
		local t = {}
		for i = 1, 4096 do t[i] = i end
		for i = 2, 4096, 2 do t[i] = nil end
		function run()
			local s = 0
			for k, v in pairs(t) do
				s = s + v
			end
			return s
		end
		assert(run() == 4194304)
	`, nil)
}

func BenchmarkVM_PairsRandom25PercentHoles(b *testing.B) {
	runBenchLua(b, `
		local t = {}
		local x = 24681
		local live = 0
		for i = 1, 4096 do
			x = (x * 16807) % 2147483647
			if x >= 536870912 then
				t[i] = i
				live = live + 1
			end
		end
		assert(live >= 2950 and live <= 3200, "unexpected live count: " .. live)
		function run()
			local s = 0
			for k, v in pairs(t) do s = s + v end
			return s
		end
	`, nil)
}

func BenchmarkVM_PairsRandom50PercentHoles(b *testing.B) {
	runBenchLua(b, `
		local t = {}
		local x = 13579
		local live = 0
		for i = 1, 4096 do
			x = (x * 16807) % 2147483647
			if x < 1073741824 then
				t[i] = i
				live = live + 1
			end
		end
		assert(live >= 1900 and live <= 2200, "unexpected live count: " .. live)
		function run()
			local s = 0
			for k, v in pairs(t) do s = s + v end
			return s
		end
	`, nil)
}

func BenchmarkVM_PairsBoolSparse(b *testing.B) {
	runBenchLua(b, `
		local t = {}
		for i = 1, 4096 do
			if i % 3 == 0 then t[i] = true end
		end
		function run()
			local c = 0
			for k, v in pairs(t) do
				if v then c = c + 1 end
			end
			return c
		end
		assert(run() == 1365)
	`, nil)
}

func BenchmarkVM_TableInsertDense(b *testing.B) {
	runBenchLua(b, `
		function run()
			local a = {}
			for i = 1, 1000 do
				table.insert(a, i)
			end
			return #a
		end
		assert(run() == 1000)
	`, nil)
}

func BenchmarkGo_LTableAppendNumber(b *testing.B) {
	L := NewState()
	defer L.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tb := L.CreateTable(0, 0)
		for j := 1; j <= 1000; j++ {
			tb.Append(LNumber(j))
		}
	}
}

func BenchmarkGo_LTableAppendAny(b *testing.B) {
	L := NewState()
	defer L.Close()
	v := LString("item")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tb := L.CreateTable(0, 0)
		for j := 1; j <= 1000; j++ {
			tb.Append(v)
		}
	}
}

func BenchmarkVM_CoroutineResumeDirect(b *testing.B) {
	runBenchLua(b, `
		local resume, yield = coroutine.resume, coroutine.yield
		local co = coroutine.create(function(v)
			while true do
				v = yield(v + 1)
			end
		end)
		function run()
			local v = 0
			local ok
			for i = 1, 2000 do
				ok, v = resume(co, v)
			end
			return v
		end
		assert(run() == 2000)
	`, nil)
}

func BenchmarkVM_CoroutineResumeArrayLookup(b *testing.B) {
	runBenchLua(b, `
		local resume, yield = coroutine.resume, coroutine.yield
		local co = coroutine.create(function(v)
			while true do
				v = yield(v + 1)
			end
		end)
		local a = { co }
		local k = 1
		function run()
			local v = 0
			local ok
			for i = 1, 2000 do
				ok, v = resume(a[k], v)
			end
			return v
		end
		assert(run() == 2000)
	`, nil)
}

func BenchmarkGo_RawSetIntNum(b *testing.B) {
	L := NewState()
	defer L.Close()
	tb := L.CreateTable(256, 0)
	for j := 1; j <= 256; j++ {
		tb.RawSetInt(j, LNumber(j))
	}
	var v LValue = LNumber(42)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := 1; j <= 256; j++ {
			tb.RawSetInt(j, v)
		}
	}
}

func BenchmarkGo_RawSetIntAny(b *testing.B) {
	L := NewState()
	defer L.Close()
	tb := L.CreateTable(256, 0)
	var v LValue = LString("item")
	for j := 1; j <= 256; j++ {
		tb.RawSetInt(j, v)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := 1; j <= 256; j++ {
			tb.RawSetInt(j, v)
		}
	}
}

func BenchmarkGo_RawGetIntBool(b *testing.B) {
	L := NewState()
	defer L.Close()
	tb := L.CreateTable(256, 0)
	for j := 1; j <= 256; j++ {
		tb.RawSetInt(j, LBool(j%2 == 0))
	}
	var sink LValue
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := 1; j <= 256; j++ {
			sink = tb.RawGetInt(j)
		}
	}
	runtime.KeepAlive(sink)
}
